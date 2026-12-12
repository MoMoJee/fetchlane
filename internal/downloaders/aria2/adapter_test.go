package aria2

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/MoMoJee/fetchlane/internal/downloaders"
)

func TestE08RPCOptionMapping(t *testing.T) {
	id := hex.EncodeToString(make([]byte, 16))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Method string
			Params []json.RawMessage
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			w.WriteHeader(400)
			return
		}
		if req.Method != "aria2.addUri" || len(req.Params) != 3 {
			t.Error(req)
			w.WriteHeader(400)
			return
		}
		var opts map[string]string
		if err := json.Unmarshal(req.Params[2], &opts); err != nil {
			t.Error(err)
		}
		for k, v := range map[string]string{"split": "8", "max-connection-per-server": "4", "continue": "false", "max-download-limit": "0", "dir": "/fixture/" + id} {
			if opts[k] != v {
				t.Errorf("%s got %q want %q", k, opts[k], v)
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"result": id[:16]})
	}))
	defer srv.Close()
	a, err := New(srv.URL, "fixture-secret", "/fixture")
	if err != nil {
		t.Fatal(err)
	}
	source := downloaders.Source{Kind: "url", URL: "https://example.invalid/file"}
	var opts map[string]json.RawMessage
	_ = json.Unmarshal([]byte(`{"split":8,"connections_per_server":4,"resume":false,"max_download_bytes_per_second":0}`), &opts)
	if _, err := a.Submit(context.Background(), downloaders.Attempt{ID: id, Folder: id, Source: source, Options: opts}); err != nil {
		t.Fatal(err)
	}
	opts["dir"] = json.RawMessage(`"/other"`)
	if _, err := a.Submit(context.Background(), downloaders.Attempt{ID: id, Folder: id, Source: source, Options: opts}); err == nil {
		t.Fatal("arbitrary RPC option accepted")
	}
}
