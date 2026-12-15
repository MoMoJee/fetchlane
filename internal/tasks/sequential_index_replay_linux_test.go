//go:build linux && (amd64 || arm64 || loong64 || riscv64)

package tasks

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/MoMoJee/fetchlane/internal/downloaders"
	"golang.org/x/sys/unix"
)

type repeatRange []byte

func (r repeatRange) ReadAt(dst []byte, off int64) (int, error) {
	if off%int64(len(r)) != 0 || len(dst) != len(r) {
		return 0, io.ErrUnexpectedEOF
	}
	return copy(dst, r), nil
}

// Opt in with a dedicated directory. Reuse the same physical data blocks
// for every round, prewriting once to avoid charging only the first arm
// for converting unwritten extents. Each round gets fresh index names.
func TestSequentialIndexReplay(t *testing.T) {
	base := os.Getenv("FETCHLANE_INDEX_REPLAY_DIR")
	if base == "" {
		t.Skip("opt-in index replay")
	}
	dir, err := os.MkdirTemp(base, "index-replay-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	const piece = 16 << 20
	const files = 8
	const chunks = 32
	const size = int64(files) * chunks * piece
	f, err := root.OpenFile("data", os.O_CREATE|os.O_RDWR|os.O_EXCL, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err = unix.Fallocate(int(f.Fd()), 0, 0, size); err != nil {
		t.Fatal(err)
	}
	writer, release, err := openSequentialDirect(f)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	data := make(repeatRange, piece)
	for i := range data {
		data[i] = byte(i % 251)
	}
	digest := sha256.Sum256(data)
	crc := crc32.Checksum(data, crc32.MakeTable(crc32.Castagnoli))
	var parts []downloaders.RangeChunk
	for i := range chunks {
		parts = append(parts, downloaders.RangeChunk{Length: piece, Offset: int64(i) * piece, SHA256: hex.EncodeToString(digest[:]), StagingCRC: &crc})
	}
	for round, mode := range []string{"warm", "inline", "batch", "batch", "inline", "inline", "batch"} {
		attempt := fmt.Sprintf("%032x", round+1)
		folder := filepath.Join(attempt, ".fetchlane-v31")
		if err := root.MkdirAll(folder, 0700); err != nil {
			t.Fatal(err)
		}
		q := newSequenceQueue()
		b := sequenceBatch{queue: q, work: work{id: "test", owner: "test", attempt: attempt}, file: f, root: root, direct: writer, buffers: q.attachBuffers(), allocated: size}
		if mode == "inline" {
			b.pendingRanges = maxDeferredExtents
		}
		done := make(chan error, files)
		start := time.Now()
		for i := range files {
			final := make(chan downloaders.RangeCompletion, 1)
			final <- downloaders.RangeCompletion{SourceModified: start}
			stream := downloaders.RangeStream{Source: data, Output: downloaders.Output{RelativePath: fmt.Sprintf("%s/%d", attempt, i), Size: chunks * piece}, Final: final, Snapshot: func(from int) []downloaders.RangeChunk { return parts[from:] }}
			go func() { done <- b.stage(t.Context(), stream) }()
			time.Sleep(55 * time.Millisecond)
		}
		for range files {
			if err := <-done; err != nil {
				t.Error(err)
			}
		}
		q.detachBuffers()
		if t.Failed() || b.received.Load() != size || b.indexed.Load() != files {
			t.Fatal("incomplete writes")
		}
		if err := f.Sync(); err != nil {
			t.Fatal(err)
		}
		indexStart := time.Now()
		if err := b.flushIndexes(); err != nil {
			t.Fatal(err)
		}
		elapsed := time.Since(start)
		fmt.Printf("INDEX %s %.3f %.2f MB/s index_ms=%d\n", mode, elapsed.Seconds(), float64(size)/1e6/elapsed.Seconds(), time.Since(indexStart).Milliseconds())
		for i := range files {
			rel := fmt.Sprintf("%s/%d", attempt, i)
			var index sequentialIndex
			if err := loadStorageJSON(root, sequentialIndexPath(rel), &index); err != nil {
				t.Fatal(err)
			}
			if _, err := index.validate("test", "test", rel, chunks*piece, "", size); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func TestDeferredIndexFailure(t *testing.T) {
	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	rel := strings.Repeat("a", 32) + "/file"
	b := sequenceBatch{root: root, pending: []pendingIndex{{index: sequentialIndex{Relative: rel}}}}
	if err := b.flushIndexes(); err == nil {
		t.Fatal("missing index directory accepted")
	}
	if _, err := root.Stat(preparedReceipt(rel)); !os.IsNotExist(err) {
		t.Fatal("receipt visible after failure")
	}
}
