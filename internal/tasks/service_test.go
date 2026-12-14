package tasks

import (
	"archive/zip"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/MoMoJee/fetchlane/internal/downloaders/aria2"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/MoMoJee/fetchlane/internal/downloaders"
	"github.com/MoMoJee/fetchlane/internal/httpapi"
	"github.com/MoMoJee/fetchlane/internal/identity"
	"github.com/MoMoJee/fetchlane/internal/store"
)

type fixture struct {
	root      string
	submitted int
}

func (f *fixture) Submit(_ context.Context, a downloaders.Attempt) (downloaders.Observation, error) {
	f.submitted++
	if err := os.MkdirAll(filepath.Join(f.root, a.Folder), 0700); err != nil {
		return downloaders.Observation{}, err
	}
	if err := os.WriteFile(filepath.Join(f.root, a.Folder, "same.bin"), []byte(a.Source.URL), 0600); err != nil {
		return downloaders.Observation{}, err
	}
	return downloaders.Observation{JobID: a.ID, Phase: "complete", Progress: 100}, nil
}
func (f *fixture) Query(_ context.Context, id string) (downloaders.Observation, error) {
	return downloaders.Observation{JobID: id, Phase: "complete"}, nil
}
func (f *fixture) Cancel(context.Context, string) error { return nil }
func (f *fixture) Reconcile(ctx context.Context, a downloaders.Attempt) (downloaders.Observation, error) {
	return f.Query(ctx, a.ID)
}
func (f *fixture) Outputs(_ context.Context, a downloaders.Attempt, _ string) ([]downloaders.Output, error) {
	return []downloaders.Output{{RelativePath: a.Folder + "/same.bin"}}, nil
}

func setup(t *testing.T) (Service, *fixture, *http.ServeMux) {
	t.Helper()
	ctx := context.Background()
	db, err := store.Open(ctx, filepath.Join(t.TempDir(), "db.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if _, err := store.Migrate(ctx, db, true); err != nil {
		t.Fatal(err)
	}
	auth := identity.Service{DB: db, Origin: "http://fetchlane.test"}
	ssd := t.TempDir()
	f := &fixture{root: ssd}
	service := New(Service{DB: db, Identity: auth, Engines: []Engine{{ID: "baidu", Kinds: []string{"baidu_path"}}, {ID: "fixture", Kinds: []string{"url"}, Slots: 8, Adapter: f}}, MaxRunning: 16, UserMaxRunning: 4, SSD: ssd, Persistent: t.TempDir(), QuotaBytes: 1 << 20, SSDBytes: 1 << 20, PersistentBytes: 2 << 20, FileTTL: 604800, ZIPTTL: 86400})
	mux := http.NewServeMux()
	auth.Register(mux, nil)
	service.Register(mux)
	return service, f, mux
}

func login(t *testing.T, s Service, h http.Handler, name, role string) (identity.User, *http.Cookie, string) {
	t.Helper()
	user, err := s.Identity.CreateLocal(context.Background(), name, "fixture-password", role)
	if err != nil {
		t.Fatal(err)
	}
	response := request(h, "POST", "/api/v1/session/local", fmt.Sprintf(`{"username":%q,"password":"fixture-password"}`, name), nil, nil)
	if response.Code != 200 {
		t.Fatal(response.Code, response.Body.String())
	}
	var session struct {
		CSRF string `json:"csrf"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &session); err != nil {
		t.Fatal(err)
	}
	return user, response.Result().Cookies()[0], session.CSRF
}
func request(h http.Handler, method, url, body string, c *http.Cookie, headers map[string]string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, "http://fetchlane.test"+url, strings.NewReader(body))
	if c != nil {
		r.AddCookie(c)
	}
	if body != "" {
		r.Header.Set("Content-Type", "application/json")
	}
	r.Header.Set("Origin", "http://fetchlane.test")
	for k, v := range headers {
		r.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func TestE05ToE13BrowserAPIIsolationDeliveryAndArchive(t *testing.T) {
	s, engine, mux := setup(t)
	userA, a, csrfA := login(t, s, mux, "alice", "user")
	_, b, csrfB := login(t, s, mux, "bobby", "user")
	ctx := context.Background()
	create := func(c *http.Cookie, csrf, source string) Task {
		t.Helper()
		response := request(mux, "POST", "/api/v1/tasks", fmt.Sprintf(`{"source":{"kind":"url","url":%q},"selection":{"mode":"smart"}}`, source), c, map[string]string{"X-CSRF-Token": csrf, "Idempotency-Key": "same"})
		if response.Code != 202 {
			t.Fatal(response.Code, response.Body.String())
		}
		var task Task
		if err := json.Unmarshal(response.Body.Bytes(), &task); err != nil {
			t.Fatal(err)
		}
		return task
	}
	taskA := create(a, csrfA, "https://a.example/same.bin")
	if another := create(a, csrfA, "https://a.example/same.bin"); another.ID != taskA.ID {
		t.Fatal("idempotency failed")
	}
	taskB := create(b, csrfB, "https://b.example/same.bin")
	if taskB.ID == taskA.ID {
		t.Fatal("isolation collision")
	}
	if w := request(mux, "POST", "/api/v1/tasks/"+taskA.ID+"/cancel", "", b, map[string]string{"X-CSRF-Token": csrfB}); w.Code != 404 {
		t.Fatal(w.Code, w.Body.String())
	}
	for range 2 {
		work, err := s.pending(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, w := range work {
			if w.state == "queued" {
				ok, err := s.reserve(ctx, &w)
				if err != nil || !ok {
					t.Fatal(ok, err)
				}
			}
			if err := s.process(ctx, w); err != nil {
				t.Fatal(err)
			}
		}
	}
	if engine.submitted != 2 {
		t.Fatal(engine.submitted)
	}
	var fileID string
	if err := s.DB.QueryRow(`SELECT id FROM files WHERE owner_id=?`, userA.ID).Scan(&fileID); err != nil {
		t.Fatal(err)
	}
	route := "/api/v1/files/" + fileID + "/content"
	if w := request(mux, "GET", route, "", b, nil); w.Code != 404 {
		t.Fatal(w.Code)
	}
	partial := request(mux, "GET", route, "", a, map[string]string{"Range": "bytes=0-4"})
	if partial.Code != 206 || partial.Body.String() != "https" {
		t.Fatal(partial.Code, partial.Body.String())
	}
	for i, key := range []string{"alice-archive", "bobby-archive"} {
		cookie, csrf := a, csrfA
		if i == 1 {
			cookie, csrf = b, csrfB
		}
		resp := request(mux, "POST", "/api/v1/archives", fmt.Sprintf(`{"file_ids":[%q]}`, fileID), cookie, map[string]string{"X-CSRF-Token": csrf, "Idempotency-Key": key})
		want := 202
		if i == 1 {
			want = 404
		}
		if resp.Code != want {
			t.Fatal(resp.Code, resp.Body.String())
		}
	}
	if listing := request(mux, "GET", "/api/v1/files", "", a, nil); listing.Code != 200 || !strings.Contains(listing.Body.String(), `"in_active_archive":true`) {
		t.Fatal(listing.Code, listing.Body.String())
	}
	var ownedArchive string
	if err := s.DB.QueryRow(`SELECT id FROM archives WHERE owner_id=?`, userA.ID).Scan(&ownedArchive); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Exec(`UPDATE archives SET state='running' WHERE id=?`, ownedArchive); err != nil {
		t.Fatal(err)
	}
	meter := &archiveMeter{id: ownedArchive, total: 26}
	meter.written.Store(13)
	s.archiveMeter.Store(meter)
	for _, path := range []string{"/api/v1/archives", "/api/v1/archives/" + ownedArchive} {
		w := request(mux, "GET", path, "", a, nil)
		if w.Code != 200 || !strings.Contains(w.Body.String(), `"processed_bytes":"13"`) || !strings.Contains(w.Body.String(), `"total_bytes":"26"`) {
			t.Fatal(w.Code, w.Body.String())
		}
	}
	if err := s.archiveTick(ctx); err != nil {
		t.Fatal(err)
	}
	listed := request(mux, "GET", "/api/v1/files", "", a, nil)
	if listed.Code != 200 || strings.Contains(listed.Body.String(), `"in_active_archive":true`) || !strings.Contains(listed.Body.String(), `"is_archive":true`) || !strings.Contains(listed.Body.String(), `"is_archive":false`) {
		t.Fatal(listed.Code, listed.Body.String())
	}
	detail := request(mux, "GET", "/api/v1/archives/"+ownedArchive, "", a, nil)
	if s.archiveMeter.Load() != nil || detail.Code != 200 || strings.Contains(detail.Body.String(), `"progress"`) || !strings.Contains(detail.Body.String(), `"stored_name":"same.bin"`) || !strings.Contains(detail.Body.String(), `"task_title":"same.bin"`) || strings.Contains(detail.Body.String(), "a.example") || !strings.Contains(detail.Body.String(), `"file_count":1`) {
		t.Fatal(detail.Code, detail.Body.String())
	}
	if other := request(mux, "GET", "/api/v1/archives/"+ownedArchive, "", b, nil); other.Code != 404 {
		t.Fatal(other.Code)
	}
	var zipPath sql.NullString
	if err := s.DB.QueryRow(`SELECT f.relative_path FROM archives a LEFT JOIN files f ON f.id=a.destination_id WHERE a.owner_id=?`, userA.ID).Scan(&zipPath); err != nil || !zipPath.Valid {
		t.Fatal(zipPath, err)
	}
	reader, err := zip.OpenReader(filepath.Join(s.Persistent, zipPath.String))
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	if len(reader.File) != 1 || reader.File[0].Name != "same.bin" {
		t.Fatal(reader.File)
	}
	r, err := reader.File[0].Open()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	data, _ := io.ReadAll(r)
	if string(data) != "https://a.example/same.bin" {
		t.Fatal(string(data))
	}
}

func TestE04TokenAndBaiduUnavailable(t *testing.T) {
	s, _, mux := setup(t)
	user, c, _ := login(t, s, mux, "alice", "user")
	_, admin, csrf := login(t, s, mux, "admin", "admin")
	uri := "/api/v1/admin/users/" + user.ID + "/tokens"
	if w := request(mux, "GET", uri, "", c, nil); w.Code != 403 {
		t.Fatal(w.Code)
	}
	response := request(mux, "POST", uri, `{"label":"fixture"}`, admin, map[string]string{"X-CSRF-Token": csrf})
	if response.Code != 201 {
		t.Fatal(response.Code, response.Body.String())
	}
	for _, tc := range []struct {
		path       string
		cookie     *http.Cookie
		showIssuer bool
	}{{"/api/v1/tokens", c, false}, {uri, admin, true}} {
		list := request(mux, "GET", tc.path, "", tc.cookie, nil)
		if list.Code != 200 || !strings.Contains(list.Body.String(), `"fixture"`) || strings.Contains(list.Body.String(), `"issued_by"`) != tc.showIssuer {
			t.Fatal(list.Code, list.Body.String())
		}
	}
	var issued map[string]string
	_ = json.Unmarshal(response.Body.Bytes(), &issued)
	auth := map[string]string{"Authorization": "Bearer " + issued["token"]}
	response = request(mux, "GET", "/api/v1/downloaders", "", nil, auth)
	if response.Code != 200 || !strings.Contains(response.Body.String(), `"available":false`) {
		t.Fatal(response.Code, response.Body.String())
	}
	auth["Idempotency-Key"] = "no-baidu"
	response = request(mux, "POST", "/api/v1/tasks", `{"source":{"kind":"baidu_path","path":"/apps/fixture/sample"},"selection":{"mode":"manual","downloader_id":"baidu"}}`, nil, auth)
	if response.Code != 422 {
		t.Fatal(response.Code, response.Body.String())
	}
	if w := request(mux, "DELETE", uri+"/"+issued["id"], "", admin, map[string]string{"X-CSRF-Token": csrf}); w.Code != 204 {
		t.Fatal(w.Code, w.Body.String())
	}
	if w := request(mux, "GET", "/api/v1/downloaders", "", nil, auth); w.Code != 401 {
		t.Fatal(w.Code, w.Body.String())
	}
	if w := request(mux, "GET", uri, "", admin, nil); strings.Contains(w.Body.String(), issued["token"]) {
		t.Fatal("exported token appeared in list")
	}
}

func TestE17RawJSONCode(t *testing.T) {
	w := httptest.NewRecorder()
	httpapi.WriteError(w, &httpapi.Problem{Status: 502, Source: "xunlei", Code: json.RawMessage(`9007199254740993`), HTTPStatus: 402, RawMessage: "original"})
	if !strings.Contains(w.Body.String(), `"code":9007199254740993`) || !strings.Contains(w.Body.String(), `"http_status":402`) {
		t.Fatal(w.Body.String())
	}
}

func TestE08E09CapabilitiesAndHotPolicy(t *testing.T) {
	ctx := context.Background()
	svc, backend, mux := setup(t)
	alice, a, csrf := login(t, svc, mux, "alice", "user")
	_, admin, adminCSRF := login(t, svc, mux, "admin", "admin")
	svc = New(Service{DB: svc.DB, Identity: svc.Identity, Engines: []Engine{
		{ID: "xunlei", Kinds: []string{"url"}, Slots: 1, Adapter: backend},
		{ID: "aria2", Kinds: []string{"url"}, Slots: 1, Adapter: backend, Capability: aria2.Capability()},
	}, MaxRunning: 2, UserMaxRunning: 1, SSD: svc.SSD, Persistent: svc.Persistent, QuotaBytes: 1 << 20, SSDBytes: 1 << 20, PersistentBytes: 3 << 20})
	mux = http.NewServeMux()
	svc.Identity.Register(mux, nil)
	svc.Register(mux)
	create := func(key, input string, c *http.Cookie, csrf string) (Task, int) {
		w := request(mux, "POST", "/api/v1/tasks", input, c, map[string]string{"Idempotency-Key": key, "X-CSRF-Token": csrf})
		var task Task
		_ = json.Unmarshal(w.Body.Bytes(), &task)
		return task, w.Code
	}
	if w := request(mux, "GET", "/api/v1/downloaders", "", a, nil); w.Code != 200 || !strings.Contains(w.Body.String(), `"parameter_mode":"configurable"`) || !strings.Contains(w.Body.String(), `"protocols":["http","https"`) {
		t.Fatal(w.Code, w.Body.String())
	}
	smart := `{"source":{"kind":"url","url":"https://example.invalid/test"},"selection":{"mode":"smart"},"options":{"split":4,"resume":false}}`
	manual := strings.Replace(smart, `"mode":"smart"`, `"mode":"manual","downloader_id":"xunlei"`, 1)
	if _, status := create("invalid-backend", manual, a, csrf); status != 422 {
		t.Fatal(status)
	}
	if _, status := create("invalid-range", strings.Replace(smart, `"split":4`, `"split":17`, 1), a, csrf); status != 422 {
		t.Fatal(status)
	}
	if _, status := create("invalid-type", strings.Replace(smart, `"resume":false`, `"resume":"false"`, 1), a, csrf); status != 422 {
		t.Fatal(status)
	}
	if _, status := create("invalid-proto", strings.Replace(smart, "https:", "telnet:", 1), a, csrf); status != 400 {
		t.Fatal(status)
	}
	a1, status := create("first", smart, a, csrf)
	if status != 202 {
		t.Fatal(status)
	}
	a2, status := create("second", smart, a, csrf)
	if status != 202 {
		t.Fatal(status)
	}
	pick := func(id string) work {
		t.Helper()
		items, err := svc.pending(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, item := range items {
			if item.id == id {
				return item
			}
		}
		t.Fatal("missing work", id)
		return work{}
	}
	start := func(id string, want bool) work {
		t.Helper()
		w := pick(id)
		ok, err := svc.reserve(ctx, &w)
		if err != nil || ok != want {
			t.Fatal(ok, err)
		}
		return w
	}
	first := start(a1.ID, true)
	if first.backend != "aria2" {
		t.Fatal("smart selected a backend without all explicit options", first.backend)
	}
	start(a2.ID, false)
	if tsk, _ := svc.get(ctx, alice.ID, a2.ID); tsk.Reason != "user_concurrency" {
		t.Fatal(tsk)
	}
	ownTask := request(mux, "GET", "/api/v1/tasks/"+a1.ID, "", a, nil)
	if ownTask.Code != 200 || strings.Contains(ownTask.Body.String(), `"owner_name"`) || strings.Contains(ownTask.Body.String(), `"owner_id"`) {
		t.Fatal(ownTask.Code, ownTask.Body.String())
	}
	users := request(mux, "GET", "/api/v1/admin/users?q=LIC", "", admin, nil)
	if users.Code != 200 || !strings.Contains(users.Body.String(), alice.ID) || strings.Contains(users.Body.String(), `"display_name":"admin"`) {
		t.Fatal(users.Code, users.Body.String())
	}
	active := request(mux, "GET", "/api/v1/admin/queue?status=active", "", admin, nil)
	if active.Code != 200 || !strings.Contains(active.Body.String(), `"owner_name":"alice"`) || !strings.Contains(active.Body.String(), a1.ID) || strings.Contains(active.Body.String(), a2.ID) {
		t.Fatal(active.Code, active.Body.String())
	}
	route := "/api/v1/admin/users/" + alice.ID + "/policy"
	change := func(body string, want int) {
		t.Helper()
		r := request(mux, "PATCH", route, body, admin, map[string]string{"X-CSRF-Token": adminCSRF})
		if r.Code != want {
			t.Fatal(r.Code, r.Body.String())
		}
	}
	change(`{"quota_bytes":"1048576","max_running":2,"priority":10,"downloaders":["aria2"],"version":0}`, 200)
	change(`{"quota_bytes":"1048576","max_running":2,"priority":10,"version":0}`, 409)
	start(a2.ID, false)
	if task, _ := svc.get(ctx, alice.ID, a2.ID); task.Reason != "downloader_capacity" {
		t.Fatal(task)
	}
	change(`{"quota_bytes":"1048576","max_running":2,"priority":10,"downloaders":["xunlei"],"version":1}`, 200)
	start(a2.ID, false)
	if task, _ := svc.get(ctx, alice.ID, a2.ID); task.Reason != "no_eligible_downloader" {
		t.Fatal(task)
	}
	if task, _ := svc.get(ctx, alice.ID, a1.ID); task.State != "dispatching" {
		t.Fatal("running attempt was preempted", task)
	}
	if w := request(mux, "GET", "/api/v1/downloaders", "", a, nil); w.Code != 200 || strings.Contains(w.Body.String(), `"aria2"`) || strings.Contains(w.Body.String(), `"slots"`) || !strings.Contains(w.Body.String(), `"xunlei"`) {
		t.Fatal(w.Code, w.Body.String())
	}
	if _, status := create("disallowed", smart, a, csrf); status != 422 {
		t.Fatal(status)
	}
	if _, status := create("second", smart, a, csrf); status != 202 {
		t.Fatal("replay changed after policy update", status)
	}
	plain := strings.Split(smart, `,"options":`)[0] + "}"
	a3, status := create("third", plain, a, csrf)
	if status != 202 {
		t.Fatal(status)
	}
	if start(a3.ID, true).backend != "xunlei" {
		t.Fatal("policy did not take effect")
	}
	a4, status := create("fourth", plain, a, csrf)
	if status != 202 {
		t.Fatal(status)
	}
	start(a4.ID, false)
	if task, _ := svc.get(ctx, alice.ID, a4.ID); task.Reason != "platform_concurrency" {
		t.Fatal(task)
	}
}

func TestE09ColdStartAndRecordedRate(t *testing.T) {
	ctx := context.Background()
	svc, backend, _ := setup(t)
	user, err := svc.Identity.CreateLocal(ctx, "cold-user", "fixture-password", "user")
	if err != nil {
		t.Fatal(err)
	}
	svc.Engines = []Engine{{ID: "a", Kinds: []string{"url"}, Slots: 4, Adapter: backend, Capability: downloaders.URLCapability()}, {ID: "b", Kinds: []string{"url"}, Slots: 4, Adapter: backend, Capability: downloaders.URLCapability()}}
	now := time.Now().Unix()
	for _, row := range []struct {
		id, attempt string
		size        int
	}{{"a-history", "a-attempt", 10000}} {
		if _, err := svc.DB.Exec(`INSERT INTO tasks(id,owner_id,source_json,attempt_id,state,backend,created_at,updated_at,started_at,finished_at,source_host,result_bytes) VALUES(?,?, '{"kind":"url","url":"https://example.invalid/file"}',?,'ready','a',?,?,?,?,?,?)`, row.id, user.ID, row.attempt, now-20, now-10, now-20, now-10, "example.invalid", row.size); err != nil {
			t.Fatal(err)
		}
	}
	var input createInput
	_ = json.Unmarshal([]byte(`{"source":{"kind":"url","url":"https://example.invalid/test"},"selection":{"mode":"smart"}}`), &input)
	for n, want := range []string{"b", "a"} {
		task, err := svc.create(ctx, user.ID, fmt.Sprintf("new-%d", n), input)
		if err != nil {
			t.Fatal(err)
		}
		jobs, err := svc.pending(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, w := range jobs {
			if w.id == task.ID {
				ok, err := svc.reserve(ctx, &w)
				if err != nil || !ok || w.backend != want {
					t.Fatal(w.backend, want, err)
				}
			}
		}
	}
}

type brokenDownloadWriter struct{ http.ResponseWriter }

func (brokenDownloadWriter) Write([]byte) (int, error) {
	return 0, errors.New("test receiver disconnected")
}

func TestE12ZipExpiryRefreshAndReadProtection(t *testing.T) {
	s, _, mux := setup(t)
	user, c, _ := login(t, s, mux, "alice", "user")
	ctx := context.Background()
	past := time.Now().Add(-48 * time.Hour).Unix()
	if _, err := s.DB.Exec(`INSERT INTO tasks(id,owner_id,source_json,attempt_id,state,created_at,updated_at) VALUES ('task',?,'{}','attempt','ready',?,?)`, user.ID, past, past); err != nil {
		t.Fatal(err)
	}
	rel := filepath.Join("zip-test", "f.zip")
	full := filepath.Join(s.Persistent, rel)
	if err := os.MkdirAll(filepath.Dir(full), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Exec(`INSERT INTO files(id,owner_id,task_id,name,relative_path,bytes,sha256,created_at,last_access,archive_id) VALUES ('file',?,'task','f.zip',?,7,'hash',?,?, 'archive')`, user.ID, rel, past, past); err != nil {
		t.Fatal(err)
	}
	route := "/api/v1/files/file/content"
	if r := request(mux, "HEAD", route, "", c, nil); r.Code != 200 {
		t.Fatal(r.Code)
	}
	if r := request(mux, "GET", route, "", c, map[string]string{"Range": "bytes=999-1000"}); r.Code != 416 {
		t.Fatal(r.Code)
	}
	brokenRequest := httptest.NewRequest(http.MethodGet, "http://fetchlane.test"+route, nil)
	brokenRequest.AddCookie(c)
	brokenResponse := httptest.NewRecorder()
	mux.ServeHTTP(brokenDownloadWriter{brokenResponse}, brokenRequest)
	if brokenResponse.Code != 200 {
		t.Fatalf("interrupted transfer did not reach the response body: %d", brokenResponse.Code)
	}
	old, err := s.file(ctx, user.ID, "file")
	if err != nil || old.accessed != past {
		t.Fatal(old.accessed, err)
	}
	s.fileMu.RLock()
	if err := s.cleanExpired(ctx); err != nil {
		t.Fatal(err)
	}
	s.fileMu.RUnlock()
	if _, err := os.Stat(full); err != nil {
		t.Fatal("read protection failed", err)
	}
	if r := request(mux, "GET", route, "", c, map[string]string{"Range": "bytes=0-2"}); r.Code != 206 {
		t.Fatal(r.Code)
	}
	fresh, err := s.file(ctx, user.ID, "file")
	if err != nil || fresh.accessed <= past || fresh.Expires == old.Expires {
		t.Fatal(fresh, err)
	}
	if err := s.cleanExpired(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(full); err != nil {
		t.Fatal("refreshed archive removed", err)
	}
	if _, err := s.DB.Exec(`UPDATE files SET last_access=? WHERE id='file'`, past); err != nil {
		t.Fatal(err)
	}
	if err := s.cleanExpired(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(full); !os.IsNotExist(err) {
		t.Fatal("expired ZIP remains", err)
	}
}

func TestE14MissingStaleAndMeasuredZero(t *testing.T) {
	s, _, _ := setup(t)
	_, missing, process, _ := s.readMetrics()
	if missing["status"] != "missing" || missing["cpu_percent"] != nil || process["process_threads"] != nil {
		t.Fatal(missing)
	}
	s.metrics.time = time.Now()
	s.metrics.host = map[string]any{"receive_bytes_per_second": float64(0), "host_threads": uint64(321)}
	s.metrics.process = map[string]any{"process_threads": uint64(17)}
	s.metrics.engines = map[string]map[string]any{"fixture": {"pids": "7"}}
	_, live, process, engines := s.readMetrics()
	if live["host_threads"] != uint64(321) || live["process_threads"] != nil || process["process_threads"] != uint64(17) || process["host_threads"] != nil {
		t.Fatal(live, process)
	}
	if fields := engines["fixture"]["field_status"].(map[string]string); fields["receive_bytes_per_second"] != "missing" || fields["send_bytes_per_second"] != "missing" || fields["pids"] != "available" {
		t.Fatal(fields)
	}
	fields := live["field_status"].(map[string]string)
	if fields["receive_bytes_per_second"] != "available" || fields["send_bytes_per_second"] != "missing" || live["receive_bytes_per_second"] != float64(0) {
		t.Fatal(live)
	}
	s.metrics.time = time.Now().Add(-time.Hour)
	_, stale, process, engines := s.readMetrics()
	if stale["field_status"].(map[string]string)["receive_bytes_per_second"] != "stale" || engines["fixture"]["status"] != "stale" || process["field_status"].(map[string]string)["process_threads"] != "stale" || engines["fixture"]["field_status"].(map[string]string)["receive_bytes_per_second"] != "missing" {
		t.Fatal(stale, engines)
	}
}

func TestE11XunleiDispatchFenceAndFailedPreparationCleanup(t *testing.T) {
	ctx := context.Background()
	s, backend, _ := setup(t)
	s.Engines = []Engine{{ID: "xunlei", Kinds: []string{"url"}, Slots: 4, Adapter: backend, Capability: downloaders.URLCapability()}}
	user, err := s.Identity.CreateLocal(ctx, "alice", "fixture-password", "user")
	if err != nil {
		t.Fatal(err)
	}
	var in createInput
	_ = json.Unmarshal([]byte(`{"source":{"kind":"url","url":"https://example.invalid/file"},"selection":{"mode":"manual","downloader_id":"xunlei"}}`), &in)
	item, err := s.create(ctx, user.ID, "create", in)
	if err != nil {
		t.Fatal(err)
	}
	pending, err := s.pending(ctx)
	if err != nil || len(pending) != 1 {
		t.Fatal(pending, err)
	}
	w := pending[0]
	if ok, err := s.reserve(ctx, &w); !ok || err != nil {
		t.Fatal(ok, err)
	}
	folder := filepath.Join(s.SSD, w.attempt)
	if err := os.Mkdir(folder, 0700); err != nil {
		t.Fatal(err)
	}
	w.state = "dispatching"
	if err := s.process(ctx, w); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(folder); !os.IsNotExist(err) {
		t.Fatal("pre-submission folder was not cleaned", err)
	}
	observed, _ := s.get(ctx, user.ID, item.ID)
	if observed.State != "queued" || backend.submitted != 0 {
		t.Fatal(observed, backend.submitted)
	}
	w.state = "queued"
	if ok, err := s.reserve(ctx, &w); !ok || err != nil {
		t.Fatal(ok, err)
	}
	if err := os.Mkdir(folder, 0700); err != nil {
		t.Fatal(err)
	}
	if err := s.recordSubmitError(ctx, w, &downloaders.Unsubmitted{Err: fmt.Errorf("folder was not visible"), Cleanup: true}); err != nil {
		t.Fatal(err)
	}
	if err := s.cleanupStaleAttempts(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(folder); !os.IsNotExist(err) {
		t.Fatal("failed preparation folder was not cleaned", err)
	}
	observed, _ = s.get(ctx, user.ID, item.ID)
	if observed.State != "failed" {
		t.Fatal(observed)
	}
}

type cancellingFixture struct {
	fixture
	called bool
	gone   bool
}

func (f *cancellingFixture) Query(_ context.Context, id string) (downloaders.Observation, error) {
	if f.gone {
		return downloaders.Observation{}, downloaders.ErrJobMissing
	}
	return downloaders.Observation{JobID: id, Phase: "running"}, nil
}

func (f *cancellingFixture) Cancel(_ context.Context, id string) error {
	if id != "job-a" {
		return fmt.Errorf("unexpected cancel target %s", id)
	}
	f.called = true
	return nil
}

func TestE08CancellationWaitsForNativeRemovalBeforeCleanup(t *testing.T) {
	ctx := context.Background()
	svc, base, _ := setup(t)
	backend := &cancellingFixture{fixture: *base}
	svc.Engines = []Engine{{ID: "xunlei", Kinds: []string{"url"}, Slots: 2, Adapter: backend, Capability: downloaders.URLCapability()}}
	user, err := svc.Identity.CreateLocal(ctx, "cancel-user", "fixture-password", "user")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().Unix()
	source := `{"kind":"url","url":"https://example.invalid/file"}`
	attempts := []string{strings.Repeat("a", 32), strings.Repeat("b", 32)}
	for i, attempt := range attempts {
		suffix := string(rune('a' + i))
		state := "running"
		if i == 0 {
			state = "cancel_requested"
		}
		_, err := svc.DB.ExecContext(ctx, `INSERT INTO tasks(id,owner_id,source_json,attempt_id,state,backend,job_id,created_at,updated_at,submit_started,reserved_bytes) VALUES (?,?,?,?,?,'xunlei',?,?,?,1,100)`, "task-"+suffix, user.ID, source, attempt, state, "job-"+suffix, now, now)
		if err != nil {
			t.Fatal(err)
		}
		dir := filepath.Join(svc.SSD, attempt)
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "partial"), []byte("fixture"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	poll := func() {
		t.Helper()
		jobs, err := svc.pending(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, w := range jobs {
			if w.id == "task-a" {
				if err := svc.process(ctx, w); err != nil {
					t.Fatal(err)
				}
				return
			}
		}
		t.Fatal("cancelling job missing")
	}
	poll()
	task, err := svc.get(ctx, user.ID, "task-a")
	if err != nil || !backend.called || task.State != "cancel_requested" {
		t.Fatal(task, err)
	}
	if _, err := os.Stat(filepath.Join(svc.SSD, attempts[0], "partial")); err != nil {
		t.Fatal("cleanup ran before confirmation", err)
	}
	backend.gone = true
	poll()
	task, err = svc.get(ctx, user.ID, "task-a")
	if err != nil || task.State != "cancelled" {
		t.Fatal(task, err)
	}
	var reserved int64
	if err := svc.DB.QueryRowContext(ctx, `SELECT reserved_bytes FROM tasks WHERE id='task-a'`).Scan(&reserved); err != nil || reserved != 0 {
		t.Fatal(reserved, err)
	}
	if _, err := os.Stat(filepath.Join(svc.SSD, attempts[0])); !os.IsNotExist(err) {
		t.Fatal("cancelled attempt was not cleaned", err)
	}
	if _, err := os.Stat(filepath.Join(svc.SSD, attempts[1], "partial")); err != nil {
		t.Fatal("other attempt was affected", err)
	}
}
