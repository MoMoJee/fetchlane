package surge

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MoMoJee/fetchlane/internal/downloaders"
)

func TestV0131ContractLateSubmitAndFinalizedArtifact(t *testing.T) {
	const id = "0123456789abcdef0123456789abcdef"
	payload := []byte("surge fixture payload")
	digest := fmt.Sprintf("%x", sha256.Sum256(payload))
	var state atomic.Value
	state.Store("missing")
	var count atomic.Int32
	var fence, privateReadiness, badPath atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/readyz" {
			if r.Header.Get("Authorization") != "" {
				t.Error("Surge token reached readiness endpoint")
			}
			if privateReadiness.Load() {
				w.WriteHeader(503)
			}
			return
		}
		if r.Header.Get("Authorization") != "Bearer fixture" {
			t.Error("missing Surge bearer token")
		}
		if r.URL.Path != "/capabilities" && r.URL.Path != "/list" && r.URL.Query().Get("id") != id {
			t.Error("missing attempt identity")
		}
		switch r.URL.Path {
		case "/list":
			fmt.Fprint(w, "null")
		case "/capabilities":
			fmt.Fprint(w, `{"schema_version":1,"features":{"finalized_results":true,"artifact_sha256":true,"destination_policy":true}}`)
		case "/download":
			count.Add(1)
			var body struct {
				URL, Path, Filename string
				Workers             int
				Approval            bool `json:"skip_approval"`
				Duplicate           bool `json:"skip_duplicate_warning"`
				ExplicitPath        bool `json:"is_explicit_category"`
				Artifact            artifact
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil || !fence.Load() || r.Method != "POST" ||
				body.URL != "https://8.8.8.8/example.bin" || body.Path != "/staging/"+id || body.Filename != "example.bin" ||
				!body.Approval || !body.Duplicate || !body.ExplicitPath || body.Workers != 3 || body.Artifact.OnExists != "fail" || body.Artifact.ExpectedSHA256 != digest {
				t.Errorf("unexpected Surge request %+v (%v)", body, err)
			}
			w.WriteHeader(504)
		case "/download/result":
			w.Header().Set(resultVersion, "1")
			status := state.Load().(string)
			if status == "missing" {
				w.WriteHeader(404)
				return
			}
			dest := "/staging/" + id + "/example.bin"
			if badPath.Load() {
				dest = "/elsewhere/example.bin"
			}
			r := result{ID: id, Status: status, Filename: "example.bin", DestPath: dest, Bytes: int64(len(payload)), Total: int64(len(payload)),
				Artifact: artifact{Verification: "verified", ExpectedSHA256: digest, SHA256: digest}}
			_ = json.NewEncoder(w).Encode(r)
		case "/resume":
			if r.Method != "POST" || state.Load() != "paused" {
				t.Error("wrong resume request")
			}
			state.Store("downloading")
		case "/delete":
			if r.Method != "POST" {
				t.Error("wrong removal method")
			}
			state.Store("missing")
		default:
			t.Errorf("unexpected endpoint %s", r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	defer server.Close()
	client, err := NewClient(server.URL, "fixture", server.URL+"/readyz")
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	client.checkHealth(ctx)
	if !client.Ready() {
		t.Fatal("valid capabilities and readiness rejected")
	}
	a := Adapter{Client: client, LocalRoot: t.TempDir(), RemoteRoot: "/staging", Workers: 3}
	attempt := downloaders.Attempt{ID: id, Folder: id, Source: downloaders.Source{Kind: "url", URL: "https://8.8.8.8/example.bin"},
		Options:      map[string]json.RawMessage{"expected_sha256": json.RawMessage(`"` + strings.ToUpper(digest) + `"`)},
		BeforeSubmit: func(context.Context) error { fence.Store(true); return nil }}
	if _, err := a.Submit(ctx, attempt); err != statusError(504) {
		t.Fatalf("ambiguous enqueue: %v", err)
	}
	if _, err := a.Reconcile(ctx, attempt); !errors.Is(err, downloaders.ErrJobMissing) {
		t.Fatalf("expected absent before late enqueue: %v", err)
	}
	for _, status := range []string{"queued", "downloading", "verifying", "finalizing", "paused"} {
		state.Store(status)
		o, err := a.Reconcile(ctx, attempt)
		if err != nil || o.Phase != "running" || o.NativeState != status || o.JobID != id {
			t.Fatalf("status %s: %+v %v", status, o, err)
		}
	}
	if err := a.Resume(ctx, id); err != nil || state.Load() != "downloading" {
		t.Fatalf("could not resume owned job: %v", err)
	}
	state.Store("error")
	if got, err := a.Query(ctx, id); got.Phase != "failed" || err == nil {
		t.Fatalf("native failure %+v %v", got, err)
	}
	state.Store("completed")
	file := filepath.Join(a.LocalRoot, id, "example.bin")
	if err := os.WriteFile(file, payload, 0600); err != nil {
		t.Fatal(err)
	}
	out, err := a.Outputs(ctx, attempt, id)
	if err != nil || len(out) != 1 || out[0].SHA256 != digest || out[0].Size != int64(len(payload)) || !out[0].ExactSize {
		t.Fatalf("finalized output %+v %v", out, err)
	}
	badPath.Store(true)
	if _, err := a.Outputs(ctx, attempt, id); !errors.Is(err, downloaders.ErrInvalidOutput) {
		t.Fatalf("unsafe path accepted: %v", err)
	}
	badPath.Store(false)
	if err := os.WriteFile(file, []byte("wrong size"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Outputs(ctx, attempt, id); !errors.Is(err, downloaders.ErrInvalidOutput) {
		t.Fatalf("incorrect bytes accepted: %v", err)
	}
	if err := a.CleanupAttempt(ctx, id); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(file); err != nil {
		t.Fatal("provider record removal touched the owned local file", err)
	}
	privateReadiness.Store(true)
	client.checkHealth(ctx)
	if _, err := a.Submit(ctx, attempt); err == nil || client.Ready() || count.Load() != 1 {
		t.Fatal("unready proxy dispatched a new job")
	}
	client.readyUntil.Store(time.Now().Add(-time.Second).UnixNano())
	if client.Ready() {
		t.Fatal("expired readiness was accepted")
	}
}

func TestSourceAndManagementBoundaries(t *testing.T) {
	var attempts int
	for _, target := range []string{"ftp://example.com/a", "http://127.0.0.1/a", "http://127.1/", "http://2130706433/", "http://0x7f000001/", "http://[::ffff:127.0.0.1]/a", "http://[fe80::1%25eth0]/", "https://169.254.169.254/", "https://100.64.0.1/", "http://8.8.8.8:8080/a", "http://8.8.8.8/a.torrent", "https://8.8.8.8/a,http://127.0.0.1/", "http://user:pass@example.com/a", "https://host.internal/a", "https://example.org/a#fragment"} {
		lookup := func(context.Context, string, string) ([]netip.Addr, error) { attempts++; return nil, nil }
		if err := checkSource(t.Context(), downloaders.Source{Kind: "url", URL: target}, lookup); err == nil {
			t.Errorf("accepted %s", target)
		}
	}
	if attempts != 0 {
		t.Fatalf("%d rejected inputs reached DNS", attempts)
	}
	lookup := func(_ context.Context, _, host string) ([]netip.Addr, error) {
		if host != "example.org." {
			t.Errorf("expected absolute DNS query, got %s", host)
		}
		return []netip.Addr{netip.MustParseAddr("8.8.8.8"), netip.MustParseAddr("192.168.1.1")}, nil
	}
	if err := checkSource(t.Context(), downloaders.Source{Kind: "url", URL: "https://example.org/"}, lookup); err == nil {
		t.Fatal("mixed public and private answers accepted")
	}
	if ManagementURL("http://example.org") || ManagementURL("https://user@control.example.org") || ManagementURL("http://127.0.0.1?token=abc") || !ManagementURL("http://[::1]:1234") {
		t.Fatal("unexpected management URL policy")
	}
	if conn, err := DialPublic(t.Context(), "tcp", "127.0.0.1:80"); err == nil {
		conn.Close()
		t.Fatal("direct HEAD dialed a private endpoint")
	}
}

func TestControlDoesNotFollowRedirect(t *testing.T) {
	var redirected atomic.Bool
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { redirected.Store(true) }))
	defer other.Close()
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL, http.StatusTemporaryRedirect)
	}))
	defer s.Close()
	client, err := NewClient(s.URL, "fixture", s.URL+"/readyz")
	if err != nil {
		t.Fatal(err)
	}
	client.checkHealth(t.Context())
	if client.Ready() || redirected.Load() {
		t.Fatal("control followed redirect or treated it as ready")
	}
}
