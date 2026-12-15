//go:build linux && (amd64 || arm64 || loong64 || riscv64)

package tasks

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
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
		if err := b.flushIndexes(t.Context()); err != nil {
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
	if err := b.flushIndexes(t.Context()); err == nil {
		t.Fatal("missing index directory accepted")
	}
	if _, err := root.Stat(preparedReceipt(rel)); !os.IsNotExist(err) {
		t.Fatal("receipt visible after failure")
	}
}

func indexTestBatch(t *testing.T) *sequenceBatch {
	t.Helper()
	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { root.Close() })
	w := work{id: "task", owner: "owner", attempt: strings.Repeat("b", 32)}
	dir := filepath.Join(w.attempt, ".fetchlane-v31")
	if err := root.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	f, err := root.OpenFile(filepath.Join(dir, "data"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	return &sequenceBatch{root: root, file: f, direct: f, queue: newSequenceQueue(), work: w, directory: dir, allocated: 4 << 20}
}

func indexTestStream(b *sequenceBatch, name string, data []byte, modified time.Time) downloaders.RangeStream {
	sum := sha256.Sum256(data)
	chunks := []downloaders.RangeChunk{{Length: int64(len(data)), SHA256: hex.EncodeToString(sum[:])}}
	final := make(chan downloaders.RangeCompletion, 1)
	final <- downloaders.RangeCompletion{SourceModified: modified}
	return downloaders.RangeStream{
		Source: bytes.NewReader(data), Final: final,
		Output:   downloaders.Output{RelativePath: b.work.attempt + "/" + name, Size: int64(len(data))},
		Snapshot: func(from int) []downloaders.RangeChunk { return chunks[from:] },
	}
}

func TestSequentialFinishRecovery(t *testing.T) {
	for _, mode := range []string{"success", "cancel", "sync-error", "partial-group"} {
		t.Run(mode, func(t *testing.T) {
			b := indexTestBatch(t)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			data := []byte("verified staging bytes")
			if err := b.root.WriteFile("source", data, 0600); err != nil {
				t.Fatal(err)
			}
			info, err := b.root.Stat("source")
			if err != nil {
				t.Fatal(err)
			}
			for i := range indexWriters + 1 {
				stream := indexTestStream(b, fmt.Sprint(i), data, info.ModTime())
				if err := b.stage(ctx, stream); err != nil {
					t.Fatal(err)
				}
			}
			rel := b.work.attempt + "/0"
			switch mode {
			case "cancel":
				cancel()
			case "sync-error":
				if err := b.file.Close(); err != nil {
					t.Fatal(err)
				}
			case "partial-group":
				// One successful group followed by a receipt write failure.
				if err := b.root.Mkdir(preparedReceipt(b.work.attempt+"/4")+".tmp", 0700); err != nil {
					t.Fatal(err)
				}
			}
			err = b.finish(ctx)
			if (err == nil) != (mode == "success") || mode == "cancel" && !errors.Is(err, context.Canceled) {
				t.Fatalf("unexpected finish result: %v", err)
			}
			if mode == "cancel" || mode == "sync-error" {
				if _, err := b.root.Stat(preparedReceipt(rel)); !os.IsNotExist(err) {
					t.Fatalf("receipt written without successful sync: %v", err)
				}
			}
			receipt, err := usePreparedOutput(b.root, rel, info.Size(), b.root, "source")
			if err != nil || receipt.Indexed != (mode == "success") {
				t.Fatalf("recovery picked wrong output: %+v %v", receipt, err)
			}
			if mode != "success" {
				if _, err := b.root.Stat(b.directory); !os.IsNotExist(err) {
					t.Fatalf("partial batch survived: %v", err)
				}
				if _, err := copyOrdinaryOutput(t.Context(), b.root, b.root, "source", rel, info.Size(), ""); err != nil {
					t.Fatal(err)
				}
			}
			f, err := openStoredFile(b.root, rel, b.work.id, b.work.owner, info.Size(), "")
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()
			got, err := io.ReadAll(f)
			if err != nil || !bytes.Equal(got, data) {
				t.Fatalf("recovered data %q: %v", got, err)
			}
		})
	}
}

func TestSequentialOverflowFallbackKeepsDeferredData(t *testing.T) {
	b := indexTestBatch(t)
	data := []byte("retained")
	first := indexTestStream(b, "first", data, time.Now())
	if err := b.stage(t.Context(), first); err != nil {
		t.Fatal(err)
	}
	b.pendingRanges = maxDeferredExtents
	// Fail after index rename, before receipt creation. Repair the output
	// directory and retry as an ordinary file while the first index is pending.
	dir := b.work.attempt + "/sub"
	if err := b.root.WriteFile(dir, data, 0600); err != nil {
		t.Fatal(err)
	}
	second := indexTestStream(b, "sub/second", data, time.Now())
	if err := b.stage(t.Context(), second); err == nil || errors.Is(err, downloaders.ErrInvalidOutput) {
		t.Fatalf("expected recoverable preparation failure: %v", err)
	}
	if err := b.root.Rename(dir, "source"); err != nil {
		t.Fatal(err)
	}
	if err := b.root.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := copyOrdinaryOutput(t.Context(), b.root, b.root, "source", second.Output.RelativePath, second.Output.Size, ""); err != nil {
		t.Fatal(err)
	}
	if err := b.finish(t.Context()); err != nil {
		t.Fatal(err)
	}
	f, err := openStoredFile(b.root, first.Output.RelativePath, b.work.id, b.work.owner, first.Output.Size, "")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	got, err := io.ReadAll(f)
	if err != nil || !bytes.Equal(got, data) {
		t.Fatalf("ordinary fallback damaged sibling: %q %v", got, err)
	}
}
