package tasks

import (
	"archive/zip"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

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
	if err := s.archiveTick(ctx); err != nil {
		t.Fatal(err)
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
