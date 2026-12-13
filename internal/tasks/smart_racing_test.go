package tasks

import (
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MoMoJee/fetchlane/internal/downloaders"
	"github.com/MoMoJee/fetchlane/internal/downloaders/surge"
)

type routeTransport func(*http.Request) (*http.Response, error)

func (f routeTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestSmartHTTPProbe(t *testing.T) {
	const landing = "https://static.example.com/installer.exe"
	type response struct {
		status                int
		media, location, body string
		err                   error
	}
	for _, tc := range []struct {
		name, url, mode, target string
		replies                 []response
		requests                string
	}{
		{"unregistered query", "https://download.example.org/archive.bin?format=full", routePublic, "", []response{{200, "application/octet-stream", "", "", nil}}, "HEAD download.example.org "},
		{"entry and transient second hop", "https://vendor.example.org/fid/path-ticket", routePublic, landing, []response{{301, "", landing, "", nil}, {0, "", "", "", context.DeadlineExceeded}, {200, "application/octet-stream", "", "", nil}}, "HEAD vendor.example.org HEAD static.example.com HEAD static.example.com "},
		{"head unsupported range ignored", "https://download.example.org/archive.bin", routePublic, "", []response{{405, "", "", "", nil}, {200, "", "", "sample", nil}}, "HEAD download.example.org GET download.example.org "},
		{"error page", "https://download.example.org/archive.bin", routeSingle, "", []response{{405, "", "", "", nil}, {200, "application/octet-stream", "", "<!doctype html><html>not a file</html>", nil}}, "HEAD download.example.org GET download.example.org "},
		{"signed one-shot", "https://download.example.org/archive.bin?ticket=private", routeSingle, "", nil, ""},
		{"denied redirect", "https://download.example.org/archive.bin", routeSingle, "", []response{{301, "", "https://127.0.0.1/file", "", nil}}, "HEAD download.example.org "},
		{"nonpublic resolution", "https://download.example.org/archive.bin", routeSingle, "", []response{{0, "", "", "", surge.ErrNonPublicSource}}, "HEAD download.example.org "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var requests strings.Builder
			n := 0
			client := &http.Client{CheckRedirect: publicRouteClient.CheckRedirect, Transport: routeTransport(func(r *http.Request) (*http.Response, error) {
				fmt.Fprintf(&requests, "%s %s ", r.Method, r.URL.Host)
				if r.Method == "GET" && r.Header.Get("Range") != "bytes=0-65535" {
					t.Fatal("unbounded GET")
				}
				if n >= len(tc.replies) {
					t.Fatal("unexpected request")
				}
				f := tc.replies[n]
				n++
				if f.err != nil {
					return nil, f.err
				}
				return &http.Response{StatusCode: f.status, Request: r, Header: http.Header{"Content-Type": {f.media}, "Location": {f.location}}, Body: io.NopCloser(strings.NewReader(f.body)), ContentLength: -1}, nil
			})}
			got := inspectHTTPRoute(t.Context(), client, downloaders.Source{Kind: "url", URL: tc.url})
			if got.mode != tc.mode || got.landing != tc.target || requests.String() != tc.requests {
				t.Fatalf("route=%+v requests=%q", got, requests.String())
			}
		})
	}
}

func smartFixture(t *testing.T, maxRunning int) (Service, map[string]*raceFixture, string) {
	s, aria, surge, owner := raceService(t)
	s.SmartHTTP = true
	s.MaxRunning, s.UserMaxRunning = maxRunning, maxRunning
	engines := map[string]*raceFixture{"aria2": aria, "surge": surge}
	for _, id := range []string{"xunlei", "fourth"} {
		a := &raceFixture{root: s.SSD}
		engines[id] = a
		s.Engines = append(s.Engines, Engine{ID: id, Kinds: []string{"url"}, Slots: 1, Adapter: a, Capability: downloaders.URLCapability()})
	}
	s.httpRouteProbe = func(context.Context, downloaders.Source) httpRoute {
		return httpRoute{mode: routePublic, landing: "https://static.example.com/content.bin", size: 5}
	}
	return s, engines, owner
}

func startSmart(t *testing.T, s Service, owner string) work {
	t.Helper()
	input := createInput{Source: downloaders.Source{Kind: "url", URL: "https://vendor.example.com/fid/path-ticket"}}
	input.Selection.Mode = "smart"
	task, err := s.create(t.Context(), owner, "smart-example", input)
	smartOK(t, err)
	w := releasePending(t, s, task.ID)
	got, err := s.reserve(t.Context(), &w)
	smartOK(t, err)
	if got || !w.probe {
		t.Fatalf("expected classifier, got %+v", w)
	}
	smartOK(t, s.recordSourceSize(t.Context(), w))
	w = releasePending(t, s, task.ID)
	checkReleaseReservation(t, s, &w, "")
	smartOK(t, s.smartStepWithAdmission(t.Context(), w, true))
	return releasePending(t, s, w.id)
}

func smartOK(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func TestSmartNativeRoutesStopAndDeliverOnce(t *testing.T) {
	s, engines, owner := smartFixture(t, 4)
	w := startSmart(t, s, owner)
	for id, a := range engines {
		if a.submits != 1 {
			t.Fatalf("%s submissions=%d", id, a.submits)
		}
	}
	task, err := s.get(t.Context(), owner, w.id)
	smartOK(t, err)
	if task.Routing.Active != 4 || len(task.Routing.Candidates) != 4 {
		t.Fatalf("routes: %+v", task.Routing)
	}
	foreign, err := s.Identity.CreateLocal(t.Context(), "route-other", "fixture-password", "user")
	smartOK(t, err)
	if _, err := s.stopRoute(t.Context(), foreign.ID, w.id, w.attempt); err == nil {
		t.Fatal("cross-owner route cancellation allowed")
	}
	_, err = s.stopRoute(t.Context(), owner, w.id, w.attempt)
	smartOK(t, err)
	_, err = s.stopRoute(t.Context(), owner, w.id, w.attempt)
	smartOK(t, err)
	var survivorIDs = map[string]string{}
	for id, a := range engines {
		if id != w.backend {
			survivorIDs[id] = a.job
		}
	}
	step := func() { smartOK(t, s.smartStepWithAdmission(t.Context(), releasePending(t, s, w.id), true)) }
	step()
	step()
	step()
	continued := releasePending(t, s, w.id)
	if continued.attempt == w.attempt || continued.job != survivorIDs[continued.backend] || engines[w.backend].cancels != 1 {
		t.Fatalf("route did not continue by native identity: %+v", continued)
	}
	for id := range survivorIDs {
		engines[id].digest = fmt.Sprintf("%x", sha256.Sum256([]byte("hello")))
		engines[id].complete(t, "hello")
	}
	step()
	step()
	for range 3 {
		smartOK(t, s.runRaceTick(t.Context(), w.id))
	}
	task, err = s.get(t.Context(), owner, w.id)
	smartOK(t, err)
	if task.State != "ready" || task.Routing.Winner == "" || task.PrimaryFile == "" {
		t.Fatalf("delivery: %+v", task)
	}
	var files, reserved int
	smartOK(t, s.DB.QueryRow(`SELECT (SELECT count(*) FROM files WHERE task_id=?),(SELECT COALESCE(sum(reserved_bytes),0) FROM task_races WHERE task_id=?)`, w.id, w.id).Scan(&files, &reserved))
	if files != 1 || reserved != 0 {
		t.Fatalf("files=%d reserved=%d", files, reserved)
	}
}

func TestSmartSingleSlotReassignsThenFillsReturnedCapacity(t *testing.T) {
	s, engines, owner := smartFixture(t, 1)
	w := startSmart(t, s, owner)
	_, err := s.DB.Exec(`UPDATE tasks SET started_at=?,progress_at=? WHERE id=?`, time.Now().Unix()-61, time.Now().Unix()-61, w.id)
	smartOK(t, err)
	step := func() { smartOK(t, s.smartStepWithAdmission(t.Context(), releasePending(t, s, w.id), true)) }
	step()
	step()
	step()
	replacement := releasePending(t, s, w.id)
	if replacement.state != "queued" {
		t.Fatalf("still %s (%s)", replacement.state, replacement.reason)
	}
	checkReleaseReservation(t, s, &replacement, "")
	if replacement.backend == w.backend {
		t.Fatal("rotation chose stopped route")
	}
	smartOK(t, s.smartStepWithAdmission(t.Context(), replacement, true))
	s.MaxRunning, s.UserMaxRunning = 4, 4
	step()
	for id, a := range engines {
		if a.submits != 1 {
			t.Fatalf("%s submissions=%d", id, a.submits)
		}
	}
}

func TestSmartETALeaderAllowsTwentySecondOvertake(t *testing.T) {
	now := time.Unix(1000, 0)
	raw := func(proxy string) []byte {
		return []byte(`[{"attempt_id":"direct","downloader_id":"aria2","active":1,"status":"running","received_bytes":"600","total_bytes":"1000","sample_time":1000,"rate_5":20},{"attempt_id":"proxy","downloader_id":"surge","active":1,"status":"running","received_bytes":"310","total_bytes":"1000","sample_time":1000,"rate_5":` + proxy + `}]`)
	}
	var task Task
	smartOK(t, task.readRoutes(raw("10"), now))
	if task.Routing.Leader != "direct" {
		t.Fatal(task.Routing)
	}
	smartOK(t, task.readRoutes(raw("90"), now))
	if task.Routing.Leader != "proxy" {
		t.Fatal(task.Routing)
	}
}

func TestSmartReadyHidesLosersAndIdleDoesNotLead(t *testing.T) {
	raw := []byte(`[{"attempt_id":"winner","downloader_id":"xunlei","primary":1,"status":"ready","received_bytes":"100"},{"attempt_id":"loser","downloader_id":"aria2","active":1,"status":"running","received_bytes":"50","total_bytes":"100","sample_time":1000,"rate_5":20}]`)
	now := time.Unix(1000, 0)
	task := Task{State: "ready"}
	smartOK(t, task.readRoutes(raw, now))
	if task.Routing.Active != 0 || task.Routing.Leader != "" || task.Routing.LeadingEngine != "" || task.Routing.Winner != "winner" || task.Routing.CleanupPending != 1 || task.Routing.Candidates[1].CanStop {
		t.Fatalf("bad terminal view: %+v", task.Routing)
	}
	task.State = "running"
	smartOK(t, task.readRoutes([]byte(`[{"attempt_id":"idle","active":1,"status":"running","received_bytes":"0","total_bytes":"100","sample_time":1000,"speed_bps":20}]`), now))
	if task.Routing.Leader != "" {
		t.Fatal("unstarted route claimed lead")
	}
}

func TestSmartFailedDigestKeepsNativeSurvivor(t *testing.T) {
	s, engines, owner := smartFixture(t, 4)
	w := startSmart(t, s, owner)
	var other string
	for id := range engines {
		if id != w.backend {
			other = id
			break
		}
	}
	engines[other].digest = strings.Repeat("a", 64)
	engines[other].complete(t, "wrong")
	survivor := engines[w.backend].job
	step := func() { smartOK(t, s.smartStepWithAdmission(t.Context(), releasePending(t, s, w.id), true)) }
	step()
	step()
	step()
	step()
	restored := releasePending(t, s, w.id)
	if restored.backend != w.backend || restored.job != survivor || engines[w.backend].submits != 1 {
		t.Fatalf("restarted survivor: %+v", restored)
	}
	engines[w.backend].complete(t, "right")
	step()
	step()
	task, err := s.get(t.Context(), owner, w.id)
	smartOK(t, err)
	if task.State != "ready" || task.Backend != w.backend {
		t.Fatalf("wrong delivery: %+v", task)
	}
}

func TestSmartWholeCancelReconcilesAllRoutesAfterRestart(t *testing.T) {
	s, engines, owner := smartFixture(t, 4)
	w := startSmart(t, s, owner)
	_, err := s.cancel(t.Context(), owner, w.id)
	smartOK(t, err)
	for range 4 {
		pending, err := s.pending(t.Context())
		smartOK(t, err)
		for _, item := range pending {
			if item.id == w.id {
				smartOK(t, s.smartStepWithAdmission(t.Context(), item, true))
			}
		}
	}
	task, err := s.get(t.Context(), owner, w.id)
	smartOK(t, err)
	if task.State != "cancelled" || task.Routing.CleanupPending != 0 {
		t.Fatalf("not reclaimed: %+v", task)
	}
	for id, engine := range engines {
		if engine.submits != 1 || engine.cancels != 1 {
			t.Fatalf("%s submit=%d cancel=%d", id, engine.submits, engine.cancels)
		}
	}
}

func TestSmartRaceYieldsWhileOrdinaryQueueIsResolving(t *testing.T) {
	s, engines, owner := smartFixture(t, 1)
	w := startSmart(t, s, owner)
	s.MaxRunning, s.UserMaxRunning = 2, 2
	source := createInput{Source: downloaders.Source{Kind: "url", URL: "https://another.example.org/queued.bin"}}
	source.Selection.Mode = "smart"
	queued, err := s.create(t.Context(), owner, "ordinary-waiter", source)
	smartOK(t, err)
	active := new(sync.Map)
	var workers []work
	allow := s.dispatchTick(t.Context(), active, func(item work) { workers = append(workers, item) })
	if allow || len(workers) != 2 || !workers[1].probe || workers[1].id != queued.ID {
		t.Fatalf("unexpected first queue pass: allow=%v work=%+v", allow, workers)
	}
	smartOK(t, s.smartStepWithAdmission(t.Context(), workers[0], allow))
	for id, engine := range engines {
		if id != w.backend && engine.submits != 0 {
			t.Fatalf("%s raced ahead of ordinary queue", id)
		}
	}
	smartOK(t, s.recordSourceSize(t.Context(), workers[1]))
	active.Clear()
	workers = nil
	allow = s.dispatchTick(t.Context(), active, func(item work) { workers = append(workers, item) })
	if !allow || len(workers) != 2 || workers[1].id != queued.ID || workers[1].backend == "" {
		t.Fatalf("ordinary task not reserved first: allow=%v work=%+v", allow, workers)
	}
	smartOK(t, s.smartStepWithAdmission(t.Context(), workers[0], allow))
	for id, engine := range engines {
		if id != w.backend && engine.submits != 0 {
			t.Fatalf("%s bypassed the reserved ordinary slot", id)
		}
	}
}
