//go:build linux && amd64

package tasks

import (
	"bytes"
	"hash/crc32"
	"os"
	"sync"
	"testing"

	"github.com/MoMoJee/fetchlane/internal/downloaders"
	"golang.org/x/sys/unix"
)

// Each iteration drains a 3 GiB backlog through the real verification, write
// and sync path. Supply a dedicated directory on the volume to opt in. Keep
// the source in memory to measure the writer independently of network stalls.
func BenchmarkSequentialBacklog(b *testing.B) {
	dir := os.Getenv("FETCHLANE_REPLAY_DIR")
	if dir == "" {
		b.Skip("set FETCHLANE_REPLAY_DIR on a test volume with at least 3 GiB free")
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
	batch := sequenceBatch{
		queue: newSequenceQueue(), allocated: size, direct: direct,
		buffers: make(chan mappedBlock, verifySlots),
	}
	defer func() {
		close(batch.buffers)
		for block := range batch.buffers {
			block.free()
		}
	}()
	data := make([]byte, piece)
	for i := range data {
		data[i] = byte(71 * i)
	}
	source := bytes.NewReader(data)
	sum := crc32.Checksum(data, crc32.MakeTable(crc32.Castagnoli))
	chunk := downloaders.RangeChunk{Length: piece, StagingCRC: &sum}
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
