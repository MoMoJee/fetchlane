package tasks

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/MoMoJee/fetchlane/internal/httpapi"
	"github.com/MoMoJee/fetchlane/internal/identity"
)

// Built from the same SQLite snapshot as the task, including batched task lists.
const routeFields = `CASE WHEN routing_mode<>'' THEN (
 WITH routes(attempt,engine,node,phase,received,total,speed,sampled,started,reason,primary_route,active) AS (
   SELECT attempt_id,backend,surge_node_id,state,COALESCE(received_bytes,0),COALESCE(byte_total,NULLIF(source_bytes,0)),speed_bps,sample_at,started_at,reason,1,state IN ('dispatching','running','reconciling','finalizing','cancel_requested') WHERE backend<>''
   UNION ALL SELECT attempt_id,backend,surge_node_id,phase,received_bytes,total_bytes,speed_bps,sample_at,started_at,stop_reason,0,reserved_bytes>0 FROM task_races WHERE task_id=tasks.id
   UNION ALL SELECT '',backend,'','waiting',0,NULL,NULL,NULL,NULL,reason,0,0 FROM task_route_decisions d WHERE d.task_id=tasks.id AND d.backend<>tasks.backend AND NOT EXISTS(SELECT 1 FROM task_races r WHERE r.task_id=d.task_id AND r.backend=d.backend AND (r.attempted OR r.reserved_bytes>0))
 ) SELECT json_group_array(json_object('attempt_id',attempt,'downloader_id',engine,'node_id',node,'status',phase,
 'received_bytes',CAST(received AS TEXT),'total_bytes',CAST(total AS TEXT),'speed_bps',speed,'sample_time',sampled,
 'started_time',started,'reason',reason,'primary',primary_route,'active',active,
 'rate_5',(SELECT max(0,received-p.received_bytes)*1.0/(sampled-p.observed_at) FROM race_progress_samples p WHERE p.task_id=tasks.id AND p.attempt_id=attempt AND p.observed_at BETWEEN MAX(COALESCE(started,0),sampled-9) AND sampled-5 ORDER BY p.observed_at DESC LIMIT 1),
 'rate_15',(SELECT max(0,received-p.received_bytes)*1.0/(sampled-p.observed_at) FROM race_progress_samples p WHERE p.task_id=tasks.id AND p.attempt_id=attempt AND p.observed_at BETWEEN MAX(COALESCE(started,0),sampled-19) AND sampled-15 ORDER BY p.observed_at DESC LIMIT 1))) FROM routes
 ) END`

type routeView struct {
	Attempt    string   `json:"attempt_id,omitempty"`
	Backend    string   `json:"downloader_id"`
	Node       string   `json:"node_id,omitempty"`
	State      string   `json:"status"`
	Received   string   `json:"received_bytes"`
	Total      string   `json:"total_bytes,omitempty"`
	Speed      *int64   `json:"speed_bps,omitempty"`
	Rate5      *float64 `json:"rate_5,omitempty"`
	Rate15     *float64 `json:"rate_15,omitempty"`
	SampleTime int64    `json:"sample_time,omitempty"`
	Started    int64    `json:"started_time,omitempty"`
	Reason     string   `json:"reason,omitempty"`
	Primary    int      `json:"primary"`
	Active     int      `json:"active"`
	ETA        *float64 `json:"eta_seconds,omitempty"`
	CanStop    bool     `json:"can_stop"`
}

type routingView struct {
	Candidates     []routeView `json:"candidates"`
	Active         int         `json:"active_count"`
	CleanupPending int         `json:"cleanup_pending"`
	Leader         string      `json:"leader_attempt_id,omitempty"`
	LeadingEngine  string      `json:"leading_downloader_id,omitempty"`
	Winner         string      `json:"winner_attempt_id,omitempty"`
	Extra          string      `json:"extra_bytes"`
}

func (t *Task) readRoutes(raw []byte, now time.Time) error {
	if len(raw) == 0 {
		return nil
	}
	view := &routingView{}
	if err := json.Unmarshal(raw, &view.Candidates); err != nil {
		return err
	}
	terminal := t.State == "ready" || t.State == "failed" || t.State == "cancelled"
	var extra, leadingBytes int64
	var leadingETA *float64
	for _, r := range view.Candidates {
		if terminal && r.Active != 0 {
			view.CleanupPending++
		}
		if !terminal && r.Active != 0 && routeCanStop(r.State) && r.Reason != "race_primary_failed" {
			view.Active++
		}
	}
	for i := range view.Candidates {
		r := &view.Candidates[i]
		received, _ := strconv.ParseInt(r.Received, 10, 64)
		total, _ := strconv.ParseInt(r.Total, 10, 64)
		if t.State == "ready" && r.Primary != 0 {
			view.Winner = r.Attempt
		} else if r.Primary == 0 {
			extra += received
		}
		r.CanStop = view.Active > 1 && r.Active != 0 && routeCanStop(r.State) && r.Reason != "race_primary_failed" && t.State != "cancel_requested"
		if terminal || r.Active == 0 || (r.State != "running" && r.State != "finalizing" && r.State != "complete") || t.State == "cancel_requested" {
			continue
		}
		complete := r.State == "finalizing" || r.State == "complete"
		if !complete && received == 0 {
			continue
		}
		if !complete && (r.SampleTime == 0 || now.Unix()-r.SampleTime > 15) {
			r.Speed, r.Rate5, r.Rate15 = nil, nil, nil
			continue
		}
		rate := 0.0
		if r.Speed != nil {
			rate = float64(*r.Speed)
		}
		if r.Rate5 != nil {
			rate = *r.Rate5
		}
		if r.Rate15 != nil {
			rate = rate*.7 + *r.Rate15*.3
		}
		if complete || (total > 0 && rate > 0) {
			eta := 0.0
			if !complete {
				eta = float64(max(0, total-received)) / rate
			}
			r.ETA = &eta
		}
		if view.Leader == "" || (r.ETA != nil && (leadingETA == nil || *r.ETA < *leadingETA)) || (r.ETA == nil && leadingETA == nil && received > leadingBytes) {
			view.Leader, view.LeadingEngine, leadingBytes, leadingETA = r.Attempt, r.Backend, received, r.ETA
		}
	}
	view.Extra = strconv.FormatInt(extra, 10)
	t.Routing = view
	return nil
}

func routeCanStop(state string) bool {
	switch state {
	case "dispatching", "running", "reconciling", "finalizing", "complete", "standby":
		return true
	default:
		return false
	}
}

func (s Service) stopRoute(ctx context.Context, owner, id, attempt string) (Task, error) {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return Task{}, err
	}
	defer tx.Rollback()
	var primary, backend, state, mode, reason string
	err = tx.QueryRowContext(ctx, `SELECT attempt_id,backend,state,routing_mode,reason FROM tasks WHERE id=? AND owner_id=?`, id, owner).Scan(&primary, &backend, &state, &mode, &reason)
	if errors.Is(err, sql.ErrNoRows) {
		return Task{}, missing()
	}
	if err != nil {
		return Task{}, err
	}
	var duplicate bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM task_route_stops WHERE task_id=? AND attempt_id=?)`, id, attempt).Scan(&duplicate); err != nil {
		return Task{}, err
	}
	if duplicate {
		tx.Rollback()
		return s.get(ctx, owner, id)
	}
	if mode == "" || state == "ready" || state == "failed" || state == "cancel_requested" || state == "cancelled" {
		return Task{}, httpapi.NewProblem(409, "route_not_active", "The task has no individually stoppable routes")
	}
	var count int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM task_races WHERE task_id=? AND reserved_bytes>0 AND phase IN ('dispatching','running','reconciling','complete','standby') AND saved_state<>'race_primary_failed'`, id).Scan(&count); err != nil {
		return Task{}, err
	}
	if primary == attempt {
		if !routeCanStop(state) || reason == "race_primary_failed" || count == 0 {
			return Task{}, httpapi.NewProblem(409, "last_active_route", "Use task cancellation to stop the last active route")
		}
		_, err = tx.ExecContext(ctx, `UPDATE tasks SET state='cancel_requested',reason=?,cancel_ack=NOT submit_started AND job_id='',revision=revision+1,updated_at=? WHERE id=? AND attempt_id=?`, routeUserStop, time.Now().Unix(), id, attempt)
	} else {
		var phase string
		err = tx.QueryRowContext(ctx, `SELECT backend,phase FROM task_races WHERE task_id=? AND attempt_id=? AND reserved_bytes>0`, id, attempt).Scan(&backend, &phase)
		if errors.Is(err, sql.ErrNoRows) {
			return Task{}, httpapi.NewProblem(404, "route_not_found", "Route not found")
		}
		if err != nil {
			return Task{}, err
		}
		if routeCanStop(state) && reason != "race_primary_failed" {
			count++
		}
		if !routeCanStop(phase) || count < 2 {
			return Task{}, httpapi.NewProblem(409, "last_active_route", "Use task cancellation to stop the last active route")
		}
		_, err = tx.ExecContext(ctx, `UPDATE task_races SET phase='stopping',stop_reason=? WHERE task_id=? AND attempt_id=?`, routeUserStop, id, attempt)
	}
	if err != nil {
		return Task{}, err
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO task_route_stops(task_id,backend,attempt_id) VALUES(?,?,?)`, id, backend, attempt); err != nil {
		return Task{}, err
	}
	if err := noteRoute(ctx, tx, id, backend, routeUserStop); err != nil {
		return Task{}, err
	}
	if err := tx.Commit(); err != nil {
		return Task{}, err
	}
	return s.get(ctx, owner, id)
}

func (s Service) stopRouteHTTP(w http.ResponseWriter, r *http.Request, user identity.Principal) error {
	task, err := s.stopRoute(r.Context(), user.ID, r.PathValue("id"), r.PathValue("attempt"))
	if err == nil {
		httpapi.WriteJSON(w, http.StatusAccepted, task)
	}
	return err
}
