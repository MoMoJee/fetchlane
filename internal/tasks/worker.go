package tasks

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/MoMoJee/fetchlane/internal/downloaders"
	"github.com/MoMoJee/fetchlane/internal/httpapi"
)

type work struct {
	id, owner, attempt, requested, backend, job, state string
	source                                             []byte
	ack                                                bool
}

func (s Service) Run(ctx context.Context) {
	timer := time.NewTicker(time.Second)
	defer timer.Stop()
	var active sync.Map
	var wg sync.WaitGroup
	defer wg.Wait()
	wg.Add(1)
	go func() {
		defer wg.Done()
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			_ = s.archiveTick(ctx)
			_ = s.cleanExpired(ctx)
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
	rows, err := s.DB.QueryContext(ctx, `SELECT id,owner_id,attempt_id,requested_backend,backend,job_id,state,source_json,cancel_ack FROM tasks WHERE state IN ('queued','dispatching','running','reconciling','finalizing','cancel_requested') ORDER BY CASE state WHEN 'queued' THEN 1 ELSE 0 END,COALESCE((SELECT priority FROM user_policies WHERE user_id=tasks.owner_id),0) DESC,created_at,id LIMIT 1024`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []work
	for rows.Next() {
		var w work
		if err := rows.Scan(&w.id, &w.owner, &w.attempt, &w.requested, &w.backend, &w.job, &w.state, &w.source, &w.ack); err != nil {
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
			return false, err
		}
	}
	used, err := s.scratchUsage()
	if err != nil {
		return false, err
	}
	stopAt := s.StopAt
	if stopAt == 0 {
		stopAt = s.SSDBytes
	}
	if stopAt > 0 && used >= stopAt {
		s.watermark.Store(true)
	}
	if s.watermark.Load() {
		resume := s.ResumeAt
		if s.StopAt == 0 {
			resume = stopAt - 1
		}
		if used > resume {
			return false, nil
		}
		s.watermark.Store(false)
	}
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	var total, user int
	if err := tx.QueryRowContext(ctx, `SELECT count(*), COALESCE(sum(owner_id=?),0) FROM tasks WHERE state IN ('dispatching','running','reconciling','finalizing','cancel_requested')`, w.owner).Scan(&total, &user); err != nil {
		return false, err
	}
	var maxUser int
	var allowed []byte
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE((SELECT max_running FROM user_policies WHERE user_id=?),?), (SELECT downloaders_json FROM user_policies WHERE user_id=?)`, w.owner, s.UserMaxRunning, w.owner).Scan(&maxUser, &allowed); err != nil {
		return false, err
	}
	var permitted []string
	if allowed != nil && json.Unmarshal(allowed, &permitted) != nil {
		return false, errors.New("invalid stored policy")
	}
	if total >= s.MaxRunning || user >= maxUser {
		return false, nil
	}
	for _, engine := range s.Engines {
		if allowed != nil && !slices.Contains(permitted, engine.ID) {
			continue
		}
		if engine.Adapter == nil || (w.requested != "" && w.requested != engine.ID) || !s.supports(source.Kind, engine.ID) {
			continue
		}
		var count int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM tasks WHERE backend=? AND state IN ('dispatching','running','reconciling','finalizing','cancel_requested')`, engine.ID).Scan(&count); err != nil {
			return false, err
		}
		if count >= engine.Slots {
			continue
		}
		result, err := tx.ExecContext(ctx, `UPDATE tasks SET backend=?,state='dispatching',revision=revision+1,updated_at=? WHERE id=? AND attempt_id=? AND state='queued'`, engine.ID, time.Now().Unix(), w.id, w.attempt)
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
		w.backend = engine.ID
		return true, nil
	}
	return false, nil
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
	attempt := downloaders.Attempt{ID: w.attempt, TaskID: w.id, Folder: w.attempt, Source: source}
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
			_, err := s.DB.ExecContext(ctx, `UPDATE tasks SET state='cancelled',updated_at=?,revision=revision+1 WHERE id=? AND attempt_id=? AND state='cancel_requested'`, time.Now().Unix(), w.id, w.attempt)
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
	_, err := s.DB.ExecContext(ctx, `UPDATE tasks SET job_id=?,state=CASE WHEN state='cancel_requested' THEN state ELSE ? END,progress=?,error_json=?,updated_at=?,revision=revision+1 WHERE id=? AND attempt_id=? AND state IN ('dispatching','running','reconciling','cancel_requested')`, o.JobID, next, o.Progress, diagnostic, time.Now().Unix(), w.id, w.attempt)
	return err
}

func (s Service) recordSubmitError(ctx context.Context, w work, err error) error {
	next := "reconciling"
	var notSent *downloaders.Unsubmitted
	if errors.As(err, &notSent) {
		next = "failed"
	}
	_, updateErr := s.DB.ExecContext(ctx, `UPDATE tasks SET state=CASE WHEN state='cancel_requested' THEN CASE WHEN ?='failed' THEN 'cancelled' ELSE state END ELSE ? END,error_json=?,updated_at=?,revision=revision+1 WHERE id=? AND attempt_id=?`, next, next, encodeDiagnostic(err, w.id), time.Now().Unix(), w.id, w.attempt)
	return updateErr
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
