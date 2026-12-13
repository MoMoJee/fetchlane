package tasks

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MoMoJee/fetchlane/internal/downloaders"
)

func TestPlacementCursorKeepsCompleteTailAtBudget(t *testing.T) {
	tail := placementStats{First: 83, Last: 85, Max: 85, Weighted: 84, Extents: 8, Runs: 2}
	front := placementStats{First: 7, Last: 12, Max: 12, Weighted: 9, Extents: 8, Runs: 2}
	early := placementStats{First: 16, Last: 20, Max: 20, Weighted: 18, Extents: 8, Runs: 2}
	for _, c := range []struct {
		now, previous placementStats
		exhausted     bool
		want          string
	}{
		{tail, placementStats{}, false, "advance_cursor"},
		{tail, tail, false, "rotate_inode"},
		{tail, tail, true, "budget_exhausted"},
		{front, tail, false, "front_15"},
		{early, tail, false, "early_available"},
	} {
		if got := choosePlacementOutcome(c.now, c.previous, 40<<30, c.exhausted); got != c.want {
			t.Fatalf("%+v: %s", c, got)
		}
	}
}

func TestSequenceQueueBatchesThreeTasksAndDrainsBeforeSwitch(t *testing.T) {
	queue := newSequenceQueue()
	var mu sync.Mutex
	var order []string
	var active int
	var activeTask string
	var overlap, peak int
	type input struct {
		batch *sequenceBatch
		label string
	}
	makeTask := func(label string) input {
		return input{&sequenceBatch{allocated: sequenceWriteQuantum * 2, direct: sequenceWriterFunc(func(p []byte, _ int64) (int, error) {
			mu.Lock()
			if active > 0 && activeTask != label {
				overlap++
			}
			activeTask = label
			active++
			peak = max(peak, active)
			order = append(order, label)
			mu.Unlock()
			time.Sleep(time.Millisecond)
			mu.Lock()
			active--
			mu.Unlock()
			return len(p), nil
		})}, label}
	}
	a, b, c := makeTask("a"), makeTask("b"), makeTask("c")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	data := make([]byte, 16<<20)
	requests := []input{a, b, c, a, a, a, a, a, a, a, a, b, c}
	var pending []*sequenceWrite
	for i, r := range requests {
		run := t.Context()
		if i == 1 {
			// A peer that has been canceled can't hold a turn. The later
			// request for this peer will be served from the waiting queue.
			run = ctx
		}
		pending = append(pending, &sequenceWrite{batch: r.batch, ctx: run, data: data, chunk: downloaders.RangeChunk{Length: int64(len(data))}, done: make(chan sequenceWriteResult, 1)})
	}
	queue.pending = append(queue.pending, pending...)
	queue.draining = true
	queue.drain()
	for i, w := range pending {
		result := <-w.done
		if i == 1 {
			if !errors.Is(result.err, context.Canceled) || result.extent.Length != 0 {
				t.Fatalf("canceled range executed: %+v", result)
			}
		} else if result.err != nil {
			t.Fatal(result.err)
		}
	}
	mu.Lock()
	want := strings.Repeat("a", 32) + strings.Repeat("c", 8) + strings.Repeat("a", 4) + strings.Repeat("b", 4)
	if got := strings.Join(order, ""); got != want || overlap != 0 || peak > 6 || peak == 0 {
		t.Errorf("writes=%s overlap=%d parallel=%d, expected %s", got, overlap, peak, want)
	}
	mu.Unlock()
	if queue.draining || len(queue.pending) != 0 {
		t.Fatal("queue did not close after demand stopped")
	}
	if _, err := queue.write(t.Context(), b.batch, data, downloaders.RangeChunk{Length: int64(len(data))}); err != nil {
		t.Fatalf("idle queue did not restart: %v", err)
	}
}

type sequenceWriterFunc func([]byte, int64) (int, error)

func (f sequenceWriterFunc) WriteAt(p []byte, off int64) (int, error) { return f(p, off) }
