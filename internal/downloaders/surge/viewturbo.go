package surge

import (
	"context"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"time"
)

const ViewPollInterval = 10 * time.Second
const viewSampleLifetime = 90 * time.Second

var NodeID = regexp.MustCompile(`^vt-[0-9a-f]{64}$`)

type NodeHealth struct {
	ID        string     `json:"id"`
	Name      string     `json:"displayName"`
	Region    string     `json:"region"`
	Candidate bool       `json:"candidate"`
	Active    bool       `json:"active"`
	Health    string     `json:"health"`
	CheckedAt *time.Time `json:"checkedAt"`
	Reason    string     `json:"reason"`
	Evidence  string     `json:"evidence"`
}

type ViewStatus struct {
	Version          int        `json:"schemaVersion"`
	CurrentName      string     `json:"currentNode"`
	CurrentID        string     `json:"currentNodeId"`
	SampledAt        *time.Time `json:"sampledAt"`
	Session          string     `json:"sessionStatus"`
	SessionCheckedAt *time.Time `json:"sessionCheckedAt"`
	Ready            *bool      `json:"ready"`
	Link             string     `json:"linkStatus"`
	Reason           string     `json:"reason"`
	Pool             string     `json:"poolStatus"`
	PoolFailureSince *time.Time `json:"poolFailureSince"`
}

type ViewCapabilities struct {
	Version                string   `json:"apiVersion"`
	Features               []string `json:"capabilities"`
	Operations             int      `json:"nodeOperationVersion"`
	Nodes                  bool     `json:"nodes"`
	Session                bool     `json:"sessionStatus"`
	Reauth                 bool     `json:"reauthenticationDetection"`
	Switch                 bool     `json:"nodeSwitch"`
	Failover               bool     `json:"nodeFailover"`
	FailureEvidenceSeconds int      `json:"nodeFailureEvidenceMaxAgeSeconds"`
}

type ViewSnapshot struct {
	Status       ViewStatus       `json:"status"`
	Nodes        []NodeHealth     `json:"nodes"`
	Capabilities ViewCapabilities `json:"capabilities"`
	readAt       time.Time
}

type ViewTurbo struct {
	client, writer *Client
	cache          atomic.Pointer[ViewSnapshot]
}

func NewViewTurbo(endpoint, token, writeToken string) (*ViewTurbo, error) {
	client, err := NewClient(endpoint, token, endpoint)
	if err != nil {
		return nil, err
	}
	v := &ViewTurbo{client: client}
	if writeToken != "" {
		v.writer, err = NewClient(endpoint, writeToken, endpoint)
	}
	return v, err
}

func (v *ViewTurbo) Run(ctx context.Context) {
	ticker := time.NewTicker(ViewPollInterval)
	defer ticker.Stop()
	for ctx.Err() == nil {
		v.refresh(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func Fresh(t *time.Time, now time.Time) bool {
	return freshFor(t, now, viewSampleLifetime)
}

func freshFor(t *time.Time, now time.Time, age time.Duration) bool {
	return t != nil && !t.After(now.Add(5*time.Second)) && now.Sub(*t) <= age
}

// The live status timestamp and healthy probes always use the short lifetime.
// A newer gateway can separately advertise bounded, same-session failure evidence.
func (s ViewSnapshot) freshFailure(t *time.Time, now time.Time) bool {
	seconds := s.Capabilities.FailureEvidenceSeconds
	if seconds <= 0 || seconds > 600 {
		return Fresh(t, now)
	}
	return freshFor(t, now, time.Duration(seconds)*time.Second)
}

func (s ViewSnapshot) AllCandidatesFailed(now time.Time) bool {
	status := s.Status
	if status.Pool != "all_unhealthy" || !Fresh(status.SampledAt, now) || status.Reason == "sample_stale" || status.Ready == nil || *status.Ready || status.Link != "unhealthy" {
		return false
	}
	count := 0
	for _, node := range s.Nodes {
		if !node.Candidate {
			continue
		}
		count++
		if node.Health != "unhealthy" || node.Evidence != "proxy_https" || !s.freshFailure(node.CheckedAt, now) {
			return false
		}
	}
	return count > 0
}

func (v *ViewTurbo) Snapshot() ViewSnapshot {
	current := v.cache.Load()
	if current == nil {
		return unknownView("not_sampled")
	}
	now := time.Now()
	if now.Sub(current.readAt) > 3*ViewPollInterval {
		return unknownView("sample_stale")
	}
	snap := *current
	snap.Nodes = slices.Clone(snap.Nodes)
	stale := snap.Status.Reason == "sample_stale" || (snap.Status.SampledAt != nil && !Fresh(snap.Status.SampledAt, now))
	if stale || snap.Status.SampledAt == nil {
		snap.Status.Ready, snap.Status.Session, snap.Status.Pool = nil, "unknown", "pending_verification"
		if snap.Status.SampledAt != nil {
			snap.Status.Reason = "sample_stale"
		}
	}
	sessionFresh := Fresh(snap.Status.SessionCheckedAt, now)
	if snap.Status.Session == "authenticated" && snap.AllCandidatesFailed(now) {
		sessionFresh = snap.freshFailure(snap.Status.SessionCheckedAt, now)
	}
	if (snap.Status.Session == "authenticated" || snap.Status.Session == "reauthentication_required") && !sessionFresh {
		snap.Status.Session = "unknown"
	}
	for i := range snap.Nodes {
		node := &snap.Nodes[i]
		fresh := Fresh(node.CheckedAt, now)
		if node.Health == "unhealthy" {
			fresh = snap.freshFailure(node.CheckedAt, now)
		}
		if node.Health != "unknown" && (stale || !fresh) {
			node.Health, node.Reason, node.Evidence = "unknown", "sample_stale", ""
		}
	}
	return snap
}

func unknownView(reason string) ViewSnapshot {
	return ViewSnapshot{Status: ViewStatus{Reason: reason, Session: "unknown"}}
}

func (v *ViewTurbo) refresh(ctx context.Context) {
	snapshot := unknownView("status_unavailable")
	snapshot.readAt = time.Now()
	defer func() { v.cache.Store(&snapshot) }()
	if err := v.get(ctx, "/v1/capabilities", &snapshot.Capabilities); err != nil || snapshot.Capabilities.Version != "v1" || !slices.Contains(snapshot.Capabilities.Features, "status") {
		return
	}
	if v.writer == nil {
		snapshot.Capabilities.Operations = 0
	}
	var status ViewStatus
	if err := v.get(ctx, "/v1/status", &status); err != nil || status.Version != 1 {
		return
	}
	snapshot.Status = checkedViewStatus(status, snapshot.Capabilities)
	if !snapshot.Capabilities.Nodes {
		return
	}
	var directory struct {
		Version   int          `json:"schemaVersion"`
		SampledAt *time.Time   `json:"sampledAt"`
		CurrentID string       `json:"currentNodeId"`
		Nodes     []NodeHealth `json:"nodes"`
		Status    *ViewStatus  `json:"status"`
	}
	if err := v.get(ctx, "/v1/nodes", &directory); err != nil || directory.Version != 1 || len(directory.Nodes) > 33 {
		return
	}
	if directory.Status != nil && directory.Status.Version == 1 {
		// A gateway can include the same-lock status sample in its directory.
		// This avoids a false gap when an upstream poll lands between the GETs.
		snapshot.Status = checkedViewStatus(*directory.Status, snapshot.Capabilities)
	}
	status = snapshot.Status
	coherent := directory.SampledAt != nil && status.SampledAt != nil && directory.SampledAt.Equal(*status.SampledAt) && directory.CurrentID == status.CurrentID
	seen := make(map[string]bool, len(directory.Nodes))
	for _, node := range directory.Nodes {
		if !NodeID.MatchString(node.ID) || seen[node.ID] {
			return
		}
		seen[node.ID] = true
	}
	snapshot.Nodes = make([]NodeHealth, 0, len(directory.Nodes))
	for _, node := range directory.Nodes {
		node.Active = node.ID == status.CurrentID
		node.Name, node.Region = viewLabel(node.Name), viewLabel(node.Region)
		node.Reason = viewReason(node.Reason)
		if !coherent || node.Evidence != "proxy_https" || (node.Health != "healthy" && node.Health != "unhealthy") {
			node.Health, node.Evidence = "unknown", ""
			if !coherent {
				node.Reason = "sample_mismatch"
			}
		}
		snapshot.Nodes = append(snapshot.Nodes, node)
	}
}

func checkedViewStatus(status ViewStatus, capabilities ViewCapabilities) ViewStatus {
	status.Reason = viewReason(status.Reason)
	status.CurrentName = viewLabel(status.CurrentName)
	if !NodeID.MatchString(status.CurrentID) {
		status.CurrentID = ""
	}
	switch {
	case !capabilities.Session && status.Reason == "waiting_for_login":
		status.Session = "waiting_for_login"
	case !capabilities.Session:
		status.Session = "unknown"
	case status.Session == "reauthentication_required" && !capabilities.Reauth:
		status.Session = "unknown"
	case status.Session != "reauthentication_required" && status.Session != "authenticated" && status.Session != "waiting_for_login":
		status.Session = "unknown"
	}
	return status
}

func (v *ViewTurbo) get(ctx context.Context, route string, out any) error {
	return v.client.do(ctx, http.MethodGet, v.client.endpoint+route, true, nil, out, false)
}

func viewLabel(label string) string {
	label = strings.TrimSpace(label)
	if len(label) > 256 || strings.ContainsAny(label, "\x00\r\n\t") {
		return ""
	}
	return label
}

func viewReason(reason string) string {
	switch reason {
	case "ready", "starting", "warming", "waiting_for_login", "waiting_for_node", "cli_unavailable", "cli_requires_root", "configuration_unreadable", "configuration_mismatch", "restoring_session", "restore_backoff", "restore_failed", "node_operation_failed", "proxy_probe_failed", "proxy_probe_passed", "sample_stale", "not_verified", "node_changed", "status_unavailable", "switching", "reauthentication_required":
		return reason
	default:
		return "unverified"
	}
}
