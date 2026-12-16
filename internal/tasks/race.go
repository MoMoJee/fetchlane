package tasks

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/MoMoJee/fetchlane/internal/downloaders"
	"github.com/MoMoJee/fetchlane/internal/httpapi"
)

const activeAttempts = `SELECT owner_id,backend,id AS task_id,state,0 AS race FROM tasks WHERE state IN ('dispatching','running','reconciling','finalizing','cancel_requested')
	UNION ALL SELECT t.owner_id,r.backend,r.task_id,
	CASE WHEN r.phase IN ('failed','stopped') THEN r.phase
	     WHEN t.state IN ('ready','failed','cancelled') OR
	          (t.state='cancel_requested' AND (t.routing_mode='' OR t.reason NOT IN ('smart_route_rotate','smart_route_user_stop','surge_fault_stopping'))) THEN 'stopping'
	     ELSE r.phase END,1 FROM task_races r JOIN tasks t ON t.id=r.task_id WHERE r.reserved_bytes>0`
const activeAttemptsCount = `SELECT count(*),COALESCE(sum(owner_id=?),0) FROM (` + activeAttempts + `)`

func backendSlots(ctx context.Context, tx *sql.Tx, engine Engine) (count, limit int, err error) {
	err = tx.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM (`+activeAttempts+`) WHERE backend=?),
		min(?,COALESCE((SELECT slots FROM backend_policies WHERE backend=?),?))`, engine.ID, engine.Slots, engine.ID, engine.Slots).Scan(&count, &limit)
	return
}

func (s Service) dispatchRaces(ctx context.Context, launch func(string, bool)) {
	rows, err := s.DB.QueryContext(ctx, `SELECT DISTINCT t.id,t.routing_mode<>'' FROM tasks t LEFT JOIN task_races r ON r.task_id=t.id
		WHERE (r.reserved_bytes>0 AND (t.routing_mode='' OR t.state IN ('ready','failed','cancelled'))) OR (t.routing_mode='' AND ? AND r.task_id IS NULL AND t.requested_backend='' AND t.backend IN ('surge','aria2','xunlei')
		AND t.state IN ('dispatching','running','reconciling') AND t.source_host<>''
		AND NOT EXISTS(SELECT 1 FROM task_failovers f WHERE f.task_id=t.id))
		ORDER BY r.reserved_bytes IS NULL, t.started_at, t.id LIMIT 1024`, s.SurgeRouting.hasReplayHosts())
	if err != nil {
		return
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var smart bool
		if rows.Scan(&id, &smart) == nil {
			launch(id, smart)
		}
	}
}

type raceWork struct {
	work
	parentState, savedState     string
	started, received, reserved int64
	speed                       *int64
	node                        string
}

func (s Service) loadRace(ctx context.Context, id string, attempt ...string) (r raceWork, err error) {
	r.id = id
	key := ""
	if len(attempt) != 0 {
		key = attempt[0]
	}
	err = s.DB.QueryRowContext(ctx, `SELECT t.owner_id,t.state,r.saved_state,t.source_json,t.options_json,t.source_bytes,r.attempt_id,r.backend,r.job_id,r.phase,
		r.submit_started,r.cancel_ack,r.staging_volume,r.staging_map,r.started_at,r.received_bytes,r.reserved_bytes,r.speed_bps,r.surge_node_id,t.routing_mode,t.effective_url,t.reason
		FROM task_races r JOIN tasks t ON t.id=r.task_id WHERE r.task_id=? AND (?='' OR r.attempt_id=?) ORDER BY r.reserved_bytes DESC,r.started_at LIMIT 1`, id, key, key).Scan(
		&r.owner, &r.parentState, &r.savedState, &r.source, &r.options, &r.sourceBytes, &r.attempt, &r.backend, &r.job, &r.state, &r.submitStarted, &r.ack,
		&r.volume, &r.mapping, &r.started, &r.received, &r.reserved, &r.speed, &r.node, &r.routingMode, &r.effectiveURL, &r.reason)
	return
}

func (s Service) admitRace(ctx context.Context, id string, now time.Time) (bool, error) {
	if s.SurgeRouting == nil {
		return false, nil
	}
	if c := s.surgeControl(); c != nil {
		c.admission.Lock()
		defer c.admission.Unlock()
	}
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	var w work
	w.id = id
	var progress raceProgress
	var reserved int64
	var source downloaders.Source
	var options map[string]json.RawMessage
	err = tx.QueryRowContext(ctx, `SELECT owner_id,backend,state,staging_volume,source_json,options_json,source_bytes,reserved_bytes,surge_ip_hint,attempt_id,
		COALESCE(started_at,?),COALESCE(progress_at,started_at,?),COALESCE(received_bytes,0),COALESCE(byte_total,0),COALESCE(speed_bps,0)
		FROM tasks WHERE id=? AND state IN ('dispatching','running','reconciling') AND requested_backend='' AND backend IN ('surge','aria2','xunlei')
		AND NOT EXISTS(SELECT 1 FROM task_failovers WHERE task_id=?) AND NOT EXISTS(SELECT 1 FROM task_races WHERE task_id=?)`, now.Unix(), now.Unix(), id, id, id).Scan(
		&w.owner, &w.backend, &w.state, &w.volume, &w.source, &w.options, &w.sourceBytes, &reserved, &w.ipHint, &w.attempt, &progress.started, &progress.advanced, &progress.received, &progress.total, &progress.speed)
	if err == sql.ErrNoRows {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if err := json.Unmarshal(w.source, &source); err != nil {
		return false, err
	}
	if !s.SurgeRouting.replayable(source) {
		return false, nil
	}
	age := max(0, now.Unix()-progress.started)
	progress.total = max(w.sourceBytes, progress.total)
	cohort := newSelectionCohort(source, "", progress.total)
	hint := s.SurgeRouting.hint(cohort.host, w.ipHint)
	initial := (hint == hintProxy || hint == hintConflict) && cohort.bytes >= largeTransferBytes
	if !initial && age < 5 && w.state != "reconciling" {
		return false, nil
	}
	if err := json.Unmarshal(w.options, &options); err != nil {
		return false, err
	}
	permitted, err := enginePolicy(ctx, tx, w.owner)
	if err != nil {
		return false, err
	}
	var active, user, userMax int
	var disabled bool
	if err := tx.QueryRowContext(ctx, activeAttemptsCount, w.owner).Scan(&active, &user); err != nil {
		return false, err
	}
	if err := tx.QueryRowContext(ctx, `SELECT u.disabled,COALESCE(p.max_running,?) FROM users u LEFT JOIN user_policies p ON p.user_id=u.id WHERE u.id=?`, s.UserMaxRunning, w.owner).Scan(&disabled, &userMax); err != nil {
		return false, err
	}
	if disabled || active >= s.MaxRunning || user >= userMax {
		return false, nil
	}
	var primaryAvailable bool
	for _, engine := range s.Engines {
		if engine.ID == w.backend {
			primaryAvailable = engine.readyFor(source)
			break
		}
	}
	main, err := s.routingEvidence(ctx, tx, source, cohort, w.backend, now)
	if err != nil {
		return false, err
	}
	var next string
	var estimate deliveryEstimate
	for _, engine := range s.Engines {
		if engine.ID == w.backend ||
			(engine.ID != "surge" && engine.ID != "aria2" && engine.ID != "xunlei") ||
			!engine.readyFor(source) || !allowedEngine(permitted, engine.ID) || !engine.supports(source, "") || (w.volume == raidVolume && engine.RAIDAdapter == nil) {
			continue
		}
		if _, err := engine.Capability.RPCOptions(options); err != nil {
			continue
		}
		count, limit, err := backendSlots(ctx, tx, engine)
		if err != nil {
			return false, err
		}
		if count >= limit {
			continue
		}
		evidence, err := s.routingEvidence(ctx, tx, source, cohort, engine.ID, now)
		if err != nil {
			return false, err
		}
		eta := evidence.estimateDelivery(engine.ID, cohort.bytes, float64(count)/float64(limit), hint)
		if next == "" || eta.seconds < estimate.seconds || (eta.seconds == estimate.seconds && engine.ID < next) {
			next, estimate = engine.ID, eta
		}
	}
	if next == "" {
		return false, nil
	}
	if progress.received > 0 {
		progress.recentRate, progress.measured, err = measureRaceProgress(ctx, tx, w, now)
		if err != nil {
			return false, err
		}
	}
	if primaryAvailable && w.state != "reconciling" && !(initial && main.rate == 0 && progress.received == 0) && !progress.warrantsRace(now, main, estimate) {
		return false, nil
	}
	w.attempt = httpapi.RequestID()
	lease := max(reserved, cohort.bytes)
	volume, reason, err := s.dispatchVolume(ctx, tx, w, lease)
	if err != nil || reason != "" {
		return false, err
	}
	for _, engine := range s.Engines {
		if engine.ID == next && volume == raidVolume && engine.RAIDAdapter == nil {
			return false, nil
		}
	}
	_, mapping, err := s.stagingRoot(next, volume, "")
	if err != nil {
		return false, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO task_races(task_id,attempt_id,backend,surge_node_id,phase,staging_volume,staging_map,reserved_bytes,started_at)
		VALUES(?,?,?,?,'dispatching',?,?,?,?)`, id, w.attempt, next, s.surgeNodeID(next), volume, mapping, lease, now.Unix()); err != nil {
		return false, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO audit_events(action,subject_id,created_at,detail_json) VALUES('task_race_started',?,?,json_object('primary',?,'alternate',?,'volume',?,'reserved_bytes',?))`, id, now.Unix(), w.backend, next, volume, lease); err != nil {
		return false, err
	}
	return true, tx.Commit()
}

func (s Service) attemptAdapter(w work) downloaders.Adapter {
	for _, engine := range s.Engines {
		if engine.ID == w.backend {
			if w.volume == raidVolume {
				return engine.RAIDAdapter
			}
			return engine.Adapter
		}
	}
	return nil
}

func (s Service) raceStep(ctx context.Context, id string) error {
	r, err := s.loadRace(ctx, id)
	if err == sql.ErrNoRows {
		admitted, admitErr := s.admitRace(ctx, id, time.Now())
		if admitErr != nil || !admitted {
			return admitErr
		}
		r, err = s.loadRace(ctx, id)
	}
	if err != nil {
		return err
	}
	return s.processRace(ctx, r)
}

func (s Service) processRace(ctx context.Context, r raceWork) error {
	if r.reserved == 0 {
		return nil
	}
	var err error
	if _, _, err := s.stagingRoot(r.backend, r.volume, r.mapping); err != nil {
		return err
	}
	if err := s.checkAttemptStorage(r.volume); err != nil {
		return err
	}
	adapter := s.attemptAdapter(r.work)
	if adapter == nil {
		return errors.New("competing downloader unavailable")
	}
	var attempt downloaders.Attempt
	attempt.ID, attempt.Folder, attempt.TaskID = r.attempt, r.attempt, r.id
	if err := json.Unmarshal(r.source, &attempt.Source); err != nil {
		return err
	}
	if r.effectiveURL != "" {
		attempt.Source.URL = r.effectiveURL
	}
	if err := json.Unmarshal(r.options, &attempt.Options); err != nil {
		return err
	}
	if r.state == "stopped" || r.state == "failed" {
		return s.finishRace(ctx, r, r.state, nil)
	}
	if r.backend == "surge" && (r.state == "dispatching" || r.state == "running" || r.state == "reconciling" || r.state == "standby") && s.stopForSurgeFault() {
		if _, err := s.DB.ExecContext(ctx, `UPDATE task_races SET phase='stopping',stop_reason='surge_fault_stopping',attempted=CASE WHEN stop_reason='smart_route_user_stop' THEN attempted ELSE 0 END WHERE task_id=? AND attempt_id=? AND phase=?`, r.id, r.attempt, r.state); err != nil {
			return err
		}
		return s.stopRace(ctx, r, attempt, adapter)
	}
	if r.state == "stopping" || (r.parentState == "cancel_requested" && (r.routingMode == "" || !routeOnlyStop(r.reason))) || r.parentState == "ready" || r.parentState == "failed" || r.parentState == "cancelled" {
		return s.stopRace(ctx, r, attempt, adapter)
	}
	if r.state == "complete" || r.state == "standby" {
		return nil
	}
	var observation downloaders.Observation
	switch {
	case r.state == "dispatching" && !r.submitStarted:
		if err := s.cleanAttempt(r.backend, r.attempt, r.volume, r.mapping); err != nil {
			return err
		}
		if s.SourcePolicy != nil {
			if err := s.SourcePolicy(ctx, attempt.Source); err != nil {
				return s.finishRace(ctx, r, "failed", err)
			}
		}
		attempt.BeforeSubmit = func(ctx context.Context) error {
			result, err := s.DB.ExecContext(ctx, `UPDATE task_races SET submit_started=1,started_at=? WHERE task_id=? AND attempt_id=? AND phase='dispatching' AND submit_started=0
				AND EXISTS(SELECT 1 FROM tasks WHERE id=? AND (state IN ('dispatching','running','reconciling','finalizing') OR (state='queued' AND routing_mode<>'')))`, time.Now().Unix(), r.id, r.attempt, r.id)
			if err != nil {
				return err
			}
			n, err := result.RowsAffected()
			if err != nil {
				return err
			}
			if n != 1 {
				return errors.New("competing dispatch superseded")
			}
			return nil
		}
		observation, err = adapter.Submit(ctx, attempt)
		var unsubmitted *downloaders.Unsubmitted
		if errors.As(err, &unsubmitted) {
			if r.routingMode != "" {
				if _, e := s.DB.ExecContext(ctx, `UPDATE task_races SET submit_started=0,stop_reason=CASE WHEN stop_reason='' THEN 'submission_unavailable' ELSE stop_reason END WHERE attempt_id=?`, r.attempt); e != nil {
					return e
				}
			}
			return s.finishRace(ctx, r, "failed", err)
		}
		if err != nil && observation.JobID == "" {
			_, updateErr := s.DB.ExecContext(ctx, `UPDATE task_races SET phase=CASE WHEN submit_started THEN 'reconciling' ELSE 'dispatching' END,error_json=? WHERE task_id=? AND attempt_id=? AND phase='dispatching'`, encodeDiagnostic(err, r.id), r.id, r.attempt)
			return updateErr
		}
	case r.job == "":
		observation, err = adapter.Reconcile(ctx, attempt)
	default:
		observation, err = adapter.Query(ctx, r.job)
		if errors.Is(err, downloaders.ErrJobMissing) {
			observation, err = adapter.Reconcile(ctx, attempt)
		}
	}
	if observation.JobID != "" && observation.JobID != r.job {
		if _, e := s.DB.ExecContext(ctx, `UPDATE task_races SET job_id=?,attempted=1 WHERE attempt_id=?`, observation.JobID, r.attempt); e != nil {
			return e
		}
		r.job = observation.JobID
	}
	if observation.Phase == "failed" || observation.Phase == "cancelled" {
		return s.finishRace(ctx, r, "failed", err)
	}
	if err != nil {
		return err
	}
	if observation.JobID == "" {
		return errors.New("competing downloader returned no job identity")
	}
	if err := resumePaused(ctx, adapter, observation); err != nil {
		return err
	}
	if observation.Phase == "complete" {
		outputs, err := adapter.Outputs(ctx, attempt, observation.JobID)
		if err != nil {
			if errors.Is(err, downloaders.ErrInvalidOutput) {
				return s.finishRace(ctx, r, "failed", err)
			}
			return err
		}
		if err := s.checkRaceOutput(ctx, r.work, outputs, max(observation.Total, r.sourceBytes), r.routingMode == ""); err != nil {
			return s.finishRace(ctx, r, "failed", err)
		}
	}
	actual, err := s.attemptStagingUsage(r.work)
	if err != nil {
		return err
	}
	proposed := max(observation.Bytes, observation.Total, actual)
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	phase := "running"
	var completed any
	now := time.Now().Unix()
	if observation.Phase == "complete" {
		phase, completed = "complete", now
	}
	if proposed > r.reserved {
		used, err := s.measureStaging(r.volume)
		if err != nil {
			return err
		}
		limits, err := s.storageHeadroom(ctx, tx, r.owner, r.attempt, r.volume, used)
		if err != nil {
			return err
		}
		if reason := limits.exceeded(proposed); reason != "" {
			if _, err := tx.ExecContext(ctx, `UPDATE task_races SET phase='stopping',job_id=?,error_json=? WHERE task_id=? AND attempt_id=? AND phase NOT IN ('stopped','failed')`, observation.JobID, encodeDiagnostic(budgetProblem(reason), r.id), r.id, r.attempt); err != nil {
				return err
			}
			return tx.Commit()
		}
	}
	received := observation.Bytes
	if r.backend == "xunlei" && received == 0 && observation.Total > 0 {
		received = int64(float64(observation.Total) * observation.Progress / 100)
	}
	if r.routingMode != "" {
		if err := recordRaceProgress(ctx, tx, r.work, time.Unix(now, 0), received); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE task_races SET phase=?,job_id=?,received_bytes=max(received_bytes,?),speed_bps=?,total_bytes=COALESCE(NULLIF(?,0),total_bytes),sample_at=?,attempted=1,reserved_bytes=max(reserved_bytes,?),
		first_byte_at=CASE WHEN ?>0 THEN COALESCE(first_byte_at,?) ELSE first_byte_at END,completed_at=? WHERE task_id=? AND attempt_id=? AND phase NOT IN ('stopping','stopped','failed')`,
		phase, observation.JobID, received, observation.Speed, observation.Total, now, proposed, received, now, completed, r.id, r.attempt); err != nil {
		return err
	}
	return tx.Commit()
}

func (s Service) stopRace(ctx context.Context, r raceWork, attempt downloaders.Attempt, adapter downloaders.Adapter) error {
	if r.job == "" && !r.submitStarted {
		return s.finishRace(ctx, r, "stopped", nil)
	}
	if r.job == "" {
		o, err := adapter.Reconcile(ctx, attempt)
		if err != nil && o.Phase != "failed" {
			return err
		} // Missing may precede a late submit.
		if o.JobID == "" {
			return errors.New("competing attempt still awaiting reconciliation")
		}
		r.job = o.JobID
		if _, err := s.DB.ExecContext(ctx, `UPDATE task_races SET job_id=? WHERE task_id=? AND attempt_id=?`, r.job, r.id, r.attempt); err != nil {
			return err
		}
	}
	o, err := adapter.Query(ctx, r.job)
	if ((r.ack || r.backend == "surge") && errors.Is(err, downloaders.ErrJobMissing)) || o.Phase == "failed" || o.Phase == "complete" || o.Phase == "cancelled" {
		return s.finishRace(ctx, r, "stopped", nil)
	}
	if err != nil && !errors.Is(err, downloaders.ErrJobMissing) {
		return err
	}
	if err := adapter.Cancel(ctx, r.job); err != nil {
		return err
	}
	_, err = s.DB.ExecContext(ctx, `UPDATE task_races SET cancel_ack=1 WHERE task_id=? AND attempt_id=?`, r.id, r.attempt)
	return err
}

func (s Service) finishRace(ctx context.Context, r raceWork, phase string, issue error) error {
	diagnostic := attemptDiagnostic(issue, r.work)
	if _, err := s.DB.ExecContext(ctx, `UPDATE task_races SET phase=?,error_json=COALESCE(?,error_json) WHERE task_id=? AND attempt_id=? AND reserved_bytes>0`, phase, diagnostic, r.id, r.attempt); err != nil {
		return err
	}
	if r.submitStarted || r.job != "" {
		if err := s.cleanupProviderAttempt(ctx, r.work); err != nil {
			return err
		}
	}
	if err := s.cleanAttempt(r.backend, r.attempt, r.volume, r.mapping); err != nil {
		return err
	}
	if err := s.cleanUnpublishedAttempt(r.attempt); err != nil {
		return err
	}
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `UPDATE task_races SET phase=?,reserved_bytes=0,completed_at=COALESCE(completed_at,unixepoch()),error_json=COALESCE(?,error_json) WHERE task_id=? AND attempt_id=? AND reserved_bytes>0`, phase, diagnostic, r.id, r.attempt); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO audit_events(action,subject_id,created_at,detail_json) VALUES('task_race_reclaimed',?,?,json_object('backend',?,'phase',?,'received_bytes',?,'speed_bps',?))`, r.id, time.Now().Unix(), r.backend, phase, r.received, r.speed); err != nil {
		return err
	}
	return tx.Commit()
}

func (s Service) checkRaceOutput(ctx context.Context, w work, outputs []downloaders.Output, length int64, verifyDigest bool) error {
	if len(outputs) != 1 {
		return downloaders.ErrInvalidOutput
	}
	o := outputs[0]
	name, inside := strings.CutPrefix(o.RelativePath, w.attempt+"/")
	if !inside || name == "." || strings.ContainsAny(name, "/\\") || !filepath.IsLocal(name) || strings.HasSuffix(name, ".fetchlane-part") {
		return downloaders.ErrInvalidOutput
	}
	folder, _, err := s.stagingRoot(w.backend, w.volume, w.mapping)
	if err != nil {
		return err
	}
	root, err := os.OpenRoot(folder)
	if err != nil {
		return err
	}
	defer root.Close()
	base, err := root.Lstat(w.attempt)
	if err != nil || !base.IsDir() {
		return downloaders.ErrInvalidOutput
	}
	file, err := root.Lstat(filepath.Join(w.attempt, name))
	if err != nil || !file.Mode().IsRegular() || ((o.ExactSize || o.Size > 0) && o.Size != file.Size()) || (length > 0 && file.Size() != length) {
		return downloaders.ErrInvalidOutput
	}
	if w.routingMode == routePublic || w.routingMode == routeUnknown {
		f, err := root.Open(filepath.Join(w.attempt, name))
		if err != nil {
			return err
		}
		defer f.Close()
		prefix, err := io.ReadAll(io.LimitReader(f, 4096))
		if err != nil {
			return err
		}
		if suspiciousErrorBody(prefix, http.DetectContentType(prefix)) {
			return downloaders.ErrInvalidOutput
		}
	}
	if verifyDigest && o.SHA256 != "" {
		f, err := root.Open(filepath.Join(w.attempt, name))
		if err != nil {
			return err
		}
		defer f.Close()
		hash := sha256.New()
		if _, err := io.Copy(hash, &contextReader{ctx: ctx, r: f}); err != nil {
			return err
		}
		if hex.EncodeToString(hash.Sum(nil)) != o.SHA256 {
			return downloaders.ErrInvalidOutput
		}
	}
	return nil
}

func markRacePrimaryFailure(ctx context.Context, tx *sql.Tx, w work, job string, diagnostic []byte) (bool, error) {
	result, err := tx.ExecContext(ctx, `UPDATE tasks SET state='reconciling',reason='race_primary_failed',job_id=CASE WHEN ?='' THEN job_id ELSE ? END,error_json=?,revision=revision+1,updated_at=?
		WHERE id=? AND attempt_id=? AND state IN ('dispatching','running','reconciling','finalizing') AND (routing_mode IN ('public','unknown','serial') OR EXISTS(SELECT 1 FROM task_races WHERE task_id=?))`, job, job, diagnostic, time.Now().Unix(), w.id, w.attempt, w.id)
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	return n == 1, err
}

func (s Service) processWithRace(ctx context.Context, w work) error {
	if w.state == "queued" || w.state == "cancel_requested" {
		return s.process(ctx, w)
	}
	r, err := s.loadRace(ctx, w.id)
	if err == sql.ErrNoRows {
		return s.process(ctx, w)
	}
	if err != nil {
		return err
	}
	if r.state == "complete" || (r.state == "standby" && w.reason == "race_primary_failed" && r.savedState != "race_primary_failed") {
		return s.promoteRace(ctx, w, r)
	}
	if r.state == "standby" && w.reason == "race_primary_failed" {
		_, err := s.DB.ExecContext(ctx, `UPDATE task_races SET phase='stopping' WHERE task_id=? AND attempt_id=? AND phase='standby'`, r.id, r.attempt)
		return err
	}
	if w.reason != "race_primary_failed" {
		return s.process(ctx, w)
	}
	if r.reserved > 0 {
		return nil
	}
	if err := s.cleanupProviderAttempt(ctx, w); err != nil {
		return err
	}
	if err := s.cleanAttempt(w.backend, w.attempt, w.volume, w.mapping); err != nil {
		return err
	}
	if err := s.cleanUnpublishedAttempt(w.attempt); err != nil {
		return err
	}
	_, err = s.DB.ExecContext(ctx, `UPDATE tasks SET state='failed',reason='',reserved_bytes=0,revision=revision+1,updated_at=? WHERE id=? AND attempt_id=? AND reason='race_primary_failed' AND state='reconciling'`, time.Now().Unix(), w.id, w.attempt)
	return err
}

func (s Service) promoteRace(ctx context.Context, w work, r raceWork) error {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var reserved, started, received int64
	var first, speed, total, sampled any
	var diagnostic []byte
	var previousNode string
	if err := tx.QueryRowContext(ctx, `SELECT surge_node_id,reserved_bytes,COALESCE(started_at,?),first_byte_at,COALESCE(received_bytes,0),speed_bps,byte_total,sample_at,error_json FROM tasks WHERE id=? AND attempt_id=?`, time.Now().Unix(), w.id, w.attempt).Scan(&previousNode, &reserved, &started, &first, &received, &speed, &total, &sampled, &diagnostic); err != nil {
		return err
	}
	newState, loserPhase, winnerReason, reason := "finalizing", "standby", "race_winner", ""
	saved := w.state
	if w.reason == "race_primary_failed" {
		saved = w.reason
		if w.routed() {
			loserPhase = "stopping"
		}
	}
	if w.state == "queued" && r.state != "complete" {
		newState = "running"
		if r.job == "" {
			newState = "reconciling"
		}
		winnerReason = "race_route_continued"
	}
	if r.state == "standby" {
		newState, loserPhase, winnerReason = r.savedState, "stopping", "race_winner_rejected"
		if newState == "dispatching" && !r.submitStarted {
			reason = "race_resume_dispatch"
		}
	}
	result, err := tx.ExecContext(ctx, `UPDATE tasks SET state=?,attempt_id=?,backend=?,surge_node_id=?,job_id=?,reserved_bytes=?,staging_volume=?,staging_map=?,reason=?,selection_reason=?,
		progress=CASE WHEN ?='finalizing' THEN 100 ELSE 0 END,native_state='',started_at=?,first_byte_at=(SELECT first_byte_at FROM task_races WHERE attempt_id=?),finished_at=(SELECT completed_at FROM task_races WHERE attempt_id=?),
		received_bytes=?,byte_total=(SELECT total_bytes FROM task_races WHERE attempt_id=?),speed_bps=?,speed_source='',sample_at=(SELECT sample_at FROM task_races WHERE attempt_id=?),progress_at=?,progress_high=0,received_high=?,submit_started=?,cancel_ack=?,error_json=NULL,revision=revision+1,updated_at=?
		WHERE id=? AND attempt_id=? AND (state=? OR (?='queued' AND state='dispatching')) AND EXISTS(SELECT 1 FROM task_races WHERE attempt_id=? AND phase=? AND reserved_bytes>0)`, newState, r.attempt, r.backend, r.node, r.job, r.reserved, r.volume, r.mapping, reason, winnerReason, newState, r.started, r.attempt, r.attempt, r.received, r.attempt, r.speed, r.attempt, time.Now().Unix(), r.received, r.submitStarted, r.ack, time.Now().Unix(), w.id, w.attempt, w.state, w.state, r.attempt, r.state)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil || n != 1 {
		return err
	}
	if w.state == "queued" && w.backend == "" {
		if _, err := tx.ExecContext(ctx, `DELETE FROM task_races WHERE attempt_id=?`, r.attempt); err != nil {
			return err
		}
		return tx.Commit()
	}
	// Retain the other attempt's lease until the winner is delivered and the old writer is stopped.
	if _, err := tx.ExecContext(ctx, `UPDATE task_races SET attempt_id=?,backend=?,surge_node_id=?,job_id=?,phase=?,saved_state=?,submit_started=?,cancel_ack=?,
		staging_volume=?,staging_map=?,reserved_bytes=?,started_at=?,first_byte_at=?,received_bytes=?,completed_at=NULL,speed_bps=?,total_bytes=?,sample_at=?,attempted=(?<>''),stop_reason='',error_json=? WHERE task_id=? AND attempt_id=?`,
		w.attempt, w.backend, previousNode, w.job, loserPhase, saved, w.submitStarted, w.ack, w.volume, w.mapping, reserved, started, first, received, speed, total, sampled, w.job, diagnostic, r.id, r.attempt); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO audit_events(action,subject_id,created_at,detail_json) VALUES('task_race_selected',?,?,json_object('backend',?,'previous_backend',?))`, r.id, time.Now().Unix(), r.backend, w.backend); err != nil {
		return err
	}
	return tx.Commit()
}
