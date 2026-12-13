package surge

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestViewTurboHeldPoolKeepsOnlyBoundedFailureEvidence(t *testing.T) {
	now := time.Now().UTC()
	old := now.Add(-4 * time.Minute)
	snapshot := ViewSnapshot{
		Status:       ViewStatus{Version: 1, Reason: "node_operation_failed", Pool: "all_unhealthy", Ready: new(false), Link: "unhealthy", SampledAt: &now, Session: "authenticated", SessionCheckedAt: &old},
		Capabilities: ViewCapabilities{FailureEvidenceSeconds: 600},
		Nodes:        []NodeHealth{{Candidate: true, Health: "unhealthy", Evidence: "proxy_https", CheckedAt: &old}},
		readAt:       now,
	}
	v := &ViewTurbo{}
	v.cache.Store(&snapshot)
	if got := v.Snapshot(); !got.AllCandidatesFailed(now) || got.Status.Session != "authenticated" || !got.Status.SampledAt.Equal(now) {
		t.Fatal(got)
	}
	legacy := snapshot
	legacy.Capabilities.FailureEvidenceSeconds = 0
	v.cache.Store(&legacy)
	if got := v.Snapshot(); got.AllCandidatesFailed(now) || got.Status.Session != "unknown" || got.Nodes[0].Health != "unknown" {
		t.Fatal(got)
	}
	stale := snapshot
	stale.Status.SampledAt = &old
	v.cache.Store(&stale)
	if got := v.Snapshot(); got.AllCandidatesFailed(now) || got.Status.Ready != nil || got.Status.Session != "unknown" {
		t.Fatal(got)
	}
	snapshot.Nodes[0].Health = "healthy"
	v.cache.Store(&snapshot)
	if got := v.Snapshot(); got.AllCandidatesFailed(now) || got.Nodes[0].Health != "unknown" {
		t.Fatal(got)
	}
}

func TestViewTurboUsesCoherentDirectoryStatusDuringPoolFailure(t *testing.T) {
	now := time.Now().UTC()
	last := now.Add(-30 * time.Second)
	probe := now.Add(-4 * time.Minute)
	id := "vt-" + strings.Repeat("a", 64)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer fixture" {
			t.Error("missing authorization")
		}
		var response any
		switch r.URL.Path {
		case "/v1/capabilities":
			response = ViewCapabilities{Version: "v1", Features: []string{"status"}, Nodes: true, Session: true, FailureEvidenceSeconds: 600}
		case "/v1/status":
			response = ViewStatus{Version: 1, SampledAt: &last, Reason: "switching"}
		case "/v1/nodes":
			response = map[string]any{"schemaVersion": 1, "sampledAt": now, "currentNodeId": "", "status": ViewStatus{Version: 1, SampledAt: &now, SessionCheckedAt: &probe, Session: "authenticated", Reason: "node_operation_failed", Pool: "all_unhealthy", Link: "unhealthy", Ready: new(false)}, "nodes": []NodeHealth{{ID: id, Candidate: true, Health: "unhealthy", Evidence: "proxy_https", CheckedAt: &probe}}}
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
			w.WriteHeader(404)
			return
		}
		if err := json.NewEncoder(w).Encode(response); err != nil {
			t.Error(err)
		}
	}))
	defer server.Close()
	client, err := NewViewTurbo(server.URL, "fixture", "")
	if err != nil {
		t.Fatal(err)
	}
	client.refresh(context.Background())
	view := client.Snapshot()
	if !view.AllCandidatesFailed(now) || !view.Status.SampledAt.Equal(now) || view.Status.Session != "authenticated" {
		t.Fatal(view)
	}
}
