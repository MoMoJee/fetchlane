package tasks

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestE14MinuteHistoryRetainsMeasuredZeroAndPrunesExpired(t *testing.T) {
	s, _, mux := setup(t)
	_, admin, _ := login(t, s, mux, "history-admin", "admin")
	_, user, _ := login(t, s, mux, "history-user", "user")
	ctx := context.Background()
	minute := time.Now().UTC().Truncate(time.Minute).Unix()
	input := []historySample{{"host.cpu_percent", "procfs", 0}}
	if err := s.recordMetricMinute(ctx, minute-8*86400, false, input); err != nil {
		t.Fatal(err)
	}
	if err := s.recordMetricMinute(ctx, minute, true, input); err != nil {
		t.Fatal(err)
	}
	if err := s.recordMetricMinute(ctx, minute, false, []historySample{{"host.cpu_percent", "procfs", 20}}); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := s.DB.QueryRow(`SELECT count(*) FROM metric_minutes`).Scan(&count); err != nil || count != 1 {
		t.Fatal(count, err)
	}
	route := "/api/v1/admin/history"
	if response := request(mux, "GET", route, "", user, nil); response.Code != http.StatusForbidden {
		t.Fatal(response.Code)
	}
	response := request(mux, "GET", route, "", admin, nil)
	var result struct {
		From, To int64
		Items    []struct {
			Mean, Peak float64
			Samples    int
			Source     string
		}
	}
	if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil || response.Code != 200 || result.To-result.From != 59*60 || len(result.Items) != 1 {
		t.Fatal(response.Body.String(), err)
	}
	point := result.Items[0]
	if point.Mean != 10 || point.Peak != 20 || point.Samples != 2 || point.Source != "procfs" {
		t.Fatal(point)
	}
	storage := map[string]string{"staging_used_bytes": "2000"}
	s.StopAt = 1000
	disks := map[string]map[string]any{"raid": {"disk_available_bytes": 1}}
	s.MetricRAIDLowBytes = 10
	engines := map[string]map[string]any{"fixture": {"oom_events": "1", "recent_oom_at": time.Now().Unix(), "pids": "10", "pids_limit": "10"}}
	if items := s.currentAlerts(time.Now(), disks, engines, storage); len(items) != 4 {
		t.Fatal(items)
	}
	delete(engines["fixture"], "recent_oom_at")
	if items := s.currentAlerts(time.Now(), disks, engines, storage); len(items) != 3 {
		t.Fatal(items)
	}
	if items := s.currentAlerts(time.Now().Add(-31*time.Second), disks, engines, storage); len(items) != 1 || items[0].Code != "telemetry_stale" {
		t.Fatal(items)
	}
}

func TestE09AdminSlotsAndDisableApplyToNextRequest(t *testing.T) {
	s, _, mux := setup(t)
	admin, adminBrowser, csrf := login(t, s, mux, "control-admin", "admin")
	user, browser, _ := login(t, s, mux, "controlled-user", "user")
	headers := map[string]string{"X-CSRF-Token": csrf}
	active := queueReleaseTask(t, s, user.ID, "control-first", "fixture")
	checkReleaseReservation(t, s, &active, "")
	if r := request(mux, "PATCH", "/api/v1/admin/downloaders/fixture/slots", `{"slots":1}`, adminBrowser, headers); r.Code != 204 {
		t.Fatal(r.Code, r.Body.String())
	}
	waiting := queueReleaseTask(t, s, user.ID, "control-waiting", "fixture")
	checkReleaseReservation(t, s, &waiting, "downloader_capacity")
	if r := request(mux, "PATCH", "/api/v1/admin/users/"+admin.ID+"/status", `{"disabled":true}`, adminBrowser, headers); r.Code != 409 {
		t.Fatal(r.Code, r.Body.String())
	}
	if r := request(mux, "PATCH", "/api/v1/admin/users/"+user.ID+"/status", `{"disabled":true}`, adminBrowser, headers); r.Code != 204 {
		t.Fatal(r.Code, r.Body.String())
	}
	if r := request(mux, "GET", "/api/v1/tasks", "", browser, nil); r.Code != 401 {
		t.Fatal(r.Code, r.Body.String())
	}
	checkReleaseReservation(t, s, &waiting, "user_disabled")
	if r := request(mux, "GET", "/api/v1/admin/tasks/"+waiting.id, "", adminBrowser, nil); r.Code != 200 || !strings.Contains(r.Body.String(), user.ID) {
		t.Fatal(r.Code, r.Body.String())
	}
	if r := request(mux, "GET", "/api/v1/admin/queue?user="+user.ID+"&status=queued", "", adminBrowser, nil); r.Code != 200 || !strings.Contains(r.Body.String(), waiting.id) || strings.Contains(r.Body.String(), active.id) {
		t.Fatal(r.Code, r.Body.String())
	}
	if r := request(mux, "GET", "/api/v1/admin/audit", "", adminBrowser, nil); r.Code != 200 || !strings.Contains(r.Body.String(), "downloader_slots_changed") || !strings.Contains(r.Body.String(), "user_status_changed") {
		t.Fatal(r.Code, r.Body.String())
	}
}

func TestE04NewTokenDefaultsAndLegacyCompatibility(t *testing.T) {
	s, _, mux := setup(t)
	user, browser, csrf := login(t, s, mux, "token-scope-user", "user")
	response := request(mux, "POST", "/api/v1/tokens", `{"label":"read-narrow","scopes":["read"]}`, browser, map[string]string{"X-CSRF-Token": csrf})
	var token struct{ ID, Token string }
	if response.Code != 201 || json.Unmarshal(response.Body.Bytes(), &token) != nil || token.Token == "" || response.Header().Get("Cache-Control") != "no-store" {
		t.Fatal(response.Code, response.Body.String())
	}
	heads := map[string]string{"Authorization": "Bearer " + token.Token}
	if r := request(mux, "GET", "/api/v1/downloaders", "", nil, heads); r.Code != 200 {
		t.Fatal(r.Code, r.Body.String())
	}
	if r := request(mux, "POST", "/api/v1/tasks", `{}`, nil, heads); r.Code != 403 || !strings.Contains(r.Body.String(), "token_scope") {
		t.Fatal(r.Code, r.Body.String())
	}
	if r := request(mux, "GET", "/api/v1/tokens", "", browser, nil); r.Code != 200 || strings.Contains(r.Body.String(), token.Token) || !strings.Contains(r.Body.String(), user.ID) {
		t.Fatal(r.Code, r.Body.String())
	}
	if r := request(mux, "DELETE", "/api/v1/tokens/"+token.ID, "", browser, map[string]string{"X-CSRF-Token": csrf}); r.Code != 204 {
		t.Fatal(r.Code, r.Body.String())
	}
	if r := request(mux, "GET", "/api/v1/downloaders", "", nil, heads); r.Code != 401 {
		t.Fatal(r.Code, r.Body.String())
	}
}
