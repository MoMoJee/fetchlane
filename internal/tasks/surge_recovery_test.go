package tasks

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MoMoJee/fetchlane/internal/downloaders"
	"github.com/MoMoJee/fetchlane/internal/downloaders/surge"
	"github.com/MoMoJee/fetchlane/internal/httpapi"
)

const failedUUID = "eaae496d-9a25-45db-8841-7ae74a4b18d0"
const probeURL = "https://8.8.8.8/sample.bin"

type preflightFixture struct {
	visible          atomic.Bool
	submits, deletes atomic.Int32
}

func preflightService(t *testing.T, s Service, attempt string) (Service, *preflightFixture) {
	t.Helper()
	f := new(preflightFixture)
	entry := map[string]any{"id": failedUUID, "status": "error", "filename": "sample.bin", "dest_path": "/staging/" + attempt + "/sample.bin", "downloaded": 0, "total_size": 0}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := r.URL.Query().Get("id")
		switch r.URL.Path {
		case "/capabilities":
			fmt.Fprint(w, `{"schema_version":1,"features":{"finalized_results":true,"artifact_sha256":true,"destination_policy":true}}`)
		case "/ready":
		case "/download":
			if id != attempt || f.submits.Add(1) != 1 {
				t.Error("repeated or unowned submit")
			}
			w.WriteHeader(504)
		case "/download/result":
			w.Header().Set("X-Surge-Result-Version", "1")
			if id != failedUUID || !f.visible.Load() {
				w.WriteHeader(404)
				return
			}
			_ = json.NewEncoder(w).Encode(entry)
		case "/list":
			if !f.visible.Load() {
				fmt.Fprint(w, "[]")
				return
			}
			row := map[string]any{"url": probeURL, "error": "private diagnostic"}
			for k, v := range entry {
				row[k] = v
			}
			_ = json.NewEncoder(w).Encode([]any{row})
		case "/delete":
			if id != failedUUID || r.Method != "POST" || !f.visible.Load() {
				t.Errorf("unsafe delete %q", id)
			}
			f.deletes.Add(1) // Record removal is asynchronous.
		default:
			t.Errorf("unexpected route %s", r.URL.Path)
			w.WriteHeader(400)
		}
	}))
	t.Cleanup(server.Close)
	client, err := surge.NewClient(server.URL, "fixture", server.URL+"/ready")
	if err != nil {
		t.Fatal(err)
	}
	go client.RunHealth(t.Context())
	for until := time.Now().Add(2 * time.Second); !client.Ready(); {
		if time.Now().After(until) {
			t.Fatal("fixture not ready")
		}
		time.Sleep(time.Millisecond)
	}
	s.Engines = []Engine{{ID: "surge", Kinds: []string{"url"}, Slots: 10, Adapter: surge.Adapter{Client: client, LocalRoot: s.SSD, RemoteRoot: "/staging"}, Capability: surge.Capability()}}
	return New(s), f
}

func TestSurgePreflightRecoveryAcrossRestart(t *testing.T) {
	for _, mode := range []string{"manual", "smart", "cancel", "race", "stop-race"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			must := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			s, _, _ := setup(t)
			u, err := s.Identity.CreateLocal(ctx, "probe-owner", "fixture-password", "user")
			must(err)
			s.Engines[1].ID = "surge"
			input := createInput{Source: downloaders.Source{Kind: "url", URL: probeURL}}
			input.Selection.Mode, input.Selection.Backend = "manual", "surge"
			task, err := s.create(ctx, u.ID, "probe", input)
			must(err)
			w := releasePending(t, s, task.ID)
			isRace := mode == "race" || mode == "stop-race"
			attempt := w.attempt
			if isRace {
				attempt = httpapi.RequestID()
			}
			s, f := preflightService(t, s, attempt)
			checkReleaseReservation(t, s, &w, "")
			view := &testSurgeView{snapshot: testViewSnapshot()}
			control := &SurgeControl{db: s.DB, view: view, basicReady: func() bool { return true }}
			must(control.tick(ctx))
			if mode != "manual" {
				_, err = s.DB.Exec(`UPDATE tasks SET requested_backend='',routing_mode='public' WHERE id=?`, w.id)
				must(err)
			}
			if isRace {
				_, err = s.DB.Exec(`UPDATE tasks SET backend='aria2',state='running',job_id='original' WHERE id=?`, w.id)
				must(err)
				_, err = s.DB.Exec(`INSERT INTO task_races(task_id,attempt_id,backend,phase,staging_volume,staging_map,reserved_bytes,started_at) VALUES(?,?,'surge','dispatching','ssd',?,10,unixepoch())`, w.id, attempt, w.mapping)
				must(err)
				must(s.raceStep(ctx, w.id))
				if mode == "stop-race" {
					_, err = s.DB.Exec(`UPDATE task_races SET phase='stopping' WHERE attempt_id=?`, attempt)
					must(err)
				}
			} else {
				must(s.process(ctx, w))
				if mode == "cancel" {
					_, err = s.cancel(ctx, u.ID, w.id)
					must(err)
				}
			}
			_, err = control.enqueue(ctx, httpapi.RequestID(), u.ID, "manual", view.snapshot.Nodes[1].ID)
			must(err)
			step := func() error {
				s = New(s)
				if isRace {
					return s.raceStep(ctx, w.id)
				}
				return s.smartStepWithAdmission(ctx, releasePending(t, s, w.id), false)
			}
			checkHeld := func(job string) {
				t.Helper()
				var actual string
				must(s.DB.QueryRow(`SELECT job_id FROM tasks WHERE attempt_id=? AND reserved_bytes>0 AND submit_started=1 UNION ALL SELECT job_id FROM task_races WHERE attempt_id=? AND reserved_bytes>0 AND submit_started=1`, attempt, attempt).Scan(&actual))
				if actual != job {
					t.Fatalf("job %q want %q", actual, job)
				}
				if _, err := os.Stat(filepath.Join(s.SSD, attempt)); err != nil {
					t.Fatal("lost staging before removal", err)
				}
				must(control.tick(ctx))
				if control.latest.Load().State != "draining" {
					t.Fatal("premature drain")
				}
			}
			_ = step() // A missing job can still be in the probe.
			checkHeld("")
			if f.deletes.Load() != 0 {
				t.Fatal("deleted before identification")
			}
			f.visible.Store(true)
			_ = step()
			checkHeld(failedUUID)
			if !isRace {
				_ = step()
				checkHeld(failedUUID)
			}
			if f.deletes.Load() != 1 {
				t.Fatalf("wanted one UUID delete, got %d", f.deletes.Load())
			}
			f.visible.Store(false) // Restart after provider removal, before local acknowledgment.
			must(step())
			must(control.tick(ctx))
			if control.latest.Load().State != "authorized" || f.submits.Load() != 1 || f.deletes.Load() != 1 {
				t.Fatal(control.latest.Load(), f.submits.Load(), f.deletes.Load())
			}
			if _, err := os.Stat(filepath.Join(s.SSD, attempt)); !os.IsNotExist(err) {
				t.Fatal("staging not reclaimed", err)
			}
			if isRace || mode == "smart" {
				r, err := s.loadRace(ctx, w.id, attempt)
				must(err)
				want := "failed"
				if mode == "stop-race" {
					want = "stopped"
				}
				if r.reserved != 0 || r.state != want || r.job != failedUUID {
					t.Fatal(r)
				}
				if mode == "smart" {
					tried, err := routeTried(ctx, s.DB, w.id)
					must(err)
					if !tried["surge"] {
						t.Fatal("failed primary eligible for duplicate dispatch")
					}
				}
			}
			var state string
			var diagnostic []byte
			must(s.DB.QueryRow(`SELECT state,error_json FROM tasks WHERE id=?`, w.id).Scan(&state, &diagnostic))
			want := map[string]string{"manual": "failed", "smart": "queued", "cancel": "cancelled", "race": "running", "stop-race": "running"}[mode]
			if state != want || strings.Contains(string(diagnostic), "private diagnostic") || ((mode == "manual" || mode == "cancel") && !strings.Contains(string(diagnostic), surgePreflightFailed)) {
				t.Fatal(state, string(diagnostic))
			}
		})
	}
}

func TestSurgeTenSlotsAndAdminOccupants(t *testing.T) {
	s, _, _ := setup(t)
	s.Engines[1].ID = "surge"
	s.Engines[1].Slots = 10
	mux := http.NewServeMux()
	s.Identity.Register(mux, nil)
	s.Register(mux)
	_, admin, csrf := login(t, s, mux, "slot-admin", "admin")
	user, cookie, _ := login(t, s, mux, "slot-owner", "user")
	ctx := t.Context()
	for _, limit := range []int{2, 10} {
		response := request(mux, "PATCH", "/api/v1/admin/downloaders/surge/slots", fmt.Sprintf(`{"slots":%d}`, limit), admin, map[string]string{"X-CSRF-Token": csrf})
		if response.Code >= 300 {
			t.Fatal(response.Code, response.Body.String())
		}
	}
	var first, extra work
	for i := range 11 {
		if i == 4 || i == 8 {
			var err error
			user, err = s.Identity.CreateLocal(ctx, fmt.Sprintf("slot-user-%d", i), "fixture-password", "user")
			if err != nil {
				t.Fatal(err)
			}
		}
		w := queueReleaseTask(t, s, user.ID, fmt.Sprintf("slot-%d", i), "surge")
		if i == 10 {
			extra = w
			checkReleaseReservation(t, s, &extra, "downloader_capacity")
			break
		}
		checkReleaseReservation(t, s, &w, "")
		if i == 0 {
			first = w
		}
	}
	if _, err := s.cancel(ctx, first.owner, first.id); err != nil {
		t.Fatal(err)
	}
	if err := s.process(ctx, releasePending(t, s, first.id)); err != nil {
		t.Fatal(err)
	}
	checkReleaseReservation(t, s, &extra, "")
	if _, err := s.cancel(ctx, extra.owner, extra.id); err != nil {
		t.Fatal(err)
	}
	// A terminal parent can retain a losing route, even above a lowered limit.
	_, err := s.DB.Exec(`INSERT INTO task_races(task_id,attempt_id,backend,phase,staging_volume,staging_map,reserved_bytes,started_at) VALUES(?,?,'surge','reconciling','ssd','',1,unixepoch()),(?,?,'surge','failed','ssd','',0,unixepoch())`, first.id, httpapi.RequestID(), first.id, httpapi.RequestID())
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/api/v1/admin/downloaders", "/api/v1/admin/overview"} {
		if response := request(mux, "GET", path, "", cookie, nil); response.Code != 403 || strings.Contains(response.Body.String(), extra.id) {
			t.Fatal(response.Code, response.Body.String())
		}
		response := request(mux, "GET", path, "", admin, nil)
		var data map[string]json.RawMessage
		if response.Code != 200 || json.Unmarshal(response.Body.Bytes(), &data) != nil {
			t.Fatal(response.Code, response.Body.String())
		}
		raw := data["items"]
		if raw == nil {
			raw = data["downloaders"]
		}
		var items []struct {
			ID             string
			Running, Slots int
			Occupants      []slotOccupant `json:"slot_occupants"`
		}
		if err := json.Unmarshal(raw, &items); err != nil {
			t.Fatal(err)
		}
		if len(items) != 2 || items[1].Slots != 10 || items[1].Running != 11 || len(items[1].Occupants) != 11 || strings.Contains(string(raw), "sample.bin") || strings.Contains(string(raw), extra.attempt) {
			t.Fatal(string(raw))
		}
		var cancelling, racing bool
		for _, o := range items[1].Occupants {
			if o.TaskID == first.id {
				racing = o.Race && o.State == "stopping" && o.OwnerName == "slot-owner"
			}
			if o.TaskID == extra.id {
				cancelling = !o.Race && o.State == "cancel_requested" && o.OwnerID == extra.owner
			}
		}
		if !cancelling || !racing {
			t.Fatal(items)
		}
	}
	if response := request(mux, "GET", "/api/v1/downloaders", "", cookie, nil); response.Code != 200 || strings.Contains(response.Body.String(), "slot_occupants") || strings.Contains(response.Body.String(), extra.id) {
		t.Fatal(response.Code, response.Body.String())
	}
}
