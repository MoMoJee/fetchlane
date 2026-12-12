package tasks

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

func TestTaskSubmissionKeepsBaiduURLAndProtectsOwnerData(t *testing.T) {
	s, adapter, _ := setup(t)
	s.Engines[0].Kinds = []string{"baidu_share"}
	s.Engines[0].Capability.Protocols = []string{"baidu_share"}
	s.Engines[0].Adapter = adapter
	mux := http.NewServeMux()
	s.Identity.Register(mux, nil)
	s.Register(mux)
	owner, browser, csrf := login(t, s, mux, "log-owner", "user")
	_, outsider, _ := login(t, s, mux, "log-outsider", "user")
	_, admin, _ := login(t, s, mux, "log-admin", "admin")
	link := "https://pan.baidu.com/s/example?pwd=Ab12&share_token=fixture-only"
	input := `{"source":{"kind":"baidu_share","url":"` + link + `"},"selection":{"mode":"manual","downloader_id":"baidu"}}`
	headers := map[string]string{"X-CSRF-Token": csrf, "Idempotency-Key": "share"}
	result := request(mux, "POST", "/api/v1/tasks", input, browser, headers)
	var task Task
	if result.Code != 202 || json.Unmarshal(result.Body.Bytes(), &task) != nil || task.ID == "" {
		t.Fatal(result.Code, result.Body.String())
	}
	var raw []byte
	if err := s.DB.QueryRow(`SELECT source_json FROM tasks WHERE id=?`, task.ID).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var source struct {
		ExtractionCode string `json:"extraction_code"`
	}
	if err := json.Unmarshal(raw, &source); err != nil || source.ExtractionCode != "Ab12" {
		t.Fatal(string(raw), err)
	}
	path := "/api/v1/tasks/" + task.ID
	detail := request(mux, "GET", path, "", browser, nil)
	var response struct {
		Submission taskSubmission `json:"submission"`
	}
	if err := json.Unmarshal(detail.Body.Bytes(), &response); err != nil || detail.Code != 200 || response.Submission.URL != link || !response.Submission.HasExtractionCode || response.Submission.RequestedBackend != "baidu" || detail.Header().Get("Cache-Control") != "no-store" {
		t.Fatal(detail.Code, detail.Body.String(), err)
	}
	for _, listPath := range []string{"/api/v1/tasks", "/api/v1/admin/tasks/" + task.ID} {
		cookie := browser
		if strings.Contains(listPath, "/admin/") {
			cookie = admin
		}
		list := request(mux, "GET", listPath, "", cookie, nil)
		if list.Code != 200 || strings.Contains(list.Body.String(), "fixture-only") || strings.Contains(list.Body.String(), "Ab12") {
			t.Fatal(list.Code, list.Body.String())
		}
	}
	if w := request(mux, "GET", path, "", outsider, nil); w.Code != 404 {
		t.Fatal(w.Code, w.Body.String())
	}
	if w := request(mux, "POST", "/api/v1/tasks", strings.Replace(input, `"kind":"baidu_share"`, `"kind":"baidu_share","extraction_code":"bad1"`, 1), browser, headers); w.Code != 422 || !strings.Contains(w.Body.String(), "baidu_code_conflict") {
		t.Fatal(w.Code, w.Body.String())
	}
	if w := request(mux, "POST", "/api/v1/tasks", input, browser, headers); w.Code != 202 || !strings.Contains(w.Body.String(), task.ID) {
		t.Fatal(w.Code, w.Body.String())
	}
	if record, err := s.taskSubmission(context.Background(), owner.ID, task.ID, false); err != nil || !record.SourcePrivate || record.URL != "" {
		t.Fatal(record, err)
	}
}

func TestLiveDownloadsDistinguishesIdleFromMissingAndStale(t *testing.T) {
	s, _, mux := setup(t)
	user, _, _ := login(t, s, mux, "rate-user", "user")
	ctx := context.Background()
	idle, _, err := s.liveDownloads(ctx)
	if err != nil || idle.Speed == nil || *idle.Speed != 0 {
		t.Fatal(idle, err)
	}
	fresh := queueReleaseTask(t, s, user.ID, "fresh-rate", "fixture")
	stale := queueReleaseTask(t, s, user.ID, "stale-rate", "fixture")
	if _, err := s.DB.Exec(`UPDATE tasks SET state='running',backend='fixture',speed_bps=1024,sample_at=unixepoch()-16 WHERE id IN (?,?)`, fresh.id, stale.id); err != nil {
		t.Fatal(err)
	}
	missing, _, err := s.liveDownloads(ctx)
	if err != nil || missing.Speed != nil || missing.Downloading != 2 || missing.Sampled != 0 {
		t.Fatal(missing, err)
	}
	if _, err := s.DB.Exec(`UPDATE tasks SET sample_at=unixepoch() WHERE id=?`, fresh.id); err != nil {
		t.Fatal(err)
	}
	partial, engines, err := s.liveDownloads(ctx)
	if err != nil || partial.Sampled != 1 || partial.Speed == nil || *partial.Speed != 1024 || engines["fixture"].Downloading != 2 {
		t.Fatal(partial, engines, err)
	}
}
