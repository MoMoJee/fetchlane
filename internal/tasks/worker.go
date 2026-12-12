package tasks

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"sort"
	"sync"
	"time"

	"github.com/MoMoJee/fetchlane/internal/downloaders"
	"github.com/MoMoJee/fetchlane/internal/httpapi"
)

type work struct {
	id, owner, attempt, requested, backend, job, state string
	source, options                                    []byte
	ack, submitStarted                                 bool
}

func (s Service) Run(ctx context.Context) {
	timer := time.NewTicker(time.Second)
	defer timer.Stop()
	var active sync.Map
	var wg sync.WaitGroup
	defer wg.Wait()
	wg.Add(1)
	go func() { defer wg.Done(); s.sampleMetrics(ctx) }()
	wg.Add(1)
	go func() {
		defer wg.Done()
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			_ = s.archiveTick(ctx)
			_ = s.cleanExpired(ctx)
			_ = s.cleanupStaleAttempts(ctx)
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
	for {
		pending, err := s.pending(ctx)
		if err != nil && ctx.Err() == nil {
			slog.Error("load task queue", "error", err)
		}
		for _, w := range pending {
			if ctx.Err() != nil {
				break
			}
			if _, running := active.LoadOrStore(w.id, struct{}{}); running {
				continue
			}
			if w.state == "queued" {
				ok, err := s.reserve(ctx, &w)
				if !ok || err != nil {
					active.Delete(w.id)
					continue
				}
			}
			wg.Add(1)
			go func(w work) {
				defer wg.Done()
				defer active.Delete(w.id)
				if err := s.process(ctx, w); err != nil && ctx.Err() == nil {
					slog.Warn("task processing pending", "task_id", w.id, "state", w.state)
				}
			}(w)
		}
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
	}
}

func (s Service) pending(ctx context.Context) ([]work, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT id,owner_id,attempt_id,requested_backend,backend,job_id,state,source_json,options_json,cancel_ack,submit_started FROM tasks WHERE state IN ('queued','dispatching','running','reconciling','finalizing','cancel_requested') ORDER BY CASE state WHEN 'queued' THEN 1 ELSE 0 END,COALESCE((SELECT priority FROM user_policies WHERE user_id=tasks.owner_id),0) DESC,created_at,id LIMIT 1024`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []work
	for rows.Next() {
		var w work
		if err := rows.Scan(&w.id, &w.owner, &w.attempt, &w.requested, &w.backend, &w.job, &w.state, &w.source, &w.options, &w.ack, &w.submitStarted); err != nil {
			return nil, err
		}
		result = append(result, w)
	}
	return result, rows.Err()
}

func (s Service) reserve(ctx context.Context, w *work) (bool, error) {
	var source downloaders.Source
	if err := json.Unmarshal(w.source, &source); err != nil {
		return false, err
	}
	if s.StorageCheck != nil {
		if err := s.StorageCheck(); err != nil {
			return false, s.wait(ctx, w.id, "storage_unavailable")
		}
	}
	used, err := s.scratchUsage()
	if err != nil {
		return false, err
	}
	stop := s.StopAt
	if stop == 0 {
		stop = s.SSDBytes
	}
	if stop > 0 && used >= stop {
		s.watermark.Store(true)
	}
	if s.watermark.Load() {
		resume := s.ResumeAt
		if s.StopAt == 0 {
			resume = stop - 1
		}
		if used > resume {
			return false, s.wait(ctx, w.id, "ssd_watermark")
		}
		s.watermark.Store(false)
	}
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	var total, user int
	var reserved, userReserved int64
	if err := tx.QueryRowContext(ctx, `SELECT count(*),COALESCE(sum(owner_id=?),0),COALESCE(sum(reserved_bytes),0),COALESCE(sum(CASE WHEN owner_id=? THEN reserved_bytes END),0) FROM tasks WHERE state IN ('dispatching','running','reconciling','finalizing','cancel_requested')`, w.owner, w.owner).Scan(&total, &user, &reserved, &userReserved); err != nil {
		return false, err
	}
	var maxUser int
	var quota, persistentUsed, userUsed int64
	var allowed []byte
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(p.max_running,?),p.downloaders_json,COALESCE(p.quota_bytes,?),COALESCE((SELECT sum(bytes) FROM files),0),COALESCE((SELECT sum(bytes) FROM files WHERE owner_id=u.id),0) FROM users u LEFT JOIN user_policies p ON p.user_id=u.id WHERE u.id=? AND u.disabled=0`, s.UserMaxRunning, s.QuotaBytes, w.owner).Scan(&maxUser, &allowed, &quota, &persistentUsed, &userUsed); err != nil {
		return false, err
	}
	waiting := func(reason string) (bool, error) {
		if _, err := tx.ExecContext(ctx, `UPDATE tasks SET reason=? WHERE id=? AND state='queued'`, reason, w.id); err != nil {
			return false, err
		}
		return false, tx.Commit()
	}
	if total >= s.MaxRunning {
		return waiting("platform_concurrency")
	}
	if user >= maxUser {
		return waiting("user_concurrency")
	}
	// Initial reservation is small and can grow after the engine reports a known total.
	initial := max(int64(1), min(int64(64<<20), s.SSDBytes/int64(s.MaxRunning), quota/int64(maxUser)))
	if initial > quota-userUsed-userReserved {
		return waiting("user_quota")
	}
	if initial > s.PersistentBytes-persistentUsed-reserved {
		return waiting("persistent_budget")
	}
	if initial > s.SSDBytes-max(used, reserved) {
		return waiting("ssd_budget")
	}
	var permitted []string
	if allowed != nil && json.Unmarshal(allowed, &permitted) != nil {
		return false, errors.New("invalid stored policy")
	}
	var options map[string]json.RawMessage
	if err := json.Unmarshal(w.options, &options); err != nil {
		return false, err
	}
	type candidate struct {
		id         string
		load, rate float64
		explore    bool
	}
	var choices []candidate
	eligible := 0
	for _, engine := range s.Engines {
		if !allowedEngine(permitted, engine.ID) || !engine.supports(source, w.requested) {
			continue
		}
		if _, err := engine.Capability.RPCOptions(options); err != nil {
			continue
		}
		eligible++
		var count, recent, inFlight int
		host := sourceHost(source)
		if err := tx.QueryRowContext(ctx, `SELECT COALESCE(sum(state IN ('dispatching','running','reconciling','finalizing','cancel_requested')),0),COALESCE(sum(source_host=? AND started_at>=?),0),COALESCE(sum(source_host=? AND state IN ('dispatching','running','reconciling','finalizing','cancel_requested')),0) FROM tasks WHERE backend=?`, host, time.Now().Add(-24*time.Hour).Unix(), host, engine.ID).Scan(&count, &recent, &inFlight); err != nil {
			return false, err
		}
		if count >= engine.Slots {
			continue
		}
		var rate float64
		if err := tx.QueryRowContext(ctx, `SELECT COALESCE(avg(1.0*result_bytes/max(1,finished_at-started_at)),0) FROM (SELECT result_bytes,finished_at,started_at FROM tasks WHERE backend=? AND source_host=? AND state='ready' AND result_bytes>0 AND finished_at>=? ORDER BY finished_at DESC LIMIT 12)`, engine.ID, host, time.Now().Add(-7*24*time.Hour).Unix()).Scan(&rate); err != nil {
			return false, err
		}
		explore := w.requested == "" && host != "" && rate == 0 && inFlight == 0 && recent < 2
		choices = append(choices, candidate{engine.ID, float64(count) / float64(engine.Slots), rate, explore})
	}
	if len(choices) == 0 {
		if eligible == 0 {
			return waiting("no_eligible_downloader")
		}
		return waiting("downloader_capacity")
	}
	sort.Slice(choices, func(i, j int) bool {
		a, b := choices[i], choices[j]
		if a.explore != b.explore {
			return a.explore
		}
		// Capacity first for unknown-only choices; measured throughput discounts a busy engine.
		aScore, bScore := a.rate/(1+a.load), b.rate/(1+b.load)
		if aScore != bScore {
			return aScore > bScore
		}
		if a.load != b.load {
			return a.load < b.load
		}
		return a.id < b.id
	})
	next := choices[0].id
	now := time.Now().Unix()
	result, err := tx.ExecContext(ctx, `UPDATE tasks SET backend=?,state='dispatching',reserved_bytes=?,reason='',started_at=?,revision=revision+1,updated_at=? WHERE id=? AND attempt_id=? AND state='queued'`, next, initial, now, now, w.id, w.attempt)
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	if err != nil || n != 1 {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	w.backend = next
	return true, nil
}

func (s Service) wait(ctx context.Context, id, reason string) error {
	_, err := s.DB.ExecContext(ctx, `UPDATE tasks SET reason=? WHERE id=? AND state='queued' AND reason<>?`, reason, id, reason)
	return err
}

func (s Service) process(ctx context.Context, w work) error {
	var adapter downloaders.Adapter
	for _, engine := range s.Engines {
		if engine.ID == w.backend {
			adapter = engine.Adapter
			break
		}
	}
	if adapter == nil {
		return errors.New("downloader unavailable")
	}
	var source downloaders.Source
	if err := json.Unmarshal(w.source, &source); err != nil {
		return err
	}
	var options map[string]json.RawMessage
	if err := json.Unmarshal(w.options, &options); err != nil {
		return err
	}
	attempt := downloaders.Attempt{ID: w.attempt, TaskID: w.id, Folder: w.attempt, Source: source, Options: options}
	if w.backend == "xunlei" {
		attempt.BeforeSubmit = func(ctx context.Context) error {
			result, err := s.DB.ExecContext(ctx, `UPDATE tasks SET submit_started=1 WHERE id=? AND attempt_id=? AND state='dispatching' AND submit_started=0`, w.id, w.attempt)
			if err != nil {
				return err
			}
			n, err := result.RowsAffected()
			if err != nil {
				return err
			}
			if n != 1 {
				return httpapi.NewProblem(409, "submission_superseded", "Xunlei dispatch is no longer active")
			}
			return nil
		}
		if w.state != "queued" && w.job == "" && !w.submitStarted && (w.state == "dispatching" || w.state == "cancel_requested") {
			// No native mutation could have occurred. Reset only this attempt's private scratch.
			if s.StorageCheck != nil {
				if err := s.StorageCheck(); err != nil {
					return err
				}
			}
			if err := s.cleanAttempt(w.backend, w.attempt); err != nil {
				return s.recordDiagnostic(ctx, w, err)
			}
			_, err := s.DB.ExecContext(ctx, `UPDATE tasks SET state=CASE state WHEN 'cancel_requested' THEN 'cancelled' ELSE 'queued' END, reserved_bytes=0,backend='',started_at=NULL,revision=revision+1,updated_at=? WHERE id=? AND attempt_id=? AND submit_started=0 AND state IN ('dispatching','cancel_requested')`, time.Now().Unix(), w.id, w.attempt)
			return err
		}
	}
	if w.state == "queued" {
		if s.SourcePolicy != nil {
			if err := s.SourcePolicy(ctx, source); err != nil {
				return s.recordSubmitError(ctx, w, &downloaders.Unsubmitted{Err: err})
			}
		}
		o, err := adapter.Submit(ctx, attempt)
		if err != nil {
			return s.recordSubmitError(ctx, w, err)
		}
		return s.observe(ctx, w, o, nil)
	}
	if w.job == "" {
		o, err := adapter.Reconcile(ctx, attempt)
		if err != nil {
			return err
		}
		return s.observe(ctx, w, o, nil)
	}
	if w.state == "finalizing" {
		if s.StorageCheck != nil {
			if err := s.StorageCheck(); err != nil {
				return err
			}
		}
		outputs, err := adapter.Outputs(ctx, attempt, w.job)
		if err != nil {
			return s.recordDiagnostic(ctx, w, err)
		}
		return s.deliver(ctx, w, outputs)
	}
	if w.state == "cancel_requested" {
		status, err := adapter.Query(ctx, w.job)
		if (errors.Is(err, downloaders.ErrJobMissing) && w.ack) || (err == nil && status.Phase == "cancelled") {
			if err := s.cleanAttempt(w.backend, w.attempt); err != nil {
				return s.recordDiagnostic(ctx, w, err)
			}
			_, err := s.DB.ExecContext(ctx, `UPDATE tasks SET state='cancelled',reserved_bytes=0,reason='',updated_at=?,revision=revision+1 WHERE id=? AND attempt_id=? AND state='cancel_requested'`, time.Now().Unix(), w.id, w.attempt)
			return err
		}
		if err != nil {
			return err
		}
		if err := adapter.Cancel(ctx, w.job); err != nil {
			return s.recordDiagnostic(ctx, w, err)
		}
		_, err = s.DB.ExecContext(ctx, `UPDATE tasks SET cancel_ack=1 WHERE id=? AND attempt_id=? AND state='cancel_requested'`, w.id, w.attempt)
		return err
	}
	o, err := adapter.Query(ctx, w.job)
	if errors.Is(err, downloaders.ErrJobMissing) {
		o, err = adapter.Reconcile(ctx, attempt)
	}
	if err != nil && o.Phase != "failed" {
		return s.recordDiagnostic(ctx, w, err)
	}
	return s.observe(ctx, w, o, err)
}

func (s Service) observe(ctx context.Context, w work, o downloaders.Observation, nativeErr error) error {
	if o.JobID == "" {
		return errors.New("missing stable job ID")
	}
	next := "running"
	switch o.Phase {
	case "complete":
		next = "finalizing"
	case "failed":
		next = "failed"
	case "cancelled":
		next = "cancelled"
	case "unknown":
		next = "reconciling"
	}
	diagnostic := encodeDiagnostic(nativeErr, w.id)
	observed := max(o.Total, o.Bytes)
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	_, err = tx.ExecContext(ctx, `UPDATE tasks SET job_id=?,state=CASE WHEN state='cancel_requested' THEN state ELSE ? END,progress=?,finished_at=CASE WHEN ?='finalizing' THEN COALESCE(finished_at,?) ELSE finished_at END,reserved_bytes=CASE WHEN ? IN ('failed','cancelled') AND state<>'cancel_requested' THEN 0 ELSE max(reserved_bytes,?) END,error_json=?,updated_at=?,revision=revision+1 WHERE id=? AND attempt_id=? AND state IN ('dispatching','running','reconciling','cancel_requested')`, o.JobID, next, o.Progress, next, time.Now().Unix(), next, observed, diagnostic, time.Now().Unix(), w.id, w.attempt)
	if err != nil {
		return err
	}
	if next == "failed" || next == "cancelled" {
		if _, err := tx.ExecContext(ctx, `INSERT INTO staging_cleanup (backend,attempt_id,cleanup_after) SELECT backend,attempt_id,? FROM tasks WHERE id=? AND attempt_id=? AND state IN ('failed','cancelled') ON CONFLICT(attempt_id) DO NOTHING`, time.Now().Add(24*time.Hour).Unix(), w.id, w.attempt); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s Service) recordSubmitError(ctx context.Context, w work, err error) error {
	next := "reconciling"
	var notSent *downloaders.Unsubmitted
	if errors.As(err, &notSent) {
		next = "failed"
	}
	tx, updateErr := s.DB.BeginTx(ctx, nil)
	if updateErr != nil {
		return updateErr
	}
	defer tx.Rollback()
	_, updateErr = tx.ExecContext(ctx, `UPDATE tasks SET state=CASE WHEN state='cancel_requested' THEN CASE WHEN ?='failed' THEN 'cancelled' ELSE state END ELSE ? END,reserved_bytes=CASE WHEN ?='failed' THEN 0 ELSE reserved_bytes END,error_json=?,updated_at=?,revision=revision+1 WHERE id=? AND attempt_id=?`, next, next, next, encodeDiagnostic(err, w.id), time.Now().Unix(), w.id, w.attempt)
	if updateErr != nil {
		return updateErr
	}
	if notSent != nil && notSent.Cleanup {
		if _, updateErr = tx.ExecContext(ctx, `INSERT INTO staging_cleanup(backend,attempt_id,cleanup_after) VALUES(?,?,?) ON CONFLICT(attempt_id) DO NOTHING`, w.backend, w.attempt, time.Now().Unix()); updateErr != nil {
			return updateErr
		}
	}
	return tx.Commit()
}

func (s Service) recordDiagnostic(ctx context.Context, w work, err error) error {
	_, updateErr := s.DB.ExecContext(ctx, `UPDATE tasks SET error_json=?,updated_at=? WHERE id=? AND attempt_id=?`, encodeDiagnostic(err, w.id), time.Now().Unix(), w.id, w.attempt)
	return updateErr
}

func encodeDiagnostic(err error, id string) []byte {
	if err == nil {
		return nil
	}
	var p *httpapi.Problem
	if !errors.As(err, &p) {
		p = httpapi.NewProblem(502, "backend_unconfirmed", "Backend status is not confirmed")
	}
	copy := *p
	copy.TaskID = id
	raw, _ := json.Marshal(&copy)
	return raw
}
