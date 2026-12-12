package tasks

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/MoMoJee/fetchlane/internal/downloaders"
	"github.com/MoMoJee/fetchlane/internal/downloaders/aria2"
)

func TestE08LinkSyntaxAndProtocolSelection(t *testing.T) {
	thunder := "thunder://" + base64.StdEncoding.EncodeToString([]byte("AAhttps://host.lan/fileZZ"))
	for _, sample := range []struct {
		input, kind string
		valid       bool
	}{
		{"http://127.0.0.1:8400/owner-file", "url", true},
		{"https://[::1]/local.torrent?key=one", "torrent_url", true},
		{"ftp://ftp.host.lan/file", "url", true},
		{"sftp://host.example/file", "url", true},
		{"magnet:?xt=urn:btih:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "url", true},
		{"ed2k://|file|test.bin|123|aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa|/", "url", true},
		{thunder, "url", true},
		{"file:///etc/hosts", "url", false},
	} {
		source := normalizeSource(downloaders.Source{Kind: "url", URL: sample.input})
		if source.Kind != sample.kind || validateSource(source) != sample.valid {
			t.Fatalf("%s yielded %+v", sample.input, source)
		}
	}
	if !aria2.Capability().Accepts(downloaders.Source{Kind: "torrent_file"}) || aria2.Capability().Accepts(downloaders.Source{Kind: "url", URL: thunder}) {
		t.Fatal("torrent and native thunder were not separated")
	}
}

func TestE06MultiFilePublishAndSymlinkBoundary(t *testing.T) {
	s, _, _ := setup(t)
	ctx := context.Background()
	user, err := s.Identity.CreateLocal(ctx, "multiple-file-user", "fixture-password", "user")
	if err != nil {
		t.Fatal(err)
	}
	w := queueReleaseTask(t, s, user.ID, "multi-payload", "fixture")
	checkReleaseReservation(t, s, &w, "")
	if err := s.observe(ctx, w, downloaders.Observation{JobID: w.attempt, Phase: "complete"}, nil); err != nil {
		t.Fatal(err)
	}
	w = releasePending(t, s, w.id)
	private := filepath.Join(s.SSD, w.attempt)
	for _, dir := range []string{"first", "second"} {
		if err := os.MkdirAll(filepath.Join(private, dir), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(private, dir, "same.bin"), []byte(dir), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(s.SSD, "nearby"), []byte("not owned"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(s.SSD, filepath.Join(private, "escape")); err == nil {
		if err := s.deliver(ctx, w, []downloaders.Output{{RelativePath: w.attempt + "/escape/nearby"}}); err == nil {
			t.Fatal("delivery accepted a path outside the attempt")
		}
		var count int
		if err := s.DB.QueryRow(`SELECT count(*) FROM files WHERE task_id=?`, w.id).Scan(&count); err != nil || count != 0 {
			t.Fatal("escaped attempt directory", count, err)
		}
	}
	outputs := []downloaders.Output{{RelativePath: w.attempt + "/first/same.bin", Size: 5}, {RelativePath: w.attempt + "/second/same.bin", Size: 6}}
	if err := s.deliver(ctx, w, outputs); err != nil {
		t.Fatal(err)
	}
	for _, out := range outputs {
		var name string
		var size int64
		if err := s.DB.QueryRow(`SELECT name,bytes FROM files WHERE owner_id=? AND relative_path=?`, user.ID, filepath.FromSlash(out.RelativePath)).Scan(&name, &size); err != nil || size != out.Size {
			t.Fatal(out, name, size, err)
		}
	}
	if err := s.cleanupStaleAttempts(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(private); !os.IsNotExist(err) {
		t.Fatal("nested staging was not reclaimed", err)
	}
	if _, err := os.Stat(filepath.Join(s.Persistent, w.attempt, "first", "same.bin")); err != nil {
		t.Fatal("published output was removed", err)
	}
}

func TestE08PausedNativeTaskAllowsCancelThenRetry(t *testing.T) {
	s, _, mux := setup(t)
	user, browser, _ := login(t, s, mux, "paused-user", "user")
	item := queueReleaseTask(t, s, user.ID, "paused-native", "fixture")
	checkReleaseReservation(t, s, &item, "")
	ctx := context.Background()
	if err := s.observe(ctx, item, downloaders.Observation{JobID: "job-a", Phase: "running", NativeState: "PHASE_TYPE_PAUSED", Total: 123}, nil); err != nil {
		t.Fatal(err)
	}
	response := request(mux, "GET", "/api/v1/tasks/"+item.id, "", browser, nil)
	var task Task
	if response.Code != 200 || json.Unmarshal(response.Body.Bytes(), &task) != nil || task.Progress != 0 || task.NativeState != "PHASE_TYPE_PAUSED" {
		t.Fatal(response.Code, response.Body.String())
	}
	s.Engines[1].Adapter = &cancellingFixture{gone: true}
	if _, err := s.cancel(ctx, user.ID, item.id); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Exec(`UPDATE tasks SET cancel_ack=1 WHERE id=?`, item.id); err != nil {
		t.Fatal(err)
	}
	if err := s.process(ctx, releasePending(t, s, item.id)); err != nil {
		t.Fatal(err)
	}
	retried, err := s.retry(ctx, user.ID, item.id, "paused-native-retry")
	if err != nil || retried.State != "queued" || retried.NativeState != "" || retried.Progress != 0 {
		t.Fatal(retried, err)
	}
}

func TestE08TorrentDispatchKeepsPrivateMetainfoOnAria2(t *testing.T) {
	for _, sample := range []struct {
		name, privateFlag, selected, wantBackend string
	}{
		{name: "public upload", wantBackend: "xunlei"},
		{name: "private link", privateFlag: "7:privatei1e", wantBackend: "aria2"},
		{name: "manual Xunlei private upload", privateFlag: "7:privatei1e", selected: "xunlei"},
	} {
		t.Run(sample.name, func(t *testing.T) {
			s, _, _ := setup(t)
			ctx := context.Background()
			user, err := s.Identity.CreateLocal(ctx, "torrent-user", "fixture-password", "user")
			if err != nil {
				t.Fatal(err)
			}
			kinds := []string{"url", "torrent_file", "torrent_url"}
			native, rpc := &torrentDispatchFixture{}, &torrentDispatchFixture{}
			s.Engines = []Engine{
				{ID: "xunlei", Kinds: kinds, Slots: 8, Adapter: native, Capability: downloaders.Capability{Protocols: []string{"magnet", "torrent_file", "torrent_url"}}},
				{ID: "aria2", Kinds: kinds, Slots: 8, Adapter: rpc, Capability: aria2.Capability()},
			}
			raw := "d4:infod6:lengthi7e4:name4:test12:piece lengthi16384e6:pieces20:" + strings.Repeat("x", 20) + sample.privateFlag + "ee"
			encoded := base64.StdEncoding.EncodeToString([]byte(raw))
			source := downloaders.Source{Kind: "torrent_file", Name: "test.torrent", Torrent: encoded}
			if sample.name == "private link" {
				remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					_, _ = w.Write([]byte(raw))
				}))
				defer remote.Close()
				source = downloaders.Source{Kind: "torrent_url", URL: remote.URL + "/test.torrent"}
			}
			input := createInput{Source: source}
			input.Selection.Mode = "smart"
			if sample.selected != "" {
				input.Selection.Mode, input.Selection.Backend = "manual", sample.selected
			}
			task, err := s.create(ctx, user.ID, "torrent-submit", input)
			if err != nil {
				t.Fatal(err)
			}
			queued := releasePending(t, s, task.ID)
			if ok, err := s.reserve(ctx, &queued); err != nil || ok || !queued.probe {
				t.Fatal(ok, err, queued.probe)
			}
			if err := s.recordSourceSize(ctx, queued); err != nil {
				t.Fatal(err)
			}
			queued = releasePending(t, s, task.ID)
			ok, err := s.reserve(ctx, &queued)
			if err != nil || ok != (sample.wantBackend != "") || queued.backend != sample.wantBackend {
				t.Fatal(ok, err, queued.backend)
			}
			if !ok {
				task, err := s.get(ctx, user.ID, task.ID)
				if err != nil || task.State != "failed" || !strings.Contains(string(task.Error), "xunlei_torrent_conversion") || native.submitted.Kind != "" || rpc.submitted.Kind != "" {
					t.Fatal(task, err)
				}
				return
			}
			if err := s.process(ctx, queued); err != nil {
				t.Fatal(err)
			}
			if queued.backend == "xunlei" {
				if !strings.HasPrefix(native.submitted.URL, "magnet:?") || native.submitted.Torrent != "" || rpc.submitted.Kind != "" {
					t.Fatal(native.submitted, rpc.submitted)
				}
			} else if native.submitted.Kind != "" || rpc.submitted.Torrent != encoded || rpc.submitted.URL != source.URL {
				t.Fatal(native.submitted, rpc.submitted)
			}
		})
	}
}

type torrentDispatchFixture struct {
	fixture
	submitted downloaders.Source
}

func (f *torrentDispatchFixture) Submit(ctx context.Context, a downloaders.Attempt) (downloaders.Observation, error) {
	if err := a.BeforeSubmit(ctx); err != nil {
		return downloaders.Observation{}, err
	}
	f.submitted = a.Source
	return downloaders.Observation{JobID: a.ID, Phase: "running"}, nil
}
