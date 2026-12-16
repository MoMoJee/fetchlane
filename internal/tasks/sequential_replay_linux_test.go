//go:build linux && (amd64 || arm64 || loong64 || riscv64)

package tasks

import (
	"bytes"
	"hash/crc32"
	"os"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/MoMoJee/fetchlane/internal/downloaders"
	"golang.org/x/sys/unix"
)

// Each iteration drains a 3 GiB backlog through the real verification, write
// and sync path. Supply a dedicated directory on the volume to opt in. Keep
// the source in memory to measure the writer independently of network stalls.
func BenchmarkSequentialBacklog(b *testing.B) {
	dir := os.Getenv("FETCHLANE_REPLAY_DIR")
	if dir == "" {
		b.Skip("set FETCHLANE_REPLAY_DIR on a test volume with at least 4 GiB free")
	}
	const size = 3 << 30
	const piece = 16 << 20
	f, err := os.CreateTemp(dir, "fetchlane-replay-*")
	if err != nil {
		b.Fatal(err)
	}
	defer os.Remove(f.Name())
	defer f.Close()
	if err := unix.Fallocate(int(f.Fd()), 0, 0, size); err != nil {
		b.Fatal(err)
	}
	direct, closeDirect, err := openSequentialDirect(f)
	if err != nil {
		b.Fatal(err)
	}
	defer closeDirect()
	profile := os.Getenv("FETCHLANE_BAIDU_WRITE_PROFILE")
	switch profile {
	case "", "balanced", "memory", "throughput":
	default:
		b.Fatal("invalid FETCHLANE_BAIDU_WRITE_PROFILE")
	}
	queue := sequenceQueueForProfile(profile)
	batch := sequenceBatch{
		queue: queue, allocated: size, direct: direct,
		buffers: queue.attachBuffers(),
	}
	defer queue.detachBuffers()
	data := make([]byte, piece)
	for i := range data {
		data[i] = byte(71 * i)
	}
	source := bytes.NewReader(data)
	sum := crc32.Checksum(data, crc32.MakeTable(crc32.Castagnoli))
	chunk := downloaders.RangeChunk{Length: piece, StagingCRC: &sum}
	if os.Getenv("FETCHLANE_REPLAY_READS") == "1" {
		stop := startReplayReads(b, dir, data)
		defer stop()
	}
	b.SetBytes(size)
	for b.Loop() {
		batch.next = 0
		batch.received.Store(0)
		var workers sync.WaitGroup
		for range verifySlots {
			workers.Go(func() {
				for range size / piece / verifySlots {
					if _, err := batch.appendRange(b.Context(), source, chunk, piece); err != nil {
						b.Error(err)
						return
					}
				}
			})
		}
		workers.Wait()
		if batch.received.Load() != size {
			b.Fatal("incomplete replay")
		}
		if err := f.Sync(); err != nil {
			b.Fatal(err)
		}
	}
}

// startReplayReads measures contention on a separate file, not the staging
// cache. Use a fixed seek sequence and one outstanding read every 50 ms.
func startReplayReads(b *testing.B, dir string, data []byte) func() {
	b.Helper()
	seed, err := os.CreateTemp(dir, "fetchlane-reader-*")
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { os.Remove(seed.Name()) })
	defer seed.Close()
	for range 4 {
		if _, err := seed.Write(data); err != nil {
			b.Fatal(err)
		}
	}
	if err := seed.Sync(); err != nil {
		b.Fatal(err)
	}
	f, err := os.OpenFile(seed.Name(), os.O_RDONLY|unix.O_DIRECT, 0)
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { f.Close() })
	page, free, err := sequentialBuffer(4096)
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(free)
	stop, done := make(chan struct{}), make(chan struct{})
	start := time.Now()
	var samples []time.Duration
	go func() {
		defer close(done)
		ticks := time.NewTicker(50 * time.Millisecond)
		defer ticks.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ticks.C:
				off := int64((len(samples)*7919)%(4*len(data)/len(page))) * int64(len(page))
				at := time.Now()
				if _, err := f.ReadAt(page, off); err != nil {
					b.Error(err)
					return
				}
				samples = append(samples, time.Since(at))
			}
		}
	}()
	return func() {
		close(stop)
		<-done
		if len(samples) == 0 {
			b.Error("no foreground reads")
			return
		}
		b.ReportMetric(float64(len(samples))/time.Since(start).Seconds(), "reads/s")
		slices.Sort(samples)
		b.ReportMetric(float64(samples[(len(samples)*95-1)/100])/float64(time.Millisecond), "ms/p95-read")
	}
}
