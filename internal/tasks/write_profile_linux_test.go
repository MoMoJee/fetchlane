//go:build linux && (amd64 || arm64 || loong64 || riscv64)

package tasks

import (
	"bytes"
	"hash/crc32"
	"io"
	"sync"
	"testing"

	"github.com/MoMoJee/fetchlane/internal/downloaders"
)

func TestWriteProfileLimits(t *testing.T) {
	for _, adaptive := range []string{"0", "1"} {
		t.Setenv("FETCHLANE_ADAPTIVE_RESOURCES", adaptive)
		for _, tc := range []struct {
			mode         string
			block, limit int
		}{
			{"", 1, 16}, {"balanced", 1, 16}, {"memory", 1, 4}, {"throughput", 4, 16},
		} {
			q := sequenceQueueForProfile(tc.mode)
			if q.blockSize != tc.block<<20 || cap(q.writes) != 6 {
				t.Fatal(tc.mode)
			}
			if q.resources == nil {
				if q.verify.capacity() != min(tc.limit, mappingSlots()) {
					t.Fatal(tc.mode)
				}
				continue
			}
			for _, limits := range []resourceLimits{{16, 16}, {2, 16}, {8, 1}, {8, 3}, {16, 16}} {
				q.applyLimits(limits)
				if q.verify.capacity() != min(tc.limit, limits.cpu, limits.memory) || cap(q.buffers) != q.verify.capacity() {
					t.Fatalf("%s: %d slots for %+v", tc.mode, q.verify.capacity(), limits)
				}
			}
		}
	}
}

type changingDepth struct {
	io.WriterAt
	plans int
}

func (w *changingDepth) writePlan() (io.WriterAt, int) {
	w.plans++
	if w.plans == 2 {
		return w.WriterAt, 3
	}
	return w.WriterAt, 6
}

func TestWriteProfilePressureTransition(t *testing.T) {
	const unit = 1 << 20
	data := make([]byte, 9*unit+321)
	for i := range data {
		data[i] = byte(i % 251)
	}
	got := make([]byte, alignedOutput(int64(len(data))))
	var mu sync.Mutex
	sizes := map[int64]int{}
	w := &changingDepth{WriterAt: testSequenceWriter(func(p []byte, off int64) (int, error) {
		mu.Lock()
		defer mu.Unlock()
		sizes[off] = len(p)
		return copy(got[off:], p), nil
	})}
	q := sequenceQueueForProfile("throughput")
	b := sequenceBatch{queue: q, direct: w, allocated: int64(len(got))}
	digest := crc32.Checksum(data, crc32.MakeTable(crc32.Castagnoli))
	chunk := downloaders.RangeChunk{Length: int64(len(data)), StagingCRC: &digest}
	if _, err := b.appendRange(t.Context(), bytes.NewReader(data), chunk, chunk.Length); err != nil {
		t.Fatal(err)
	}
	if len(sizes) != 4 || sizes[0] != 4*unit || sizes[4*unit] != unit || sizes[5*unit] != 4*unit || sizes[9*unit] != unit/4 || !bytes.Equal(got[:len(data)], data) || !bytes.Equal(got[len(data):], make([]byte, len(got)-len(data))) {
		t.Fatalf("wrong layout or content: %v", sizes)
	}
}
