package tasks

import (
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/MoMoJee/fetchlane/internal/httpapi"
	"github.com/MoMoJee/fetchlane/internal/identity"
)

func (s Service) registerManagement(mux *http.ServeMux) {
	s.registerDownloaderHealth(mux)
	mux.HandleFunc("GET /api/v1/admin/downloaders/{id}/account", s.admin(s.adminDownloaderAccount))
	mux.HandleFunc("POST /api/v1/admin/downloaders/{id}/account/actions", s.admin(s.adminDownloaderAccountAction))
	mux.HandleFunc("GET /api/v1/admin/history", s.admin(s.adminHistory))
	mux.HandleFunc("GET /api/v1/admin/storage", s.admin(s.adminStorage))
	mux.HandleFunc("GET /api/v1/admin/audit", s.admin(s.adminAudit))
	mux.HandleFunc("GET /api/v1/admin/tasks/{id}", s.admin(s.adminTask))
	mux.HandleFunc("PATCH /api/v1/admin/users/{id}/status", s.admin(s.changeAccountStatus))
	mux.HandleFunc("PATCH /api/v1/admin/downloaders/{id}/slots", s.admin(s.changeSlots))
	mux.HandleFunc("GET /api/v1/admin/selection", s.admin(func(w http.ResponseWriter, _ *http.Request, _ identity.Principal) error {
		httpapi.WriteJSON(w, 200, map[string]any{"source_policy": "protocol_only", "strategies": []string{"manual_engine_only", "smart_protocol_permission_parameters_capacity", "xunlei_cold_start_preference", "same_source_recent_failures", "same_source_throughput"}})
		return nil
	}))
}

func (s Service) adminStorage(w http.ResponseWriter, r *http.Request, _ identity.Principal) error {
	ctx := r.Context()
	now := time.Now().Unix()
	var files, zips, expiring, expired, taskReservations, raidReservations, zipReservations int64
	if err := s.DB.QueryRowContext(ctx, `SELECT COALESCE(sum(CASE WHEN archive_id IS NULL THEN bytes ELSE 0 END),0),COALESCE(sum(CASE WHEN archive_id IS NOT NULL THEN bytes ELSE 0 END),0),COALESCE(sum(CASE WHEN last_access+CASE WHEN archive_id IS NULL THEN ? ELSE ? END BETWEEN ? AND ? THEN bytes ELSE 0 END),0),COALESCE(sum(CASE WHEN last_access+CASE WHEN archive_id IS NULL THEN ? ELSE ? END<=? THEN bytes ELSE 0 END),0) FROM files`, s.FileTTL, s.ZIPTTL, now+1, now+3600, s.FileTTL, s.ZIPTTL, now).Scan(&files, &zips, &expiring, &expired); err != nil {
		return err
	}
	if err := s.DB.QueryRowContext(ctx, `SELECT COALESCE(sum(CASE WHEN staging_volume='ssd' THEN reserved_bytes ELSE 0 END),0),COALESCE(sum(CASE WHEN staging_volume='raid' THEN reserved_bytes ELSE 0 END),0),(SELECT COALESCE(sum(reserved_bytes),0) FROM archives) FROM (SELECT staging_volume,reserved_bytes FROM tasks UNION ALL SELECT staging_volume,reserved_bytes FROM task_races)`).Scan(&taskReservations, &raidReservations, &zipReservations); err != nil {
		return err
	}
	accounting := map[string]any{"file_bytes": files, "zip_bytes": zips, "expiring_in_hour_bytes": expiring, "expired_bytes": expired, "persistent_budget_bytes": s.PersistentBytes, "persistent_remaining_bytes": max(int64(0), s.PersistentBytes-files-zips-taskReservations-raidReservations-zipReservations), "ssd_budget_bytes": s.SSDBytes, "ssd_stop_at_bytes": s.StopAt, "ssd_resume_at_bytes": s.ResumeAt, "ssd_paused": s.watermark.Load(), "ssd_reserved_download_bytes": taskReservations, "ssd_reserved_zip_bytes": zipReservations, "raid_staging_budget_bytes": s.RAIDBytes, "raid_staging_reserved_bytes": raidReservations}
	if used, err := s.measureStaging(ssdVolume); err == nil {
		var stagingZIP int64
		for folder, size := range used.byFolder {
			if len(folder) > 4 && folder[:4] == "zip-" {
				stagingZIP += size
			}
		}
		accounting["ssd_download_staging_bytes"], accounting["ssd_zip_staging_bytes"] = used.total-stagingZIP, stagingZIP
	} else {
		accounting["ssd_download_staging_bytes"], accounting["ssd_zip_staging_bytes"] = nil, nil
	}
	disks, _ := s.readStorageMetrics()
	var last *int64
	var stamp int64
	if err := s.DB.QueryRowContext(ctx, `SELECT created_at FROM audit_events WHERE action IN ('pressure_removed','file_expired','file_removed','staging_reclaimed') ORDER BY id DESC LIMIT 1`).Scan(&stamp); err == nil {
		last = &stamp
	} else if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	httpapi.WriteJSON(w, 200, map[string]any{"sampled_at": time.Unix(now, 0).UTC(), "accounting": accounting, "disks": disks, "last_cleanup_at": last, "pressure": s.pressure.Load()})
	return nil
}

type alert struct {
	Code   string `json:"code"`
	Object string `json:"object"`
	Action string `json:"action"`
}

func (s Service) currentAlerts(stamp time.Time, disks map[string]map[string]any, engines map[string]map[string]any, storage map[string]string) []alert {
	out := []alert{}
	if s.pressure != nil {
		if p := s.pressure.Load(); p != nil {
			switch p.Reason {
			case "protected", "external", "quota_limit", "check_failed":
				out = append(out, alert{"storage_pressure", "raid", "自动清理受限，请检查存储余量、配额与受保护文件"})
			}
		}
	}
	if stamp.IsZero() {
		return append(out, alert{"telemetry_missing", "host", "检查采集来源"})
	}
	if time.Since(stamp) > telemetryExpiry {
		return append(out, alert{"telemetry_stale", "host", "检查采集服务"})
	}
	if bytes, ok := number(storage["staging_used_bytes"]); ok && s.StopAt > 0 {
		switch {
		case bytes >= float64(s.StopAt):
			out = append(out, alert{"ssd_stop", "ssd", "暂停新 SSD 派发，等待水位回落"})
		case s.watermark.Load():
			out = append(out, alert{"ssd_paused", "ssd", "等待降至恢复水位"})
		case s.ResumeAt > 0 && bytes >= float64(s.ResumeAt):
			out = append(out, alert{"ssd_warning", "ssd", "关注暂存增长"})
		}
	}
	if available, ok := number(disks["raid"]["disk_available_bytes"]); ok && s.MetricRAIDLowBytes > 0 && available < float64(s.MetricRAIDLowBytes) {
		out = append(out, alert{"raid_low_space", "raid", "检查卷余量和过期回收"})
	}
	for id, metrics := range engines {
		if last, ok := number(metrics["recent_oom_at"]); ok && last > 0 {
			out = append(out, alert{"cgroup_oom", id, "近 5 分钟发生内存不足，请检查下载器内存限制"})
		}
		if used, ok := number(metrics["pids"]); ok {
			if limit, ok := number(metrics["pids_limit"]); ok && limit > 0 && used >= limit {
				out = append(out, alert{"cgroup_pid_limit", id, "检查任务并发及 PID 上限"})
			}
		}
	}
	return out
}

func (s Service) adminTask(w http.ResponseWriter, r *http.Request, viewer identity.Principal) error {
	ctx := r.Context()
	id := r.PathValue("id")
	var owner, ownerName, requested, selection, volume, host string
	var attempts int
	var started, finished sql.NullInt64
	err := s.DB.QueryRowContext(ctx, `SELECT owner_id,(SELECT display_name FROM users WHERE id=tasks.owner_id),requested_backend,selection_reason,staging_volume,source_host,retries,started_at,finished_at FROM tasks WHERE id=?`, id).Scan(&owner, &ownerName, &requested, &selection, &volume, &host, &attempts, &started, &finished)
	if errors.Is(err, sql.ErrNoRows) {
		return missing()
	}
	if err != nil {
		return err
	}
	item, err := s.get(ctx, owner, id)
	if err != nil {
		return err
	}
	submission, err := s.taskSubmission(ctx, owner, id, viewer.Session && viewer.ID == owner)
	if err != nil {
		return err
	}
	w.Header().Set("Cache-Control", "no-store")
	httpapi.WriteJSON(w, 200, map[string]any{"task": item, "submission": submission, "owner_id": owner, "owner_name": ownerName, "requested_backend": requested, "learning": s.learningSummary(r.Context(), host, owner), "selection_reason": selection, "staging_volume": volume, "source_host": host, "retries": attempts, "started_at": nullableInt(started), "finished_at": nullableInt(finished)})
	return nil
}

func nullableInt(value sql.NullInt64) any {
	if value.Valid {
		return value.Int64
	}
	return nil
}

func (s Service) adminAudit(w http.ResponseWriter, r *http.Request, _ identity.Principal) error {
	before := int64(1<<63 - 1)
	if token := r.URL.Query().Get("before"); token != "" {
		parsed, err := strconv.ParseInt(token, 10, 64)
		if err != nil || parsed < 1 {
			return httpapi.NewProblem(422, "audit_cursor", "Invalid audit cursor")
		}
		before = parsed
	}
	action := r.URL.Query().Get("action")
	rows, err := s.DB.QueryContext(r.Context(), `SELECT id,COALESCE(actor_id,''),COALESCE((SELECT display_name FROM users WHERE users.id=audit_events.actor_id),''),action,subject_id,created_at,detail_json FROM audit_events WHERE id<? AND (?='' OR action=?) ORDER BY id DESC LIMIT 51`, before, action, action)
	if err != nil {
		return err
	}
	defer rows.Close()
	type event struct {
		ID        int64           `json:"id"`
		Actor     string          `json:"actor_id"`
		ActorName string          `json:"actor_name,omitempty"`
		Action    string          `json:"action"`
		Subject   string          `json:"subject_id"`
		Time      int64           `json:"created_at"`
		Detail    json.RawMessage `json:"detail,omitempty"`
	}
	items := []event{}
	for rows.Next() {
		var e event
		var detail []byte
		if err := rows.Scan(&e.ID, &e.Actor, &e.ActorName, &e.Action, &e.Subject, &e.Time, &detail); err != nil {
			return err
		}
		e.Detail = detail
		items = append(items, e)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	var next string
	if len(items) > 50 {
		items = items[:50]
		next = strconv.FormatInt(items[49].ID, 10)
	}
	httpapi.WriteJSON(w, 200, map[string]any{"items": items, "next_cursor": next})
	return nil
}

func (s Service) changeAccountStatus(w http.ResponseWriter, r *http.Request, actor identity.Principal) error {
	var in struct {
		Disabled *bool `json:"disabled"`
	}
	if err := httpapi.ReadJSON(w, r, &in); err != nil {
		return err
	}
	if in.Disabled == nil {
		return httpapi.NewProblem(422, "user_status", "Disabled is required")
	}
	id := r.PathValue("id")
	if id == actor.ID && *in.Disabled {
		return httpapi.NewProblem(409, "self_disable", "An administrator cannot disable the current account")
	}
	ctx := r.Context()
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var old bool
	if err := tx.QueryRowContext(ctx, `SELECT disabled FROM users WHERE id=?`, id).Scan(&old); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return httpapi.NewProblem(404, "user_not_found", "User not found")
		}
		return err
	}
	if old != *in.Disabled {
		if _, err := tx.ExecContext(ctx, `UPDATE users SET disabled=? WHERE id=?`, *in.Disabled, id); err != nil {
			return err
		}
		if *in.Disabled {
			if _, err := tx.ExecContext(ctx, `DELETE FROM sessions WHERE user_id=?`, id); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE api_tokens SET revoked_at=? WHERE user_id=? AND revoked_at IS NULL`, time.Now().Unix(), id); err != nil {
				return err
			}
		}
		if err := writeAudit(r, tx, actor.ID, "user_status_changed", id, map[string]bool{"before": old, "after": *in.Disabled}); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	w.WriteHeader(204)
	return nil
}

func (s Service) changeSlots(w http.ResponseWriter, r *http.Request, actor identity.Principal) error {
	var in struct {
		Slots int `json:"slots"`
	}
	if err := httpapi.ReadJSON(w, r, &in); err != nil {
		return err
	}
	if in.Slots < 1 || in.Slots > 1024 {
		return httpapi.NewProblem(422, "slot_limit", "Slot count must be between 1 and 1024")
	}
	id := r.PathValue("id")
	var capacity int
	for _, engine := range s.Engines {
		if engine.ID == id && engine.Adapter != nil {
			capacity = engine.Slots
			break
		}
	}
	if capacity < 1 {
		return httpapi.NewProblem(404, "downloader_unavailable", "Downloader is not configured")
	}
	if in.Slots > capacity {
		return httpapi.NewProblem(422, "slot_limit", "Slot count exceeds configured downloader capacity")
	}
	ctx := r.Context()
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var old int
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE((SELECT slots FROM backend_policies WHERE backend=?),?)`, id, capacity).Scan(&old); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO backend_policies(backend,slots) VALUES(?,?) ON CONFLICT(backend) DO UPDATE SET slots=excluded.slots`, id, in.Slots); err != nil {
		return err
	}
	if old != in.Slots {
		if err := writeAudit(r, tx, actor.ID, "downloader_slots_changed", id, map[string]int{"before": old, "after": in.Slots}); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	w.WriteHeader(204)
	return nil
}

func writeAudit(r *http.Request, tx *sql.Tx, actor, action, subject string, detail any) error {
	data, err := json.Marshal(detail)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(r.Context(), `INSERT INTO audit_events(actor_id,action,subject_id,created_at,detail_json) VALUES(?,?,?,?,?)`, actor, action, subject, time.Now().Unix(), string(data))
	return err
}
