package tasks

import (
	"context"
	"database/sql"
	"log/slog"
	"time"
)

type pressureReport struct {
	Mode        string `json:"mode"`
	Reason      string `json:"reason"`
	Target      int64  `json:"target"`
	Candidates  int    `json:"candidates"`
	Reclaimable int64  `json:"reclaimable"`
	Active      bool   `json:"active"`
}

func recoveryLimit(capacity, quota int64) int64 {
	// Divide before multiplication to avoid overflow at high quota values.
	return min(capacity/5*4+capacity%5*4/5, capacity-quota)
}

const eligiblePressure = ` FROM files f WHERE NOT ` + activeInputSQL + `
 AND ((f.archive_id IS NOT NULL AND f.last_access<=unixepoch()-3600
 AND EXISTS(SELECT 1 FROM archive_inputs WHERE archive_id=f.archive_id)
 AND NOT EXISTS(SELECT 1 FROM archive_inputs i LEFT JOIN files orig ON orig.id=i.file_id AND orig.owner_id=f.owner_id WHERE i.archive_id=f.archive_id AND orig.id IS NULL))
 OR (? AND f.archive_id IS NULL AND f.retrieved_at IS NOT NULL AND f.last_access<=unixepoch()-86400))
 AND f.bytes>0`

// Select at most one file per pass. file_cleanup persists the physical
// removal across restarts; a pending removal prevents further selection.
func (s Service) pressureTick(ctx context.Context) {
	if s.CleanupMode == "" || s.PersistentBytes <= 0 {
		return
	}
	if !s.fileMu.TryLock() {
		return
	}
	defer s.fileMu.Unlock()
	s.publishMu.Lock()
	defer s.publishMu.Unlock()
	r := &pressureReport{Mode: s.CleanupMode}
	if err := s.evaluatePressure(ctx, r); err != nil {
		r.Reason = "check_failed"
		slog.Warn("storage pressure check failed", "error", err)
	}
	s.pressure.Store(r)
}

func (s Service) evaluatePressure(ctx context.Context, r *pressureReport) error {
	if err := s.checkAttemptStorage(ssdVolume); err != nil {
		return err
	}
	free, err := availableSpace(s.Persistent)
	if err != nil {
		return err
	}
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var q, used, reserved, waiting, pending int64
	err = tx.QueryRowContext(ctx, `SELECT
 coalesce((SELECT max(coalesce(p.quota_bytes,?)) FROM users u LEFT JOIN user_policies p ON p.user_id=u.id WHERE u.role<>'admin'),0),
 coalesce((SELECT sum(bytes) FROM files),0),
 (SELECT coalesce(sum(reserved_bytes),0) FROM tasks)+(SELECT coalesce(sum(reserved_bytes),0) FROM task_races)+(SELECT coalesce(sum(reserved_bytes),0) FROM archives),
 coalesce((SELECT min(source_bytes) FROM tasks WHERE state='queued' AND reason='persistent_budget' AND source_bytes>0 AND source_bytes<=?),0),
 (SELECT count(*) FROM file_cleanup)`, s.QuotaBytes, s.PersistentBytes).Scan(&q, &used, &reserved, &waiting, &pending)
	if err != nil {
		return err
	}
	cap := s.PersistentBytes
	r.Target = recoveryLimit(cap, q)
	originals := r.Mode == "full" || r.Mode == "preview"
	if err = tx.QueryRowContext(ctx, "SELECT count(*),coalesce(sum(bytes),0)"+eligiblePressure, originals).Scan(&r.Candidates, &r.Reclaimable); err != nil {
		return err
	}
	if pending > 0 {
		if prior := s.pressure.Load(); prior != nil {
			r.Active = prior.Active
		}
		r.Reason = "pending"
		return nil
	}
	if r.Target <= 0 {
		r.Reason = "quota_limit"
		return nil
	}
	previous := s.pressure.Load()
	committed := used + reserved
	floor := max(int64(1<<30), s.MetricRAIDLowBytes)
	switch {
	case free-reserved < floor && used > 0:
		if free+used-reserved < floor || committed < cap/2 {
			r.Reason = "external"
			return nil
		}
		r.Reason = "physical"
	case committed >= cap-cap/10 || previous != nil && previous.Active && committed > r.Target:
		r.Reason = "budget"
	case waiting > 0 && waiting+committed > cap && waiting+reserved <= cap:
		r.Reason = "queued"
	default:
		r.Reason = "normal"
		return nil
	}
	r.Active = r.Reason == "budget"
	if r.Candidates == 0 {
		r.Reason = "protected"
		return nil
	}
	if r.Mode != "full" && r.Mode != "zip" {
		return nil
	}
	var id, path string
	err = tx.QueryRowContext(ctx, "SELECT f.id,f.relative_path"+eligiblePressure+" ORDER BY f.archive_id IS NULL,f.last_access,f.id LIMIT 1", originals).Scan(&id, &path)
	if err == sql.ErrNoRows {
		return nil
	}
	if err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO pressure_removals(file_id,owner,task_id,bytes,reason,stamp,original) SELECT id,owner_id,task_id,bytes,?,?,archive_id IS NULL FROM files WHERE id=?`, r.Reason, time.Now().Unix(), id); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, "INSERT INTO file_cleanup(relative_path,file_id) VALUES(?,?)", path, id); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, "DELETE FROM files WHERE id=?", id); err != nil {
		return err
	}
	return tx.Commit()
}
