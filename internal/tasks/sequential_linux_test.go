//go:build linux && (amd64 || arm64 || loong64 || riscv64)

package tasks

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MoMoJee/fetchlane/internal/downloaders"
	"golang.org/x/sys/unix"
)

func TestSequentialStageWritesBeforeFinalAndReclaimsOneFile(t *testing.T) {
	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	attempt := strings.Repeat("a", 32)
	w := work{id: "job", attempt: attempt, owner: "owner"}
	dir := filepath.Join(attempt, ".fetchlane-v31")
	b := sequenceBatch{work: w, queue: newSequenceQueue(), root: root, directory: dir, ready: make(chan struct{}), allocated: 32 << 20}
	b.allocate(t.Context())
	if errors.Is(b.err, placementUnavailable) {
		// Position availability depends on the host volume. Still exercise
		// the real direct-write and hole-punch path using a test-owned inode.
		t.Log("no preferred extent on test volume; using a fixture preallocation")
		b.file, err = root.OpenFile(filepath.Join(dir, "data"), os.O_CREATE|os.O_RDWR|os.O_EXCL, 0600)
		if err != nil {
			t.Fatal(err)
		}
		defer b.file.Close()
		if err = unix.Fallocate(int(b.file.Fd()), 0, 0, b.allocated); err != nil {
			t.Skipf("fixture preallocation unavailable: %v", err)
		}
		b.direct, b.closeDirect, err = openSequentialDirect(b.file)
		if errors.Is(err, placementUnavailable) {
			t.Skipf("fixture direct writes unavailable: %v", err)
		}
		if err != nil {
			t.Fatal(err)
		}
	} else if b.err != nil {
		t.Fatal(b.err)
	}
	defer b.file.Close()
	defer b.closeDirect()
	type fixture struct {
		stream  downloaders.RangeStream
		final   chan downloaders.RangeCompletion
		changes chan struct{}
		chunks  []downloaders.RangeChunk
		part    downloaders.RangeChunk
		done    chan error
		mu      sync.Mutex
	}
	makeInput := func(name string, fill byte) *fixture {
		f := &fixture{final: make(chan downloaders.RangeCompletion, 1), changes: make(chan struct{}, 1), done: make(chan error, 1)}
		data := bytes.Repeat([]byte{fill}, 16<<20)
		digest := sha256.Sum256(data)
		f.part = downloaders.RangeChunk{Offset: 0, Length: int64(len(data)), SHA256: hex.EncodeToString(digest[:])}
		f.stream = downloaders.RangeStream{Output: downloaders.Output{RelativePath: attempt + "/" + name, Size: int64(len(data))}, Source: bytes.NewReader(data), Changes: f.changes, Final: f.final, Snapshot: func(from int) []downloaders.RangeChunk {
			f.mu.Lock()
			defer f.mu.Unlock()
			return append([]downloaders.RangeChunk(nil), f.chunks[from:]...)
		}}
		go func() { f.done <- b.stage(t.Context(), f.stream) }()
		return f
	}
	a, c := makeInput("a.bin", 41), makeInput("b.bin", 97)
	a.mu.Lock()
	a.chunks = append(a.chunks, a.part)
	a.mu.Unlock()
	a.changes <- struct{}{}
	stop := time.Now().Add(3 * time.Second)
	for b.received.Load() == 0 && time.Now().Before(stop) {
		time.Sleep(time.Millisecond)
	}
	if b.received.Load() != a.part.Length {
		t.Fatal("a committed range was not mirrored before the file completed")
	}
	if _, err := root.Stat(sequentialIndexPath(a.stream.Output.RelativePath)); !os.IsNotExist(err) {
		t.Fatalf("index exposed before completion: %v", err)
	}
	c.mu.Lock()
	c.chunks = append(c.chunks, c.part)
	c.mu.Unlock()
	c.changes <- struct{}{}
	for _, f := range []*fixture{a, c} {
		f.final <- downloaders.RangeCompletion{SourceModified: time.Now()}
		if err := <-f.done; err != nil {
			t.Fatal(err)
		}
	}
	if len(b.pending) != 2 {
		t.Fatalf("queued %d indexes", len(b.pending))
	}
	if _, err := root.Stat(preparedReceipt(a.stream.Output.RelativePath)); !os.IsNotExist(err) {
		t.Fatal("receipt published before batch sync")
	}
	if err := b.file.Sync(); err != nil {
		t.Fatal(err)
	}
	if err := b.flushIndexes(t.Context()); err != nil {
		t.Fatal(err)
	}
	if len(b.pending) != 0 || b.pendingRanges != 0 {
		t.Fatal("retained index buffers")
	}
	if err := removeStoredFile(root, a.stream.Output.RelativePath); err != nil {
		t.Fatal(err)
	}
	const spot = 2459
	var check [1024]byte
	if _, err := b.file.ReadAt(check[:], spot); err != nil || !bytes.Equal(check[:], make([]byte, len(check))) {
		t.Fatalf("deleted physical range not reclaimed: %v", err)
	}
	f, err := openStoredFile(root, c.stream.Output.RelativePath, w.id, w.owner, c.part.Length, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Seek(-int64(len(check)), io.SeekEnd); err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadFull(f, check[:]); err != nil || !bytes.Equal(check[:], bytes.Repeat([]byte{97}, len(check))) {
		t.Fatalf("sibling range damaged: %v", err)
	}
	f.Close()
	if err := removeStoredFile(root, c.stream.Output.RelativePath); err != nil {
		t.Fatal(err)
	}
	if _, err := root.Stat(filepath.Join(dir, "data")); !os.IsNotExist(err) {
		t.Fatalf("container was not freed: %v", err)
	}
}

func TestFullAllocationRejectsFastProbeWithSlowTail(t *testing.T) {
	const size, capacity = 3000, 10000
	first := fiemapExtent{logical: 0, physical: 500, length: 1000}
	var probe extentPlacement
	if err := probe.append(first, first.length, capacity); err != nil || !probe.stats.preferred() {
		t.Fatalf("early probe: %+v %v", probe.stats, err)
	}
	var complete extentPlacement
	if err := complete.append(first, size, capacity); err != nil {
		t.Fatal(err)
	}
	tail := fiemapExtent{logical: 1000, physical: 7500, length: 4096}
	if err := complete.append(tail, size, capacity); err != nil {
		t.Fatal(err)
	}
	stat := complete.stats
	if stat.Weighted < 59.99 || stat.Weighted > 60.01 || stat.First != 5 || stat.Last != 95 || stat.Max != 95 || stat.Runs != 2 || stat.Front15 < 33.32 || stat.Front15 > 33.34 || stat.acceptable(size) {
		t.Fatalf("slow full reservation was mischaracterized: %+v", stat)
	}
	var early extentPlacement
	for _, e := range []fiemapExtent{{logical: 0, physical: 800, length: 200}, {logical: 200, physical: 1000, length: 200}} {
		if err := early.append(e, 400, capacity); err != nil {
			t.Fatal(err)
		}
	}
	if !early.stats.preferred() || !early.stats.acceptable(400) || !early.stats.betterThan(stat) || early.stats.Runs != 1 {
		t.Fatalf("adjacent early extents should win: %+v", early.stats)
	}
	var invalid extentPlacement
	if err := invalid.append(fiemapExtent{logical: 101, physical: 900, length: 200}, 400, capacity); !errors.Is(err, placementUnavailable) {
		t.Fatal("FIEMAP logical gap accepted", err)
	}
}

func TestSequentialWritesKeepSlotsBusyAcrossTasks(t *testing.T) {
	queue := newSequenceQueue()
	queue.verify.limit = 2
	const chunk = 3 * sequentialBlock
	data := make([]byte, chunk)
	digest := sha256.Sum256(data)
	request := downloaders.RangeChunk{Length: chunk, SHA256: hex.EncodeToString(digest[:])}
	first := make(chan struct{}, 3)
	second := make(chan struct{}, 3)
	drain := make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(drain) }) }
	defer unblock()
	task := func(began chan struct{}) *sequenceBatch {
		return &sequenceBatch{queue: queue, allocated: chunk, direct: testSequenceWriter(func(buf []byte, _ int64) (int, error) {
			began <- struct{}{}
			<-drain
			return len(buf), nil
		})}
	}
	run, stop := context.WithTimeout(t.Context(), 3*time.Second)
	defer stop()
	done := make(chan error, 2)
	start := func(b *sequenceBatch) {
		go func() { _, err := b.appendRange(run, bytes.NewReader(data), request, chunk); done <- err }()
	}
	start(task(first))
	for range 3 {
		select {
		case <-first:
		case <-run.Done():
			t.Fatal("first task did not use its slots")
		}
	}
	start(task(second))
	select {
	case <-second:
	case <-run.Done():
		t.Fatal("a second task waited for the first task's writes to drain")
	}
	unblock()
	for range 2 {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
}

type testSequenceWriter func([]byte, int64) (int, error)

func TestSequentialMappingsSharedUntilLastBatch(t *testing.T) {
	q := newSequenceQueue()
	a, b := q.attachBuffers(), q.attachBuffers()
	if a != b || cap(a) != q.verify.capacity() {
		t.Fatal("expected one shared pool")
	}
	freed := 0
	a <- mappedBlock{free: func() { freed++ }}
	q.detachBuffers()
	if freed != 0 || len(b) != 1 {
		t.Fatal("released mapping still in use")
	}
	q.detachBuffers()
	if freed != 1 || q.buffers != nil {
		t.Fatal("last batch retained memory")
	}
	if q.attachBuffers() == a {
		t.Fatal("reused closed pool")
	}
	q.detachBuffers()
}

type shortSource struct{}

func (shortSource) ReadAt(p []byte, _ int64) (int, error) { return len(p) - 1, nil }

func TestSequentialRejectsPartialOverwrite(t *testing.T) {
	q := newSequenceQueue()
	b := sequenceBatch{queue: q, buffers: q.attachBuffers(), allocated: 16 << 20}
	defer q.detachBuffers()
	_, err := b.appendRange(t.Context(), shortSource{}, downloaders.RangeChunk{Length: b.allocated}, b.allocated)
	if !errors.Is(err, io.ErrUnexpectedEOF) || b.next != 0 {
		t.Fatal("partial shared buffer accepted", err)
	}
}

func (f testSequenceWriter) WriteAt(p []byte, off int64) (int, error) { return f(p, off) }

func TestIdleWriteRestoresThreadOnError(t *testing.T) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	get := func() uintptr {
		p, _, errno := unix.Syscall(unix.SYS_IOPRIO_GET, ioPrioProcess, 0, 0)
		if errno != 0 {
			t.Skipf("thread I/O priority unavailable: %v", errno)
		}
		return p
	}
	before := get()
	if before == ioPrioIdle {
		t.Skip("test thread already idle")
	}
	if err := setThreadIO(ioPrioIdle); err != nil {
		t.Skipf("cannot set thread I/O priority: %v", err)
	}
	if err := setThreadIO(before); err != nil {
		t.Fatal(err)
	}
	var during uintptr
	w := directOutput{testSequenceWriter(func([]byte, int64) (int, error) {
		during = get()
		return 0, io.ErrShortWrite
	}), true}
	if _, err := w.WriteAt(nil, 0); err == nil || during != ioPrioIdle || get() != before {
		t.Fatalf("priority before=%d during=%d after=%d, err=%v", before, during, get(), err)
	}
}

func TestSequentialCancelWhileBlockedDrainsIssuedWrites(t *testing.T) {
	const size = 16 << 20
	q := newSequenceQueue()
	if cap(q.writes)*sequentialBlock != 6<<20 {
		t.Fatal("unexpected in-flight write budget")
	}
	started := make(chan struct{}, size/sequentialBlock)
	drain := make(chan struct{})
	var once sync.Once
	release := func() { once.Do(func() { close(drain) }) }
	defer release()
	b := sequenceBatch{queue: q, allocated: size, direct: testSequenceWriter(func(p []byte, _ int64) (int, error) {
		started <- struct{}{}
		<-drain
		return len(p), nil
	})}
	data := make([]byte, size)
	digest := sha256.Sum256(data)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := b.appendRange(ctx, bytes.NewReader(data), downloaders.RangeChunk{Length: size, SHA256: hex.EncodeToString(digest[:])}, size)
		done <- err
	}()
	deadline := time.After(5 * time.Second)
	for range cap(q.writes) {
		select {
		case <-started:
		case <-deadline:
			t.Fatal("write queue did not fill")
		}
	}
	cancel()
	// Reservation lock must be released without waiting for device completion.
	unlocked := make(chan struct{})
	go func() { q.appendMu.Lock(); q.appendMu.Unlock(); close(unlocked) }()
	select {
	case <-unlocked:
	case <-deadline:
		t.Fatal("enqueue did not stop on cancellation")
	}
	select {
	case <-done:
		t.Fatal("returned mapping before in-flight writes finished")
	default:
	}
	release()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) || len(started) != 0 || len(q.writes) != 0 || q.verify.count() != 0 || b.received.Load() != 0 {
			t.Fatalf("cancel left work or credited incomplete range: %v", err)
		}
	case <-deadline:
		t.Fatal("issued writes did not drain")
	}
}
