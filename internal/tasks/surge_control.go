package tasks

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"net/http"
	"regexp"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/MoMoJee/fetchlane/internal/downloaders/surge"
	"github.com/MoMoJee/fetchlane/internal/httpapi"
	"github.com/MoMoJee/fetchlane/internal/identity"
)

const surgeFaultDrain = 30 * time.Second
const surgeDrainLimit = 3 * time.Minute

// Allow a minute-aligned collector to first see the outage and then sustain
// its three-minute alert. Until then leave the pool evidence visible.
const surgePoolObservation = 5 * time.Minute
const surgeRecoveryBackoff = time.Minute
const surgeStopReason = "surge_fault_stopping"

var operationID = regexp.MustCompile(`^[0-9a-f]{32}$`)

type surgeView interface {
	Snapshot() surge.ViewSnapshot
	NodeOperation(context.Context, surge.NodeOperationRequest) (surge.NodeOperationResult, error)
}

type SurgeControl struct {
	db         *sql.DB
	view       surgeView
	basicReady func() bool
	// Admissions commit their database reservation under this lock. Once an
	// operation is queued no other Surge primary or competing attempt can enter.
	admission   sync.Mutex
	latest      atomic.Pointer[surgeOperation]
	lastWrite   atomic.Pointer[surgeOperation]
	initialized atomic.Bool
	// Only the controller loop accesses the fallback clock for older gateways.
	poolFailedSince time.Time
}

type surgeOperation struct {
	ID         string `json:"id"`
	Actor      string `json:"-"`
	Mode       string `json:"mode"`
	Target     string `json:"target_node_id"`
	Previous   string `json:"previous_node_id"`
	Actual     string `json:"actual_node_id"`
	Restore    string `json:"-"`
	State      string `json:"state"`
	Reason     string `json:"reason"`
	Created    int64  `json:"created_at"`
	Authorized *int64 `json:"-"`
	Finished   *int64 `json:"finished_at"`
}

func NewSurgeControl(db *sql.DB, view *surge.ViewTurbo, ready func() bool) *SurgeControl {
	c := &SurgeControl{db: db, basicReady: ready}
	if view != nil {
		c.view = view
	}
	return c
}

func (op *surgeOperation) active() bool {
	return op != nil && (op.State == "draining" || op.State == "authorized")
}

func (c *SurgeControl) snapshot() surge.ViewSnapshot {
	if c.view != nil {
		return c.view.Snapshot()
	}
	return surge.ViewSnapshot{Status: surge.ViewStatus{Reason: "basic_readiness"}}
}

func operationSupport(view surge.ViewSnapshot, mode string) bool {
	if view.Capabilities.Operations != 1 {
		return false
	}
	if mode == "manual" {
		return view.Capabilities.Switch
	}
	return view.Capabilities.Failover
}

func (c *SurgeControl) health() surgeHealth {
	view, op := c.snapshot(), c.latest.Load()
	if c.view == nil && !c.basicReady() {
		view.Status.Reason = "readiness_unavailable"
	}
	now := time.Now()
	switching := op.active()
	if switching && op.Mode == "failover" && op.State == "draining" && view.AllCandidatesFailed(now) {
		switching = false
	}
	result := surgeHealth{Summary: summarizeView(view, c.basicReady(), switching, now), CurrentID: view.Status.CurrentID,
		CurrentName: view.Status.CurrentName, SessionCheckedAt: view.Status.SessionCheckedAt, Nodes: append([]surge.NodeHealth{}, view.Nodes...), Operation: op}
	result.DispatchPaused = c.nodeFence(view, op)
	result.CanSwitch = operationSupport(view, "manual") && !op.active() && surge.Fresh(view.Status.SampledAt, time.Now()) &&
		result.Summary.Session != "waiting_for_login" && result.Summary.Session != "reauth_required"
	return result
}

func (c *SurgeControl) Ready() bool {
	if !c.initialized.Load() || !c.basicReady() {
		return false
	}
	view := c.snapshot()
	if c.nodeFence(view, c.latest.Load()) {
		return false
	}
	if c.view == nil {
		return true
	}
	return view.Status.Ready != nil && *view.Status.Ready && view.Status.Session != "reauthentication_required" && view.Status.Session != "waiting_for_login"
}

func (c *SurgeControl) nodeFence(view surge.ViewSnapshot, op *surgeOperation) bool {
	// After an authorized write, only a verified return to the former exit or
	// a subsequent verified operation can clear the fence.
	lastWrite := c.lastWrite.Load()
	// A failed receipt can describe a partially applied operation. Require an
	// observation newer than the receipt before reopening the former exit.
	return op.active() || (lastWrite != nil && lastWrite.State == "failed" && (lastWrite.Finished == nil || !observedExit(view, lastWrite.Previous, *lastWrite.Finished)))
}

func observedExit(view surge.ViewSnapshot, node string, since int64) bool {
	status := view.Status
	now := time.Now()
	if node == "" || status.CurrentID != node || status.Ready == nil || !*status.Ready ||
		!surge.Fresh(status.SampledAt, now) || status.SampledAt.Unix() <= since {
		return false
	}
	return slices.ContainsFunc(view.Nodes, func(n surge.NodeHealth) bool {
		return n.ID == node && n.Health == "healthy" && n.Evidence == "proxy_https" &&
			surge.Fresh(n.CheckedAt, now) && n.CheckedAt.Unix() > since
	})
}

func viewFault(view surge.ViewSnapshot) bool {
	return view.Status.Ready != nil && !*view.Status.Ready && view.Status.Link == "unhealthy" && view.Status.Reason == "proxy_probe_failed" &&
		view.Status.Session != "reauthentication_required" && view.Status.Session != "waiting_for_login"
}

func recoveryNeeded(view surge.ViewSnapshot) bool {
	status := view.Status
	return viewFault(view) || (status.Ready != nil && !*status.Ready && status.Link == "unhealthy" &&
		status.Reason == "node_operation_failed" && status.Session != "reauthentication_required" && status.Session != "waiting_for_login")
}

func (c *SurgeControl) poolReprobeDue(view surge.ViewSnapshot, now time.Time) bool {
	poolFailed := view.AllCandidatesFailed(now)
	if !poolFailed {
		c.poolFailedSince = time.Time{}
	} else if since := view.Status.PoolFailureSince; since != nil && !since.After(now) && !since.After(*view.Status.SampledAt) {
		c.poolFailedSince = *since
	} else if c.poolFailedSince.IsZero() {
		c.poolFailedSince = now
	}
	if !poolFailed {
		return false
	}
	lifetime := view.Capabilities.FailureEvidenceSeconds
	return lifetime > int(surgePoolObservation.Seconds()) && lifetime <= 600 && now.Sub(c.poolFailedSince) >= surgePoolObservation
}

func (c *SurgeControl) recoveryDue(view surge.ViewSnapshot, op *surgeOperation, now time.Time) bool {
	mayReprobe := c.poolReprobeDue(view, now)
	if !operationSupport(view, "failover") || !surge.Fresh(view.Status.SampledAt, now) || !recoveryNeeded(view) {
		return false
	}
	if op != nil && (op.Finished == nil || now.Sub(time.Unix(*op.Finished, 0)) < surgeRecoveryBackoff) {
		return false
	}
	if view.AllCandidatesFailed(now) {
		return mayReprobe
	}
	return slices.ContainsFunc(view.Nodes, func(n surge.NodeHealth) bool {
		return n.Candidate && n.ID != view.Status.CurrentID && n.Health != "unhealthy"
	})
}

func (c *SurgeControl) run(ctx context.Context) {
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for ctx.Err() == nil {
		if err := c.tick(ctx); err != nil && ctx.Err() == nil {
			slog.Warn("Surge node operation awaiting reconciliation")
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

const operationFields = `id,actor_id,mode,target_node_id,previous_node_id,actual_node_id,restore_node_id,state,reason,created_at,authorized_at,finished_at`

func readSurgeOperation(row *sql.Row) (*surgeOperation, error) {
	var op surgeOperation
	err := row.Scan(&op.ID, &op.Actor, &op.Mode, &op.Target, &op.Previous, &op.Actual, &op.Restore, &op.State, &op.Reason, &op.Created, &op.Authorized, &op.Finished)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &op, nil
}

func (c *SurgeControl) tick(ctx context.Context) error {
	if !c.initialized.Load() {
		// Read the durable gate before allowing any admission after a restart.
		c.admission.Lock()
		op, err := readSurgeOperation(c.db.QueryRowContext(ctx, `SELECT `+operationFields+` FROM surge_node_operations ORDER BY rowid DESC LIMIT 1`))
		if err == nil {
			var lastWrite *surgeOperation
			lastWrite, err = readSurgeOperation(c.db.QueryRowContext(ctx, `SELECT `+operationFields+` FROM surge_node_operations WHERE authorized_at IS NOT NULL ORDER BY rowid DESC LIMIT 1`))
			if err == nil {
				c.lastWrite.Store(lastWrite)
				c.latest.Store(op)
				c.initialized.Store(true)
			}
		}
		c.admission.Unlock()
		if err != nil {
			return err
		}
	}
	view, op := c.snapshot(), c.latest.Load()
	if !op.active() {
		if c.recoveryDue(view, op, time.Now()) {
			_, err := c.enqueue(ctx, httpapi.RequestID(), "", "failover", "")
			return err
		}
		return nil
	}
	if op.State == "draining" {
		return c.drain(ctx, *op, view)
	}
	if time.Since(time.Unix(*op.Authorized, 0)) >= surgeDrainLimit && op.Reason == "verifying_exit" {
		return c.transition(ctx, *op, "authorized", "operation_unconfirmed", view.Status.CurrentID)
	}
	if !operationSupport(view, op.Mode) {
		return nil
	}
	result, err := c.view.NodeOperation(ctx, surge.NodeOperationRequest{ID: op.ID, Mode: op.Mode, TargetID: op.Target, RestoreID: op.Restore})
	if err != nil {
		return err
	}
	if result.ID != op.ID {
		return errors.New("Surge node operation ID mismatch")
	}
	actual := result.ActualID
	if !surge.NodeID.MatchString(actual) {
		actual = ""
	}
	if result.RequiresVerification && (result.State == "succeeded" || result.State == "restored") {
		return c.transition(ctx, *op, "failed", "upstream_operation_failed", actual)
	}
	switch result.State {
	case "succeeded":
		if (op.Mode == "manual" && actual != op.Target) || !observedExit(view, actual, *op.Authorized) {
			return nil
		}
		return c.transition(ctx, *op, "succeeded", "proxy_verified", actual)
	case "restored":
		if actual != op.Restore || !observedExit(view, actual, *op.Authorized) {
			return nil
		}
		return c.transition(ctx, *op, "restored", "restored_previous_exit", actual)
	case "failed":
		return c.transition(ctx, *op, "failed", "upstream_operation_failed", actual)
	}
	return nil
}

func (c *SurgeControl) enqueue(ctx context.Context, id, actor, mode, target string) (*surgeOperation, error) {
	c.admission.Lock()
	defer c.admission.Unlock()
	existing, err := readSurgeOperation(c.db.QueryRowContext(ctx, `SELECT `+operationFields+` FROM surge_node_operations WHERE id=?`, id))
	if err != nil {
		return nil, err
	}
	if existing != nil {
		if existing.Mode != mode || existing.Actor != actor || existing.Target != target {
			return nil, httpapi.NewProblem(409, "switch_id_reused", "Switch ID is already in use")
		}
		return existing, nil
	}
	if !c.initialized.Load() || c.latest.Load().active() {
		return nil, httpapi.NewProblem(409, "switch_in_progress", "A Surge switch is already being processed")
	}
	view := c.snapshot()
	if !operationSupport(view, mode) || !surge.Fresh(view.Status.SampledAt, time.Now()) || view.Status.Session == "waiting_for_login" || view.Status.Session == "reauthentication_required" {
		return nil, httpapi.NewProblem(409, "node_switch_unavailable", "ViewTurbo node switching is unavailable")
	}
	if mode == "manual" && (target == view.Status.CurrentID || !slices.ContainsFunc(view.Nodes, func(n surge.NodeHealth) bool { return n.ID == target && n.Candidate && n.Health != "unhealthy" })) {
		return nil, httpapi.NewProblem(409, "node_not_selectable", "The selected node is no longer eligible")
	}
	op := surgeOperation{ID: id, Actor: actor, Mode: mode, Target: target, Previous: view.Status.CurrentID, State: "draining", Reason: "draining_attempts", Created: time.Now().Unix()}
	tx, err := c.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, `INSERT INTO surge_node_operations(id,actor_id,mode,target_node_id,previous_node_id,restore_node_id,state,reason,created_at) VALUES(?,?,?,?,?,?,?,?,?)`, id, actor, mode, target, op.Previous, "", op.State, op.Reason, op.Created); err != nil {
		return nil, err
	}
	if err := auditSurge(ctx, tx, op); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		c.initialized.Store(false)
		return nil, err
	}
	c.latest.Store(&op)
	return &op, nil
}

func (c *SurgeControl) drain(ctx context.Context, op surgeOperation, view surge.ViewSnapshot) error {
	if op.Mode == "failover" && view.Status.Ready != nil && *view.Status.Ready {
		return c.transition(ctx, op, "succeeded", "exit_recovered", view.Status.CurrentID)
	}
	age := time.Since(time.Unix(op.Created, 0))
	var busy bool
	if err := c.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM tasks WHERE backend='surge' AND state IN ('dispatching','running','reconciling','finalizing','cancel_requested')
 UNION ALL SELECT 1 FROM task_races WHERE backend='surge' AND reserved_bytes>0 AND phase <> 'complete')`).Scan(&busy); err != nil {
		return err
	}
	if age >= surgeDrainLimit {
		return c.transition(ctx, op, "failed", "drain_timeout", view.Status.CurrentID)
	}
	if busy || !operationSupport(view, op.Mode) || !surge.Fresh(view.Status.SampledAt, time.Now()) {
		return nil
	}
	if op.Mode == "manual" && view.Status.CurrentID != op.Previous {
		return c.transition(ctx, op, "failed", "exit_changed", view.Status.CurrentID)
	}
	if op.Mode == "failover" {
		now := time.Now()
		if view.AllCandidatesFailed(now) && !c.poolReprobeDue(view, now) {
			// The last missing evidence can arrive while work is draining.
			return c.transition(ctx, op, "failed", "pool_observation", view.Status.CurrentID)
		}
		if !recoveryNeeded(view) {
			return nil
		}
	}
	if view.Status.Session == "waiting_for_login" || view.Status.Session == "reauthentication_required" {
		return nil
	}
	if op.Mode == "manual" && !slices.ContainsFunc(view.Nodes, func(n surge.NodeHealth) bool {
		return n.ID == op.Target && n.Candidate && n.Health != "unhealthy"
	}) {
		return c.transition(ctx, op, "failed", "node_not_selectable", view.Status.CurrentID)
	}
	if observedExit(view, op.Previous, 0) && slices.ContainsFunc(view.Nodes, func(n surge.NodeHealth) bool {
		return n.ID == op.Previous && n.Candidate
	}) {
		op.Restore = op.Previous
	}
	return c.transition(ctx, op, "authorized", "verifying_exit", view.Status.CurrentID)
}

func (c *SurgeControl) transition(ctx context.Context, op surgeOperation, state, reason, actual string) error {
	tx, err := c.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	now := time.Now().Unix()
	op.State, op.Reason, op.Actual = state, reason, actual
	if state != "authorized" {
		op.Finished = &now
	} else if op.Authorized == nil {
		op.Authorized = &now
	}
	if _, err := tx.ExecContext(ctx, `UPDATE surge_node_operations SET state=?,reason=?,actual_node_id=?,restore_node_id=?,authorized_at=?,finished_at=? WHERE id=?`, state, reason, actual, op.Restore, op.Authorized, op.Finished, op.ID); err != nil {
		return err
	}
	if err := auditSurge(ctx, tx, op); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		c.initialized.Store(false)
		return err
	}
	if op.Authorized != nil {
		c.lastWrite.Store(&op)
	}
	c.latest.Store(&op)
	return nil
}

func auditSurge(ctx context.Context, tx *sql.Tx, op surgeOperation) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO audit_events(actor_id,action,subject_id,created_at,detail_json) VALUES(NULLIF(?,''),'surge_node_operation',?,?,json_object('mode',?,'state',?,'reason',?,'target_node_id',?,'actual_node_id',?))`, op.Actor, op.ID, time.Now().Unix(), op.Mode, op.State, op.Reason, op.Target, op.Actual)
	return err
}

func (s Service) adminSurgeSwitch(w http.ResponseWriter, r *http.Request, p identity.Principal) error {
	if !p.Session {
		return httpapi.NewProblem(403, "session_required", "Switching nodes requires an administrator browser session")
	}
	if s.DownloaderHealth == nil || s.DownloaderHealth.Surge == nil {
		return httpapi.NewProblem(409, "node_switch_unavailable", "ViewTurbo node switching is unavailable")
	}
	var input struct {
		ID     string `json:"id"`
		NodeID string `json:"node_id"`
	}
	if err := httpapi.ReadJSONLimit(w, r, &input, 2048); err != nil || !operationID.MatchString(input.ID) || !surge.NodeID.MatchString(input.NodeID) {
		return httpapi.NewProblem(400, "invalid_node_switch", "Invalid node switch request")
	}
	op, err := s.DownloaderHealth.Surge.enqueue(r.Context(), input.ID, p.ID, "manual", input.NodeID)
	if err != nil {
		return err
	}
	w.Header().Set("Cache-Control", "no-store")
	httpapi.WriteJSON(w, http.StatusAccepted, op)
	return nil
}
func (s Service) surgeControl() *SurgeControl {
	if s.DownloaderHealth == nil {
		return nil
	}
	return s.DownloaderHealth.Surge
}

func (c *SurgeControl) waitingReason() string {
	health := c.health()
	switch health.Summary.Pool {
	case "switching":
		return "surge_switch_in_progress"
	case "reauth_required", "waiting_for_login":
		return "surge_login_required"
	case "all_failed":
		return "surge_all_candidates_failed"
	}
	if health.DispatchPaused {
		return "surge_restore_pending"
	}
	return "surge_proxy_unavailable"
}

func (s Service) stopForSurgeFault() bool {
	c := s.surgeControl()
	if c == nil {
		return false
	}
	op := c.latest.Load()
	return op != nil && op.Mode == "failover" && op.State == "draining" &&
		time.Since(time.Unix(op.Created, 0)) >= surgeFaultDrain && recoveryNeeded(c.snapshot())
}

func (s Service) surgeNodeID(backend string) string {
	if backend == "surge" {
		if c := s.surgeControl(); c != nil {
			return c.snapshot().Status.CurrentID
		}
	}
	return ""
}
