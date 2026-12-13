package tasks

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/MoMoJee/fetchlane/internal/downloaders"
	"github.com/MoMoJee/fetchlane/internal/downloaders/aria2"
)

func TestE09SmartPrefersEligibleXunleiAndPreservesManualSelection(t *testing.T) {
	s, f, mux := setup(t)
	s.Engines = []Engine{
		{ID: "aria2", Kinds: []string{"url"}, Slots: 8, Adapter: f, Capability: aria2.Capability()},
		{ID: "xunlei", Kinds: []string{"url"}, Slots: 1, Adapter: f, Capability: downloaders.URLCapability()},
	}
	user, _, _ := login(t, s, mux, "priority-engine-user", "user")
	ctx := context.Background()
	s.UserMaxRunning = 5
	queue := func(key, selection, options string) work {
		t.Helper()
		var input createInput
		if err := json.Unmarshal([]byte(`{"source":{"kind":"url","url":"https://example.invalid/file"},"selection":`+selection+`,"options":`+options+`}`), &input); err != nil {
			t.Fatal(err)
		}
		task, err := s.create(ctx, user.ID, key, input)
		if err != nil {
			t.Fatal(err)
		}
		return releasePending(t, s, task.ID)
	}
	for _, step := range []struct{ key, selection, options, backend, wait string }{
		{"with-split", `{"mode":"smart"}`, `{"split":4}`, "aria2", ""},
		{"manual-aria2", `{"mode":"manual","downloader_id":"aria2"}`, `{}`, "aria2", ""},
		{"priority-first", `{"mode":"smart"}`, `{}`, "xunlei", ""},
		{"priority-fallback", `{"mode":"smart"}`, `{}`, "aria2", ""},
		{"manual-no-switch", `{"mode":"manual","downloader_id":"xunlei"}`, `{}`, "", "downloader_capacity"},
	} {
		item := queue(step.key, step.selection, step.options)
		checkReleaseReservation(t, s, &item, step.wait)
		if item.backend != step.backend {
			t.Fatalf("%s selected %s, want %s", step.key, item.backend, step.backend)
		}
	}
}

func TestE11Aria2UnsubmittedDispatchRequeuesWithoutResubmittingUnconfirmedWork(t *testing.T) {
	s, f, _ := setup(t)
	s.Engines[1].ID = "aria2"
	ctx := context.Background()
	user, err := s.Identity.CreateLocal(ctx, "aria-fence-user", "fixture-password", "user")
	if err != nil {
		t.Fatal(err)
	}
	item := queueReleaseTask(t, s, user.ID, "aria-fence", "aria2")
	checkReleaseReservation(t, s, &item, "")
	if err := s.process(ctx, releasePending(t, s, item.id)); err != nil {
		t.Fatal(err)
	}
	item = releasePending(t, s, item.id)
	if item.state != "queued" || item.backend != "" || f.submitted != 0 {
		t.Fatalf("unstarted attempt was not recovered: %+v", item)
	}
	checkReleaseReservation(t, s, &item, "")
	if _, err := s.DB.Exec(`UPDATE tasks SET submit_started=1 WHERE id=?`, item.id); err != nil {
		t.Fatal(err)
	}
	if err := s.process(ctx, releasePending(t, s, item.id)); err != nil {
		t.Fatal(err)
	}
	item = releasePending(t, s, item.id)
	if item.state != "finalizing" || item.job != item.attempt || f.submitted != 0 {
		t.Fatalf("unconfirmed attempt was not reconciled: %+v", item)
	}
}

func TestE06FilePagingAndTaskFilterKeepOtherOwnersHidden(t *testing.T) {
	s, _, mux := setup(t)
	owner, browser, _ := login(t, s, mux, "file-pages-owner", "user")
	other, _, _ := login(t, s, mux, "file-pages-other", "user")
	first := queueReleaseTask(t, s, owner.ID, "file-pages-first", "fixture")
	second := queueReleaseTask(t, s, owner.ID, "file-pages-second", "fixture")
	private := queueReleaseTask(t, s, other.ID, "file-pages-private", "fixture")
	for i := range 104 {
		item := first
		if i == 102 {
			item = second
		}
		if i == 103 {
			item = private
		}
		id := fmt.Sprintf("%032x", i)
		var archive any
		if i == 101 {
			archive = "fixture-zip"
		}
		if _, err := s.DB.Exec(`INSERT INTO files(id,owner_id,task_id,name,relative_path,bytes,sha256,created_at,last_access,archive_id) VALUES(?,?,?,?,?,1,'fixture',1,1,?)`, id, item.owner, item.id, id, id, archive); err != nil {
			t.Fatal(err)
		}
	}
	list := func(path string, count int) string {
		t.Helper()
		response := request(mux, http.MethodGet, path, "", browser, nil)
		var page struct {
			Items []fileEntry
			Next  string `json:"next_cursor"`
		}
		if response.Code != 200 || json.Unmarshal(response.Body.Bytes(), &page) != nil || len(page.Items) != count {
			t.Fatalf("%s returned %d and %d entries, expected %d", path, response.Code, len(page.Items), count)
		}
		for _, file := range page.Items {
			if file.TaskID == private.id {
				t.Fatal("listed a private file")
			}
		}
		return page.Next
	}
	path := "/api/v1/files?task_id=" + first.id
	cursor := list(path, 100)
	if cursor == "" {
		t.Fatal("missing next cursor")
	}
	if _, err := s.DB.Exec(`DELETE FROM files WHERE id=?`, strings.Split(cursor, ".")[1]); err != nil {
		t.Fatal(err)
	}
	if list(path+"&cursor="+cursor, 1) != "" {
		t.Fatal("unexpected third page")
	}
	list("/api/v1/files?task_id="+private.id, 0)
	response := request(mux, http.MethodGet, "/api/v1/files?cursor=bad", "", browser, nil)
	if response.Code != 400 {
		t.Fatal(response.Code)
	}
}

func TestE17Aria2DiagnosticRetainsNumericOrStringCode(t *testing.T) {
	for _, rawCode := range []string{`-310`, `"29"`, `9007199254740993`} {
		t.Run(rawCode, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				fmt.Fprintf(w, `{"result":{"gid":"sample","status":"error","errorCode":%s,"errorMessage":"native failure"}}`, rawCode)
			}))
			defer server.Close()
			adapter, err := aria2.New(server.URL, "fixture-secret", "/scratch")
			if err != nil {
				t.Fatal(err)
			}
			status, err := adapter.Query(context.Background(), "sample")
			encoded := string(encodeDiagnostic(err, "sample-task"))
			if status.Phase != "failed" || !strings.Contains(encoded, `"code":`+rawCode) || !strings.Contains(encoded, `"raw_message":"native failure"`) {
				t.Fatalf("%+v: %s", status, encoded)
			}
		})
	}
}

func TestE09SmartUsesMeasuredRateAndRecentNativeFailures(t *testing.T) {
	for _, scenario := range []struct {
		name          string
		ariaBytes     int64
		failures      int
		failureReason string
		want          string
	}{
		{"close", 12000, 0, "", "xunlei"},
		{"much faster", 16000, 0, "", "aria2"},
		{"one failure", 12000, 1, "", "xunlei"},
		{"two native failures", 8000, 2, "", "aria2"},
		{"budget failures do not count", 8000, 2, "ssd_budget", "xunlei"},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			s, f, _ := setup(t)
			s.Engines = []Engine{
				{ID: "aria2", Kinds: []string{"url"}, Slots: 8, Adapter: f, Capability: aria2.Capability()},
				{ID: "xunlei", Kinds: []string{"url"}, Slots: 8, Adapter: f, Capability: downloaders.URLCapability()},
			}
			ctx := context.Background()
			user, err := s.Identity.CreateLocal(ctx, "rate-user", "fixture-password", "user")
			if err != nil {
				t.Fatal(err)
			}
			now := time.Now().Unix()
			seed := func(id, backend, state, reason string, bytes, finished int64) {
				t.Helper()
				_, err := s.DB.Exec(`INSERT INTO tasks(id,owner_id,source_json,attempt_id,state,backend,source_host,reason,result_bytes,created_at,updated_at,started_at,finished_at) VALUES(?,?,'{"kind":"url","url":"https://example.invalid/file"}',?,?,?,'example.invalid',?,?,?,?,?,?)`, id, user.ID, id, state, backend, reason, bytes, finished-10, finished, finished-10, finished)
				if err != nil {
					t.Fatal(err)
				}
			}
			seed("xunlei-ready", "xunlei", "ready", "", 10000, now-20)
			seed("aria2-ready", "aria2", "ready", "", scenario.ariaBytes, now-20)
			for i := range scenario.failures {
				seed(fmt.Sprintf("failure-%d", i), "xunlei", "failed", scenario.failureReason, 0, now-10+int64(i))
			}
			var input createInput
			_ = json.Unmarshal([]byte(`{"source":{"kind":"url","url":"https://example.invalid/file"},"selection":{"mode":"smart"}}`), &input)
			task, err := s.create(ctx, user.ID, "measured-scoring", input)
			if err != nil {
				t.Fatal(err)
			}
			item := releasePending(t, s, task.ID)
			checkReleaseReservation(t, s, &item, "")
			if item.backend != scenario.want {
				t.Fatalf("selected %s, want %s", item.backend, scenario.want)
			}
		})
	}
}

func TestE09PublicBTIgnoresHTTPAndSmallSamples(t *testing.T) {
	s, f, _ := setup(t)
	ctx := context.Background()
	s.Engines = []Engine{
		{ID: "aria2", Kinds: []string{"url", "torrent_url"}, Slots: 8, Adapter: f, Capability: aria2.Capability()},
		{ID: "xunlei", Kinds: []string{"url", "torrent_url"}, Slots: 8, Adapter: f, Capability: downloaders.Capability{Protocols: []string{"https", "magnet", "torrent_url"}}},
	}
	user, err := s.Identity.CreateLocal(ctx, "bt-rate-user", "fixture-password", "user")
	if err != nil {
		t.Fatal(err)
	}
	const hash = "a3b4136a174e30b121a6bb6ab75b577ea7eda5f3"
	const magnet = "magnet:?xt=urn:btih:" + hash
	const host = "example.invalid"
	now := time.Now()
	seed := func(id, backend, state, kind, link, derivedMagnet string, size int64, ago time.Duration) {
		t.Helper()
		raw, _ := json.Marshal(downloaders.Source{Kind: kind, URL: link})
		ended := now.Add(-ago).Unix()
		if _, err := s.DB.Exec(`INSERT INTO tasks(id,owner_id,source_json,attempt_id,state,backend,source_host,torrent_magnet,result_bytes,created_at,updated_at,started_at,finished_at) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?)`, id, user.ID, raw, id, state, backend, host, derivedMagnet, size, ended-1, ended, ended-1, ended); err != nil {
			t.Fatal(err)
		}
	}
	seed("https-fast", "aria2", "ready", "url", "https://"+host+"/small", "", 128<<20, 8*time.Second)
	seed("bt-small", "aria2", "ready", "url", magnet, "", 64<<20, 7*time.Second)
	seed("ftp-large", "aria2", "ready", "url", "ftp://"+host+"/large", "", 4<<30, 6*time.Second)
	seed("private-large", "aria2", "ready", "torrent_url", "https://"+host+"/private.torrent", "", 4<<30, 5*time.Second)
	seed("https-fail-one", "xunlei", "failed", "url", "https://"+host+"/small", "", 0, 4*time.Second)
	seed("https-fail-two", "xunlei", "failed", "url", "https://"+host+"/small", "", 0, 3*time.Second)
	source := downloaders.Source{Kind: "torrent_url", URL: "https://" + host + "/linux.torrent"}
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	got, err := newSelectionCohort(source, magnet, 4<<30).stats(ctx, tx, "aria2", "", now)
	tx.Rollback()
	if err != nil || got.rate != 0 || got.recent != 1 {
		t.Fatalf("BT stats: %+v %v", got, err)
	}
	// Even a faster measured public BT alternative should not preempt healthy Xunlei.
	seed("bt-large", "aria2", "ready", "url", magnet, "", 4<<30, 2*time.Second)
	reserve := func(key string, inputSource downloaders.Source, choice string, size int64, chosen, why string) {
		t.Helper()
		input := createInput{Source: inputSource}
		input.Selection.Mode = "smart"
		if choice != "" {
			input.Selection.Mode, input.Selection.Backend = "manual", choice
		}
		task, err := s.create(ctx, user.ID, key, input)
		if err != nil {
			t.Fatal(err)
		}
		if isTorrent(inputSource) {
			if _, err := s.DB.Exec(`UPDATE tasks SET torrent_magnet=?,source_bytes=? WHERE id=?`, magnet, size, task.ID); err != nil {
				t.Fatal(err)
			}
		}
		item := releasePending(t, s, task.ID)
		checkReleaseReservation(t, s, &item, "")
		var reason string
		err = s.DB.QueryRow(`SELECT selection_reason FROM tasks WHERE id=?`, item.id).Scan(&reason)
		if err != nil || item.backend != chosen || reason != why {
			t.Fatal(item.backend, reason, err)
		}
		if _, err := s.DB.Exec(`UPDATE tasks SET state='cancelled',reserved_bytes=0 WHERE id=?`, item.id); err != nil {
			t.Fatal(err)
		}
	}
	// The fixture stores only KiB/MiB sized files, while this reservation models a large torrent.
	s.SSDBytes, s.PersistentBytes, s.QuotaBytes = 8<<30, 8<<30, 8<<30
	reserve("public-torrent", source, "", 4<<30, "xunlei", "bt_xunlei_preferred")
	paste := downloaders.Source{Kind: "url", URL: magnet}
	reserve("pasted-magnet", paste, "", 0, "xunlei", "bt_xunlei_preferred")
	reserve("manual-aria", paste, "aria2", 0, "aria2", "manual")
	seed("bt-fail-one", "xunlei", "failed", "torrent_url", source.URL, magnet, 0, time.Second)
	seed("bt-fail-two", "xunlei", "failed", "url", magnet, "", 0, 0)
	reserve("degraded-torrent", source, "", 4<<30, "aria2", "measured_throughput")
}
