package tasks

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/MoMoJee/fetchlane/internal/downloaders"
	"github.com/MoMoJee/fetchlane/internal/httpapi"
)

const stallTimeout = 60 * time.Second

// startFailover records the old attempt before issuing any native cancellation.
// It stays in the active-slot and storage accounting until cleanup is confirmed.
func (s Service) startFailover(ctx context.Context, tx *sql.Tx, w work, job, cause string, diagnostic []byte, stopped bool) (bool, error) {
	if w.requested != "" || w.routed() {
		return false, nil
	}
	var used bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM task_failovers WHERE task_id=? UNION ALL SELECT 1 FROM task_races WHERE task_id=?)`, w.id, w.id).Scan(&used); err != nil || used {
		return false, err
	}
	var source downloaders.Source
	if err := json.Unmarshal(w.source, &source); err != nil {
		return false, err
	}
	var options map[string]json.RawMessage
	if err := json.Unmarshal(w.options, &options); err != nil {
		return false, err
	}
	allowed, err := enginePolicy(ctx, tx, w.owner)
	if err != nil {
		return false, err
	}
	for _, engine := range s.Engines {
		if engine.ID == w.backend || !engine.readyFor(source) || !allowedEngine(allowed, engine.ID) || !engine.supports(source, "") {
			continue
		}
		if (isTorrent(source) && engine.ID == "xunlei" && w.torrentMagnet == "") || (w.volume == raidVolume && engine.RAIDAdapter == nil) {
			continue
		}
		if _, err := engine.Capability.RPCOptions(options); err != nil {
			continue
		}
		cohort := newSelectionCohort(source, w.torrentMagnet, w.sourceBytes)
		now := time.Now().Unix()
		result, err := tx.ExecContext(ctx, `UPDATE tasks SET state='cancel_requested',job_id=?,cancel_ack=?,reason='failover_stopping',error_json=?,updated_at=?,revision=revision+1 WHERE id=? AND attempt_id=? AND state IN ('dispatching','running','reconciling') AND EXISTS(SELECT 1 FROM users WHERE id=tasks.owner_id AND disabled=0)`, job, stopped, diagnostic, now, w.id, w.attempt)
		if err != nil {
			return false, err
		}
		n, err := result.RowsAffected()
		if err != nil || n != 1 {
			return false, err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO task_failovers(task_id,previous_attempt_id,previous_backend,previous_surge_node_id,previous_selection_reason,protocol,source_host,cause,error_json,state,created_at) SELECT id,attempt_id,backend,surge_node_id,selection_reason,?,?,?,?,'stopping',? FROM tasks WHERE id=?`, cohort.protocol, cohort.host, cause, diagnostic, now, w.id)
		return err == nil, err
	}
	return false, nil
}

// finishStoppedAttempt runs only after a native terminal response, an acknowledged
// missing job, or a submission proven not to have reached the backend.
func (s Service) finishStoppedAttempt(ctx context.Context, w work, nativeDiagnostic []byte) error {
	var racing bool
	if err := s.DB.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM task_races WHERE task_id=? AND reserved_bytes>0)`, w.id).Scan(&racing); err != nil || (racing && !(w.routed() && routeOnlyStop(w.reason))) {
		return err
	}
	if err := s.checkAttemptStorage(w.volume); err != nil {
		return s.recordDiagnostic(ctx, w, err)
	}
	if w.reason != surgeStopReason || w.submitStarted || w.job != "" {
		if err := s.cleanupProviderAttempt(ctx, w); err != nil {
			if w.backend == "surge" && w.job != "" && w.job != w.attempt {
				return err // Preserve the native failure across asynchronous removal.
			}
			return s.recordDiagnostic(ctx, w, err)
		}
	}
	if err := s.cleanAttempt(w.backend, w.attempt, w.volume, w.mapping); err != nil {
		return s.recordDiagnostic(ctx, w, err)
	}
	if err := s.cleanUnpublishedAttempt(w.attempt); err != nil {
		return s.recordDiagnostic(ctx, w, err)
	}
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var reason string
	err = tx.QueryRowContext(ctx, `SELECT reason FROM tasks WHERE id=? AND attempt_id=? AND state='cancel_requested'`, w.id, w.attempt).Scan(&reason)
	if err == sql.ErrNoRows {
		return nil
	}
	if err != nil {
		return err
	}
	now := time.Now().Unix()
	if reason == routeRotate || reason == routeUserStop || (reason == surgeStopReason && w.routed() && (w.routingMode != routeSingle || !w.submitStarted)) {
		return s.requeueSmartPrimary(ctx, tx, w, "stopped", reason, now)
	}
	if reason == "failover_stopping" {
		next := httpapi.RequestID()
		result, err := tx.ExecContext(ctx, `UPDATE task_failovers SET state='requeued',replacement_attempt_id=?,error_json=COALESCE(error_json,?) WHERE task_id=? AND previous_attempt_id=? AND state='stopping'`, next, nativeDiagnostic, w.id, w.attempt)
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if n != 1 {
			return errors.New("stopped attempt has no matching failover record")
		}

		if _, err := tx.ExecContext(ctx, `UPDATE tasks SET attempt_id=?,state='queued',backend='',job_id='',reserved_bytes=0,cancel_ack=0,submit_started=0,progress=0,progress_at=NULL,first_byte_at=NULL,progress_high=0,received_high=0,received_bytes=NULL,byte_total=NULL,speed_bps=NULL,speed_source='',sample_at=NULL,native_state='',started_at=NULL,finished_at=NULL,staging_volume='ssd',staging_map='',reason='',selection_reason='automatic_failover',error_json=NULL,revision=revision+1,updated_at=? WHERE id=?`, next, now, w.id); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO audit_events(action,subject_id,created_at,detail_json) SELECT 'task_failover',task_id,?,json_object('previous_backend',previous_backend,'cause',cause,'previous_selection_reason',previous_selection_reason) FROM task_failovers WHERE task_id=?`, now, w.id); err != nil {
			return err
		}
		return tx.Commit()
	}
	if reason == surgeStopReason && w.routingMode == routeSingle && w.submitStarted {
		reason = "one_shot_interrupted"
		nativeDiagnostic = encodeDiagnostic(httpapi.NewProblem(422, reason, "The source cannot be reused automatically"), w.id)
	}
	if reason == surgeStopReason {
		if _, err := tx.ExecContext(ctx, `UPDATE tasks SET attempt_id=?,state='queued',backend='',job_id='',reserved_bytes=0,cancel_ack=0,submit_started=0,progress=0,progress_at=NULL,first_byte_at=NULL,progress_high=0,received_high=0,received_bytes=NULL,byte_total=NULL,speed_bps=NULL,speed_source='',sample_at=NULL,native_state='',started_at=NULL,finished_at=NULL,staging_volume='ssd',staging_map='',reason='surge_proxy_unavailable',selection_reason='',error_json=NULL,revision=revision+1,updated_at=? WHERE id=? AND attempt_id=?`, httpapi.RequestID(), now, w.id, w.attempt); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO audit_events(action,subject_id,created_at,detail_json) VALUES('surge_attempt_requeued',?,?,json_object('previous_attempt_id',?))`, w.id, now, w.attempt); err != nil {
			return err
		}
		return tx.Commit()
	}
	state := "cancelled"
	if budgetStop(reason) || reason == "invalid_output" || reason == "one_shot_interrupted" || reason == surgePreflightFailed {
		state = "failed"
	}
	if _, err := tx.ExecContext(ctx, `UPDATE tasks SET state=?,reserved_bytes=0,error_json=COALESCE(?,error_json),updated_at=?,revision=revision+1 WHERE id=? AND attempt_id=?`, state, nativeDiagnostic, now, w.id, w.attempt); err != nil {
		return err
	}
	return tx.Commit()
}

// Keep a result that completed before the automatic stop could be applied.
func (s Service) keepCompletedAttempt(ctx context.Context, w work) error {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	now := time.Now().Unix()
	result, err := tx.ExecContext(ctx, `UPDATE tasks SET state='finalizing',reason='',error_json=NULL,finished_at=COALESCE(finished_at,?),revision=revision+1,updated_at=? WHERE id=? AND attempt_id=? AND state='cancel_requested' AND reason IN ('failover_stopping','surge_fault_stopping')`, now, now, w.id, w.attempt)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil || n != 1 {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE task_failovers SET state='aborted' WHERE task_id=? AND state='stopping'`, w.id); err != nil {
		return err
	}
	return tx.Commit()
}
