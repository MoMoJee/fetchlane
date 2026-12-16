package tasks

import (
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"runtime"
	"strconv"
	"time"

	"github.com/MoMoJee/fetchlane/internal/httpapi"
	"github.com/MoMoJee/fetchlane/internal/identity"
)

type policy struct {
	QuotaBytes  string   `json:"quota_bytes"`
	MaxRunning  int      `json:"max_running"`
	Priority    int      `json:"priority"`
	Downloaders []string `json:"downloaders"`
	Version     int      `json:"version"`
}
type profile struct {
	RunningLimit  int    `json:"running_limit"`
	ID            string `json:"id"`
	Name          string `json:"display_name"`
	Role          string `json:"role"`
	Disabled      bool   `json:"disabled"`
	Bytes         string `json:"bytes"`
	Running       int    `json:"running"`
	Reserved      string `json:"reserved_bytes"`
	DownloadSpeed *int64 `json:"download_speed_bps,omitempty"`
	Policy        policy `json:"policy"`
}

func (s Service) admin(handler func(http.ResponseWriter, *http.Request, identity.Principal) error) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		p, err := s.Identity.Require(r, true)
		if err == nil {
			err = handler(w, r, p)
		}
		if err != nil {
			httpapi.WriteError(w, err)
		}
	}
}

func (s Service) registerAdmin(mux *http.ServeMux) {
	own := func(handler func(http.ResponseWriter, *http.Request, identity.Principal) error) http.HandlerFunc {
		return s.authorized(func(w http.ResponseWriter, r *http.Request, p identity.Principal) error {
			if !p.Session && r.Pattern != "GET /api/v1/tokens" {
				return httpapi.NewProblem(403, "session_required", "Issuing or revoking tokens requires a browser session")
			}
			r.SetPathValue("id", p.ID)
			return handler(w, r, p)
		})
	}
	mux.HandleFunc("GET /api/v1/tokens", own(s.listTokens))
	mux.HandleFunc("POST /api/v1/tokens", own(s.issueToken))
	mux.HandleFunc("DELETE /api/v1/tokens/{tokenId}", own(s.revokeToken))
	s.registerManagement(mux)
	mux.HandleFunc("GET /api/v1/admin/overview", s.admin(func(w http.ResponseWriter, r *http.Request, _ identity.Principal) error {
		ctx := r.Context()
		var queued, running, failures int
		if err := s.DB.QueryRowContext(ctx, `SELECT COALESCE(sum(state='queued'),0),COALESCE(sum(state IN ('dispatching','running','cancel_requested','reconciling','finalizing')),0),COALESCE(sum(state='failed'),0) FROM tasks`).Scan(&queued, &running, &failures); err != nil {
			return err
		}
		var used, reserved int64
		if err := s.DB.QueryRowContext(ctx, `SELECT COALESCE(sum(bytes),0) FROM files`).Scan(&used); err != nil {
			return err
		}
		if err := s.DB.QueryRowContext(ctx, `SELECT (SELECT COALESCE(sum(reserved_bytes),0) FROM tasks)+(SELECT COALESCE(sum(reserved_bytes),0) FROM archives)`).Scan(&reserved); err != nil {
			return err
		}
		scratch, scratchErr := s.scratchUsage()
		storage := map[string]string{"persistent_used_bytes": strconv.FormatInt(used, 10), "persistent_budget_bytes": strconv.FormatInt(s.PersistentBytes, 10), "ssd_budget_bytes": strconv.FormatInt(s.SSDBytes, 10), "reserved_bytes": strconv.FormatInt(reserved, 10), "staging_used_bytes": "missing"}
		if scratchErr == nil {
			storage["staging_used_bytes"] = strconv.FormatInt(scratch, 10)
		}
		if s.RAIDBytes > 0 {
			storage["raid_staging_budget_bytes"] = strconv.FormatInt(s.RAIDBytes, 10)
			storage["raid_staging_used_bytes"] = "missing"
			if staging, err := s.measureStaging(raidVolume); err == nil {
				storage["raid_staging_used_bytes"] = strconv.FormatInt(staging.total, 10)
			}
		}
		activity, byDownloader, err := s.liveDownloads(ctx)
		if err != nil {
			return err
		}
		topUsers, err := s.topUserUsage(ctx)
		if err != nil {
			return err
		}
		var mem runtime.MemStats
		runtime.ReadMemStats(&mem)
		now, host, process, engines := s.readMetrics()
		disks, traffic := s.readStorageMetrics()
		process["pid"] = os.Getpid()
		process["go_goroutines"] = runtime.NumGoroutine()
		process["go_heap_bytes"] = strconv.FormatUint(mem.HeapAlloc, 10)
		summary, err := s.engineSummary(r)
		if err != nil {
			return err
		}
		httpapi.WriteJSON(w, 200, map[string]any{"sampled_at": now, "activity": activity, "downloader_activity": byDownloader, "top_users": topUsers, "queue": map[string]int{"queued": queued, "running": running, "failed": failures}, "storage": storage, "process": process, "host": host, "disks": disks, "traffic": traffic, "alerts": s.currentAlerts(now, disks, engines, storage), "downloaders": summary})
		return nil
	}))
	mux.HandleFunc("GET /api/v1/admin/downloaders", s.admin(func(w http.ResponseWriter, r *http.Request, _ identity.Principal) error {
		summary, err := s.engineSummary(r)
		if err != nil {
			return err
		}
		httpapi.WriteJSON(w, 200, map[string]any{"items": summary})
		return nil
	}))
	mux.HandleFunc("GET /api/v1/admin/queue", s.admin(func(w http.ResponseWriter, r *http.Request, _ identity.Principal) error {
		q := r.URL.Query()
		user, backend, state, cursor := q.Get("user"), q.Get("backend"), q.Get("status"), q.Get("cursor")
		var cutoff int64
		if cursor != "" {
			if err := s.DB.QueryRowContext(r.Context(), `SELECT created_at FROM tasks WHERE id=?`, cursor).Scan(&cutoff); err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					return httpapi.NewProblem(422, "task_cursor", "Invalid task cursor")
				}
				return err
			}
		}
		rows, err := s.DB.QueryContext(r.Context(), `SELECT `+taskFields+`,owner_id,(SELECT display_name FROM users WHERE id=tasks.owner_id) FROM tasks WHERE (?='' OR owner_id=?) AND (?='' OR backend=?) AND (?='' OR state=? OR (?='active' AND state IN ('dispatching','running','cancel_requested','reconciling','finalizing'))) AND (?='' OR (created_at,id)<(?,?)) ORDER BY created_at DESC,id DESC LIMIT 51`, user, user, backend, backend, state, state, state, cursor, cutoff, cursor)
		if err != nil {
			return err
		}
		defer rows.Close()
		type queueItem struct {
			Task
			OwnerID   string `json:"owner_id"`
			OwnerName string `json:"owner_name"`
		}
		items := []queueItem{}
		for rows.Next() {
			var item queueItem
			task, err := scanTask(rows, &item.OwnerID, &item.OwnerName)
			item.Task = task
			if err != nil {
				return err
			}
			items = append(items, item)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		next := ""
		if len(items) > 50 {
			items = items[:50]
			next = items[49].ID
		}
		httpapi.WriteJSON(w, 200, map[string]any{"items": items, "next_cursor": next})
		return nil
	}))
	for _, pattern := range []string{"GET /api/v1/admin/users", "GET /api/v1/admin/users/{id}"} {
		mux.HandleFunc(pattern, s.admin(func(w http.ResponseWriter, r *http.Request, _ identity.Principal) error {
			id := r.PathValue("id")
			var search string
			if id == "" {
				search = r.URL.Query().Get("q")
			}
			rows, err := s.DB.QueryContext(r.Context(), `SELECT u.id,u.display_name,u.role,u.disabled,COALESCE((SELECT sum(bytes) FROM files WHERE owner_id=u.id),0),COALESCE(p.quota_bytes,?),COALESCE(p.max_running,?),COALESCE(p.priority,0),p.downloaders_json,COALESCE(p.version,0),(SELECT count(*) FROM tasks WHERE owner_id=u.id AND state IN ('running','dispatching','reconciling','cancel_requested','finalizing')),(SELECT COALESCE(sum(reserved_bytes),0) FROM tasks WHERE owner_id=u.id)+(SELECT COALESCE(sum(reserved_bytes),0) FROM archives WHERE owner_id=u.id),(SELECT sum(speed_bps) FROM tasks WHERE owner_id=u.id AND state='running' AND sample_at>=unixepoch()-15) FROM users u LEFT JOIN user_policies p ON p.user_id=u.id WHERE (?='' OR u.id=?) AND (?='' OR u.id=? OR instr(lower(u.display_name),lower(?))>0) ORDER BY u.created_at DESC,u.id LIMIT 100`, s.QuotaBytes, s.UserMaxRunning, id, id, search, search, search)
			if err != nil {
				return err
			}
			defer rows.Close()
			result := make([]profile, 0)
			for rows.Next() {
				var p profile
				var used, quota, reserved int64
				var speed sql.NullInt64
				var engines sql.NullString
				if err := rows.Scan(&p.ID, &p.Name, &p.Role, &p.Disabled, &used, &quota, &p.Policy.MaxRunning, &p.Policy.Priority, &engines, &p.Policy.Version, &p.Running, &reserved, &speed); err != nil {
					return err
				}
				p.RunningLimit = s.MaxRunning
				p.Bytes = strconv.FormatInt(used, 10)
				p.Reserved = strconv.FormatInt(reserved, 10)
				if speed.Valid {
					p.DownloadSpeed = &speed.Int64
				}
				p.Policy.QuotaBytes = strconv.FormatInt(quota, 10)
				if engines.Valid {
					_ = json.Unmarshal([]byte(engines.String), &p.Policy.Downloaders)
				}
				result = append(result, p)
			}
			if err := rows.Err(); err != nil {
				return err
			}
			if id != "" {
				if len(result) == 0 {
					return httpapi.NewProblem(404, "user_not_found", "User not found")
				}
				httpapi.WriteJSON(w, 200, result[0])
			} else {
				httpapi.WriteJSON(w, 200, map[string]any{"items": result})
			}
			return nil
		}))
	}
	mux.HandleFunc("PATCH /api/v1/admin/users/{id}/policy", s.admin(s.changePolicy))
	mux.HandleFunc("GET /api/v1/admin/users/{id}/tokens", s.admin(s.listTokens))
	mux.HandleFunc("POST /api/v1/admin/users/{id}/tokens", s.admin(s.issueToken))
	mux.HandleFunc("DELETE /api/v1/admin/users/{id}/tokens/{tokenId}", s.admin(s.revokeToken))
}

type slotOccupant struct {
	TaskID    string `json:"task_id"`
	OwnerID   string `json:"owner_id"`
	OwnerName string `json:"owner_name"`
	State     string `json:"state"`
	Race      bool   `json:"race"`
}

func (s Service) engineSummary(r *http.Request) ([]map[string]any, error) {
	// Use one snapshot for both the count and its breakdown. A race can
	// still hold a reservation after its parent has finished.
	rows, err := s.DB.QueryContext(r.Context(), `SELECT a.backend,a.task_id,a.owner_id,u.display_name,a.state,a.race
		FROM (`+activeAttempts+`) a JOIN users u ON a.owner_id=u.id ORDER BY a.owner_id,a.task_id,a.race`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	occupants := make(map[string][]slotOccupant)
	for rows.Next() {
		var backend string
		var item slotOccupant
		if err := rows.Scan(&backend, &item.TaskID, &item.OwnerID, &item.OwnerName, &item.State, &item.Race); err != nil {
			return nil, err
		}
		occupants[backend] = append(occupants[backend], item)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	results := make([]map[string]any, 0, len(s.Engines))
	_, _, _, metrics := s.readMetrics()
	for _, e := range s.Engines {
		slots := occupants[e.ID]
		if slots == nil {
			slots = []slotOccupant{}
		}
		var limit, queued, failed, ready int
		var wait sql.NullFloat64
		if err := s.DB.QueryRowContext(r.Context(), `SELECT min(?,COALESCE((SELECT slots FROM backend_policies WHERE backend=?),?)),COALESCE(sum(requested_backend=? AND state='queued'),0),COALESCE(sum(backend=? AND state='failed'),0),COALESCE(sum(backend=? AND state='ready'),0),avg(CASE WHEN backend=? AND started_at IS NOT NULL THEN max(0,started_at-created_at) END) FROM tasks`, e.Slots, e.ID, e.Slots, e.ID, e.ID, e.ID, e.ID).Scan(&limit, &queued, &failed, &ready, &wait); err != nil {
			return nil, err
		}
		var issue []byte
		_ = s.DB.QueryRowContext(r.Context(), `SELECT error_json FROM tasks WHERE backend=? AND error_json IS NOT NULL ORDER BY updated_at DESC LIMIT 1`, e.ID).Scan(&issue)
		var waitSeconds any
		if wait.Valid {
			waitSeconds = wait.Float64
		}
		telemetry := metrics[e.ID]
		if telemetry == nil {
			telemetry = map[string]any{"status": "missing"}
		}
		results = append(results, map[string]any{"id": e.ID, "available": e.Adapter != nil && e.ready(), "slots": limit, "configured_slots": e.Slots, "queued": queued, "failed": failed, "ready": ready, "mean_wait_seconds": waitSeconds, "last_error": json.RawMessage(issue), "running": len(slots), "slot_occupants": slots, "telemetry_status": telemetry["status"], "telemetry": telemetry})
	}
	return results, nil
}

func (s Service) changePolicy(w http.ResponseWriter, r *http.Request, actor identity.Principal) error {
	var p policy
	if err := httpapi.ReadJSON(w, r, &p); err != nil {
		return err
	}
	quota, err := strconv.ParseInt(p.QuotaBytes, 10, 64)
	if err != nil || quota < 1 || p.MaxRunning < 1 || p.MaxRunning > s.MaxRunning || p.Priority < 0 || p.Priority > 100 || p.Version < 0 {
		return httpapi.NewProblem(422, "policy_bounds", "Policy is outside its supported bounds")
	}
	known := map[string]bool{}
	for _, e := range s.Engines {
		known[e.ID] = true
	}
	for _, id := range p.Downloaders {
		if !known[id] {
			return httpapi.NewProblem(422, "policy_downloader", "Policy lists an unknown downloader")
		}
	}
	var engines any
	if p.Downloaders != nil {
		encoded, _ := json.Marshal(p.Downloaders)
		engines = string(encoded)
	}
	ctx := r.Context()
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	user := r.PathValue("id")
	var id string
	if err := tx.QueryRowContext(ctx, `SELECT id FROM users WHERE id=?`, user).Scan(&id); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return httpapi.NewProblem(404, "user_not_found", "User not found")
		}
		return err
	}
	var old policy
	var oldQuota int64
	var oldEngines sql.NullString
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(p.quota_bytes,?),COALESCE(p.max_running,?),COALESCE(p.priority,0),p.downloaders_json,COALESCE(p.version,0) FROM users u LEFT JOIN user_policies p ON p.user_id=u.id WHERE u.id=?`, s.QuotaBytes, s.UserMaxRunning, user).Scan(&oldQuota, &old.MaxRunning, &old.Priority, &oldEngines, &old.Version); err != nil {
		return err
	}
	old.QuotaBytes = strconv.FormatInt(oldQuota, 10)
	if oldEngines.Valid {
		if err := json.Unmarshal([]byte(oldEngines.String), &old.Downloaders); err != nil {
			return err
		}
	}
	if old.Version != p.Version {
		return httpapi.NewProblem(409, "policy_version", "Policy changed since it was read")
	}

	p.Version++
	if _, err := tx.ExecContext(ctx, `INSERT INTO user_policies VALUES(?,?,?,?,?,?) ON CONFLICT(user_id) DO UPDATE SET quota_bytes=excluded.quota_bytes,max_running=excluded.max_running,priority=excluded.priority,downloaders_json=excluded.downloaders_json,version=excluded.version`, user, quota, p.MaxRunning, p.Priority, engines, p.Version); err != nil {
		return err
	}
	if err := writeAudit(r, tx, actor.ID, "policy_updated", user, map[string]policy{"before": old, "after": p}); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	httpapi.WriteJSON(w, 200, p)
	return nil
}

type tokenMetadata struct {
	ID       string   `json:"id"`
	Label    string   `json:"label"`
	Created  int64    `json:"created_at"`
	Expires  int64    `json:"expires_at"`
	Revoked  *int64   `json:"revoked_at"`
	IssuedBy *string  `json:"issued_by,omitempty"`
	LastUsed *int64   `json:"last_used_at,omitempty"`
	Scopes   []string `json:"scopes"`
}

func (s Service) listTokens(w http.ResponseWriter, r *http.Request, _ identity.Principal) error {
	rows, err := s.DB.QueryContext(r.Context(), `SELECT id,label,created_at,expires_at,revoked_at,issued_by,last_used_at,scopes FROM api_tokens WHERE user_id=? ORDER BY created_at DESC LIMIT 100`, r.PathValue("id"))
	if err != nil {
		return err
	}
	defer rows.Close()
	result := make([]tokenMetadata, 0)
	for rows.Next() {
		var t tokenMetadata
		var scopes sql.NullString
		if err := rows.Scan(&t.ID, &t.Label, &t.Created, &t.Expires, &t.Revoked, &t.IssuedBy, &t.LastUsed, &scopes); err != nil {
			return err
		}
		if r.Pattern == "GET /api/v1/tokens" && t.IssuedBy != nil && *t.IssuedBy != r.PathValue("id") {
			t.IssuedBy = nil
		}
		if scopes.Valid {
			if err := json.Unmarshal([]byte(scopes.String), &t.Scopes); err != nil {
				return err
			}
		}
		result = append(result, t)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	w.Header().Set("Cache-Control", "no-store")
	httpapi.WriteJSON(w, 200, map[string]any{"items": result})
	return nil
}

func (s Service) issueToken(w http.ResponseWriter, r *http.Request, actor identity.Principal) error {
	var input struct {
		Label  string   `json:"label"`
		Days   int      `json:"days"`
		Scopes []string `json:"scopes"`
	}
	if err := httpapi.ReadJSON(w, r, &input); err != nil {
		return err
	}
	if input.Days == 0 {
		input.Days = 30
	}
	if input.Label == "" || len(input.Label) > 100 || input.Days < 1 || input.Days > 90 {
		return httpapi.NewProblem(422, "token_limits", "Token label or lifetime is invalid")
	}
	if input.Scopes == nil {
		input.Scopes = []string{"submit", "read"}
	}
	seen := map[string]bool{}
	for _, scope := range input.Scopes {
		if seen[scope] || !identity.ValidTokenScope(scope) {
			return httpapi.NewProblem(422, "token_scope", "Unknown or duplicate scope")
		}
		seen[scope] = true
	}
	if seen["source:read"] && !seen["read"] {
		return httpapi.NewProblem(422, "token_scope", "Reading original sources also requires read")
	}
	if len(input.Scopes) == 0 {
		return httpapi.NewProblem(422, "token_scope", "At least one scope is required")
	}
	scopes, _ := json.Marshal(input.Scopes)
	raw := "fl_" + identity.Secret()
	digest := sha256.Sum256([]byte(raw))
	now := time.Now()
	id := httpapi.RequestID()
	ctx := r.Context()
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx, `INSERT INTO api_tokens(id,digest,user_id,label,created_at,expires_at,scopes,issued_by) SELECT ?,?,id,?,?,?,?,? FROM users WHERE id=? AND disabled=0`, id, digest[:], input.Label, now.Unix(), now.Add(time.Duration(input.Days)*24*time.Hour).Unix(), string(scopes), actor.ID, r.PathValue("id"))
	if err != nil {
		return err
	}
	if n, _ := result.RowsAffected(); n != 1 {
		return httpapi.NewProblem(404, "user_not_found", "Active user not found")
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO audit_events(actor_id,action,subject_id,created_at) VALUES(?,'token_issued',?,?)`, actor.ID, id, now.Unix()); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	w.Header().Set("Cache-Control", "no-store")
	httpapi.WriteJSON(w, 201, map[string]string{"id": id, "token": raw})
	return nil
}

func (s Service) revokeToken(w http.ResponseWriter, r *http.Request, actor identity.Principal) error {
	ctx := r.Context()
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	id := r.PathValue("tokenId")
	now := time.Now().Unix()
	result, err := tx.ExecContext(ctx, `UPDATE api_tokens SET revoked_at=? WHERE id=? AND user_id=? AND revoked_at IS NULL`, now, id, r.PathValue("id"))
	if err != nil {
		return err
	}
	if n, _ := result.RowsAffected(); n == 1 {
		if _, err := tx.ExecContext(ctx, `INSERT INTO audit_events(actor_id,action,subject_id,created_at) VALUES(?,'token_revoked',?,?)`, actor.ID, id, now); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	w.WriteHeader(204)
	return nil
}
