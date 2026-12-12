package tasks

import (
	"context"
	"encoding/base64"
	"os"
	"path/filepath"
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
		if err := s.deliver(ctx, w, []downloaders.Output{{RelativePath: w.attempt + "/escape/nearby"}}); err != nil {
			t.Fatal(err)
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
}
