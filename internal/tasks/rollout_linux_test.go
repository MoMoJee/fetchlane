//go:build linux && (amd64 || arm64 || loong64 || riscv64)

package tasks

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MoMoJee/fetchlane/internal/downloaders"
	"golang.org/x/sys/unix"
)

// Wrap only the replay writer. No sample timers or callbacks in production.
type rolloutWriter struct {
	io.WriterAt
	depth atomic.Int32
	idle  atomic.Bool
}

func (w *rolloutWriter) writePlan() (io.WriterAt, int) {
	out, depth := w.WriterAt, sequentialWriteSlots
	if p, ok := out.(*pressureWriter); ok {
		out, depth = p.writePlan()
	}
	w.depth.Store(int32(depth))
	w.idle.Store(out.(directOutput).idle)
	return out, depth
}
func rolloutFile(t *testing.T, dir string) *os.File {
	t.Helper()
	f, err := os.CreateTemp(dir, "rollout-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close(); os.Remove(f.Name()) })
	return f
}
func rolloutEmit(fields map[string]any) {
	raw, err := json.Marshal(fields)
	if err != nil {
		panic(err)
	}
	fmt.Printf("ROLLOUT %s\n", raw)
}
func rolloutP95(times []int64) float64 {
	if len(times) == 0 {
		return 0
	}
	slices.Sort(times)
	return float64(times[(len(times)*95-1)/100]) / 1e6
}

// Fixed batches use the same payload under every policy. Keep an independent
// foreground descriptor on the target volume and stop reads before recovery.
func TestRolloutDisk(t *testing.T) {
	dir := os.Getenv("FETCHLANE_ROLLOUT_DIR")
	if dir == "" {
		t.Skip("opt-in disk replay")
	}
	seconds, err := strconv.Atoi(os.Getenv("FETCHLANE_ROLLOUT_SECONDS"))
	if err != nil || seconds < 1 {
		t.Fatal("invalid phase duration")
	}
	const piece = 16 << 20
	const size = 32 * piece
	f := rolloutFile(t, dir)
	if err := unix.Fallocate(int(f.Fd()), 0, 0, size); err != nil {
		t.Fatal(err)
	}
	direct, closeDirect, err := openSequentialDirect(f)
	if err != nil {
		t.Fatal(err)
	}
	defer closeDirect()
	writer := &rolloutWriter{WriterAt: direct}
	_, pressure := direct.(*pressureWriter)
	data := make([]byte, piece)
	for i := range data {
		data[i] = byte(i*71 + i/65536)
	}
	digest := sha256.Sum256(data)
	source := bytes.NewReader(data)
	sum := crc32.Checksum(data, crc32.MakeTable(crc32.Castagnoli))
	chunk := downloaders.RangeChunk{Length: piece, StagingCRC: &sum}
	seed := rolloutFile(t, dir)
	for range 4 {
		if _, err := seed.Write(data); err != nil {
			t.Fatal(err)
		}
	}
	if err := seed.Sync(); err != nil {
		t.Fatal(err)
	}
	fg, err := os.OpenFile(seed.Name(), os.O_RDWR|unix.O_DIRECT, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer fg.Close()
	page, free, err := sequentialBuffer(128 << 10)
	if err != nil {
		t.Fatal(err)
	}
	defer free()
	q := newSequenceQueue()
	// Diagnostic arms only. Never change the production admission policy.
	switch os.Getenv("FETCHLANE_ROLLOUT_ARM") {
	case "slots":
		limits := sampleResourceLimits()
		q.resources = nil
		q.verify.resize(min(limits.cpu, limits.memory))
	case "pool", "plus":
		if q.resources == nil {
			t.Fatal("diagnostic arm requires resource mode")
		}
		arm := os.Getenv("FETCHLANE_ROLLOUT_ARM")
		q.resources.sample = func() resourceLimits {
			limits := sampleResourceLimits()
			if arm == "pool" {
				limits.cpu = verifySlots
			} else {
				limits.cpu++
			}
			return limits
		}
	}
	batches, err := strconv.Atoi(os.Getenv("FETCHLANE_ROLLOUT_BATCHES"))
	if os.Getenv("FETCHLANE_ROLLOUT_BATCHES") != "" && (err != nil || batches < 0) {
		t.Fatal("invalid batch count")
	}
	b := sequenceBatch{queue: q, allocated: size, direct: writer, buffers: q.attachBuffers()}
	defer q.detachBuffers()
	start := time.Now()
	phases := []string{"idle", "read", "mixed", "recover"}
	if os.Getenv("FETCHLANE_ROLLOUT_IDLE_ONLY") == "1" {
		phases = phases[:1]
	}
	for _, phase := range phases {
		ctx, cancel := context.WithCancel(t.Context())
		begin := time.Now()
		var syncNS, completed atomic.Int64
		var mu sync.Mutex
		var latencies []int64
		var monitors sync.WaitGroup
		busy := phase == "read" || phase == "mixed"
		if busy {
			monitors.Go(func() {
				tick := time.NewTicker(50 * time.Millisecond)
				defer tick.Stop()
				for i := 0; ; i++ {
					select {
					case <-ctx.Done():
						return
					case <-tick.C:
					}
					offset := int64(i * 7919 % (4 * len(data) / len(page)) * len(page))
					at := time.Now()
					if _, err := fg.ReadAt(page, offset); err != nil {
						t.Error(err)
						cancel()
						return
					}
					latency := time.Since(at).Nanoseconds()
					mu.Lock()
					latencies = append(latencies, latency)
					mu.Unlock()
					if phase == "mixed" && i%4 == 0 {
						if _, err := fg.WriteAt(page, offset); err != nil {
							t.Error(err)
							cancel()
							return
						}
					}
				}
			})
		}
		monitors.Go(func() {
			tick := time.NewTicker(10 * time.Millisecond)
			defer tick.Stop()
			last, progress, prev := begin, begin, begin
			var prevBytes, lastBytes, prevSync int64
			var yielded, wait time.Duration
			n := 0
			for {
				final := false
				select {
				case <-ctx.Done():
					final = true
				case <-tick.C:
				}
				now := time.Now()
				written := completed.Load()
				if written != lastBytes {
					lastBytes = written
					progress = now
				}
				if now.Sub(progress) >= 30*time.Second {
					t.Error("30s without write progress")
					cancel()
					return
				}
				q.verify.mu.Lock()
				waiting, active := len(q.verify.pending), q.verify.active
				q.verify.mu.Unlock()
				wait += now.Sub(prev) * time.Duration(waiting)
				if writer.idle.Load() {
					yielded += now.Sub(prev)
				}
				prev = now
				if !final && now.Sub(last) < time.Second {
					continue
				}
				mu.Lock()
				reads := slices.Clone(latencies[n:])
				n = len(latencies)
				mu.Unlock()
				syncTotal := syncNS.Load()
				rolloutEmit(map[string]any{
					"phase":          phase,
					"at_s":           now.Sub(start).Seconds(),
					"elapsed_s":      now.Sub(begin).Seconds(),
					"interval_s":     now.Sub(last).Seconds(),
					"bytes":          written,
					"MBps":           float64(written-prevBytes) / 1e6 / now.Sub(last).Seconds(),
					"reads":          len(reads),
					"p95_ms":         rolloutP95(reads),
					"depth":          writer.depth.Load(),
					"inflight":       len(q.writes),
					"yield_ms":       yielded.Milliseconds(),
					"pending_bytes":  (waiting + active) * piece,
					"verify_wait_ms": wait.Milliseconds(),
					"verify_slots":   q.verify.capacity(),
					"sync_ms":        float64(syncTotal-prevSync) / 1e6,
				})
				last, prevBytes, prevSync = now, written, syncTotal
				if final {
					return
				}
			}
		})
		for {
			b.next = 0
			b.received.Store(0)
			var workers sync.WaitGroup
			for range verifySlots {
				workers.Go(func() {
					for range size / piece / verifySlots {
						if _, err := b.appendRange(ctx, source, chunk, piece); err != nil {
							t.Error(err)
							cancel()
							return
						}
						completed.Add(piece)
					}
				})
			}
			workers.Wait()
			if ctx.Err() != nil {
				break
			}
			at := time.Now()
			if err := f.Sync(); err != nil {
				t.Error(err)
				break
			}
			syncNS.Add(time.Since(at).Nanoseconds())
			if (batches > 0 && completed.Load()/size >= int64(batches)) ||
				(batches == 0 && time.Since(begin) >= time.Duration(seconds)*time.Second) {
				break
			}
		}
		cancel()
		monitors.Wait()
		if t.Failed() {
			return
		}
		elapsed := time.Since(begin).Seconds()
		var usage unix.Rusage
		if err := unix.Getrusage(unix.RUSAGE_SELF, &usage); err != nil {
			t.Fatal(err)
		}
		rolloutEmit(map[string]any{
			"summary":   phase,
			"elapsed_s": elapsed,
			"MBps":      float64(completed.Load()) / elapsed / 1e6,
			"reads_s":   float64(len(latencies)) / elapsed,
			"p95_ms":    rolloutP95(latencies),
			"rss_kib":   usage.Maxrss,
			"pressure":  pressure,
			"slots":     q.verify.capacity(),
			"sync_ms":   float64(syncNS.Load()) / 1e6,
		})
	}
	// Outside timed phases, check every extent of the final synced batch.
	for off := int64(0); off < size; off += piece {
		if _, err := f.ReadAt(data, off); err != nil || sha256.Sum256(data) != digest {
			t.Fatalf("readback offset=%d err=%v", off, err)
		}
	}
}
