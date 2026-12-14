package tasks

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"time"

	"github.com/MoMoJee/fetchlane/internal/httpapi"
)

type stagingUsage struct {
	total    int64
	byFolder map[string]int64
}

type storageCapacity struct {
	user, persistent, staging int64
	volume                    string
}

func (b storageCapacity) limit() int64 { return min(b.user, b.persistent, b.staging) }

func (b storageCapacity) exceeded(bytes int64) string {
	switch {
	case bytes > b.user:
		return "user_quota"
	case bytes > b.persistent:
		return "persistent_budget"
	case bytes > b.staging:
		return b.volume + "_budget"
	default:
		return ""
	}
}

func budgetStop(reason string) bool {
	return reason == "user_quota" || reason == "persistent_budget" || reason == "ssd_budget" || reason == "raid_budget"
}

func budgetProblem(reason string) *httpapi.Problem {
	return httpapi.NewProblem(409, reason, "Download exceeds the available storage budget")
}

// storageHeadroom returns the most this attempt may reserve across all three budgets.
// Scratch already written for another attempt counts once even when covered by its reservation.
func (s Service) storageHeadroom(ctx context.Context, tx *sql.Tx, owner, folder, volume string, used stagingUsage) (storageCapacity, error) {
	volume = stagingVolume(volume)
	budget := s.SSDBytes
	if volume == raidVolume {
		budget = s.RAIDBytes
	}
	limits := storageCapacity{persistent: s.PersistentBytes, staging: budget - used.total + used.byFolder[folder], volume: volume}
	var persistentUsed, userUsed int64
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE((SELECT quota_bytes FROM user_policies WHERE user_id=?),?),COALESCE(sum(bytes),0),COALESCE(sum(CASE WHEN owner_id=? THEN bytes END),0) FROM files`, owner, s.QuotaBytes, owner).Scan(&limits.user, &persistentUsed, &userUsed); err != nil {
		return limits, err
	}
	limits.persistent -= persistentUsed
	if s.CleanupMode == "full" || s.CleanupMode == "zip" {
		var pending int64
		if err := tx.QueryRowContext(ctx, "SELECT coalesce(sum(bytes),0) FROM pressure_removals WHERE done=0").Scan(&pending); err != nil {
			return limits, err
		}
		limits.persistent -= pending
		if free, err := availableSpace(s.Persistent); err != nil {
			return limits, err
		} else {
			limits.persistent = min(limits.persistent, max(int64(0), free-max(int64(1<<30), s.MetricRAIDLowBytes)))
		}
	}
	limits.user -= userUsed
	rows, err := tx.QueryContext(ctx, `SELECT attempt_id,owner_id,reserved_bytes,staging_volume FROM tasks WHERE reserved_bytes>0 UNION ALL SELECT r.attempt_id,t.owner_id,r.reserved_bytes,r.staging_volume FROM task_races r JOIN tasks t ON t.id=r.task_id WHERE r.reserved_bytes>0 UNION ALL SELECT 'zip-'||id,owner_id,reserved_bytes,'ssd' FROM archives WHERE reserved_bytes>0`)
	if err != nil {
		return limits, err
	}
	defer rows.Close()
	for rows.Next() {
		var otherFolder, otherOwner, otherVolume string
		var bytes int64
		if err := rows.Scan(&otherFolder, &otherOwner, &bytes, &otherVolume); err != nil {
			return limits, err
		}
		if otherFolder == folder {
			continue
		}
		limits.persistent -= bytes
		if otherVolume == volume {
			limits.staging -= max(int64(0), bytes-used.byFolder[otherFolder])
		}
		if otherOwner == owner {
			limits.user -= bytes
		}
	}
	return limits, rows.Err()
}

// allowReservationGrowth checks and fences a rejected enlargement using the same transaction
// that persists the job ID. A rejected native job keeps its current lease until cleanup.
func (s Service) allowReservationGrowth(ctx context.Context, tx *sql.Tx, w work, job string, proposed int64, checkActual bool) (bool, error) {
	var reserved int64
	var state string
	if err := tx.QueryRowContext(ctx, `SELECT reserved_bytes,state FROM tasks WHERE id=? AND attempt_id=?`, w.id, w.attempt).Scan(&reserved, &state); err != nil {
		if err == sql.ErrNoRows {
			return false, nil
		}
		return false, err
	}
	if state == "cancel_requested" {
		// A user may cancel while Submit is still returning its native ID.
		_, err := tx.ExecContext(ctx, `UPDATE tasks SET job_id=? WHERE id=? AND attempt_id=? AND job_id=''`, job, w.id, w.attempt)
		return false, err
	}
	if state != "dispatching" && state != "running" && state != "reconciling" && state != "finalizing" {
		return false, nil
	}
	if checkActual {
		actual, err := s.attemptStagingUsage(w)
		if err != nil {
			return false, err
		}
		proposed = max(proposed, actual)
	}
	if proposed <= reserved && state != "finalizing" {
		return true, nil
	}
	used, err := s.measureStaging(stagingVolume(w.volume))
	if err != nil {
		return false, err
	}
	proposed = max(proposed, used.byFolder[w.attempt])
	limits, err := s.storageHeadroom(ctx, tx, w.owner, w.attempt, w.volume, used)
	if err != nil {
		return false, err
	}
	if reason := limits.exceeded(proposed); reason != "" {
		_, err := tx.ExecContext(ctx, `UPDATE tasks SET state='cancel_requested',job_id=?,reason=?,error_json=?,updated_at=?,revision=revision+1 WHERE id=? AND attempt_id=?`, job, reason, encodeDiagnostic(budgetProblem(reason), w.id), time.Now().Unix(), w.id, w.attempt)
		return false, err
	}
	if proposed <= reserved {
		return true, nil
	}
	_, err = tx.ExecContext(ctx, `UPDATE tasks SET reserved_bytes=? WHERE id=? AND attempt_id=?`, proposed, w.id, w.attempt)
	return err == nil, err
}

func (s Service) reserveArchiveStorage(ctx context.Context, id, owner string, inputs []archiveInput) (int64, error) {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	used, err := s.measureStaging(ssdVolume)
	if err != nil {
		return 0, err
	}
	limits, err := s.storageHeadroom(ctx, tx, owner, "zip-"+id, ssdVolume, used)
	if err != nil {
		return 0, err
	}
	limit := limits.limit()
	if limit <= 0 {
		return 0, httpapi.NewProblem(409, "storage_quota", "Archive storage quota exhausted")
	}
	// Reserve the inputs plus space for ZIP metadata and potential deflate expansion.
	// The capped writer enforces the allowance even for unusually inefficient inputs.
	allowance := min(limit, int64(64<<10))
	for _, input := range inputs {
		allowance += min(limit-allowance, input.bytes)
		allowance += min(limit-allowance, input.bytes/100+1024)
	}
	result, err := tx.ExecContext(ctx, `UPDATE archives SET reserved_bytes=? WHERE id=? AND state='running'`, allowance, id)
	if err != nil {
		return 0, err
	}
	updated, err := result.RowsAffected()
	if err != nil || updated != 1 {
		return 0, err
	}
	return allowance, tx.Commit()
}

func (s Service) releaseArchiveStorage(ctx context.Context, id string) error {
	if err := s.checkAttemptStorage(ssdVolume); err != nil {
		return err
	}
	if !opaqueID.MatchString(id) {
		return errors.New("invalid archive ID")
	}
	root, err := os.OpenRoot(s.SSD)
	if err != nil {
		return err
	}
	defer root.Close()
	if err := root.RemoveAll("zip-" + id); err != nil {
		return err
	}
	_, err = s.DB.ExecContext(ctx, `UPDATE archives SET reserved_bytes=0 WHERE id=?`, id)
	return err
}

// dispatchVolume applies the shared persistent and user limits before considering RAID.
func (s Service) dispatchVolume(ctx context.Context, tx *sql.Tx, w work, bytes int64) (string, string, error) {
	used, err := s.measureStaging(ssdVolume)
	if err != nil {
		return "", "", err
	}
	stop, resume := s.StopAt, s.ResumeAt
	if stop == 0 {
		stop, resume = s.SSDBytes, s.SSDBytes-1
	}
	if used.total >= stop {
		s.watermark.Store(true)
	} else if used.total <= resume {
		s.watermark.Store(false)
	}
	limits, err := s.storageHeadroom(ctx, tx, w.owner, w.attempt, ssdVolume, used)
	if err != nil {
		return "", "", err
	}
	reason := limits.exceeded(bytes)
	if reason == "user_quota" || reason == "persistent_budget" {
		return "", reason, nil
	}
	if s.watermark.Load() {
		reason = "ssd_watermark"
	}
	if reason == "" || w.sourceBytes <= 0 || s.RAIDBytes <= 0 {
		return ssdVolume, reason, nil
	}
	if err := s.checkAttemptStorage(raidVolume); err != nil {
		return "", "raid_unavailable", nil
	}
	used, err = s.measureStaging(raidVolume)
	if err != nil {
		return "", "", err
	}
	limits, err = s.storageHeadroom(ctx, tx, w.owner, w.attempt, raidVolume, used)
	if err != nil {
		return "", "", err
	}
	return raidVolume, limits.exceeded(bytes), nil
}
