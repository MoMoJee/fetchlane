package tasks

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/MoMoJee/fetchlane/internal/downloaders"
)

func TestBaiduEarlyPublishIsPrivateUntilBatchCommits(t *testing.T) {
	s, _, _ := setup(t)
	ctx := context.Background()
	user, err := s.Identity.CreateLocal(ctx, "early-publish-user", "fixture-password", "user")
	if err != nil {
		t.Fatal(err)
	}
	w := queueReleaseTask(t, s, user.ID, "early-batch", "fixture")
	checkReleaseReservation(t, s, &w, "")
	if err := s.observe(ctx, w, downloaders.Observation{JobID: w.attempt, Phase: "running"}, nil); err != nil {
		t.Fatal(err)
	}
	w = releasePending(t, s, w.id)
	w.backend = "baidu"
	w.mapping = ""
	folder := filepath.Join(s.SSD, w.attempt)
	if err := os.MkdirAll(folder, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(folder, "a.bin"), []byte("first"), 0600); err != nil {
		t.Fatal(err)
	}
	a := downloaders.Output{RelativePath: w.attempt + "/a.bin", Size: 5}
	if err := s.stageVerifiedOutput(ctx, w, a); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := s.DB.QueryRow(`SELECT count(*) FROM files WHERE task_id=?`, w.id).Scan(&count); err != nil || count != 0 {
		t.Fatalf("prematurely published output count=%d err=%v", count, err)
	}
	original := filepath.Join(s.Persistent, filepath.FromSlash(a.RelativePath))
	if got, err := os.ReadFile(original); err != nil || string(got) != "first" {
		t.Fatalf("missing early copy %q: %v", got, err)
	}
	// Reopening the service retains a prepared receipt without exposing it.
	before, err := os.Stat(original)
	if err != nil {
		t.Fatal(err)
	}
	s = New(s)
	if err := s.stageVerifiedOutput(ctx, w, a); err != nil {
		t.Fatal(err)
	}
	after, err := os.Stat(original)
	if err != nil || !after.ModTime().Equal(before.ModTime()) {
		t.Fatal("early output was copied twice", err)
	}
	if err := os.WriteFile(filepath.Join(folder, "b.bin"), []byte("second"), 0600); err != nil {
		t.Fatal(err)
	}
	b := downloaders.Output{RelativePath: w.attempt + "/b.bin", Size: 6}
	// When the early queue is full, the finalizer must copy an unstaged file.
	if _, err := os.Stat(filepath.Join(s.Persistent, filepath.FromSlash(b.RelativePath))); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("deferred file was unexpectedly staged", err)
	}
	if err := s.observe(ctx, w, downloaders.Observation{JobID: w.attempt, Phase: "complete"}, nil); err != nil {
		t.Fatal(err)
	}
	if err := s.deliver(ctx, w, []downloaders.Output{a, b}); err != nil {
		t.Fatal(err)
	}
	if err := s.DB.QueryRow(`SELECT count(*) FROM files WHERE task_id=? AND owner_id=?`, w.id, user.ID).Scan(&count); err != nil || count != 2 {
		t.Fatalf("want complete batch count=%d err=%v", count, err)
	}
	if got, err := os.ReadFile(filepath.Join(s.Persistent, filepath.FromSlash(b.RelativePath))); err != nil || string(got) != "second" {
		t.Fatalf("finalizer lost the file deferred to final publication: %q %v", got, err)
	}
	if _, err := os.Stat(filepath.Join(s.Persistent, preparedReceipt(filepath.FromSlash(a.RelativePath)))); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("published receipt was left behind", err)
	}
}

func TestBaiduPublishMonitorStopsOnTaskCancellation(t *testing.T) {
	s, _, _ := setup(t)
	ctx := context.Background()
	user, err := s.Identity.CreateLocal(ctx, "publish-cancel-user", "fixture-password", "user")
	if err != nil {
		t.Fatal(err)
	}
	w := queueReleaseTask(t, s, user.ID, "publish-cancel", "fixture")
	checkReleaseReservation(t, s, &w, "")
	if err := s.observe(ctx, w, downloaders.Observation{JobID: w.attempt, Phase: "complete"}, nil); err != nil {
		t.Fatal(err)
	}
	w = releasePending(t, s, w.id)
	copyCtx, stop := s.monitorPublish(ctx, w)
	defer stop()
	if _, err := s.cancel(ctx, user.ID, w.id); err != nil {
		t.Fatal(err)
	}
	select {
	case <-copyCtx.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("publisher ignored committed cancellation")
	}
}
