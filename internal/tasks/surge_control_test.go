package tasks

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/MoMoJee/fetchlane/internal/downloaders/surge"
)

type testSurgeView struct {
	snapshot surge.ViewSnapshot
	result   surge.NodeOperationResult
	requests []surge.NodeOperationRequest
}

func (v *testSurgeView) Snapshot() surge.ViewSnapshot { return v.snapshot }
func (v *testSurgeView) NodeOperation(_ context.Context, request surge.NodeOperationRequest) (surge.NodeOperationResult, error) {
	v.requests = append(v.requests, request)
	result := v.result
	result.ID = request.ID
	return result, nil
}

func testViewSnapshot() surge.ViewSnapshot {
	now := time.Now().UTC()
	a, b := "vt-"+strings.Repeat("a", 64), "vt-"+strings.Repeat("b", 64)
	return surge.ViewSnapshot{
		Status: surge.ViewStatus{Version: 1, CurrentID: a, CurrentName: "fixture-current", SampledAt: &now, SessionCheckedAt: &now, Session: "authenticated", Ready: new(true), Link: "healthy", Pool: "available", Reason: "ready"},
		Nodes: []surge.NodeHealth{
			{ID: a, Name: "fixture-current", Candidate: true, Active: true, Health: "healthy", CheckedAt: &now, Evidence: "proxy_https"},
			{ID: b, Name: "fixture-alternate", Candidate: true, Health: "healthy", CheckedAt: &now, Evidence: "proxy_https"},
		},
		Capabilities: surge.ViewCapabilities{Version: "v1", Session: true, Nodes: true, Switch: true, Failover: true, Operations: 1},
	}
}

func TestDownloaderHealthAlertTupleAndReadCredential(t *testing.T) {
	s, _, _ := setup(t)
	view := &testSurgeView{snapshot: testViewSnapshot()}
	view.snapshot.Status.Ready, view.snapshot.Status.Link, view.snapshot.Status.Reason, view.snapshot.Status.Pool = new(false), "unhealthy", "proxy_probe_failed", "all_unhealthy"
	for i := range view.snapshot.Nodes {
		view.snapshot.Nodes[i].Health = "unhealthy"
	}
	c := &SurgeControl{db: s.DB, view: view, basicReady: func() bool { return false }}
	token := strings.Repeat("a", 32)
	digest := sha256.Sum256([]byte(token))
	s.DownloaderHealth = &DownloaderHealth{Surge: c, token: &digest}
	mux := http.NewServeMux()
	s.Identity.Register(mux, nil)
	s.Register(mux)
	const ops = "/api/v1/ops/downloader-health"
	const admin = "/api/v1/admin/downloaders/surge/health"
	_, cookie, _ := login(t, s, mux, "health-admin", "admin")
	_, user, _ := login(t, s, mux, "health-user", "user")
	headers := map[string]string{"Authorization": "Bearer " + token}
	for _, tc := range []struct {
		path    string
		cookie  *http.Cookie
		headers map[string]string
		want    int
	}{
		{ops, cookie, nil, 401}, {admin, nil, headers, 401}, {admin, user, nil, 403}, {admin, cookie, nil, 200},
	} {
		if r := request(mux, "GET", tc.path, "", tc.cookie, tc.headers); r.Code != tc.want {
			t.Fatal(tc.path, r.Code, r.Body.String())
		}
	}
	r := request(mux, "GET", ops, "", nil, headers)
	if r.Code != 200 || strings.Contains(r.Body.String(), "fixture-current") || strings.Contains(r.Body.String(), view.snapshot.Status.CurrentID) || strings.Contains(r.Body.String(), token) || r.Header().Get("Cache-Control") != "no-store" {
		t.Fatal(r.Code, r.Body.String())
	}
	var output struct {
		Version int          `json:"schema_version"`
		Surge   surgeSummary `json:"surge"`
	}
	if err := json.Unmarshal(r.Body.Bytes(), &output); err != nil {
		t.Fatal(err)
	}
	got := output.Surge
	if output.Version != 1 || got.Pool != "all_failed" || got.Session != "valid" || got.Proxy != "unavailable" || got.ConfiguredCandidates == nil || *got.ConfiguredCandidates != 2 || got.SampledAt == nil || !got.SampledAt.Equal(*view.snapshot.Status.SampledAt) {
		t.Fatal(got)
	}
	view.snapshot.Nodes[1].Health = "unknown"
	if got := c.health().Summary; got.Pool != "degraded" {
		t.Fatal(got)
	}
	view.snapshot.Status.Session = "reauthentication_required"
	if got := c.health().Summary; got.Pool != "reauth_required" {
		t.Fatal(got)
	}
	c.latest.Store(&surgeOperation{State: "draining"})
	if got := c.health().Summary; got.Pool != "switching" {
		t.Fatal(got)
	}
	c.latest.Store(nil)
	view.snapshot = surge.ViewSnapshot{}
	if got := c.health().Summary; got.Pool != "unknown" || got.Proxy != "unknown" || got.ConfiguredCandidates != nil {
		t.Fatal(got)
	}
}

func TestSurgeSwitchFencesAdmissionAndReconcilesAfterRestart(t *testing.T) {
	ctx := context.Background()
	s, fixture, mux := setup(t)
	view := &testSurgeView{snapshot: testViewSnapshot()}
	control := &SurgeControl{db: s.DB, view: view, basicReady: func() bool { return true }}
	s.DownloaderHealth = &DownloaderHealth{Surge: control}
	s.Engines = append(s.Engines, Engine{ID: "surge", Kinds: []string{"url"}, Slots: 3, Adapter: fixture, Ready: control.Ready})
	s = New(s)
	admin, _, _ := login(t, s, mux, "surge-admin", "admin")
	if err := control.tick(ctx); err != nil {
		t.Fatal(err)
	}
	inFlight := queueReleaseTask(t, s, admin.ID, "existing-surge", "surge")
	if ok, err := s.reserve(ctx, &inFlight); err != nil || !ok {
		t.Fatal(ok, err)
	}
	queued := queueReleaseTask(t, s, admin.ID, "waiting-surge", "surge")
	id, target := strings.Repeat("a", 32), view.snapshot.Nodes[1].ID
	op, err := control.enqueue(ctx, id, admin.ID, "manual", target)
	if err != nil || op.State != "draining" {
		t.Fatal(op, err)
	}
	if duplicate, err := control.enqueue(ctx, id, admin.ID, "manual", target); err != nil || duplicate.ID != id {
		t.Fatal(duplicate, err)
	}
	if _, err := control.enqueue(ctx, strings.Repeat("b", 32), admin.ID, "manual", target); err == nil {
		t.Fatal("concurrent switch accepted")
	}
	if ok, err := s.reserve(ctx, &queued); err != nil || ok || queued.reason != "surge_switch_in_progress" {
		t.Fatal(ok, err, queued.reason)
	}
	if err := control.tick(ctx); err != nil || len(view.requests) > 0 || control.latest.Load().State != "draining" {
		t.Fatal(err, view.requests)
	}
	if _, err := s.DB.Exec(`UPDATE tasks SET state='cancelled',reserved_bytes=0 WHERE id=?`, inFlight.id); err != nil {
		t.Fatal(err)
	}
	if err := control.tick(ctx); err != nil || control.latest.Load().State != "authorized" || len(view.requests) > 0 {
		t.Fatal(err, view.requests)
	}
	// No command may be sent until the committed authorization is loaded.
	restarted := &SurgeControl{db: s.DB, view: view, basicReady: func() bool { return true }}
	if restarted.Ready() {
		t.Fatal("restart opened the gate before reconciliation")
	}
	view.result = surge.NodeOperationResult{State: "succeeded", ActualID: target}
	if err := restarted.tick(ctx); err != nil || restarted.Ready() || len(view.requests) != 1 || view.requests[0].ID != id || view.requests[0].RestoreID != view.snapshot.Status.CurrentID {
		t.Fatal(err, view.requests)
	}
	afterAuthorization := time.Unix(*restarted.latest.Load().Authorized+1, 0).UTC()
	view.snapshot.Status.CurrentID, view.snapshot.Status.SampledAt = target, &afterAuthorization
	view.snapshot.Nodes[1].CheckedAt = &afterAuthorization
	if err := restarted.tick(ctx); err != nil || !restarted.Ready() || restarted.latest.Load().State != "succeeded" {
		t.Fatal(err, restarted.latest.Load())
	}
	var events int
	if err := s.DB.QueryRow(`SELECT count(*) FROM audit_events WHERE action='surge_node_operation' AND subject_id=?`, id).Scan(&events); err != nil || events != 3 {
		t.Fatal(events, err)
	}
}

func TestSurgeFaultRequeuesOnlyConfirmedOldAttempt(t *testing.T) {
	ctx := context.Background()
	s, fixture, mux := setup(t)
	view := &testSurgeView{snapshot: testViewSnapshot()}
	view.snapshot.Status.Ready, view.snapshot.Status.Link, view.snapshot.Status.Reason = new(false), "unhealthy", "proxy_probe_failed"
	control := &SurgeControl{db: s.DB, view: view, basicReady: func() bool { return false }}
	s.DownloaderHealth = &DownloaderHealth{Surge: control}
	s.Engines = append(s.Engines, Engine{ID: "surge", Kinds: []string{"url"}, Slots: 3, Adapter: fixture, Ready: control.Ready})
	s = New(s)
	owner, _, _ := login(t, s, mux, "surge-fault-user", "user")
	queued := queueReleaseTask(t, s, owner.ID, "surge-unqueued", "surge")
	if _, err := s.DB.Exec(`UPDATE tasks SET state='dispatching',backend='surge',reserved_bytes=1024 WHERE id=?`, queued.id); err != nil {
		t.Fatal(err)
	}
	if err := control.tick(ctx); err != nil {
		t.Fatal(err)
	}
	op := control.latest.Load()
	if op == nil || op.Mode != "failover" || op.State != "draining" {
		t.Fatal(op)
	}
	old := *op
	old.Created -= int64(surgeFaultDrain.Seconds()) + 1
	control.latest.Store(&old)
	active := releasePending(t, s, queued.id)
	if err := s.process(ctx, active); err != nil {
		t.Fatal(err)
	}
	stopping := releasePending(t, s, queued.id)
	if stopping.state != "cancel_requested" || !stopping.ack {
		t.Fatal(stopping)
	}
	if err := s.process(ctx, stopping); err != nil {
		t.Fatal(err)
	}
	again := releasePending(t, s, queued.id)
	if again.id != queued.id || again.attempt == queued.attempt || again.state != "queued" {
		t.Fatal(again)
	}
	if err := control.tick(ctx); err != nil || control.latest.Load().State != "authorized" {
		t.Fatal(err, control.latest.Load())
	}
}

func TestSurgeUnverifiedExitFenceSurvivesNewDrainFailure(t *testing.T) {
	ctx := context.Background()
	s, _, _ := setup(t)
	view := &testSurgeView{snapshot: testViewSnapshot()}
	previous, other := view.snapshot.Nodes[0].ID, view.snapshot.Nodes[1].ID
	view.snapshot.Status.CurrentID = other
	now := time.Now()
	old := now.Add(-time.Hour).Unix()
	const writeID = "11111111111111111111111111111111"
	const drainID = "22222222222222222222222222222222"
	_, err := s.DB.Exec(`INSERT INTO surge_node_operations(id,mode,previous_node_id,actual_node_id,authorized_at,state,created_at,finished_at) VALUES(?,?,?,?,?,'failed',?,?)`, writeID, "manual", previous, other, old, old, old+10)
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.DB.Exec(`INSERT INTO surge_node_operations(id,mode,previous_node_id,state,created_at) VALUES(?,?,?,'draining',?)`, drainID, "manual", other, now.Add(-2*surgeDrainLimit).Unix())
	if err != nil {
		t.Fatal(err)
	}
	control := &SurgeControl{db: s.DB, view: view, basicReady: func() bool { return true }}
	if err := control.tick(ctx); err != nil || control.latest.Load().Reason != "drain_timeout" {
		t.Fatal(err, control.latest.Load())
	}
	if control.Ready() {
		t.Fatal("a pre-authorization timeout cleared an earlier exit fence")
	}
	restarted := &SurgeControl{db: s.DB, view: view, basicReady: func() bool { return true }}
	if err := restarted.tick(ctx); err != nil || restarted.Ready() {
		t.Fatal(err, "unverified exit was admitted after restart")
	}
	view.snapshot.Status.CurrentID = previous
	if !restarted.Ready() {
		t.Fatal("verified original exit did not recover")
	}
}

func TestSurgeSwitchDoesNotOfferUnconfiguredExitForRestore(t *testing.T) {
	ctx := context.Background()
	s, _, mux := setup(t)
	admin, _, _ := login(t, s, mux, "surge-unconfigured", "admin")
	view := &testSurgeView{snapshot: testViewSnapshot()}
	view.snapshot.Nodes[0].Candidate = false
	control := &SurgeControl{db: s.DB, view: view, basicReady: func() bool { return true }}
	if err := control.tick(ctx); err != nil {
		t.Fatal(err)
	}
	id := strings.Repeat("d", 32)
	if _, err := control.enqueue(ctx, id, admin.ID, "manual", view.snapshot.Nodes[1].ID); err != nil {
		t.Fatal(err)
	}
	if err := control.tick(ctx); err != nil || control.latest.Load().State != "authorized" {
		t.Fatal(err, control.latest.Load())
	}
	view.result = surge.NodeOperationResult{State: "failed", ActualID: view.snapshot.Status.CurrentID, RequiresVerification: true}
	if err := control.tick(ctx); err != nil || len(view.requests) != 1 {
		t.Fatal(err, view.requests)
	}
	if view.requests[0].RestoreID != "" || control.Ready() {
		t.Fatal(view.requests, "unverified former exit was reopened")
	}
}

func TestSurgeAllFailedSuppliesMinuteSamplesBeforeBoundedRetry(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	start := now.Add(-surgePoolObservation)
	probe := start.Add(-90 * time.Second)
	view := testViewSnapshot()
	view.Status.Ready, view.Status.Link, view.Status.Reason, view.Status.Pool = new(false), "unhealthy", "node_operation_failed", "all_unhealthy"
	view.Status.CurrentID = "" // ViewTurbo stops the CLI and holds admission after failed writes.
	view.Status.PoolFailureSince = &start
	view.Capabilities.FailureEvidenceSeconds = 600
	for i := range view.Nodes {
		view.Nodes[i].Health = "unhealthy"
		view.Nodes[i].CheckedAt = &probe
	}
	control := &SurgeControl{}
	prior := &surgeOperation{State: "failed", Finished: new(start.Unix())}
	for _, m := range []int{1, 2, 3, 4} {
		at := start.Add(time.Duration(m) * time.Minute)
		view.Status.SampledAt = &at
		if summary := summarizeView(view, false, false, at); summary.Pool != "all_failed" || summary.Proxy != "unavailable" || summary.Session != "valid" || !summary.SampledAt.Equal(at) || control.recoveryDue(view, prior, at) {
			t.Fatalf("observation interrupted at minute %d", m)
		}
		if !view.AllCandidatesFailed(at) {
			t.Fatalf("lost failure evidence at minute %d", m)
		}
	}
	view.Status.SampledAt = &now
	if summary := summarizeView(view, false, false, now); summary.Pool != "all_failed" || summary.Proxy != "unavailable" || summary.Session != "valid" || !summary.SampledAt.Equal(now) {
		t.Fatal(summary)
	}
	if !control.recoveryDue(view, prior, now) {
		t.Fatal("fully failed pool never became eligible for a reprobe")
	}
	backedOff := *prior
	backedOff.Finished = new(now.Add(-30 * time.Second).Unix())
	if control.recoveryDue(view, &backedOff, now) {
		t.Fatal("manual failure backoff was ignored")
	}
	// A restart can use the upstream outage start without waiting another window.
	restarted := &SurgeControl{}
	if !restarted.recoveryDue(view, prior, now) {
		t.Fatal("restart lost the outage start")
	}
	if got := summarizeView(view, false, true, now); got.Pool != "switching" {
		t.Fatal(got)
	}
	view.Status.Pool = "pending_verification"
	view.Nodes[1].Health = "unknown"
	if !control.recoveryDue(view, prior, now) {
		t.Fatal("held gateway with an eligible candidate cannot recover")
	}
	view.Status.Session = "waiting_for_login"
	if control.recoveryDue(view, prior, now) {
		t.Fatal("attempted recovery without initialized login")
	}
}
