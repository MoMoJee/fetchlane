package tasks

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/MoMoJee/fetchlane/internal/config"
	"github.com/MoMoJee/fetchlane/internal/downloaders"
)

type raceFixture struct {
	root, job, phase, digest string
	submits, cancels         int
	holdCancel               bool
}

func (f *raceFixture) Submit(ctx context.Context, a downloaders.Attempt) (downloaders.Observation, error) {
	if err := a.BeforeSubmit(ctx); err != nil {
		return downloaders.Observation{}, &downloaders.Unsubmitted{Err: err}
	}
	f.submits++
	f.job = a.ID
	f.phase = "running"
	if err := os.MkdirAll(filepath.Join(f.root, a.Folder), 0700); err != nil {
		return downloaders.Observation{}, err
	}
	return f.Query(ctx, f.job)
}
func (f *raceFixture) Query(_ context.Context, id string) (downloaders.Observation, error) {
	if id != f.job || id == "" {
		return downloaders.Observation{}, downloaders.ErrJobMissing
	}
	o := downloaders.Observation{JobID: id, Phase: f.phase, Total: 5, NativeState: "downloading"}
	if f.phase == "complete" {
		o.Bytes, o.Progress = 5, 100
	}
	return o, nil
}
func (f *raceFixture) Reconcile(ctx context.Context, a downloaders.Attempt) (downloaders.Observation, error) {
	return f.Query(ctx, a.ID)
}
func (f *raceFixture) Cancel(_ context.Context, id string) error {
	if f.job != id {
		return downloaders.ErrJobMissing
	}
	f.cancels++
	if !f.holdCancel {
		f.phase = "cancelled"
	}
	return nil
}
func (f *raceFixture) Outputs(_ context.Context, a downloaders.Attempt, id string) ([]downloaders.Output, error) {
	if f.phase != "complete" || id != f.job {
		return nil, fmt.Errorf("no fixture artifact")
	}
	return []downloaders.Output{{RelativePath: a.Folder + "/sample.bin", Size: 5, ExactSize: true, SHA256: f.digest}}, nil
}
func (f *raceFixture) complete(t *testing.T, text string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(f.root, f.job, "sample.bin"), []byte(text), 0600); err != nil {
		t.Fatal(err)
	}
	f.phase = "complete"
}

func raceService(t *testing.T) (Service, *raceFixture, *raceFixture, string) {
	t.Helper()
	s, _, _ := setup(t)
	direct := &raceFixture{root: s.SSD}
	proxy := &raceFixture{root: s.SSD}
	s.Engines = []Engine{{ID: "aria2", Kinds: []string{"url"}, Slots: 3, Adapter: direct, Capability: downloaders.URLCapability()},
		{ID: "surge", Kinds: []string{"url"}, Slots: 3, Adapter: proxy, Capability: downloaders.URLCapability()}}
	var err error
	s.SurgeRouting, err = LoadSurgeRouting(config.Surge{ReplayHosts: []string{"example.com"}})
	if err != nil {
		t.Fatal(err)
	}
	user, err := s.Identity.CreateLocal(t.Context(), "race-user", "fixture-password", "user")
	if err != nil {
		t.Fatal(err)
	}
	return s, direct, proxy, user.ID
}

func startDirect(t *testing.T, s Service, owner, url string) work {
	t.Helper()
	input := createInput{Source: downloaders.Source{Kind: "url", URL: url}}
	input.Selection.Mode = "smart"
	task, err := s.create(t.Context(), owner, "race-case", input)
	if err != nil {
		t.Fatal(err)
	}
	w := releasePending(t, s, task.ID)
	w.sourceBytes = 5
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	checkReleaseReservation(t, s, &w, "")
	if w.backend != "aria2" {
		t.Fatalf("unexpected first route %s", w.backend)
	}
	must(s.processWithRace(t.Context(), w))
	_, err = s.DB.Exec(`UPDATE tasks SET started_at=?,source_bytes=5 WHERE id=?`, time.Now().Add(-20*time.Second).Unix(), w.id)
	must(err)
	return releasePending(t, s, w.id)
}

func TestSurgeRaceWinnerSurvivesPromotionAndReclaimsLoser(t *testing.T) {
	s, direct, proxy, owner := raceService(t)
	ctx := t.Context()
	w := startDirect(t, s, owner, "https://example.com/sample.bin")
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(s.raceStep(ctx, w.id))
	if direct.submits != 1 || proxy.submits != 1 || proxy.job == direct.job {
		t.Fatal("race did not submit one distinct job per engine")
	}
	proxy.complete(t, "right")
	must(s.raceStep(ctx, w.id))
	must(s.processWithRace(ctx, releasePending(t, s, w.id)))
	w = releasePending(t, s, w.id)
	if w.backend != "surge" || w.state != "finalizing" {
		t.Fatalf("winner was not durably promoted: %+v", w)
	}
	s = New(s)
	must(s.raceStep(ctx, w.id))
	if direct.cancels != 0 {
		t.Fatal("loser cancelled before successful publish")
	}
	must(s.processWithRace(ctx, w))
	direct.holdCancel = true
	must(s.raceStep(ctx, w.id))
	if direct.cancels != 1 {
		t.Fatal("losing writer is still active")
	}
	if _, err := os.Stat(filepath.Join(s.SSD, direct.job)); err != nil {
		t.Fatal("losing staging was reclaimed before native stop")
	}
	direct.phase = "cancelled"
	must(s.raceStep(ctx, w.id))
	r, err := s.loadRace(ctx, w.id)
	must(err)
	if r.reserved != 0 || r.state != "stopped" {
		t.Fatalf("loser retained its lease %+v", r)
	}
	var count int
	var relative string
	must(s.DB.QueryRow(`SELECT count(*),min(relative_path) FROM files WHERE task_id=?`, w.id).Scan(&count, &relative))
	data, err := os.ReadFile(filepath.Join(s.Persistent, relative))
	must(err)
	if count != 1 || string(data) != "right" || proxy.submits != 1 || direct.submits != 1 {
		t.Fatalf("wrong delivery count=%d bytes=%q", count, data)
	}
}

func TestSurgeRaceKeepsOtherAttemptWhenArtifactIsWrong(t *testing.T) {
	s, direct, proxy, owner := raceService(t)
	ctx := t.Context()
	w := startDirect(t, s, owner, "https://example.com/sample.bin")
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(s.raceStep(ctx, w.id))
	proxy.digest = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	proxy.complete(t, "wrong")
	must(s.raceStep(ctx, w.id))
	r, err := s.loadRace(ctx, w.id)
	must(err)
	if r.state != "failed" || r.reserved != 0 {
		t.Fatalf("invalid artifact still participates: %+v", r)
	}
	direct.complete(t, "right")
	must(s.processWithRace(ctx, releasePending(t, s, w.id)))
	must(s.processWithRace(ctx, releasePending(t, s, w.id)))
	item, err := s.get(ctx, owner, w.id)
	must(err)
	if item.State != "ready" || item.Backend != "aria2" {
		t.Fatalf("valid alternative did not deliver: %+v", item)
	}
}

func TestSurgeRaceRespectsReplayAndConcurrency(t *testing.T) {
	for _, test := range []struct {
		name, url string
		slot      int
	}{
		{"signed", "https://example.com/sample.bin?signature=test", 2},
		{"unlisted", "https://other.example/sample.bin", 2},
		{"limited", "https://example.com/sample.bin", 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			s, _, proxy, owner := raceService(t)
			s.MaxRunning = test.slot
			w := startDirect(t, s, owner, test.url)
			if err := s.raceStep(t.Context(), w.id); err != nil {
				t.Fatal(err)
			}
			if _, err := s.loadRace(t.Context(), w.id); err != sql.ErrNoRows || proxy.submits != 0 {
				t.Fatalf("unapproved second attempt: %v", err)
			}
		})
	}
}

func TestSurgeRaceCancellationWaitsForBothAttempts(t *testing.T) {
	s, direct, proxy, owner := raceService(t)
	ctx := t.Context()
	w := startDirect(t, s, owner, "https://example.com/sample.bin")
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(s.raceStep(ctx, w.id))
	_, err := s.cancel(ctx, owner, w.id)
	must(err)
	must(s.processWithRace(ctx, releasePending(t, s, w.id)))
	proxy.holdCancel = true
	must(s.raceStep(ctx, w.id))
	must(s.processWithRace(ctx, releasePending(t, s, w.id)))
	if direct.cancels != 1 || proxy.cancels != 1 || releasePending(t, s, w.id).state != "cancel_requested" {
		t.Fatal("cancellation finished before both writers stopped")
	}
	proxy.phase = "cancelled"
	must(s.raceStep(ctx, w.id))
	must(s.processWithRace(ctx, releasePending(t, s, w.id)))
	item, err := s.get(ctx, owner, w.id)
	must(err)
	if item.State != "cancelled" {
		t.Fatalf("cancellation did not finish: %+v", item)
	}
}

func TestSurgeRaceFallsBackIfPromotedArtifactChangesBeforePublish(t *testing.T) {
	s, direct, proxy, owner := raceService(t)
	ctx := t.Context()
	w := startDirect(t, s, owner, "https://example.com/sample.bin")
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(s.raceStep(ctx, w.id))
	proxy.complete(t, "right")
	proxy.digest = fmt.Sprintf("%x", sha256.Sum256([]byte("right")))
	must(s.raceStep(ctx, w.id))
	must(s.processWithRace(ctx, releasePending(t, s, w.id)))
	proxy.complete(t, "wrong")
	must(s.processWithRace(ctx, releasePending(t, s, w.id)))
	if releasePending(t, s, w.id).reason != "race_primary_failed" {
		t.Fatal("digest mismatch was not retained")
	}
	must(s.processWithRace(ctx, releasePending(t, s, w.id)))
	if releasePending(t, s, w.id).backend != "aria2" {
		t.Fatal("previous attempt was not restored")
	}
	direct.complete(t, "right")
	must(s.processWithRace(ctx, releasePending(t, s, w.id)))
	must(s.processWithRace(ctx, releasePending(t, s, w.id)))
	item, err := s.get(ctx, owner, w.id)
	must(err)
	if item.State != "ready" || item.Backend != "aria2" || direct.submits != 1 {
		t.Fatalf("fallback lost or resubmitted original: %+v", item)
	}
}

func TestSurgeRoutingUsesRulesThenHealthAndResourceHistory(t *testing.T) {
	for _, test := range []struct {
		name, want     string
		ready, history bool
	}{
		{"proxy hint", "surge", true, false},
		{"proxy unavailable", "aria2", false, false},
		{"cached resource", "aria2", true, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			s, _, _, owner := raceService(t)
			proxyRules := filepath.Join(t.TempDir(), "proxy-list.txt")
			if err := os.WriteFile(proxyRules, []byte("domain:example.com\nfull:elsewhere.example\n"), 0600); err != nil {
				t.Fatal(err)
			}
			var err error
			s.SurgeRouting, err = LoadSurgeRouting(config.Surge{ReplayHosts: []string{"example.com"}, ProxyRules: proxyRules})
			if err != nil {
				t.Fatal(err)
			}
			s.Engines[1].Ready = func() bool { return test.ready }
			const resource = "https://example.com/cache.bin"
			input := createInput{Source: downloaders.Source{Kind: "url", URL: resource}}
			ctx := t.Context()
			if test.history {
				input.Selection.Mode, input.Selection.Backend = "manual", "aria2"
				item, err := s.create(ctx, owner, "race-history", input)
				if err != nil {
					t.Fatal(err)
				}
				now := time.Now().Unix()
				if _, err := s.DB.Exec(`UPDATE tasks SET backend='aria2',state='ready',result_bytes=?,started_at=?,finished_at=?,updated_at=? WHERE id=?`, 128<<20, now-2, now-1, now-1, item.ID); err != nil {
					t.Fatal(err)
				}
			}
			input.Selection.Mode, input.Selection.Backend = "smart", ""
			item, err := s.create(ctx, owner, "race-evidence", input)
			if err != nil {
				t.Fatal(err)
			}
			w := releasePending(t, s, item.ID)
			w.sourceBytes = 128 << 20
			s.QuotaBytes, s.SSDBytes, s.PersistentBytes = 1<<30, 1<<30, 1<<30
			checkReleaseReservation(t, s, &w, "")
			if w.backend != test.want {
				t.Fatalf("selected %s, want %s", w.backend, test.want)
			}
		})
	}
}

func TestSurgeRoutingCombinesGFWAndNetworkHints(t *testing.T) {
	ctx := t.Context()
	gfw := filepath.Join(t.TempDir(), "gfw.txt")
	if err := os.WriteFile(gfw, []byte("# release list\nexample.com\nfull:one.test\n"), 0600); err != nil {
		t.Fatal(err)
	}
	settings := config.Surge{GFWRules: gfw, ProxyNetworks: []string{"9.9.9.9"}, DirectNetworks: []string{"8.8.8.0/24"}}
	routing, err := LoadSurgeRouting(settings)
	if err != nil {
		t.Fatal(err)
	}
	routing.lookup = func(_ context.Context, _, host string) ([]netip.Addr, error) {
		if host != "example.com." {
			t.Fatalf("unexpected DNS lookup %s", host)
		}
		return []netip.Addr{netip.MustParseAddr("8.8.8.8")}, nil
	}
	source := downloaders.Source{Kind: "url", URL: "https://example.com/sample.bin"}
	address := routing.addressHint(ctx, source)
	if address != hintDirect || routing.hint("example.com", address) != hintConflict || routing.hint("sub.example.com", 0) != hintProxy {
		t.Fatal("GFW suffix and direct network were not combined as conflicting evidence")
	}
	if routing.hint("one.test", 0) != hintProxy || routing.hint("sub.one.test", 0) != 0 {
		t.Fatal("exact text rule was treated like a suffix")
	}
	source.URL = "https://9.9.9.9/sample.bin"
	if hint := routing.addressHint(ctx, source); hint != hintProxy {
		t.Fatalf("literal proxy address hint=%d", hint)
	}
	settings.DirectNetworks = []string{"bad-prefix"}
	if _, err := LoadSurgeRouting(settings); err == nil {
		t.Fatal("invalid operator network was accepted")
	}
}

func TestSurgeRoutingKeepsConflictingHintEligibleForInitialRace(t *testing.T) {
	s, direct, proxy, owner := raceService(t)
	ctx := t.Context()
	const size = largeTransferBytes
	s.SSDBytes, s.PersistentBytes, s.QuotaBytes = 4*size, 4*size, 4*size
	gfw := filepath.Join(t.TempDir(), "gfw.txt")
	if err := os.WriteFile(gfw, []byte("example.com\n"), 0600); err != nil {
		t.Fatal(err)
	}
	var err error
	s.SurgeRouting, err = LoadSurgeRouting(config.Surge{ReplayHosts: []string{"example.com"}, GFWRules: gfw, DirectNetworks: []string{"8.8.8.8"}})
	if err != nil {
		t.Fatal(err)
	}
	s.SurgeRouting.lookup = func(context.Context, string, string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("8.8.8.8")}, nil
	}
	input := createInput{Source: downloaders.Source{Kind: "url", URL: "https://example.com/sample.bin"}}
	input.Selection.Mode = "smart"
	item, err := s.create(ctx, owner, "conflicting-route", input)
	if err != nil {
		t.Fatal(err)
	}
	w := releasePending(t, s, item.ID)
	if ok, err := s.reserve(ctx, &w); err != nil || ok || !w.probe {
		t.Fatalf("network hint was not prepared: %v %v", ok, err)
	}
	if err := s.recordSourceSize(ctx, w); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Exec(`UPDATE tasks SET source_bytes=? WHERE id=?`, size, w.id); err != nil {
		t.Fatal(err)
	}
	w = releasePending(t, s, w.id)
	if w.ipHint != hintDirect {
		t.Fatal("lost prepared DNS hint")
	}
	checkReleaseReservation(t, s, &w, "")
	if err := s.processWithRace(ctx, w); err != nil {
		t.Fatal(err)
	}
	if err := s.raceStep(ctx, w.id); err != nil {
		t.Fatal(err)
	}
	if direct.submits != 1 || proxy.submits != 1 {
		t.Fatal("conflicting signals prevented parallel eligibility")
	}
}

func TestSurgeRaceUsesObservedWindowAndCloseDeliveryEstimates(t *testing.T) {
	now := time.Unix(1000, 0)
	for _, tc := range []struct {
		name        string
		progress    raceProgress
		alternative deliveryEstimate
		want        bool
	}{
		{"sustained 6 KiB/s even when alternative point estimate is later", raceProgress{started: 900, advanced: 999, received: (6 << 10) * 40, total: 1 << 20, speed: 6 << 10, recentRate: 6 << 10, measured: true}, deliveryEstimate{seconds: 175, earliest: 145, latest: 200}, true},
		{"positive progress and overlapping delivery estimates", raceProgress{started: 982, advanced: 1000, received: 2 << 20, total: 10 << 20, speed: 512 << 10}, deliveryEstimate{seconds: 18, earliest: 14, latest: 24}, true},
		{"transient slow poll with distant alternative", raceProgress{started: 900, advanced: 1000, received: 2 << 20, total: 10 << 20, speed: 512 << 10}, deliveryEstimate{seconds: 30, earliest: 25, latest: 35}, false},
		{"stable fast progress despite overlap", raceProgress{started: 900, advanced: 1000, received: 150 << 20, total: 200 << 20, speed: 4 << 20, recentRate: 4 << 20, measured: true}, deliveryEstimate{seconds: 12, earliest: 9, latest: 17}, false},
		{"stale first byte assumption does not shorten source-specific wait", raceProgress{started: 988}, deliveryEstimate{seconds: 8, earliest: 6, latest: 10}, false},
		{"slow positive progress without total length", raceProgress{started: 900, advanced: 1000, received: 8 << 10, speed: 128, recentRate: 128, measured: true}, deliveryEstimate{seconds: 18, earliest: 14, latest: 24}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.progress.warrantsRace(now, deliveryEvidence{firstSec: 10}, tc.alternative); got != tc.want {
				t.Fatalf("race=%v want %v", got, tc.want)
			}
		})
	}
}

func TestSurgeRacePrimaryKeepsSinglePublicationAndCancelsAlternate(t *testing.T) {
	s, direct, proxy, owner := raceService(t)
	ctx := t.Context()
	w := startDirect(t, s, owner, "https://example.com/sample.bin")
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(s.raceStep(ctx, w.id))
	direct.complete(t, "right")
	must(s.processWithRace(ctx, releasePending(t, s, w.id)))
	must(s.processWithRace(ctx, releasePending(t, s, w.id)))
	must(s.raceStep(ctx, w.id))
	must(s.raceStep(ctx, w.id))
	var winner, attempt string
	var winnerAudit, reclaimedAudit int64
	must(s.DB.QueryRow(`SELECT id,json_extract(detail_json,'$.backend'),json_extract(detail_json,'$.attempt_id') FROM audit_events WHERE subject_id=? AND action='task_race_winner'`, w.id).Scan(&winnerAudit, &winner, &attempt))
	must(s.DB.QueryRow(`SELECT id FROM audit_events WHERE subject_id=? AND action='task_race_reclaimed'`, w.id).Scan(&reclaimedAudit))
	loser, err := s.loadRace(ctx, w.id)
	must(err)
	var files, winnerEvents int
	must(s.DB.QueryRow(`SELECT (SELECT count(*) FROM files WHERE task_id=?),(SELECT count(*) FROM audit_events WHERE subject_id=? AND action='task_race_winner')`, w.id, w.id).Scan(&files, &winnerEvents))
	if files != 1 || winnerEvents != 1 {
		t.Fatalf("expected one file and one winner audit, got %d and %d", files, winnerEvents)
	}
	if winner != "aria2" || attempt != w.attempt || winnerAudit >= reclaimedAudit || loser.job != proxy.job || !loser.ack || loser.reserved != 0 {
		t.Fatalf("primary winner or exact loser cleanup was not recorded: %s %s %+v", winner, attempt, loser)
	}
}

func TestSurgeRaceAdmitsSustainedSlowWhenCandidateETAPointIsLater(t *testing.T) {
	s, _, _, owner := raceService(t)
	now := time.Now().Truncate(time.Second)
	ctx := t.Context()
	w := startDirect(t, s, owner, "https://example.com/sample.bin")
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	const size, speed, received = 512 << 10, 6 << 10, (6 << 10) * 45
	_, err := s.DB.Exec(`UPDATE tasks SET source_bytes=?,started_at=?,progress_at=? WHERE id=?`, size, now.Add(-50*time.Second).Unix(), now.Unix(), w.id)
	must(err)
	// This candidate's measured total delivery takes 80 seconds, versus less than
	// 40 seconds by the current native rate. Sustained slow alone enables the race.
	history := queueReleaseTask(t, s, owner, "slow-proxy-history", "surge")
	_, err = s.DB.Exec(`UPDATE tasks SET backend='surge',state='ready',result_bytes=?,started_at=?,finished_at=?,updated_at=? WHERE id=?`, size, now.Add(-100*time.Second).Unix(), now.Add(-20*time.Second).Unix(), now.Add(-20*time.Second).Unix(), history.id)
	must(err)
	speedValue := int64(speed)
	must(s.observe(ctx, w, downloaders.Observation{JobID: w.job, Phase: "running", Bytes: received, Total: size, Speed: &speedValue, NativeState: "downloading"}, nil))
	var sampledAt int64
	must(s.DB.QueryRow(`SELECT max(observed_at) FROM race_progress_samples WHERE task_id=? AND attempt_id=?`, w.id, w.attempt).Scan(&sampledAt))
	now = time.Unix(sampledAt, 0)
	admitted, err := s.admitRace(ctx, w.id, now)
	must(err)
	if admitted {
		t.Fatal("one slow observation forced a race")
	}
	tx, err := s.DB.BeginTx(ctx, nil)
	must(err)
	defer tx.Rollback()
	for _, age := range []time.Duration{30 * time.Second, 15 * time.Second} {
		must(recordRaceProgress(ctx, tx, w, now.Add(-age), received-speed*int64(age/time.Second)))
	}
	must(tx.Commit())
	s.UserMaxRunning = 1
	admitted, err = s.admitRace(ctx, w.id, now)
	must(err)
	if admitted {
		t.Fatal("slow transfer bypassed user slot limit")
	}
	s.UserMaxRunning = 2
	admitted, err = s.admitRace(ctx, w.id, now)
	must(err)
	if !admitted {
		t.Fatal("sustained slow transfer could not open an eligible second route")
	}
}
