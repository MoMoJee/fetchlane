package tasks

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/MoMoJee/fetchlane/internal/downloaders"
	"github.com/MoMoJee/fetchlane/internal/httpapi"
)

type failoverFixture struct {
	fixture
	phase                  string
	diag                   error
	cancellations          int
	cancelled, unsubmitted bool
}

func (f *failoverFixture) Submit(ctx context.Context, a downloaders.Attempt) (downloaders.Observation, error) {
	if f.unsubmitted {
		return downloaders.Observation{}, &downloaders.Unsubmitted{Err: f.diag}
	}
	if err := a.BeforeSubmit(ctx); err != nil {
		return downloaders.Observation{}, err
	}
	if _, err := f.fixture.Submit(ctx, a); err != nil {
		return downloaders.Observation{}, err
	}
	return downloaders.Observation{JobID: a.ID, Phase: "running", Total: 3}, nil
}

func (f *failoverFixture) Query(_ context.Context, id string) (downloaders.Observation, error) {
	if f.cancelled {
		return downloaders.Observation{JobID: id, Phase: "cancelled"}, nil
	}
	return downloaders.Observation{JobID: id, Phase: f.phase, Total: 3, NativeState: "NATIVE_PHASE"}, f.diag
}

func (f *failoverFixture) Cancel(context.Context, string) error {
	f.cancellations++
	return nil
}

func setupFailover(t *testing.T, selected string, alternate bool) (Service, *failoverFixture, *failoverFixture, work) {
	t.Helper()
	s, _, _ := setup(t)
	ctx := context.Background()
	user, err := s.Identity.CreateLocal(ctx, "fallback-user", "fixture-password", "user")
	if err != nil {
		t.Fatal(err)
	}
	first := &failoverFixture{fixture: fixture{root: s.SSD}, phase: "running"}
	other := &failoverFixture{fixture: fixture{root: s.SSD}, phase: "running"}
	s.Engines = []Engine{{ID: "xunlei", Kinds: []string{"url"}, Slots: 8, Adapter: first, Capability: downloaders.URLCapability()}}
	if alternate {
		s.Engines = append(s.Engines, Engine{ID: "aria2", Kinds: []string{"url"}, Slots: 8, Adapter: other, Capability: downloaders.URLCapability()})
	}
	in := createInput{Source: downloaders.Source{Kind: "url", URL: "https://example.invalid/fixture"}}
	in.Selection.Mode = "smart"
	if selected != "" {
		in.Selection.Mode, in.Selection.Backend = "manual", selected
	}
	task, err := s.create(ctx, user.ID, "fallback-fixture", in)
	if err != nil {
		t.Fatal(err)
	}
	return s, first, other, releasePending(t, s, task.ID)
}

func assertFailoverState(t *testing.T, s Service, w work, state, reason string) Task {
	t.Helper()
	task, err := s.get(context.Background(), w.owner, w.id)
	if err != nil || task.State != state || task.Reason != reason {
		t.Fatal(task, err)
	}
	return task
}

func TestE09FailoverWaitsForNativeStopAndCleanup(t *testing.T) {
	s, first, other, w := setupFailover(t, "", true)
	ctx := context.Background()
	checkReleaseReservation(t, s, &w, "")
	if w.backend != "xunlei" {
		t.Fatal(w.backend)
	}
	if err := s.process(ctx, w); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Exec(`UPDATE tasks SET progress_at=? WHERE id=?`, time.Now().Add(-stallTimeout-time.Second).Unix(), w.id); err != nil {
		t.Fatal(err)
	}
	if err := s.process(ctx, releasePending(t, s, w.id)); err != nil {
		t.Fatal(err)
	}
	task := assertFailoverState(t, s, w, "cancel_requested", "failover_stopping")
	if task.Progress != 0 || !strings.Contains(string(task.Failover), `"cause":"no_progress"`) {
		t.Fatal(task)
	}
	// Read work from durable state as a restarted worker would.
	stopping := releasePending(t, s, w.id)
	if err := s.process(ctx, stopping); err != nil {
		t.Fatal(err)
	}
	if first.cancellations != 1 || other.submitted != 0 {
		t.Fatal(first.cancellations, other.submitted)
	}
	assertFailoverState(t, s, w, "cancel_requested", "failover_stopping")
	if _, err := os.Stat(filepath.Join(s.SSD, w.attempt)); err != nil {
		t.Fatal(err)
	}
	first.cancelled = true
	// If the old mount cannot be verified, no reservation or output is released.
	broken := s
	broken.StorageCheck = func() error { return errors.New("fixture mount missing") }
	if err := broken.process(ctx, releasePending(t, s, w.id)); err != nil {
		t.Fatal(err)
	}
	assertFailoverState(t, s, w, "cancel_requested", "failover_stopping")
	var retained int64
	if err := s.DB.QueryRow(`SELECT reserved_bytes FROM tasks WHERE id=?`, w.id).Scan(&retained); err != nil || retained <= 0 {
		t.Fatal(retained, err)
	}
	if err := s.process(ctx, releasePending(t, s, w.id)); err != nil {
		t.Fatal(err)
	}
	assertFailoverState(t, s, w, "queued", "")
	if _, err := os.Stat(filepath.Join(s.SSD, w.attempt)); !os.IsNotExist(err) {
		t.Fatal(err)
	}
	replacement := releasePending(t, s, w.id)
	if replacement.attempt == w.attempt || replacement.owner != w.owner || replacement.excludedBackend != "xunlei" {
		t.Fatal(replacement)
	}
	checkReleaseReservation(t, s, &replacement, "")
	if replacement.backend != "aria2" {
		t.Fatal(replacement)
	}
	if err := s.process(ctx, replacement); err != nil {
		t.Fatal(err)
	}
	other.phase = "failed"
	other.diag = &httpapi.Problem{Status: 502, Code: 22, Source: "aria2", RawMessage: "second attempt failed"}
	if err := s.process(ctx, releasePending(t, s, w.id)); err != nil {
		t.Fatal(err)
	}
	task = assertFailoverState(t, s, w, "failed", "")
	if !strings.Contains(string(task.Error), `"code":22`) || !strings.Contains(string(task.Failover), `"status":"requeued"`) {
		t.Fatal(task)
	}
	var result int
	if err := s.DB.QueryRow(`SELECT count(*) FROM task_failovers WHERE task_id=?`, w.id).Scan(&result); err != nil || result != 1 {
		t.Fatal(result, err)
	}
}

func TestE09NativeFailurePreservedAndManualStallUnchanged(t *testing.T) {
	for _, sample := range []struct {
		name, selected         string
		alternate, unsubmitted bool
	}{
		{name: "native task", alternate: true},
		{name: "known unsubmitted", alternate: true, unsubmitted: true},
		{name: "strict manual", selected: "xunlei", alternate: true},
		{name: "single engine"},
	} {
		t.Run(sample.name, func(t *testing.T) {
			s, first, other, w := setupFailover(t, sample.selected, sample.alternate)
			first.unsubmitted = sample.unsubmitted
			ctx := context.Background()
			diag := &httpapi.Problem{Status: 502, Code: 9113, Source: "xunlei", RawMessage: "下载(9113)"}
			if first.unsubmitted {
				first.diag = diag
			}
			checkReleaseReservation(t, s, &w, "")
			if err := s.process(ctx, w); err != nil {
				t.Fatal(err)
			}
			if !first.unsubmitted {
				if sample.selected != "" || !sample.alternate {
					if _, err := s.DB.Exec(`UPDATE tasks SET progress_at=? WHERE id=?`, time.Now().Add(-2*stallTimeout).Unix(), w.id); err != nil {
						t.Fatal(err)
					}
					if err := s.process(ctx, releasePending(t, s, w.id)); err != nil {
						t.Fatal(err)
					}
					task := assertFailoverState(t, s, w, "running", "")
					if task.Progress != 0 || len(task.Failover) > 0 || first.cancellations != 0 {
						t.Fatal(task)
					}
					return
				}
				first.phase, first.diag = "failed", diag
				if err := s.process(ctx, releasePending(t, s, w.id)); err != nil {
					t.Fatal(err)
				}
			}
			assertFailoverState(t, s, w, "cancel_requested", "failover_stopping")
			if err := s.process(ctx, releasePending(t, s, w.id)); err != nil {
				t.Fatal(err)
			}
			task := assertFailoverState(t, s, w, "queued", "")
			var history struct {
				Error           httpapi.Problem
				PreviousBackend string `json:"previous_backend"`
				Cause           string
			}
			if err := json.Unmarshal(task.Failover, &history); err != nil || history.PreviousBackend != "xunlei" || history.Cause != "native_failure" || history.Error.Code != float64(9113) || history.Error.RawMessage != "下载(9113)" || other.submitted != 0 || first.cancellations != 0 {
				t.Fatal(history, err)
			}
		})
	}
}

func TestE09UserCancelStopsPendingFailover(t *testing.T) {
	s, first, other, w := setupFailover(t, "", true)
	ctx := context.Background()
	checkReleaseReservation(t, s, &w, "")
	if err := s.process(ctx, w); err != nil {
		t.Fatal(err)
	}
	first.phase = "failed"
	if err := s.process(ctx, releasePending(t, s, w.id)); err != nil {
		t.Fatal(err)
	}
	stopping := releasePending(t, s, w.id)
	if _, err := s.cancel(ctx, w.owner, w.id); err != nil {
		t.Fatal(err)
	}
	// Simulate a worker that loaded its stopping state before the user cancelled.
	if err := s.process(ctx, stopping); err != nil {
		t.Fatal(err)
	}
	task := assertFailoverState(t, s, w, "cancelled", "")
	if !strings.Contains(string(task.Failover), `"status":"aborted"`) || other.submitted != 0 {
		t.Fatal(task)
	}
}

func TestE09ProgressResetsTimerAndLateCompletionIsKept(t *testing.T) {
	s, first, other, w := setupFailover(t, "", true)
	ctx := context.Background()
	checkReleaseReservation(t, s, &w, "")
	if err := s.process(ctx, w); err != nil {
		t.Fatal(err)
	}
	age := func() {
		t.Helper()
		if _, err := s.DB.Exec(`UPDATE tasks SET progress_at=? WHERE id=?`, time.Now().Add(-2*stallTimeout).Unix(), w.id); err != nil {
			t.Fatal(err)
		}
	}
	age()
	live := releasePending(t, s, w.id)
	if err := s.observe(ctx, live, downloaders.Observation{JobID: live.job, Phase: "running", Progress: 25, Total: 3}, nil); err != nil {
		t.Fatal(err)
	}
	assertFailoverState(t, s, w, "running", "")
	age()
	if err := s.process(ctx, releasePending(t, s, w.id)); err != nil {
		t.Fatal(err)
	}
	first.phase = "complete"
	if err := s.process(ctx, releasePending(t, s, w.id)); err != nil {
		t.Fatal(err)
	}
	task := assertFailoverState(t, s, w, "finalizing", "")
	if !strings.Contains(string(task.Failover), `"status":"aborted"`) || first.cancellations != 0 || other.submitted != 0 {
		t.Fatal(task)
	}
	if _, err := os.Stat(filepath.Join(s.SSD, w.attempt, "same.bin")); err != nil {
		t.Fatal(err)
	}
	if err := s.process(ctx, releasePending(t, s, w.id)); err != nil {
		t.Fatal(err)
	}
	assertFailoverState(t, s, w, "ready", "")
}
