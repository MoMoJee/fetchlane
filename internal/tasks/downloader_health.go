package tasks

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/MoMoJee/fetchlane/internal/downloaders"
	"github.com/MoMoJee/fetchlane/internal/downloaders/surge"
	"github.com/MoMoJee/fetchlane/internal/httpapi"
	"github.com/MoMoJee/fetchlane/internal/identity"
)

type DownloaderHealth struct {
	BaiduCLI, BaiduOpen, Xunlei *downloaders.SessionMonitor
	Surge                       *SurgeControl
	token                       *[sha256.Size]byte
}

func NewDownloaderHealth(token string) *DownloaderHealth {
	h := &DownloaderHealth{}
	if token != "" {
		digest := sha256.Sum256([]byte(token))
		h.token = &digest
	}
	return h
}

func (h *DownloaderHealth) run(ctx context.Context) {
	var wg sync.WaitGroup
	for _, monitor := range []*downloaders.SessionMonitor{h.BaiduCLI, h.BaiduOpen, h.Xunlei} {
		if monitor != nil {
			wg.Go(func() { monitor.Run(ctx) })
		}
	}
	wg.Wait()
}

func (s Service) registerDownloaderHealth(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/v1/admin/downloaders/{id}/health", s.admin(s.adminDownloaderHealth))
	mux.HandleFunc("POST /api/v1/admin/downloaders/surge/node-switch", s.admin(s.adminSurgeSwitch))
	h := s.DownloaderHealth
	if h == nil || h.token == nil {
		return
	}
	mux.HandleFunc("GET /api/v1/ops/downloader-health", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		digest := sha256.Sum256([]byte(token))
		if !ok || subtle.ConstantTimeCompare(digest[:], h.token[:]) != 1 {
			w.Header().Set("WWW-Authenticate", "Bearer")
			httpapi.WriteError(w, httpapi.NewProblem(401, "invalid_health_credential", "Downloader health requires a dedicated credential"))
			return
		}
		httpapi.WriteJSON(w, 200, map[string]any{
			"schema_version": 1, "surge": s.surgeHealth().Summary,
			"baidu":  map[string]downloaders.SessionHealth{"cli": h.BaiduCLI.Snapshot(), "open_platform": h.BaiduOpen.Snapshot()},
			"xunlei": map[string]downloaders.SessionHealth{"session": h.Xunlei.Snapshot()},
		})
	})
}

func (s Service) adminDownloaderHealth(w http.ResponseWriter, r *http.Request, _ identity.Principal) error {
	var result any
	h := s.DownloaderHealth
	if h == nil {
		h = &DownloaderHealth{}
	}
	switch r.PathValue("id") {
	case "surge":
		result = s.surgeHealth()
	case "baidu":
		result = map[string]downloaders.SessionHealth{"cli": h.BaiduCLI.Snapshot(), "open_platform": h.BaiduOpen.Snapshot()}
	case "xunlei":
		result = map[string]downloaders.SessionHealth{"session": h.Xunlei.Snapshot()}
	default:
		return httpapi.NewProblem(404, "downloader_not_found", "Downloader health is unavailable")
	}
	w.Header().Set("Cache-Control", "no-store")
	httpapi.WriteJSON(w, 200, result)
	return nil
}

type surgeSummary struct {
	Pool                 string     `json:"pool"`
	Session              string     `json:"session"`
	Proxy                string     `json:"proxy"`
	ConfiguredCandidates *int       `json:"configured_candidates"`
	SampledAt            *time.Time `json:"sampled_at"`
	Reason               string     `json:"reason"`
}

type surgeHealth struct {
	Summary          surgeSummary       `json:"summary"`
	CurrentID        string             `json:"current_node_id"`
	CurrentName      string             `json:"current_node"`
	SessionCheckedAt *time.Time         `json:"session_checked_at"`
	Nodes            []surge.NodeHealth `json:"nodes"`
	CanSwitch        bool               `json:"can_switch"`
	DispatchPaused   bool               `json:"dispatch_paused"`
	Operation        *surgeOperation    `json:"operation,omitempty"`
}

func (s Service) surgeHealth() surgeHealth {
	if s.DownloaderHealth == nil || s.DownloaderHealth.Surge == nil {
		return surgeHealth{Summary: surgeSummary{Pool: "not_applicable", Session: "not_applicable", Proxy: "not_applicable", Reason: "not_configured"}, Nodes: []surge.NodeHealth{}}
	}
	return s.DownloaderHealth.Surge.health()
}

func summarizeView(view surge.ViewSnapshot, legacyReady, switching bool) surgeSummary {
	status := view.Status
	result := surgeSummary{Pool: "unknown", Session: "unknown", Proxy: "unknown", Reason: status.Reason}
	if status.SampledAt != nil {
		sampledAt := status.SampledAt.UTC()
		result.SampledAt = &sampledAt
	}
	now := time.Now()
	switch status.Session {
	case "authenticated":
		result.Session = "valid"
	case "waiting_for_login":
		result.Session = "waiting_for_login"
	case "reauthentication_required":
		result.Session = "reauth_required"
	}
	if status.Ready != nil {
		if *status.Ready {
			result.Proxy = "available"
		} else if status.Link == "unhealthy" || result.Session == "reauth_required" || result.Session == "waiting_for_login" {
			result.Proxy = "unavailable"
		}
	} else if status.Reason == "basic_readiness" && legacyReady {
		result.Proxy = "available"
	}
	var count, failed, healthy int
	for _, node := range view.Nodes {
		if node.Candidate {
			count++
			if node.Evidence != "proxy_https" || !surge.Fresh(node.CheckedAt, now) {
				continue
			}
			if node.Health == "unhealthy" {
				failed++
			}
			if node.Health == "healthy" {
				healthy++
			}
		}
	}
	if view.Nodes != nil {
		result.ConfiguredCandidates = &count
	}
	switch {
	case switching:
		result.Pool, result.Proxy, result.Reason = "switching", "unknown", "switch_in_progress"
	case result.Session == "reauth_required":
		result.Pool = "reauth_required"
	case result.Session == "waiting_for_login":
		result.Pool = "waiting_for_login"
	case status.Pool == "all_unhealthy" && count > 0 && count == failed && surge.Fresh(status.SampledAt, now):
		result.Pool, result.Reason = "all_failed", "all_candidates_failed"
	case failed > 0 || (result.Proxy == "unavailable" && status.Reason == "proxy_probe_failed"):
		result.Pool = "degraded"
	case healthy > 0 || result.Proxy == "available":
		result.Pool = "healthy"
	}
	return result
}
