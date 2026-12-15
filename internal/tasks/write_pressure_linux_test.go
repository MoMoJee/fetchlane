//go:build linux && (amd64 || arm64 || loong64 || riscv64)

package tasks

import (
	"bytes"
	"context"
	"errors"
	"hash/crc32"
	"io"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/MoMoJee/fetchlane/internal/downloaders"
)

func TestPressureSampling(t *testing.T) {
	path := filepath.Join(t.TempDir(), "stat")
	set := func(value string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
	}
	set("3 0 0 10")
	if _, ok := deviceReads(path); ok {
		t.Fatal("incomplete sample")
	}
	set("3 0 0 10 0 0 0 0 0 0 0")
	synctest.Test(t, func(t *testing.T) {
		p := &pressureWriter{stat: path}
		expect := func(idle bool, depth int) {
			t.Helper()
			out, n := p.writePlan()
			if n != depth || out.(directOutput).idle != idle {
				t.Fatalf("plan: idle=%v depth=%d", out.(directOutput).idle, n)
			}
		}
		expect(false, 6)
		set("4 0 0 45 0 0 0 0 0 0 0")
		expect(false, 6)
		time.Sleep(100 * time.Millisecond)
		expect(true, 6)
		time.Sleep(100 * time.Millisecond)
		set("5 0 0 125 0 0 0 0 0 0 0")
		expect(true, 3)
		time.Sleep(550 * time.Millisecond)
		expect(true, 6)
		set("0 0 0 0 0 0 0 0 0 0 0")
		time.Sleep(time.Second)
		expect(false, 6)
		p.flash = true
		set("100 0 0 15 0 0 0 0 0 0 0")
		time.Sleep(time.Second)
		expect(false, 6)
		set("110 0 0 45 0 0 0 0 0 0 0")
		time.Sleep(time.Second)
		expect(true, 3)
		set("bad")
		time.Sleep(time.Second)
		expect(false, 6)
	})
}

type pressureTestWriter struct{ io.WriterAt }

func (w pressureTestWriter) writePlan() (io.WriterAt, int) { return w.WriterAt, 3 }

func TestPressureCancelDrainsWrites(t *testing.T) {
	for _, mode := range []string{"balanced", "throughput", "memory"} {
		t.Run(mode, func(t *testing.T) { checkPressureCancel(t, sequenceQueueForProfile(mode)) })
	}
}
func checkPressureCancel(t *testing.T, q *sequenceQueue) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	const size = 5 * sequentialBlock
	data := make([]byte, size)
	digest := crc32.Checksum(data, crc32.MakeTable(crc32.Castagnoli))
	started, release := make(chan struct{}, 5), make(chan struct{})
	w := testSequenceWriter(func(p []byte, _ int64) (int, error) { started <- struct{}{}; <-release; return len(p), nil })
	batch := sequenceBatch{queue: q, direct: pressureTestWriter{w}, allocated: size}
	done := make(chan error, 1)
	go func() {
		_, err := batch.appendRange(ctx, bytes.NewReader(data), downloaders.RangeChunk{Length: size, StagingCRC: &digest}, size)
		done <- err
	}()
	for range 3 {
		select {
		case <-started:
		case <-time.After(3 * time.Second):
			close(release)
			t.Fatal("queue stalled")
		}
	}
	cancel()
	unlocked := make(chan struct{})
	go func() { q.appendMu.Lock(); q.appendMu.Unlock(); close(unlocked) }()
	select {
	case <-unlocked:
	case <-time.After(3 * time.Second):
		close(release)
		t.Fatal("dispatch did not stop on cancellation")
	}
	select {
	case <-done:
		close(release)
		t.Fatal("early release")
	default:
	}
	close(release)
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) || len(started) > 0 || len(q.writes) != 0 || q.verify.count() != 0 {
			t.Fatalf("cancellation: %v, extra writes=%d", err, len(started))
		}
	case <-time.After(3 * time.Second):
		t.Fatal("cancel blocked")
	}
}
