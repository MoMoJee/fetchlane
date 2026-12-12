package tasks

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MoMoJee/fetchlane/internal/downloaders"
)

func queueReleaseTask(t *testing.T, s Service, owner, key, backend string) work {
	t.Helper()
	ctx := context.Background()
	input := createInput{Source: downloaders.Source{Kind: "url", URL: "https://example.com/sample.bin"}}
	input.Selection.Mode, input.Selection.Backend = "manual", backend
	task, err := s.create(ctx, owner, key, input)
	if err != nil {
		t.Fatal(err)
	}
	return releasePending(t, s, task.ID)
}

func releasePending(t *testing.T, s Service, id string) work {
	t.Helper()
	pending, err := s.pending(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range pending {
		if item.id == id {
			return item
		}
	}
	t.Fatal("task missing from pending queue", id)
	return work{}
}

func checkReleaseReservation(t *testing.T, s Service, item *work, wantReason string) {
	t.Helper()
	ctx := context.Background()
	ok, err := s.reserve(ctx, item)
	if err != nil || ok != (wantReason == "") {
		t.Fatalf("reserve = %v, %v; expected reason %q", ok, err, wantReason)
	}
	task, err := s.get(ctx, item.owner, item.id)
	if err != nil || task.Reason != wantReason {
		t.Fatalf("task = %+v, %v; expected reason %q", task, err, wantReason)
	}
}

func TestE09ReleaseScaleAndSlotReuse(t *testing.T) {
	s, f, mux := setup(t)
	ctx := context.Background()
	second := s.Engines[1]
	second.ID, second.Adapter = "second", f
	s.Engines = append(s.Engines, second)
	var active []work
	var firstOwner string
	for i, count := range []int{4, 2, 2, 2, 2, 2, 1, 1} {
		user, err := s.Identity.CreateLocal(ctx, fmt.Sprintf("release-user-%d", i), "fixture-password", "user")
		if err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			firstOwner = user.ID
		}
		for range count {
			backend := "fixture"
			if len(active)%2 != 0 {
				backend = "second"
			}
			item := queueReleaseTask(t, s, user.ID, fmt.Sprintf("release-task-%02d", len(active)), backend)
			checkReleaseReservation(t, s, &item, "")
			active = append(active, item)
		}
		if i == 0 {
			item := queueReleaseTask(t, s, firstOwner, "release-fifth-task", "second")
			checkReleaseReservation(t, s, &item, "user_concurrency")
		}
	}
	var slots, owners int
	if err := s.DB.QueryRow(`SELECT count(*),count(DISTINCT owner_id) FROM tasks WHERE state='dispatching'`).Scan(&slots, &owners); err != nil || slots != 16 || owners != 8 {
		t.Fatalf("active slots = %d, owners = %d, error = %v", slots, owners, err)
	}
	waiter := queueReleaseTask(t, s, active[4].owner, "release-seventeenth", "second")
	checkReleaseReservation(t, s, &waiter, "platform_concurrency")
	_, admin, csrf := login(t, s, mux, "priority-admin", "admin")
	updated := request(mux, "PATCH", "/api/v1/admin/users/"+waiter.owner+"/policy", `{"quota_bytes":"1048576","max_running":4,"priority":100,"version":0}`, admin, map[string]string{"X-CSRF-Token": csrf})
	if updated.Code != 200 {
		t.Fatal(updated.Code, updated.Body.String())
	}
	pending, err := s.pending(ctx)
	if err != nil || len(pending) != 18 || pending[16].id != waiter.id {
		t.Fatalf("priority did not reorder the queued attempts: %+v, %v", pending, err)
	}
	for i, attempt := range active[:2] {
		if err := s.observe(ctx, attempt, downloaders.Observation{JobID: attempt.attempt, Phase: "failed"}, nil); err != nil {
			t.Fatal(err)
		}
		want := "downloader_capacity"
		if i == 1 {
			want = ""
		}
		checkReleaseReservation(t, s, &waiter, want)
	}
}

func TestE10WatermarkAndInitialVolumeBudget(t *testing.T) {
	s, _, mux := setup(t)
	s.SSDBytes, s.PersistentBytes = 4096, 256
	s.StopAt, s.ResumeAt = 2048, 1024
	ctx := context.Background()
	user, err := s.Identity.CreateLocal(ctx, "volume-user", "fixture-password", "user")
	if err != nil {
		t.Fatal(err)
	}
	first := queueReleaseTask(t, s, user.ID, "volume-first", "fixture")
	second := queueReleaseTask(t, s, user.ID, "volume-second", "fixture")
	third := queueReleaseTask(t, s, user.ID, "volume-third", "fixture")
	pressure := filepath.Join(s.SSD, "pressure.bin")
	for _, step := range []struct {
		bytes int
		item  *work
		wait  string
	}{
		{2048, &first, "ssd_watermark"},
		{1025, &first, "ssd_watermark"},
		{1024, &first, ""},
		{0, &second, "persistent_budget"},
	} {
		if err := os.WriteFile(pressure, make([]byte, step.bytes), 0600); err != nil {
			t.Fatal(err)
		}
		checkReleaseReservation(t, s, step.item, step.wait)
	}
	if err := s.observe(ctx, first, downloaders.Observation{JobID: first.attempt, Phase: "failed"}, nil); err != nil {
		t.Fatal(err)
	}
	s.PersistentBytes, s.StopAt = 4096, 8192
	if err := os.WriteFile(pressure, make([]byte, 4096), 0600); err != nil {
		t.Fatal(err)
	}
	checkReleaseReservation(t, s, &second, "ssd_budget")
	if err := os.Remove(pressure); err != nil {
		t.Fatal(err)
	}
	s.QuotaBytes = 260
	checkReleaseReservation(t, s, &second, "")
	for _, key := range []string{"volume-fourth", "volume-fifth"} {
		item := queueReleaseTask(t, s, user.ID, key, "fixture")
		checkReleaseReservation(t, s, &item, "")
	}
	// Lowering the limit keeps the existing reservations and holds a queued attempt.
	_, admin, csrf := login(t, s, mux, "quota-admin", "admin")
	updated := request(mux, "PATCH", "/api/v1/admin/users/"+user.ID+"/policy", `{"quota_bytes":"180","max_running":4,"priority":0,"version":0}`, admin, map[string]string{"X-CSRF-Token": csrf})
	if updated.Code != 200 {
		t.Fatal(updated.Code, updated.Body.String())
	}
	checkReleaseReservation(t, s, &third, "user_quota")
}

func TestE10DeliveryRetriesAfterWriteAndRegistrationFailures(t *testing.T) {
	s, _, _ := setup(t)
	ctx := context.Background()
	user, err := s.Identity.CreateLocal(ctx, "delivery-user", "fixture-password", "user")
	if err != nil {
		t.Fatal(err)
	}
	item := queueReleaseTask(t, s, user.ID, "delivery-faults", "fixture")
	checkReleaseReservation(t, s, &item, "")
	payload := []byte("payload from a download with no reported total")
	if err := s.observe(ctx, item, downloaders.Observation{JobID: item.attempt, Phase: "complete", Bytes: int64(len(payload))}, nil); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(s.SSD, item.attempt), 0700); err != nil {
		t.Fatal(err)
	}
	const name = "sample.bin"
	rel := filepath.Join(item.attempt, name)
	if err := os.WriteFile(filepath.Join(s.SSD, rel), payload, 0600); err != nil {
		t.Fatal(err)
	}
	blockedPath := filepath.Join(s.Persistent, rel+".fetchlane-part")
	if err := os.MkdirAll(blockedPath, 0700); err != nil {
		t.Fatal(err)
	}
	outputs := []downloaders.Output{{RelativePath: item.attempt + "/" + name}}
	checkUnpublished := func() {
		t.Helper()
		var fileCount int
		var reserved int64
		var state string
		if err := s.DB.QueryRow(`SELECT state,reserved_bytes,(SELECT count(*) FROM files WHERE task_id=tasks.id) FROM tasks WHERE id=?`, item.id).Scan(&state, &reserved, &fileCount); err != nil || state != "finalizing" || reserved <= 0 || fileCount != 0 {
			t.Fatalf("interrupted publication = %s, %d reserved, %d visible files, %v", state, reserved, fileCount, err)
		}
	}
	if err := s.deliver(ctx, item, outputs); err != nil {
		t.Fatal(err)
	}
	checkUnpublished()
	if task, err := s.get(ctx, item.owner, item.id); err != nil || len(task.Error) == 0 {
		t.Fatalf("write error was not recorded: %s, %v", task.Error, err)
	}
	if err := os.Remove(blockedPath); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Exec(`CREATE TRIGGER fail_registration BEFORE INSERT ON files BEGIN SELECT RAISE(ABORT,'injected file registration failure'); END`); err != nil {
		t.Fatal(err)
	}
	if err := s.deliver(ctx, item, outputs); err == nil {
		t.Fatal("expected file registration to fail")
	}
	checkUnpublished()
	if _, err := s.DB.Exec(`DROP TRIGGER fail_registration`); err != nil {
		t.Fatal(err)
	}
	if err := s.deliver(ctx, item, outputs); err != nil {
		t.Fatal(err)
	}
	var state, digest string
	var reserved, counted int64
	if err := s.DB.QueryRow(`SELECT t.state,t.reserved_bytes,f.bytes,f.sha256 FROM tasks t JOIN files f ON f.task_id=t.id WHERE t.id=?`, item.id).Scan(&state, &reserved, &counted, &digest); err != nil || state != "ready" || reserved != 0 || counted != int64(len(payload)) || digest != fmt.Sprintf("%x", sha256.Sum256(payload)) {
		t.Fatalf("publication = %s, %d reserved, %d bytes, %s, %v", state, reserved, counted, digest, err)
	}
	if err := s.cleanupStaleAttempts(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(s.SSD, item.attempt)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("staging remains after cleanup: %v", err)
	}
}

func TestE12FileRetentionAndArchiveReferences(t *testing.T) {
	s, _, _ := setup(t)
	ctx := context.Background()
	user, err := s.Identity.CreateLocal(ctx, "retention-user", "fixture-password", "user")
	if err != nil {
		t.Fatal(err)
	}
	item := queueReleaseTask(t, s, user.ID, "retention-file", "fixture")
	const id = "00000000000000000000000000000001"
	const rel = "fixture.bin"
	full := filepath.Join(s.Persistent, rel)
	if err := os.WriteFile(full, []byte("file"), 0600); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	sixDaysAgo := now.Add(-6 * 24 * time.Hour).Unix()
	eightDaysAgo := now.Add(-8 * 24 * time.Hour).Unix()
	if _, err := s.DB.Exec(`INSERT INTO files(id,owner_id,task_id,name,relative_path,bytes,sha256,created_at,last_access) VALUES (?,?,?,?,?,4,'fixture',?,?)`, id, user.ID, item.id, rel, rel, sixDaysAgo, sixDaysAgo); err != nil {
		t.Fatal(err)
	}
	verifyRetained := func(accessed int64) {
		t.Helper()
		if err := s.cleanExpired(ctx); err != nil {
			t.Fatal(err)
		}
		file, err := s.file(ctx, user.ID, id)
		if err != nil || file.accessed < accessed {
			t.Fatalf("file missing or last access too old: %+v, %v", file, err)
		}
		if _, err := os.Stat(full); err != nil {
			t.Fatal(err)
		}
	}
	verifyRetained(sixDaysAgo)
	archive, err := s.createArchive(ctx, user.ID, "retention-archive", []string{id})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Exec(`UPDATE files SET last_access=? WHERE id=?`, eightDaysAgo, id); err != nil {
		t.Fatal(err)
	}
	verifyRetained(eightDaysAgo)
	if _, err := s.DB.Exec(`UPDATE archives SET state='running' WHERE id=?`, archive.ID); err != nil {
		t.Fatal(err)
	}
	verifyRetained(eightDaysAgo)
	if err := s.archiveTick(ctx); err != nil {
		t.Fatal(err)
	}
	if archive, err := s.getArchive(ctx, user.ID, archive.ID); err != nil || archive.State != "ready" {
		t.Fatalf("archive = %+v, %v", archive, err)
	}
	verifyRetained(now.Unix())
	if _, err := s.DB.Exec(`UPDATE files SET last_access=? WHERE id=?`, eightDaysAgo, id); err != nil {
		t.Fatal(err)
	}
	if err := s.cleanExpired(ctx); err != nil {
		t.Fatal(err)
	}
	var rows int
	if err := s.DB.QueryRow(`SELECT count(*) FROM files WHERE id=?`, id).Scan(&rows); err != nil || rows != 0 {
		t.Fatalf("expired file rows = %d, %v", rows, err)
	}
	if _, err := os.Stat(full); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expired file remains: %v", err)
	}
}

func TestE10ConcurrentGrowthUsesAllActiveReservations(t *testing.T) {
	for _, limit := range []string{"user_quota", "persistent_budget", "ssd_budget"} {
		t.Run(limit, func(t *testing.T) {
			s, _, _ := setup(t)
			s.QuotaBytes, s.PersistentBytes, s.SSDBytes = 4096, 4096, 4096
			switch limit {
			case "user_quota":
				s.QuotaBytes = 1024
			case "persistent_budget":
				s.PersistentBytes = 1024
			case "ssd_budget":
				s.SSDBytes = 1024
			}
			ctx := context.Background()
			user, err := s.Identity.CreateLocal(ctx, "growth-user", "fixture-password", "user")
			if err != nil {
				t.Fatal(err)
			}
			first := queueReleaseTask(t, s, user.ID, "growth-first", "fixture")
			second := queueReleaseTask(t, s, user.ID, "growth-second", "fixture")
			checkReleaseReservation(t, s, &first, "")
			checkReleaseReservation(t, s, &second, "")
			start := make(chan struct{})
			results := make(chan error, 2)
			for _, attempt := range []work{first, second} {
				go func() {
					<-start
					results <- s.observe(ctx, attempt, downloaders.Observation{JobID: attempt.attempt, Phase: "running", Total: 700}, nil)
				}()
			}
			close(start)
			for range 2 {
				if err := <-results; err != nil {
					t.Fatal(err)
				}
			}
			var accepted, stopping int
			if err := s.DB.QueryRow(`SELECT sum(state='running' AND reserved_bytes=700),sum(state='cancel_requested' AND reason=? AND job_id<>'' AND reserved_bytes<700) FROM tasks`, limit).Scan(&accepted, &stopping); err != nil || accepted != 1 || stopping != 1 {
				t.Fatalf("growth results for %s: %d accepted, %d stopping, %v", limit, accepted, stopping, err)
			}
		})
	}
}

func TestE10UnknownLengthGrowthStopsAndCleansOversizeNativeJob(t *testing.T) {
	s, f, _ := setup(t)
	s.SSDBytes, s.PersistentBytes, s.QuotaBytes = 1024, 4096, 4096
	backend := &cancellingFixture{fixture: *f}
	s.Engines[1].Adapter = backend
	ctx := context.Background()
	user, err := s.Identity.CreateLocal(ctx, "oversize-user", "fixture-password", "user")
	if err != nil {
		t.Fatal(err)
	}
	item := queueReleaseTask(t, s, user.ID, "oversize-task", "fixture")
	checkReleaseReservation(t, s, &item, "")
	scratch := filepath.Join(s.SSD, item.attempt)
	if err := os.Mkdir(scratch, 0700); err != nil {
		t.Fatal(err)
	}
	writeAndObserve := func(bytes int) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(scratch, "partial"), make([]byte, bytes), 0600); err != nil {
			t.Fatal(err)
		}
		if err := s.observe(ctx, item, downloaders.Observation{JobID: "job-a", Phase: "running"}, nil); err != nil {
			t.Fatal(err)
		}
	}
	checkState := func(state string, reservation int64) {
		t.Helper()
		task, err := s.get(ctx, user.ID, item.id)
		if err != nil || task.State != state {
			t.Fatalf("expected %s, got %+v, %v", state, task, err)
		}
		if state != "running" && (task.Reason != "ssd_budget" || !strings.Contains(string(task.Error), `"code":"ssd_budget"`)) {
			t.Fatalf("budget diagnostic missing: %+v", task)
		}
		var reserved int64
		if err := s.DB.QueryRow(`SELECT reserved_bytes FROM tasks WHERE id=?`, item.id).Scan(&reserved); err != nil || reserved != reservation {
			t.Fatalf("reserved = %d, expected %d, %v", reserved, reservation, err)
		}
	}
	writeAndObserve(500)
	checkState("running", 500)
	writeAndObserve(1100)
	checkState("cancel_requested", 500)
	// A new worker picks up the persisted cancellation without submitting another job.
	s = New(s)
	if err := s.process(ctx, releasePending(t, s, item.id)); err != nil {
		t.Fatal(err)
	}
	if !backend.called {
		t.Fatal("native cancellation was not sent")
	}
	checkState("cancel_requested", 500)
	if _, err := os.Stat(scratch); err != nil {
		t.Fatal("staging removed before native termination", err)
	}
	backend.gone = true
	if err := s.process(ctx, releasePending(t, s, item.id)); err != nil {
		t.Fatal(err)
	}
	checkState("failed", 0)
	if _, err := os.Stat(scratch); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("residue left by oversize task", err)
	}
}

func TestE10ArchiveAndDownloadsShareStorageAllowance(t *testing.T) {
	s, _, _ := setup(t)
	s.SSDBytes, s.PersistentBytes, s.QuotaBytes = 1024, 4096, 4096
	ctx := context.Background()
	user, err := s.Identity.CreateLocal(ctx, "shared-storage-user", "fixture-password", "user")
	if err != nil {
		t.Fatal(err)
	}
	item := queueReleaseTask(t, s, user.ID, "archive-budget-task", "fixture")
	checkReleaseReservation(t, s, &item, "")
	if err := s.observe(ctx, item, downloaders.Observation{JobID: item.attempt, Phase: "running", Total: 600}, nil); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(s.SSD, item.attempt)
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "partial"), make([]byte, 400), 0600); err != nil {
		t.Fatal(err)
	}
	id := "00000000000000000000000000000001"
	if _, err := s.DB.Exec(`INSERT INTO archives(id,owner_id,state,key,digest,created_at) VALUES(?,?,'running','budget','digest',?)`, id, user.ID, time.Now().Unix()); err != nil {
		t.Fatal(err)
	}
	limit, err := s.reserveArchiveStorage(ctx, id, user.ID, []archiveInput{{bytes: 500}})
	if err != nil || limit != 424 {
		t.Fatalf("archive allowance = %d, %v; expected 424 with actual bytes counted once", limit, err)
	}
	waiting := queueReleaseTask(t, s, user.ID, "archive-budget-waiting", "fixture")
	checkReleaseReservation(t, s, &waiting, "ssd_budget")
	if _, err := s.DB.Exec(`UPDATE archives SET state='cancelled' WHERE id=?`, id); err != nil {
		t.Fatal(err)
	}
	if err := s.archiveTick(ctx); err != nil {
		t.Fatal(err)
	}
	checkReleaseReservation(t, s, &waiting, "")
}

func TestE10MappedStagingSharesBudgetAndCleanup(t *testing.T) {
	s, _, _ := setup(t)
	s.SSDBytes, s.PersistentBytes, s.QuotaBytes = 1024, 4096, 4096
	mapped := t.TempDir()
	s.Engines[1].LocalRoot = mapped
	ctx := context.Background()
	user, err := s.Identity.CreateLocal(ctx, "mapped-staging-user", "fixture-password", "user")
	if err != nil {
		t.Fatal(err)
	}
	unrelated := filepath.Join(s.SSD, "untracked")
	if err := os.WriteFile(unrelated, make([]byte, 512), 0600); err != nil {
		t.Fatal(err)
	}
	item := queueReleaseTask(t, s, user.ID, "mapped-staging-task", "fixture")
	checkReleaseReservation(t, s, &item, "")
	dir := filepath.Join(mapped, item.attempt)
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "partial"), make([]byte, 600), 0600); err != nil {
		t.Fatal(err)
	}
	if err := s.observe(ctx, item, downloaders.Observation{JobID: item.attempt, Phase: "complete"}, nil); err != nil {
		t.Fatal(err)
	}
	pending := releasePending(t, s, item.id)
	if pending.state != "cancel_requested" || pending.reason != "ssd_budget" {
		t.Fatalf("mapped root overrun not fenced: %s %s", pending.state, pending.reason)
	}
	if err := s.process(ctx, pending); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("mapped residue remains: %v", err)
	}
	if _, err := os.Stat(unrelated); err != nil {
		t.Fatalf("unrelated data removed: %v", err)
	}
}

func TestE10ShortSourceStaysUnpublished(t *testing.T) {
	source, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer source.Close()
	target, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer target.Close()
	const filename = "sample"
	if err := source.WriteFile(filename, []byte("shor"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := publishFile(source, target, filename, 5); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("short copy error: %v", err)
	}
	if _, err := target.Stat(filename); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("short copy was published: %v", err)
	}
	if err := source.WriteFile(filename, []byte("short"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := publishFile(source, target, filename, 5); err != nil {
		t.Fatal(err)
	}
	if data, err := target.ReadFile(filename); err != nil || string(data) != "short" {
		t.Fatalf("retried copy = %q, %v", data, err)
	}
}

func TestE09ReleasedSlotReturnsToTopOfQueue(t *testing.T) {
	for _, finalState := range []string{"ready", "cancelled"} {
		t.Run(finalState, func(t *testing.T) {
			s, _, mux := setup(t)
			s.MaxRunning, s.UserMaxRunning = 1, 1
			ctx := context.Background()
			low, _, _ := login(t, s, mux, "low-priority", "user")
			high, _, _ := login(t, s, mux, "high-priority", "user")
			_, admin, csrf := login(t, s, mux, "priority-admin", "admin")
			occupant := queueReleaseTask(t, s, low.ID, "priority-occupant", "fixture")
			checkReleaseReservation(t, s, &occupant, "")
			lowWait := queueReleaseTask(t, s, low.ID, "priority-low", "fixture")
			highWait := queueReleaseTask(t, s, high.ID, "priority-high", "fixture")
			if _, err := s.DB.Exec(`UPDATE tasks SET created_at=0 WHERE id=?`, lowWait.id); err != nil {
				t.Fatal(err)
			}
			updated := request(mux, "PATCH", "/api/v1/admin/users/"+high.ID+"/policy", `{"quota_bytes":"1048576","max_running":1,"priority":100,"version":0}`, admin, map[string]string{"X-CSRF-Token": csrf})
			if updated.Code != 200 {
				t.Fatal(updated.Code, updated.Body.String())
			}
			// Inject a worker releasing the slot after the high-priority check has
			// counted it, but before the scheduler can inspect the lower-priority row.
			interleave := fmt.Sprintf(`CREATE TRIGGER release_slot AFTER UPDATE OF reason ON tasks
				WHEN NEW.id='%s' AND NEW.reason='platform_concurrency' BEGIN
				UPDATE tasks SET state='%s', reserved_bytes=0 WHERE id='%s'; END`, highWait.id, finalState, occupant.id)
			if _, err := s.DB.Exec(interleave); err != nil {
				t.Fatal(err)
			}
			var active sync.Map
			active.Store(occupant.id, struct{}{})
			var dispatched []string
			launch := func(w work) { dispatched = append(dispatched, w.id) }
			s.dispatchTick(ctx, &active, launch)
			if len(dispatched) != 0 {
				t.Fatalf("lower-priority task admitted after saturation: %v", dispatched)
			}
			for _, waiter := range []work{highWait, lowWait} {
				task, err := s.get(ctx, waiter.owner, waiter.id)
				if err != nil || task.State != "queued" || task.Reason != "platform_concurrency" {
					t.Fatalf("queued task %s did not receive the platform wait reason: %+v, %v", waiter.id, task, err)
				}
			}
			task, err := s.get(ctx, low.ID, occupant.id)
			if err != nil || task.State != finalState {
				t.Fatalf("slot not released: %+v, %v", task, err)
			}
			active.Delete(occupant.id)
			s.dispatchTick(ctx, &active, launch)
			if len(dispatched) != 1 || dispatched[0] != highWait.id {
				t.Fatalf("slot did not return to the high-priority task: %v", dispatched)
			}
		})
	}
}
