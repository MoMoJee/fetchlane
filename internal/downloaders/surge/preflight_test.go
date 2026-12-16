package surge

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/MoMoJee/fetchlane/internal/downloaders"
)

func TestPreflightRequiresOneOwnedFinalError(t *testing.T) {
	const id = "0123456789abcdef0123456789abcdef"
	const uuid = "eaae496d-9a25-45db-8841-7ae74a4b18d0"
	const source = "https://example.org/get?filename=sample.bin"
	const dest = "/staging/" + id + "/sample.bin"
	attempt := downloaders.Attempt{ID: id, Folder: id, Source: downloaders.Source{Kind: "url", URL: source}}
	for _, tc := range []string{"confirmed", "different source", "sibling", "nested", "dot segments", "ambiguous", "bad UUID", "active", "nonzero bytes", "result moved", "result active", "wrong result ID", "unversioned", "conflict", "unavailable", "late enqueue"} {
		t.Run(tc, func(t *testing.T) {
			row := map[string]any{"id": uuid, "status": "error", "dest_path": dest, "filename": "sample.bin", "url": source}
			other := map[string]any{"id": "5036e1e6-0123-4567-8901-012345678900", "status": "error", "dest_path": "/staging/" + id + "-other/sample.bin", "filename": "sample.bin", "url": source, "error": strings.Repeat("x", 70<<10)}
			final := result{ID: uuid, Status: "error", DestPath: dest, Filename: "sample.bin"}
			switch tc {
			case "different source":
				row["url"] = source + "2"
			case "sibling":
				row["dest_path"] = other["dest_path"]
			case "nested":
				row["dest_path"] = "/staging/" + id + "/foo/sample.bin"
			case "dot segments":
				row["dest_path"] = "/staging/" + id + "/../sample.bin"
			case "ambiguous":
				other["dest_path"] = dest
			case "bad UUID":
				row["id"] = strings.Repeat("1", 36)
			case "active":
				row["status"] = "queued"
			case "nonzero bytes":
				final.Bytes = 1
			case "result moved":
				final.DestPath = "/elsewhere/sample.bin"
			case "result active":
				final.Status = "downloading"
			case "wrong result ID":
				final.ID = id
			}
			var lookups atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != "GET" || r.Header.Get("Authorization") != "Bearer fixture" {
					t.Errorf("unexpected control mutation or authentication: %s", r.URL)
					w.WriteHeader(400)
					return
				}
				switch r.URL.Path {
				case "/list":
					_ = json.NewEncoder(w).Encode([]any{other, row})
				case "/download/result":
					w.Header().Set(resultVersion, "1")
					switch r.URL.Query().Get("id") {
					case id:
						if lookups.Add(1) > 1 && tc == "late enqueue" {
							_ = json.NewEncoder(w).Encode(result{ID: id, Status: "queued"})
							return
						}
						w.WriteHeader(404)
					case uuid:
						switch tc {
						case "unversioned":
							w.Header().Del(resultVersion)
						case "conflict":
							w.WriteHeader(409)
							return
						case "unavailable":
							w.WriteHeader(503)
							return
						}
						_ = json.NewEncoder(w).Encode(final)
					default:
						t.Error("unowned lookup")
						w.WriteHeader(400)
					}
				default:
					t.Error("unexpected route")
					w.WriteHeader(400)
				}
			}))
			defer server.Close()
			client, err := NewClient(server.URL, "fixture", server.URL+"/ready")
			if err != nil {
				t.Fatal(err)
			}
			a := Adapter{Client: client, RemoteRoot: "/staging"}
			ctx := t.Context()
			got, err := a.Reconcile(ctx, attempt)
			switch tc {
			case "confirmed":
				if err == nil || got.JobID != uuid || got.Phase != "failed" || strings.Contains(fmt.Sprint(err), source) {
					t.Fatal(got, err)
				}
			case "late enqueue":
				if err != nil || got.JobID != id || got.Phase != "running" {
					t.Fatal(got, err)
				}
			default:
				if err == nil || got.JobID != "" || got.Phase != "" {
					t.Fatalf("adopted unconfirmed record: %+v %v", got, err)
				}
			}
			if a.Cancel(ctx, uuid) == nil || a.Resume(ctx, uuid) == nil {
				t.Fatal("bare UUID authorized a mutation")
			}
			if tc == "result moved" || tc == "result active" || tc == "late enqueue" || tc == "conflict" {
				if err := a.CleanupJob(ctx, id, uuid); err == nil {
					t.Fatal("unsafe cleanup accepted")
				}
			}
		})
	}
}
