package tasks

import (
	"context"
	"github.com/MoMoJee/fetchlane/internal/downloaders"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestSavings(t *testing.T) {
	cases := []struct {
		engine             string
		web, share         bool
		size, actual, want int64
		m                  measurement
	}{
		{"baidu", false, true, 100000000, 100000, 900000, measurement{}},
		{"aria2", false, false, 300000000, 15000, 0, measurement{}},
		{"surge", true, false, 100000000, 8000, 13000, measurement{Bytes: 20000000, First: time.Second, Elapsed: 5 * time.Second}},
		{"xunlei", true, false, 100, 600000, 85800000, measurement{Timeout: true}},
		{"aria2", true, false, 100, 90000000, 0, measurement{Timeout: true}},
	}
	for _, x := range cases {
		got := compareDelivery(x.engine, x.web, x.share, x.size, x.actual, x.m)
		if got == nil || got.Saved != x.want {
			t.Fatalf("%+v got %+v", x, got)
		}
	}
	if compareDelivery("baidu", true, false, 100, 1, measurement{}) != nil || compareDelivery("surge", true, false, 100, 1, measurement{Invalid: "response", Timeout: true}) != nil {
		t.Fatal("missing comparison must be omitted")
	}
}
func TestProbe(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/slow" {
			<-r.Context().Done()
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write([]byte("test"))
	}))
	defer srv.Close()
	var p probe
	p.run(t.Context(), srv.Client(), srv.URL)
	if p.m.Bytes != 4 {
		t.Fatal(p.m)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	var slow probe
	slow.run(ctx, srv.Client(), srv.URL+"/slow")
	if !slow.m.Timeout || slow.m.Bytes != 0 {
		t.Fatal(slow.m)
	}
}
func TestPressureAndRecovery(t *testing.T) {
	for _, v := range [][3]int64{{400, 100, 300}, {600, 100, 480}, {500, 100, 400}, {501, 0, 400}} {
		if recoveryLimit(v[0], v[1]) != v[2] {
			t.Fatal(v)
		}
	}
	s, _, mux := setup(t)
	u, _, _ := login(t, s, mux, "reader", "user")
	a, _, _ := login(t, s, mux, "operator", "admin")
	s.PersistentBytes = 1000
	s.QuotaBytes = 300
	s.CleanupMode = "preview"
	ctx := t.Context()
	exec := func(q string, args ...any) { t.Helper(); _, err := s.DB.Exec(q, args...); smartOK(t, err) }
	exec("INSERT INTO user_policies(user_id,quota_bytes,max_running) VALUES(?,2000,4) ON CONFLICT(user_id) DO UPDATE SET quota_bytes=2000", a.ID)
	exec("INSERT INTO tasks(id,owner_id,source_json,attempt_id,state,created_at,updated_at) VALUES('example',?,'{}','attempt','ready',1,1)", u.ID)
	for _, name := range []string{"keep", "remove"} {
		smartOK(t, os.WriteFile(filepath.Join(s.Persistent, name), make([]byte, 470), 0600))
		exec("INSERT INTO files(id,owner_id,task_id,name,relative_path,bytes,sha256,created_at,last_access) VALUES(?,?,'example',?,?,470,'hash',1,1)", name, u.ID, name, name)
	}
	exec("UPDATE files SET retrieved_at=1 WHERE id='remove'")
	s.pressureTick(ctx)
	if r := s.pressure.Load(); r.Target != 700 || r.Candidates != 1 || !r.Active {
		t.Fatalf("%+v", r)
	}
	s.CleanupMode = "full"
	s.fileMu.RLock()
	s.pressureTick(ctx)
	s.fileMu.RUnlock()
	var count int
	smartOK(t, s.DB.QueryRow("SELECT count(*) FROM files").Scan(&count))
	if count != 2 {
		t.Fatal(count)
	}
	s.pressureTick(ctx)
	smartOK(t, s.cleanupRemovedFile(ctx))
	s.pressureTick(ctx)
	if _, err := os.Stat(filepath.Join(s.Persistent, "remove")); !os.IsNotExist(err) {
		t.Fatal("not removed", err)
	}
	if _, err := os.Stat(filepath.Join(s.Persistent, "keep")); err != nil {
		t.Fatal(err)
	}
	if s.pressure.Load().Active {
		t.Fatal("did not stop")
	}
	smartOK(t, s.DB.QueryRow("SELECT count(*) FROM pressure_removals WHERE done=1").Scan(&count))
	if count != 1 {
		t.Fatal(count)
	}
}
func TestLearningManualFeedback(t *testing.T) {
	s, _, owner := smartFixture(t, 4)
	w := startSmart(t, s, owner)
	ctx := t.Context()
	for range 2 {
		_, err := s.stopRoute(ctx, owner, w.id, w.attempt)
		smartOK(t, err)
	}
	var host string
	var n int
	smartOK(t, s.DB.QueryRow("SELECT host,count(*) FROM route_samples WHERE outcome='manual'").Scan(&host, &n))
	if n != 1 {
		t.Fatal(n)
	}
	tx, err := s.DB.BeginTx(ctx, nil)
	smartOK(t, err)
	defer tx.Rollback()
	co := selectionCohort{protocol: "https", host: host}
	mine, err := s.learnRoute(ctx, tx, co, owner, w.backend, time.Now())
	smartOK(t, err)
	other, err := s.learnRoute(ctx, tx, co, "other", w.backend, time.Now())
	smartOK(t, err)
	if mine.Penalty <= 0 || other.Penalty != 0 {
		t.Fatal(mine, other)
	}
}

func TestDeliveryRecord(t *testing.T) {
	s, _, mux := setup(t)
	u, _, _ := login(t, s, mux, "record", "user")
	ctx := t.Context()
	src := `{"kind":"url","url":"magnet:?xt=urn:btih:fixture"}`
	_, err := s.DB.Exec("INSERT INTO tasks(id,owner_id,source_json,attempt_id,state,created_at,updated_at) VALUES('record',?,?,'first','queued',1,1)", u.ID, src)
	smartOK(t, err)
	_, err = s.DB.Exec("UPDATE tasks SET state='dispatching',backend='aria2',started_at=unixepoch() WHERE id='record'")
	smartOK(t, err)
	tx, err := s.DB.BeginTx(ctx, nil)
	smartOK(t, err)
	defer tx.Rollback()
	_, err = tx.Exec("UPDATE tasks SET state='ready',finished_at=unixepoch(),result_bytes=300000000 WHERE id='record'")
	smartOK(t, err)
	smartOK(t, s.settle(ctx, tx, work{id: "record", backend: "aria2", source: []byte(src)}, 300000000, false))
	smartOK(t, tx.Commit())
	got, err := s.get(ctx, u.ID, "record")
	smartOK(t, err)
	if got.Comparison == nil || got.Comparison.Baseline != 10000 {
		t.Fatalf("comparison=%+v", got.Comparison)
	}
	var n int
	smartOK(t, s.DB.QueryRow("SELECT count(*) FROM route_samples WHERE task_id='record' AND outcome='ready'").Scan(&n))
	if n != 1 {
		t.Fatal(n)
	}
}

func TestComparisonEligibility(t *testing.T) {
	for _, tc := range []struct {
		target, mode    string
		receiving, want bool
	}{
		{"https://cdn.example.com/install.exe", routeUnknown, false, true},
		{"https://cdn.example.com/install.exe?sig=test", routeUnknown, false, false},
		{"https://cdn.example.com/once/install.exe", routeUnknown, false, false},
		{"https://cdn.example.com/install.exe", routeSingle, true, false},
		{"http://8.8.8.8:8299/file.deb", routeSingle, false, false},
		{"http://8.8.8.8:8299/file.deb", routeSingle, true, true},
		{"http://8.8.8.8:8299/file.deb?ticket=test", routeSingle, true, false},
		{"http://127.0.0.1:8299/file.deb", routeSingle, true, false},
		{"http://8.8.8.8:25/file.deb", routeSingle, true, false},
	} {
		u, tr := comparisonTarget(downloaders.Source{Kind: "url", URL: tc.target}, tc.mode, tc.receiving)
		if (u != nil && tr != nil) != tc.want {
			t.Errorf("%+v", tc)
		}
		if tc.mode == routeSingle && tc.want {
			if _, err := tr.DialContext(t.Context(), "tcp", "127.0.0.1:8299"); err == nil {
				t.Fatal("destination changed")
			}
		}
	}
}

func TestComparisonSkippedPreflightToTaskAPI(t *testing.T) {
	for _, tc := range []struct {
		engine, target, mode string
		receiving            bool
	}{
		{"xunlei", "https://cdn.example.com/install.exe", routeUnknown, false},
		{"aria2", "http://8.8.8.8:8299/file.deb", routeSingle, true},
	} {
		t.Run(tc.engine, func(t *testing.T) {
			s, _, mux := setup(t)
			s.SmartHTTP = true
			u, _, _ := login(t, s, mux, "reader", "user")
			ctx := t.Context()
			var calls atomic.Int32
			s.probes.testTransport = routeTransport(func(r *http.Request) (*http.Response, error) {
				calls.Add(1)
				return &http.Response{StatusCode: 200, Header: http.Header{}, ContentLength: 5, Body: io.NopCloser(strings.NewReader("hello"))}, nil
			})
			src := downloaders.Source{Kind: "url", URL: tc.target}
			w := work{id: "test", attempt: "attempt", backend: tc.engine, routingMode: tc.mode, source: []byte(`{"kind":"url","url":"` + tc.target + `"}`)}
			_, err := s.DB.Exec("INSERT INTO tasks(id,owner_id,source_json,attempt_id,state,created_at,updated_at) VALUES('test',?,?,'attempt','queued',1,1)", u.ID, w.source)
			smartOK(t, err)
			_, err = s.DB.Exec("UPDATE tasks SET state='dispatching',backend=?,started_at=unixepoch() WHERE id='test'", w.backend)
			smartOK(t, err)
			_, err = s.DB.Exec("UPDATE tasks SET state='running' WHERE id='test'")
			smartOK(t, err)
			for range 2 {
				s.startComparison(ctx, w, src, tc.receiving)
			}
			deadline := time.Now().Add(2 * time.Second)
			for len(s.probes.slots) > 0 && time.Now().Before(deadline) {
				time.Sleep(time.Millisecond)
			}
			if calls.Load() != 1 {
				t.Fatal(calls.Load())
			}
			tx, err := s.DB.BeginTx(ctx, nil)
			smartOK(t, err)
			defer tx.Rollback()
			_, err = tx.Exec("UPDATE tasks SET state='ready',finished_at=unixepoch(),result_bytes=5 WHERE id='test'")
			smartOK(t, err)
			smartOK(t, s.settle(ctx, tx, w, 5, false))
			smartOK(t, tx.Commit())
			item, err := s.get(ctx, u.ID, w.id)
			smartOK(t, err)
			list, _, err := s.list(ctx, u.ID, "", "", "")
			smartOK(t, err)
			if item.Comparison == nil || item.Comparison.Method != "direct" || len(list) != 1 || list[0].Comparison == nil {
				t.Fatalf("missing comparison: %+v", item)
			}
		})
	}
}
