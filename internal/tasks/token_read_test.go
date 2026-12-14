package tasks

import (
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"
)

func TestPersonalTokenReadScopes(t *testing.T) {
	s, _, mux := setup(t)
	owner, browser, csrf := login(t, s, mux, "reader", "user")
	_, other, otherCSRF := login(t, s, mux, "second", "user")
	type issued struct{ ID, Token string }
	issue := func(cookie *http.Cookie, key, label string, scopes ...string) issued {
		t.Helper()
		input, _ := json.Marshal(map[string]any{"label": label, "scopes": scopes})
		w := request(mux, "POST", "/api/v1/tokens", string(input), cookie, map[string]string{"X-CSRF-Token": key})
		var result issued
		if w.Code != 201 || json.Unmarshal(w.Body.Bytes(), &result) != nil || result.Token == "" {
			t.Fatalf("issue %s: %d", label, w.Code)
		}
		return result
	}
	auth := func(token issued) map[string]string {
		return map[string]string{"Authorization": "Bearer " + token.Token}
	}
	all := []string{"read", "submit", "archives", "cancel", "delete", "source:read", "tokens:read"}
	full := issue(browser, csrf, "full", all...)
	sources := issue(browser, csrf, "sources", "read", "source:read")
	metadata := issue(browser, csrf, "metadata", "tokens:read")
	defaults := issue(browser, csrf, "defaults")
	legacy := issue(browser, csrf, "legacy")
	outsider := issue(other, otherCSRF, "other-account", all...)
	if _, err := s.DB.Exec(`UPDATE api_tokens SET scopes=NULL WHERE id=?`, legacy.ID); err != nil {
		t.Fatal(err)
	}
	const tokens = "/api/v1/tokens"
	for _, token := range []issued{metadata, full} {
		w := request(mux, "GET", tokens, "", nil, auth(token))
		var list struct{ Items []tokenMetadata }
		if w.Code != 200 || w.Header().Get("Cache-Control") != "no-store" || json.Unmarshal(w.Body.Bytes(), &list) != nil || len(list.Items) != 5 {
			t.Fatalf("list status %d, count %d", w.Code, len(list.Items))
		}
		for _, record := range list.Items {
			if record.ID == outsider.ID || record.Expires <= record.Created || record.IssuedBy == nil || *record.IssuedBy != owner.ID {
				t.Fatal("unexpected personal metadata")
			}
			if record.ID == full.ID && !slices.Equal(record.Scopes, all) {
				t.Fatal(record.Scopes)
			}
			if record.ID == defaults.ID && !slices.Equal(record.Scopes, []string{"submit", "read"}) {
				t.Fatal(record.Scopes)
			}
		}
		if strings.Contains(w.Body.String(), full.Token) || strings.Contains(w.Body.String(), `"token":`) || strings.Contains(w.Body.String(), `"digest":`) {
			t.Fatal("unexpected secret in metadata")
		}
	}
	for _, token := range []issued{defaults, legacy, sources} {
		if w := request(mux, "GET", tokens, "", nil, auth(token)); w.Code != 403 {
			t.Fatal("list", w.Code)
		}
	}
	for _, method := range []string{"POST", "DELETE"} {
		path := tokens
		if method == "DELETE" {
			path += "/" + full.ID
		}
		if w := request(mux, method, path, `{"label":"new"}`, nil, auth(full)); w.Code != 403 || !strings.Contains(w.Body.String(), "session_required") {
			t.Fatal(method, w.Code)
		}
	}
	if w := request(mux, "POST", tokens, `{"label":"invalid","scopes":["source:read"]}`, browser, map[string]string{"X-CSRF-Token": csrf}); w.Code != 422 {
		t.Fatal(w.Code)
	}
	create := request(mux, "POST", "/api/v1/tasks", `{"source":{"kind":"url","url":"https://example.org/file"},"selection":{"mode":"smart"}}`, nil, map[string]string{"Authorization": "Bearer " + full.Token, "Idempotency-Key": "source"})
	var task Task
	if create.Code != 202 || json.Unmarshal(create.Body.Bytes(), &task) != nil {
		t.Fatal(create.Code)
	}
	path := "/api/v1/tasks/" + task.ID
	for _, tc := range []struct {
		token  issued
		status int
	}{{outsider, 404}, {metadata, 403}} {
		if w := request(mux, "GET", path, "", nil, auth(tc.token)); w.Code != tc.status {
			t.Fatal(w.Code)
		}
	}
	for _, tc := range []struct{ source, field, want string }{
		{`{"kind":"url","url":"https://example.org/file?sig=example"}`, "url", "https://example.org/file?sig=example"},
		{`{"kind":"url","url":"magnet:?xt=urn:btih:example"}`, "url", "magnet:?xt=urn:btih:example"},
		{`{"kind":"torrent_url","url":"https://example.org/a.torrent"}`, "url", "https://example.org/a.torrent"},
		{`{"kind":"baidu_share","url":"https://pan.baidu.com/s/example","original_url":"https://pan.baidu.com/s/example?pwd=Ab12","extraction_code":"Ab12"}`, "url", "https://pan.baidu.com/s/example?pwd=Ab12"},
		{`{"kind":"baidu_path","path":"/sample/file"}`, "path", "/sample/file"},
		{`{"kind":"baidu_file_id","file_id":"123456789"}`, "file_id", "123456789"},
		{`{"kind":"torrent_file","name":"example.torrent","torrent":"AQID"}`, "name", "example.torrent"},
	} {
		if _, err := s.DB.Exec(`UPDATE tasks SET source_json=? WHERE id=?`, []byte(tc.source), task.ID); err != nil {
			t.Fatal(err)
		}
		for _, token := range []issued{sources, full, defaults, legacy} {
			w := request(mux, "GET", path, "", nil, auth(token))
			var detail struct{ Submission map[string]any }
			if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &detail) != nil || w.Header().Get("Cache-Control") != "no-store" {
				t.Fatal(tc.field, w.Code)
			}
			data := detail.Submission
			if data["torrent"] != nil || data["extraction_code"] != nil {
				t.Fatal("unexpected source fields")
			}
			if token == sources || token == full {
				if data[tc.field] != tc.want || data["source_private"] == true {
					t.Fatal("missing", tc.field)
				}
			} else if data[tc.field] != nil || data["source_private"] != true {
				t.Fatal("expected private", tc.field)
			}
		}
	}
}
