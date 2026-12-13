package tasks

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/MoMoJee/fetchlane/internal/downloaders"
)

func setupRAID(t *testing.T) (Service, *fixture, *fixture) {
	t.Helper()
	s, primary, _ := setup(t)
	s.SSDBytes, s.RAIDBytes, s.PersistentBytes, s.QuotaBytes = 1024, 4096, 16384, 16384
	s.RAID = t.TempDir()
	raid := &fixture{root: filepath.Join(s.RAID, "engine")}
	if err := os.Mkdir(raid.root, 0700); err != nil {
		t.Fatal(err)
	}
	s.Engines[1].RAIDAdapter, s.Engines[1].RAIDLocalRoot, s.Engines[1].RAIDRemoteRoot = raid, raid.root, "/engine/raid"
	return s, primary, raid
}

func setKnownSize(t *testing.T, s Service, item *work, size int64) {
	t.Helper()
	item.sourceBytes = size
	if _, err := s.DB.Exec(`UPDATE tasks SET source_bytes=? WHERE id=?`, size, item.id); err != nil {
		t.Fatal(err)
	}
}

func TestE10KnownLengthRAIDUsesIndependentVolumeBudget(t *testing.T) {
	s, _, _ := setupRAID(t)
	ctx := context.Background()
	user, err := s.Identity.CreateLocal(ctx, "raid-budget-user", "fixture-password", "user")
	if err != nil {
		t.Fatal(err)
	}
	small := queueReleaseTask(t, s, user.ID, "staging-small", "fixture")
	setKnownSize(t, s, &small, 500)
	checkReleaseReservation(t, s, &small, "")
	if small.volume != ssdVolume {
		t.Fatal("small download did not prefer SSD", small.volume)
	}
	overflow := queueReleaseTask(t, s, user.ID, "staging-overflow", "fixture")
	setKnownSize(t, s, &overflow, 600)
	checkReleaseReservation(t, s, &overflow, "")
	if overflow.volume != raidVolume {
		t.Fatal("known length exceeded available SSD headroom", overflow.volume)
	}
	large := queueReleaseTask(t, s, user.ID, "staging-large", "fixture")
	setKnownSize(t, s, &large, 3400)
	checkReleaseReservation(t, s, &large, "")
	another := queueReleaseTask(t, s, user.ID, "staging-second-large", "fixture")
	setKnownSize(t, s, &another, 2048)
	checkReleaseReservation(t, s, &another, "raid_budget")
	// RAID reservations consume the shared persistent allowance too.
	s.PersistentBytes = 5000
	checkReleaseReservation(t, s, &another, "persistent_budget")
	s.PersistentBytes = 16384
	if err := s.observe(ctx, large, downloaders.Observation{JobID: large.attempt, Phase: "failed"}, nil); err != nil {
		t.Fatal(err)
	}
	checkReleaseReservation(t, s, &another, "")
	if another.volume != raidVolume {
		t.Fatal("RAID capacity was not reused", another.volume)
	}
}

func TestE10RAIDAttemptSurvivesReloadAndPublishesFromSelectedRoot(t *testing.T) {
	s, primary, raid := setupRAID(t)
	ctx := context.Background()
	user, err := s.Identity.CreateLocal(ctx, "raid-delivery-user", "fixture-password", "user")
	if err != nil {
		t.Fatal(err)
	}
	item := queueReleaseTask(t, s, user.ID, "raid-delivery", "fixture")
	setKnownSize(t, s, &item, 3400)
	checkReleaseReservation(t, s, &item, "")
	if err := s.process(ctx, item); err != nil {
		t.Fatal(err)
	}
	if raid.submitted != 1 || primary.submitted != 0 {
		t.Fatal("attempt submitted to the wrong adapter")
	}
	if err := os.Mkdir(filepath.Join(s.SSD, item.attempt), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(s.SSD, item.attempt, "same.bin"), []byte("wrong volume"), 0600); err != nil {
		t.Fatal(err)
	}
	restarted := New(s)
	pending := releasePending(t, restarted, item.id)
	if pending.volume != raidVolume || pending.mapping == "" || pending.mapping != item.mapping || pending.job != item.attempt {
		t.Fatal("selected staging mapping or native job was not persisted", pending)
	}
	// An operator remap must neither publish nor remove data from the wrong root.
	badMapping := New(s)
	badMapping.Engines = append([]Engine(nil), s.Engines...)
	badMapping.Engines[1].RAIDLocalRoot = t.TempDir()
	if err := badMapping.process(ctx, pending); err != nil {
		t.Fatal(err)
	}
	if task, err := badMapping.get(ctx, user.ID, item.id); err != nil || task.State != "finalizing" || !strings.Contains(string(task.Error), "staging_mapping_changed") {
		t.Fatalf("unsafe remap handling: %+v, %v", task, err)
	}
	if err := restarted.process(ctx, pending); err != nil {
		t.Fatal(err)
	}
	var digest, relative string
	if err := s.DB.QueryRow(`SELECT sha256,relative_path FROM files WHERE task_id=? AND owner_id=?`, item.id, user.ID).Scan(&digest, &relative); err != nil || digest != fmt.Sprintf("%x", sha256.Sum256([]byte("https://example.com/sample.bin"))) {
		t.Fatalf("incorrect persisted RAID artifact: %s %v", digest, err)
	}
	if payload, err := os.ReadFile(filepath.Join(s.Persistent, relative)); err != nil || string(payload) != "https://example.com/sample.bin" {
		t.Fatalf("published incorrect data: %q, %v", payload, err)
	}
	if err := restarted.cleanupStaleAttempts(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(raid.root, item.attempt)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("RAID staging remained after publication", err)
	}
	if _, err := os.Stat(filepath.Join(s.SSD, item.attempt, "same.bin")); err != nil {
		t.Fatal("cleanup touched the other volume", err)
	}
}

func TestE10RAIDCancelUsesRecordedAdapterAndRoot(t *testing.T) {
	s, _, raid := setupRAID(t)
	ctx := context.Background()
	backend := &cancellingFixture{fixture: *raid}
	s.Engines[1].RAIDAdapter = backend
	user, err := s.Identity.CreateLocal(ctx, "raid-cancel-user", "fixture-password", "user")
	if err != nil {
		t.Fatal(err)
	}
	item := queueReleaseTask(t, s, user.ID, "raid-cancel", "fixture")
	setKnownSize(t, s, &item, 3500)
	checkReleaseReservation(t, s, &item, "")
	if err := s.observe(ctx, item, downloaders.Observation{JobID: "job-a", Phase: "running", Total: 3500}, nil); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(raid.root, item.attempt)
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := s.cancel(ctx, user.ID, item.id); err != nil {
		t.Fatal(err)
	}
	s = New(s)
	if err := s.process(ctx, releasePending(t, s, item.id)); err != nil || !backend.called {
		t.Fatal("cancel did not use the recorded RAID adapter", err)
	}
	if _, err := os.Stat(dir); err != nil {
		t.Fatal("cleanup preceded native confirmation", err)
	}
	backend.gone = true
	if err := s.process(ctx, releasePending(t, s, item.id)); err != nil {
		t.Fatal(err)
	}
	var state string
	var reserved int64
	if err := s.DB.QueryRow(`SELECT state,reserved_bytes FROM tasks WHERE id=?`, item.id).Scan(&state, &reserved); err != nil || state != "cancelled" || reserved != 0 {
		t.Fatalf("cancelled: %s %d %v", state, reserved, err)
	}
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("cancel left RAID attempt directory", err)
	}
}

func TestE10RAIDProbeCachesSizeAndUnknownRemainsOnSSD(t *testing.T) {
	for _, size := range []int64{0, 3000} {
		t.Run(fmt.Sprint(size), func(t *testing.T) {
			s, _, _ := setupRAID(t)
			ctx := context.Background()
			user, err := s.Identity.CreateLocal(ctx, "raid-probe-user", "fixture-password", "user")
			if err != nil {
				t.Fatal(err)
			}
			var measurements int
			s.SourceSize = func(context.Context, downloaders.Source) int64 {
				measurements++
				return size
			}
			item := queueReleaseTask(t, s, user.ID, "raid-probe", "fixture")
			var active sync.Map
			var launched []work
			launch := func(w work) { launched = append(launched, w) }
			s.dispatchTick(ctx, &active, launch)
			if len(launched) != 1 || !launched[0].probe || launched[0].id != item.id {
				t.Fatal("attempt was launched before determining its source size", launched)
			}
			if err := s.recordSourceSize(ctx, launched[0]); err != nil {
				t.Fatal(err)
			}
			active.Delete(item.id)
			launched = nil
			s.dispatchTick(ctx, &active, launch)
			wanted := ssdVolume
			if size > 0 {
				wanted = raidVolume
			}
			if len(launched) != 1 || launched[0].probe || launched[0].volume != wanted || measurements != 1 {
				t.Fatal("cached source size was not used", launched, measurements)
			}
			if size == 0 {
				if err := s.observe(ctx, launched[0], downloaders.Observation{JobID: "job-a", Phase: "running", Bytes: 2000}, nil); err != nil {
					t.Fatal(err)
				}
				pending := releasePending(t, s, item.id)
				if pending.volume != ssdVolume || pending.reason != "ssd_budget" || pending.state != "cancel_requested" {
					t.Fatal("unknown length must stop and retain its SSD mapping", pending)
				}
			}
		})
	}
}

func TestE10SourceSizeRequiresDirectIdentityHEAD(t *testing.T) {
	var followed bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodHead || r.Header.Get("Accept-Encoding") != "identity" {
			t.Error("incorrect source probe", r.Method, r.Header.Get("Accept-Encoding"))
		}
		switch r.URL.Path {
		case "/redirect":
			http.Redirect(w, r, "/followed", http.StatusFound)
		case "/followed":
			followed = true
		case "/encoded":
			w.Header().Set("Content-Encoding", "gzip")
			w.Header().Set("Content-Length", "1234")
		case "/plain":
			w.Header().Set("Content-Length", "1234")
		case "/unsupported":
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	defer server.Close()
	client := server.Client()
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	for path, want := range map[string]int64{"/plain": 1234, "/encoded": 0, "/redirect": 0, "/unsupported": 0, "/unknown": 0} {
		if got := headSourceSize(context.Background(), client, server.URL+path); got != want {
			t.Fatalf("%s length = %d, expected %d", path, got, want)
		}
	}
	if followed {
		t.Fatal("followed a HEAD redirect")
	}
	probe := HTTPSourceSize()
	if got := probe(context.Background(), downloaders.Source{Kind: "url", URL: server.URL + "/plain"}); got != 1234 {
		t.Fatal("size probe rejected the source", got)
	}
}

func TestSurgeManualSizeAdmissionDoesNotProbeSource(t *testing.T) {
	s, _, _, owner := raceService(t)
	ctx := t.Context()
	s.RAID, s.RAIDBytes = t.TempDir(), 1<<20
	s.SourceSize = func(context.Context, downloaders.Source) int64 {
		t.Fatal("manual Surge reached the direct size probe")
		return 0
	}
	source := downloaders.Source{Kind: "url", URL: "https://example.com/sample.bin"}
	if s.sourceSizeProbe("surge", source) != nil || s.sourceSizeProbe("", source) == nil {
		t.Fatal("manual Surge and smart public probing must have separate policies")
	}
	if s.sourceSizeProbe("", downloaders.Source{Kind: "url", URL: source.URL + "?one-time=value"}) != nil {
		t.Fatal("smart mode probed a non-replayable URL")
	}
	w := queueReleaseTask(t, s, owner, "surge-no-direct-head", "surge")
	if err := s.recordSourceSize(ctx, w); err != nil {
		t.Fatal(err)
	}
	w = releasePending(t, s, w.id)
	if w.sourceBytes != 0 {
		t.Fatalf("manual Surge length must remain unknown, got %d", w.sourceBytes)
	}
	checkReleaseReservation(t, s, &w, "")
	if w.backend != "surge" || w.volume != ssdVolume {
		t.Fatalf("manual Surge did not use normal SSD admission: %+v", w)
	}
}
