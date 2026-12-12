package aria2

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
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

func TestE08TorrentRPCFollowsOnlyItsOwnPayloadAndKeepsOriginalJob(t *testing.T) {
	const parent = "aaaaaaaaaaaaaaaa"
	const child = "bbbbbbbbbbbbbbbb"
	const folder = parent + parent
	var submitted, removed bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			_, _ = io.WriteString(w, "d4:infodee")
			return
		}
		var req struct {
			Method string
			Params []json.RawMessage
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			return
		}
		switch req.Method {
		case "aria2.addTorrent":
			var data string
			_ = json.Unmarshal(req.Params[1], &data)
			raw, _ := base64.StdEncoding.DecodeString(data)
			var options map[string]string
			_ = json.Unmarshal(req.Params[3], &options)
			if string(raw) != "d4:infodee" || options["dir"] != "/scratch/"+folder || options["seed-time"] != "0" {
				t.Errorf("unexpected torrent payload or options: %s %v", raw, options)
			}
			submitted = true
			fmt.Fprintf(w, `{"result":%q}`, parent)
		case "aria2.tellStatus":
			if string(req.Params[1]) == `"`+parent+`"` {
				fmt.Fprintf(w, `{"result":{"gid":%q,"status":"complete","followedBy":[%q]}}`, parent, child)
				return
			}
			state := "complete"
			if removed {
				state = "removed"
			}
			fmt.Fprintf(w, `{"result":{"gid":%q,"following":%q,"status":%q,"completedLength":"7","totalLength":"7","downloadSpeed":"0","files":[{"path":%q,"length":"7","selected":"true"}]}}`, child, parent, state, "/scratch/"+folder+"/directory/file.bin")
		case "aria2.remove":
			if string(req.Params[1]) != `"`+child+`"` {
				t.Error("cancel did not use payload ID")
			}
			removed = true
			fmt.Fprint(w, `{"result":"OK"}`)
		default:
			t.Errorf("unexpected method %s", req.Method)
		}
	}))
	defer server.Close()
	adapter, err := New(server.URL, "fixture-secret", "/scratch")
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	a := downloaders.Attempt{ID: folder, Folder: folder, Source: downloaders.Source{Kind: "torrent_url", URL: server.URL + "/source.torrent"}}
	if _, err := adapter.Submit(ctx, a); err != nil || !submitted {
		t.Fatal("seed was not submitted", err)
	}
	status, err := adapter.Query(ctx, parent)
	if err != nil || status.JobID != parent || status.Bytes != 7 || status.Speed == nil || *status.Speed != 0 {
		t.Fatal(status, err)
	}
	out, err := adapter.Outputs(ctx, a, parent)
	if err != nil || len(out) != 1 || out[0].RelativePath != folder+"/directory/file.bin" {
		t.Fatal(out, err)
	}
	if err := adapter.Cancel(ctx, parent); err != nil || !removed {
		t.Fatal(err)
	}
}
