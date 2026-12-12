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
	ID       string `json:"id"`
	Name     string `json:"display_name"`
	Role     string `json:"role"`
	Disabled bool   `json:"disabled"`
	Bytes    string `json:"bytes"`
	Policy   policy `json:"policy"`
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
		var mem runtime.MemStats
		runtime.ReadMemStats(&mem)
		now, host, process, _ := s.readMetrics()
		process["pid"] = os.Getpid()
		process["go_goroutines"] = runtime.NumGoroutine()
		process["go_heap_bytes"] = strconv.FormatUint(mem.HeapAlloc, 10)
		httpapi.WriteJSON(w, 200, map[string]any{"sampled_at": now, "queue": map[string]int{"queued": queued, "running": running, "failed": failures}, "storage": storage, "process": process, "host": host, "downloaders": s.engineSummary(r)})
		return nil
	}))
	mux.HandleFunc("GET /api/v1/admin/downloaders", s.admin(func(w http.ResponseWriter, r *http.Request, _ identity.Principal) error {
		httpapi.WriteJSON(w, 200, map[string]any{"items": s.engineSummary(r)})
		return nil
	}))
	mux.HandleFunc("GET /api/v1/admin/queue", s.admin(func(w http.ResponseWriter, r *http.Request, _ identity.Principal) error {
		rows, err := s.DB.QueryContext(r.Context(), `SELECT `+taskFields+` FROM tasks WHERE state NOT IN ('cancelled','ready') ORDER BY created_at DESC,id DESC LIMIT 100`)
		if err != nil {
			return err
		}
		defer rows.Close()
		items := make([]Task, 0)
		for rows.Next() {
			t, err := scanTask(rows)
			if err != nil {
				return err
			}
			items = append(items, t)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		httpapi.WriteJSON(w, 200, map[string]any{"items": items})
		return nil
	}))
	for _, pattern := range []string{"GET /api/v1/admin/users", "GET /api/v1/admin/users/{id}"} {
		mux.HandleFunc(pattern, s.admin(func(w http.ResponseWriter, r *http.Request, _ identity.Principal) error {
			id := r.PathValue("id")
			rows, err := s.DB.QueryContext(r.Context(), `SELECT u.id,u.display_name,u.role,u.disabled,COALESCE((SELECT sum(bytes) FROM files WHERE owner_id=u.id),0),COALESCE(p.quota_bytes,?),COALESCE(p.max_running,?),COALESCE(p.priority,0),p.downloaders_json,COALESCE(p.version,0) FROM users u LEFT JOIN user_policies p ON p.user_id=u.id WHERE (?='' OR u.id=?) ORDER BY u.created_at DESC LIMIT 100`, s.QuotaBytes, s.UserMaxRunning, id, id)
			if err != nil {
				return err
			}
			defer rows.Close()
			result := make([]profile, 0)
			for rows.Next() {
				var p profile
				var used, quota int64
				var engines sql.NullString
				if err := rows.Scan(&p.ID, &p.Name, &p.Role, &p.Disabled, &used, &quota, &p.Policy.MaxRunning, &p.Policy.Priority, &engines, &p.Policy.Version); err != nil {
					return err
				}
				p.Bytes = strconv.FormatInt(used, 10)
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

func (s Service) engineSummary(r *http.Request) []map[string]any {
	results := make([]map[string]any, 0, len(s.Engines))
	_, _, _, metrics := s.readMetrics()
	for _, e := range s.Engines {
		var slots int
		_ = s.DB.QueryRowContext(r.Context(), `SELECT count(*) FROM tasks WHERE backend=? AND state IN ('running','dispatching','reconciling','cancel_requested','finalizing')`, e.ID).Scan(&slots)
		telemetry := metrics[e.ID]
		if telemetry == nil {
			telemetry = map[string]any{"status": "missing"}
		}
		results = append(results, map[string]any{"id": e.ID, "available": e.Adapter != nil, "slots": e.Slots, "running": slots, "telemetry_status": telemetry["status"], "telemetry": telemetry})
	}
	return results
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
	var version int
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE((SELECT version FROM user_policies WHERE user_id=?),0)`, user).Scan(&version); err != nil {
		return err
	}
	if version != p.Version {
		return httpapi.NewProblem(409, "policy_version", "Policy changed since it was read")
	}
	p.Version++
	if _, err := tx.ExecContext(ctx, `INSERT INTO user_policies VALUES(?,?,?,?,?,?) ON CONFLICT(user_id) DO UPDATE SET quota_bytes=excluded.quota_bytes,max_running=excluded.max_running,priority=excluded.priority,downloaders_json=excluded.downloaders_json,version=excluded.version`, user, quota, p.MaxRunning, p.Priority, engines, p.Version); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO audit_events(actor_id,action,subject_id,created_at) VALUES(?,'policy_updated',?,?)`, actor.ID, user, time.Now().Unix()); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	httpapi.WriteJSON(w, 200, p)
	return nil
}

type tokenMetadata struct {
	ID      string `json:"id"`
	Label   string `json:"label"`
	Created int64  `json:"created_at"`
	Expires int64  `json:"expires_at"`
	Revoked *int64 `json:"revoked_at"`
}

func (s Service) listTokens(w http.ResponseWriter, r *http.Request, _ identity.Principal) error {
	rows, err := s.DB.QueryContext(r.Context(), `SELECT id,label,created_at,expires_at,revoked_at FROM api_tokens WHERE user_id=? ORDER BY created_at DESC LIMIT 100`, r.PathValue("id"))
	if err != nil {
		return err
	}
	defer rows.Close()
	result := make([]tokenMetadata, 0)
	for rows.Next() {
		var t tokenMetadata
		if err := rows.Scan(&t.ID, &t.Label, &t.Created, &t.Expires, &t.Revoked); err != nil {
			return err
		}
		result = append(result, t)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	httpapi.WriteJSON(w, 200, map[string]any{"items": result})
	return nil
}

func (s Service) issueToken(w http.ResponseWriter, r *http.Request, actor identity.Principal) error {
	var input struct {
		Label string `json:"label"`
		Days  int    `json:"days"`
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
	result, err := tx.ExecContext(ctx, `INSERT INTO api_tokens(id,digest,user_id,label,created_at,expires_at) SELECT ?,?,id,?,?,? FROM users WHERE id=? AND disabled=0`, id, digest[:], input.Label, now.Unix(), now.Add(time.Duration(input.Days)*24*time.Hour).Unix(), r.PathValue("id"))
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
