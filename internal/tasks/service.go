package tasks

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/MoMoJee/fetchlane/internal/config"
	"github.com/MoMoJee/fetchlane/internal/downloaders"
	"github.com/MoMoJee/fetchlane/internal/httpapi"
	"github.com/MoMoJee/fetchlane/internal/identity"
)

type Engine struct {
	Capability                    downloaders.Capability
	LocalRoot, RemoteRoot         string
	RAIDLocalRoot, RAIDRemoteRoot string
	RAIDAdapter                   downloaders.Adapter
	ID                            string
	Kinds                         []string
	Slots                         int
	Adapter                       downloaders.Adapter
	Account                       downloaders.AccountProvider
	Ready                         func() bool
	SourceReady                   func(downloaders.Source) bool
	AcceptSource                  func(downloaders.Source) bool
}
type Service struct {
	probes                                           *probes
	CleanupMode                                      string
	pressure                                         *atomic.Pointer[pressureReport]
	DB                                               *sql.DB
	Identity                                         identity.Service
	Engines                                          []Engine
	SurgeRouting                                     *SurgeRouting
	BaiduWriteProfile                                string
	BaiduSequentialStorage                           bool
	sequentialPublish                                *sequenceQueue
	SmartHTTP                                        bool
	httpRouteProbe                                   func(context.Context, downloaders.Source) httpRoute
	DownloaderHealth                                 *DownloaderHealth
	MaxRunning, UserMaxRunning                       int
	SSD, RAID, Persistent                            string
	QuotaBytes, SSDBytes, RAIDBytes, PersistentBytes int64
	FileTTL, ZIPTTL                                  int64
	SourcePolicy                                     func(context.Context, downloaders.Source) error
	SourceSize                                       func(context.Context, downloaders.Source) int64
	StorageCheck                                     func() error
	StorageMountCheck                                func(bool) error
	StopAt, ResumeAt                                 int64
	watermark                                        *atomic.Bool
	MetricDisks                                      map[string]config.MetricDisk
	MetricRAIDLowBytes                               int64
	traffic                                          *transferMeters
	MetricInterface                                  string
	MetricInterval                                   time.Duration
	MetricCgroups                                    map[string]string
	metrics                                          *metricSampler
	publishMu                                        *sync.Mutex
	earlyPublish                                     chan struct{}
	fileMu                                           *sync.RWMutex
	archiveMeter                                     *atomic.Pointer[archiveMeter]
}

func New(s Service) Service {
	s.probes = &probes{slots: make(chan struct{}, 4)}
	s.pressure = new(atomic.Pointer[pressureReport])
	s.publishMu = new(sync.Mutex)
	s.earlyPublish = make(chan struct{}, 1)
	s.sequentialPublish = sequenceQueueForProfile(s.BaiduWriteProfile)
	s.fileMu = new(sync.RWMutex)
	s.archiveMeter = new(atomic.Pointer[archiveMeter])
	s.watermark = new(atomic.Bool)
	s.metrics = &metricSampler{}
	s.traffic = &transferMeters{}
	for i := range s.Engines {
		engine := &s.Engines[i]
		if engine.Capability.Protocols == nil {
			if slices.Contains(engine.Kinds, "url") {
				engine.Capability = downloaders.URLCapability()
			} else {
				engine.Capability = downloaders.Capability{Protocols: engine.Kinds, Parameters: []downloaders.Parameter{}, ParameterMode: "engine_managed"}
			}
		}
	}
	return s
}

type Task struct {
	Reclaimed   int             `json:"reclaimed_files,omitempty"`
	Comparison  *comparison     `json:"comparison,omitempty"`
	Routing     *routingView    `json:"routing,omitempty"`
	PrimaryFile string          `json:"primary_file_id,omitempty"`
	NativeState string          `json:"native_state,omitempty"`
	Title       string          `json:"title"`
	Received    string          `json:"received_bytes,omitempty"`
	Total       string          `json:"total_bytes,omitempty"`
	Speed       *int64          `json:"speed_bps,omitempty"`
	SpeedSource string          `json:"speed_source,omitempty"`
	Sample      string          `json:"sampled_at,omitempty"`
	Average     *int64          `json:"average_bps,omitempty"`
	ID          string          `json:"id"`
	State       string          `json:"status"`
	Backend     string          `json:"downloader_id,omitempty"`
	Progress    float64         `json:"progress"`
	Time        string          `json:"created_at"`
	Revision    int             `json:"revision"`
	Error       json.RawMessage `json:"error,omitempty"`
	Failover    json.RawMessage `json:"failover,omitempty"`
	Reason      string          `json:"queue_reason,omitempty"`
}

type createInput struct {
	Source    downloaders.Source `json:"source"`
	Selection struct {
		Mode    string `json:"mode"`
		Backend string `json:"downloader_id"`
	} `json:"selection"`
	Options map[string]json.RawMessage `json:"options"`
}

var validKey = regexp.MustCompile(`^[!-~]{1,128}$`)
var digits = regexp.MustCompile(`^[1-9][0-9]{0,29}$`)

func validateSource(s downloaders.Source) bool {
	if s.Kind == "torrent_file" {
		return s.URL == "" && s.Path == "" && s.FileID == "" && s.ExtractionCode == "" && len(s.Name) <= 255 && !strings.ContainsAny(s.Name, "/\\\r\n") && len(s.Torrent) > 0 && len(s.Torrent) <= base64.StdEncoding.EncodedLen(downloaders.MaxTorrentBytes)
	}
	if s.Torrent != "" || s.Name != "" {
		return false
	}
	switch s.Kind {
	case "url", "torrent_url":
		return s.Path == "" && s.FileID == "" && s.ExtractionCode == "" && linkValid(s.URL, s.Kind == "torrent_url")
	case "baidu_share":
		return linkValid(s.URL, true) && s.Path == "" && s.FileID == "" && len(s.ExtractionCode) <= 32
	case "baidu_path":
		return strings.HasPrefix(s.Path, "/") && len(s.Path) <= 4096 && s.URL == "" && s.FileID == "" && s.ExtractionCode == ""
	case "baidu_file_id":
		return digits.MatchString(s.FileID) && s.URL == "" && s.Path == "" && s.ExtractionCode == ""
	default:
		return false
	}
}

func (e Engine) supports(source downloaders.Source, selected string) bool {
	return e.Adapter != nil && (selected == "" || selected == e.ID) && slices.Contains(e.Kinds, source.Kind) && e.Capability.Accepts(source) && (e.AcceptSource == nil || e.AcceptSource(source))
}

func (e Engine) ready() bool { return e.Ready == nil || e.Ready() }

func (e Engine) readyFor(source downloaders.Source) bool {
	return e.ready() && (e.SourceReady == nil || e.SourceReady(source))
}

type policyReader interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func enginePolicy(ctx context.Context, q policyReader, owner string) ([]string, error) {
	var raw []byte
	if err := q.QueryRowContext(ctx, `SELECT (SELECT downloaders_json FROM user_policies WHERE user_id=?)`, owner).Scan(&raw); err != nil {
		return nil, err
	}
	var allowed []string
	if raw != nil && json.Unmarshal(raw, &allowed) != nil {
		return nil, errors.New("invalid stored downloader policy")
	}
	return allowed, nil
}

func allowedEngine(allowed []string, id string) bool {
	return allowed == nil || slices.Contains(allowed, id)
}

func (s Service) checkSelection(ctx context.Context, q policyReader, owner string, input createInput) error {
	allowed, err := enginePolicy(ctx, q, owner)
	if err != nil {
		return err
	}
	var optionErr error
	for _, e := range s.Engines {
		if !allowedEngine(allowed, e.ID) || !e.supports(input.Source, input.Selection.Backend) {
			continue
		}
		_, err := e.Capability.RPCOptions(input.Options)
		if err == nil {
			return nil
		}
		optionErr = err
	}
	if optionErr != nil {
		return httpapi.NewProblem(422, "unsupported_options", optionErr.Error())
	}
	return httpapi.NewProblem(422, "unsupported_source", "No permitted downloader supports this source")
}

func (s Service) create(ctx context.Context, owner, key string, input createInput) (Task, error) {
	if !validKey.MatchString(key) {
		return Task{}, httpapi.NewProblem(400, "idempotency_key", "A valid Idempotency-Key is required")
	}
	originalURL := strings.TrimSpace(input.Source.URL)
	input.Source = normalizeSource(input.Source)
	if !validateSource(input.Source) {
		return Task{}, httpapi.NewProblem(400, "invalid_source", "Source is invalid")
	}
	if s.SourcePolicy != nil {
		if err := s.SourcePolicy(ctx, input.Source); err != nil {
			return Task{}, err
		}
	}
	if (input.Selection.Mode != "smart" && input.Selection.Mode != "manual") || (input.Selection.Mode == "manual") != (input.Selection.Backend != "") {
		return Task{}, httpapi.NewProblem(400, "invalid_selection", "Select smart mode or specify one downloader")
	}
	raw, err := json.Marshal(input)
	if err != nil {
		return Task{}, err
	}
	if input.Source.Kind == "baidu_share" {
		code, err := shareExtractionCode(input.Source.URL, input.Source.ExtractionCode)
		if err != nil {
			return Task{}, err
		}
		if len(code) > 32 {
			return Task{}, httpapi.NewProblem(400, "invalid_source", "Extraction code is too long")
		}
		input.Source.ExtractionCode = code
	}
	sum := sha256.Sum256(raw)
	hash := hex.EncodeToString(sum[:])
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return Task{}, err
	}
	defer tx.Rollback()
	var taskID, existing string
	err = tx.QueryRowContext(ctx, `SELECT task_id,digest FROM task_idempotency WHERE owner_id=? AND operation='create' AND key=?`, owner, key).Scan(&taskID, &existing)
	switch {
	case err == nil:
		if existing != hash {
			return Task{}, httpapi.NewProblem(409, "idempotency_conflict", "The key is already bound to a different request")
		}
	case errors.Is(err, sql.ErrNoRows):
		if err := s.checkSelection(ctx, tx, owner, input); err != nil {
			return Task{}, err
		}
		options, err := json.Marshal(input.Options)
		if err != nil {
			return Task{}, err
		}
		taskID = httpapi.RequestID()
		created := time.Now()
		now := created.Unix()
		stored := struct {
			downloaders.Source
			OriginalURL string `json:"original_url,omitempty"`
		}{Source: input.Source}
		if originalURL != input.Source.URL {
			stored.OriginalURL = originalURL
		}
		encoded, err := json.Marshal(stored)
		if err != nil {
			return Task{}, err
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO tasks(id,owner_id,source_json,requested_backend,attempt_id,state,created_at,updated_at,source_host,options_json) VALUES(?,?,?,?,?,'queued',?,?,?,?)`, taskID, owner, encoded, input.Selection.Backend, httpapi.RequestID(), now, now, sourceHost(input.Source), options); err != nil {
			return Task{}, err
		}
		if strings.HasPrefix(input.Source.Kind, "baidu_") {
			if _, err := tx.ExecContext(ctx, `INSERT INTO audit_events(actor_id,action,subject_id,created_at,detail_json) VALUES(?,'baidu_submitted',?,?,json_object('at_ms',?))`, owner, taskID, now, created.UnixMilli()); err != nil {
				return Task{}, err
			}
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO task_idempotency VALUES(?,'create',?,?,?)`, owner, key, hash, taskID); err != nil {
			return Task{}, err
		}
	default:
		return Task{}, err
	}
	if err := tx.Commit(); err != nil {
		return Task{}, err
	}
	return s.get(ctx, owner, taskID)
}

const taskFields = `id,state,backend,progress,created_at,revision,error_json,reason,source_json,received_bytes,byte_total,speed_bps,speed_source,sample_at,result_bytes,started_at,finished_at,native_state,CASE WHEN state='ready' THEN (SELECT CASE WHEN count(*)=1 THEN min(f.id) END FROM files f WHERE f.task_id=tasks.id AND f.owner_id=tasks.owner_id AND f.archive_id IS NULL) END,(SELECT json_object('previous_backend',previous_backend,'previous_selection_reason',previous_selection_reason,'cause',cause,'status',state,'error',json(CAST(error_json AS TEXT))) FROM task_failovers WHERE task_id=tasks.id),` + routeFields + `,effective_url,source_filename,routing_mode,(SELECT result FROM delivery_runs WHERE task_id=tasks.id AND round=tasks.retries),(SELECT count(*) FROM pressure_removals WHERE task_id=tasks.id AND done=1 AND original=1)`

type scanner interface{ Scan(...any) error }

func scanTask(row scanner, extra ...any) (Task, error) {
	var t Task
	var timestamp int64
	var errorJSON, sourceJSON, failoverJSON, routingJSON []byte
	var effectiveURL, sourceName, routingMode string
	var received, total, speed, sampled, started, finished sql.NullInt64
	var result int64
	var savings []byte
	var file sql.NullString
	columns := []any{&t.ID, &t.State, &t.Backend, &t.Progress, &timestamp, &t.Revision, &errorJSON, &t.Reason, &sourceJSON, &received, &total, &speed, &t.SpeedSource, &sampled, &result, &started, &finished, &t.NativeState, &file, &failoverJSON, &routingJSON, &effectiveURL, &sourceName, &routingMode, &savings, &t.Reclaimed}
	err := row.Scan(append(columns, extra...)...)
	if err != nil {
		return t, err
	}
	if t.State == "ready" && len(savings) > 0 {
		_ = json.Unmarshal(savings, &t.Comparison)
	}
	t.Title = taskTitle(sourceJSON)
	if routingMode == "" {
		t.Title = safePendingTitle(sourceJSON, t.Title)
	}
	if routingMode != "" {
		t.Title = smartSourceTitle(sourceJSON, effectiveURL, sourceName)
	}
	t.PrimaryFile = file.String
	if received.Valid {
		t.Received = strconv.FormatInt(received.Int64, 10)
	}
	if total.Valid {
		t.Total = strconv.FormatInt(total.Int64, 10)
	}
	if sampled.Valid {
		t.Sample = time.Unix(sampled.Int64, 0).UTC().Format(time.RFC3339)
	}
	if t.State != "ready" && (t.Backend == "xunlei" || t.Received == "") && !received.Valid && (t.State == "failed" || t.State == "queued") {
		t.Received = "0"
	}
	if t.State == "running" && speed.Valid && sampled.Valid && time.Since(time.Unix(sampled.Int64, 0)) <= 15*time.Second {
		t.Speed = &speed.Int64
	}
	if t.State == "ready" {
		t.Received = strconv.FormatInt(result, 10)
		t.Total = t.Received
		if started.Valid && finished.Valid && finished.Int64 > started.Int64 {
			average := result / (finished.Int64 - started.Int64)
			t.Average = &average
		}
	}
	t.Time = time.Unix(timestamp, 0).UTC().Format(time.RFC3339)
	t.Error, t.Failover = errorJSON, failoverJSON
	return t, t.readRoutes(routingJSON, time.Now())
}

func missing() error { return httpapi.NewProblem(404, "task_not_found", "Task not found") }

func (s Service) get(ctx context.Context, owner, id string) (Task, error) {
	t, err := scanTask(s.DB.QueryRowContext(ctx, `SELECT `+taskFields+` FROM tasks WHERE owner_id=? AND id=?`, owner, id))
	if errors.Is(err, sql.ErrNoRows) {
		return Task{}, missing()
	}
	return t, err
}

func (s Service) list(ctx context.Context, owner, state, backend, cursor string) ([]Task, string, error) {
	var cutoff int64
	if cursor != "" {
		err := s.DB.QueryRowContext(ctx, `SELECT created_at FROM tasks WHERE owner_id=? AND id=?`, owner, cursor).Scan(&cutoff)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, "", httpapi.NewProblem(400, "invalid_cursor", "Cursor does not identify a task")
		}
		if err != nil {
			return nil, "", err
		}
	}
	rows, err := s.DB.QueryContext(ctx, `SELECT `+taskFields+` FROM tasks WHERE owner_id=? AND (?='' OR state=?) AND (?='' OR backend=?) AND (?='' OR (created_at,id)<(?,?)) ORDER BY created_at DESC,id DESC LIMIT 26`, owner, state, state, backend, backend, cursor, cutoff, cursor)
	if err != nil {
		return nil, "", err
	}
	defer rows.Close()
	result := make([]Task, 0, 26)
	for rows.Next() {
		t, err := scanTask(rows)
		if err != nil {
			return nil, "", err
		}
		result = append(result, t)
	}
	next := ""
	if len(result) > 25 {
		result = result[:25]
		next = result[24].ID
	}
	return result, next, rows.Err()
}

func (s Service) cancel(ctx context.Context, owner, id string) (Task, error) {
	current, err := s.get(ctx, owner, id)
	if err != nil {
		return Task{}, err
	}
	if current.State == "ready" || current.State == "cancelled" {
		return current, nil
	}
	if current.State == "failed" {
		return Task{}, httpapi.NewProblem(409, "task_terminal", "Failed task is already stopped")
	}
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return Task{}, err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `UPDATE task_failovers SET state='aborted' WHERE task_id=? AND state='stopping' AND EXISTS(SELECT 1 FROM tasks WHERE id=? AND owner_id=? AND reason='failover_stopping')`, id, id, owner); err != nil {
		return Task{}, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE tasks SET state=CASE state WHEN 'queued' THEN 'cancelled' ELSE 'cancel_requested' END,reason=CASE WHEN reason IN ('failover_stopping','surge_fault_stopping','race_primary_failed','race_resume_dispatch','smart_route_rotate','smart_route_user_stop') THEN '' ELSE reason END,revision=revision+1,updated_at=? WHERE id=? AND owner_id=? AND (state IN ('queued','dispatching','running','reconciling','finalizing') OR (state='cancel_requested' AND reason IN ('failover_stopping','surge_fault_stopping','smart_route_rotate','smart_route_user_stop')))`, time.Now().Unix(), id, owner); err != nil {
		return Task{}, err
	}
	if err := tx.Commit(); err != nil {
		return Task{}, err
	}
	return s.get(ctx, owner, id)
}

func (s Service) retry(ctx context.Context, owner, id, key string) (Task, error) {
	if !validKey.MatchString(key) {
		return Task{}, httpapi.NewProblem(400, "idempotency_key", "A valid Idempotency-Key is required")
	}
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return Task{}, err
	}
	defer tx.Rollback()
	var existing string
	err = tx.QueryRowContext(ctx, `SELECT task_id FROM task_idempotency WHERE owner_id=? AND operation='retry' AND key=?`, owner, key).Scan(&existing)
	if err == nil && existing != id {
		return Task{}, httpapi.NewProblem(409, "idempotency_conflict", "The key is already bound to another task")
	}
	if errors.Is(err, sql.ErrNoRows) {
		var state string
		var cleanup bool
		err = tx.QueryRowContext(ctx, `SELECT state, EXISTS(SELECT 1 FROM task_races WHERE task_id=tasks.id AND reserved_bytes>0) FROM tasks WHERE owner_id=? AND id=?`, owner, id).Scan(&state, &cleanup)
		if errors.Is(err, sql.ErrNoRows) {
			return Task{}, missing()
		}
		if err != nil {
			return Task{}, err
		}
		if cleanup {
			return Task{}, httpapi.NewProblem(409, "routes_reconciling", "Wait for the previous routes to stop before retrying")
		}
		if state != "failed" && state != "cancelled" {
			return Task{}, httpapi.NewProblem(409, "retry_state", "Only stopped tasks can be retried")
		}
		if _, err = tx.ExecContext(ctx, `DELETE FROM task_route_stops WHERE task_id=?`, id); err != nil {
			return Task{}, err
		}
		if _, err = tx.ExecContext(ctx, `DELETE FROM task_route_decisions WHERE task_id=?`, id); err != nil {
			return Task{}, err
		}
		if _, err = tx.ExecContext(ctx, `DELETE FROM task_races WHERE task_id=? AND reserved_bytes=0`, id); err != nil {
			return Task{}, err
		}
		if _, err = tx.ExecContext(ctx, `UPDATE tasks SET attempt_id=?,retries=retries+1,routing_mode='',effective_url='',source_etag='',source_modified='',source_media_type='',source_filename='',selection_reason='',progress_at=NULL,first_byte_at=NULL,progress_high=0,received_high=0,received_bytes=NULL,byte_total=NULL,speed_bps=NULL,speed_source='',sample_at=NULL,native_state='',source_bytes=-1,torrent_magnet='',surge_ip_hint=0,staging_volume='ssd',staging_map='',state='queued',backend='',job_id='',progress=0,error_json=NULL,cancel_ack=0,submit_started=0,reserved_bytes=0,reason='',started_at=NULL,finished_at=NULL,result_bytes=0,revision=revision+1,updated_at=? WHERE id=? AND owner_id=?`, httpapi.RequestID(), time.Now().Unix(), id, owner); err != nil {
			return Task{}, err
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO task_idempotency VALUES(?,'retry',?,?,?)`, owner, key, id, id); err != nil {
			return Task{}, err
		}
	} else if err != nil {
		return Task{}, err
	}
	if err := tx.Commit(); err != nil {
		return Task{}, err
	}
	return s.get(ctx, owner, id)
}

func (s Service) Register(mux *http.ServeMux) {
	s.registerFiles(mux)
	s.registerArchives(mux)
	s.registerAdmin(mux)
	mux.HandleFunc("GET /api/v1/downloaders", s.authorized(func(w http.ResponseWriter, r *http.Request, user identity.Principal) error {
		allowed, err := enginePolicy(r.Context(), s.DB, user.ID)
		if err != nil {
			return err
		}
		result := make([]map[string]any, 0, len(s.Engines))
		for _, engine := range s.Engines {
			if !allowedEngine(allowed, engine.ID) {
				continue
			}
			result = append(result, map[string]any{"id": engine.ID, "source_kinds": engine.Kinds, "parameters": engine.Capability.Parameters, "protocols": engine.Capability.Protocols, "parameter_mode": engine.Capability.ParameterMode, "available": engine.Adapter != nil && engine.ready()})
		}
		httpapi.WriteJSON(w, 200, map[string]any{"items": result})
		return nil
	}))
	mux.HandleFunc("POST /api/v1/tasks", s.authorized(func(w http.ResponseWriter, r *http.Request, user identity.Principal) error {
		var input createInput
		if err := httpapi.ReadJSONLimit(w, r, &input, 3<<20); err != nil {
			return err
		}
		t, err := s.create(r.Context(), user.ID, r.Header.Get("Idempotency-Key"), input)
		if err != nil {
			return err
		}
		httpapi.WriteJSON(w, 202, t)
		return nil
	}))
	mux.HandleFunc("GET /api/v1/tasks", s.authorized(func(w http.ResponseWriter, r *http.Request, user identity.Principal) error {
		q := r.URL.Query()
		result, next, err := s.list(r.Context(), user.ID, q.Get("status"), q.Get("downloader_id"), q.Get("cursor"))
		if err != nil {
			return err
		}
		httpapi.WriteJSON(w, 200, map[string]any{"items": result, "next_cursor": next})
		return nil
	}))
	mux.HandleFunc("POST /api/v1/tasks/{id}/routes/{attempt}/cancel", s.authorized(s.stopRouteHTTP))
	for _, op := range []string{"get", "cancel", "retry"} {
		pattern := "GET /api/v1/tasks/{id}"
		if op != "get" {
			pattern = fmt.Sprintf("POST /api/v1/tasks/{id}/%s", op)
		}
		mux.HandleFunc(pattern, s.authorized(func(w http.ResponseWriter, r *http.Request, user identity.Principal) error {
			var t Task
			var err error
			id := r.PathValue("id")
			switch op {
			case "get":
				t, err = s.get(r.Context(), user.ID, id)
			case "cancel":
				t, err = s.cancel(r.Context(), user.ID, id)
			case "retry":
				t, err = s.retry(r.Context(), user.ID, id, r.Header.Get("Idempotency-Key"))
			}
			if err != nil {
				return err
			}
			if op == "get" {
				submission, err := s.taskSubmission(r.Context(), user.ID, id, user.Allows("source:read"))
				if err != nil {
					return err
				}
				w.Header().Set("Cache-Control", "no-store")
				httpapi.WriteJSON(w, http.StatusOK, struct {
					Task
					Submission taskSubmission `json:"submission"`
				}{t, submission})
			} else {
				httpapi.WriteJSON(w, 202, t)
			}
			return nil
		}))
	}
}

func (s Service) authorized(handler func(http.ResponseWriter, *http.Request, identity.Principal) error) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		user, err := s.Identity.Require(r, false)
		if err == nil && !user.Allows(tokenScope(r)) {
			err = httpapi.NewProblem(403, "token_scope", "Token does not allow this operation")
		}
		if err == nil {
			err = handler(w, r, user)
		}
		if err != nil {
			httpapi.WriteError(w, err)
		}
	}
}

func tokenScope(r *http.Request) string {
	if r.Pattern == "GET /api/v1/tokens" {
		return "tokens:read"
	}
	if strings.HasPrefix(r.URL.Path, "/api/v1/archives") {
		return "archives"
	}
	if r.Method == http.MethodDelete {
		return "delete"
	}
	if r.Method == http.MethodGet || r.Method == http.MethodHead {
		return "read"
	}
	if strings.HasSuffix(r.URL.Path, "/cancel") {
		return "cancel"
	}
	return "submit"
}

func sourceHost(source downloaders.Source) string {
	u, _ := url.Parse(source.URL)
	if u != nil {
		return strings.ToLower(u.Hostname())
	}
	return ""
}
