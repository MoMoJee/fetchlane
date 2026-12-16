package tasks

import (
	"context"
	"encoding/hex"
	"errors"
	"hash/crc32"
	"io"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/MoMoJee/fetchlane/internal/downloaders"
	"github.com/MoMoJee/fetchlane/internal/rangehash"
)

// Reserve whole transfer units for new writes only. Readers keep accepting
// legacy 4 KiB alignment. A short file tail must not misalign the next file.
func alignedOutput(n int64) int64 {
	const unit = 256 << 10
	return (n + unit - 1) &^ (unit - 1)
}

type sequenceQueue struct {
	blockSize, maxVerify int
	verify               writeAdmission
	resources            *adaptiveResources
	writes, placement    chan struct{}
	writeDone            chan struct{}
	appendMu             sync.Mutex
	poolMu               sync.Mutex
	buffers              chan mappedBlock
	batches              int
}

func newSequenceQueue() *sequenceQueue {
	return sequenceQueueForProfile("balanced")
}

func sequenceQueueForProfile(profile string) *sequenceQueue {
	q := &sequenceQueue{
		blockSize: sequentialBlock, maxVerify: verifySlots,
		resources: newAdaptiveResources(),
		writes:    make(chan struct{}, sequentialWriteSlots),
		writeDone: make(chan struct{}, 1),
		placement: make(chan struct{}, 1),
	}
	switch profile {
	case "memory":
		q.maxVerify = 4
	case "throughput":
		q.blockSize = 4 << 20
	}
	if q.resources == nil {
		q.verify.limit = min(mappingSlots(), q.maxVerify)
	}
	return q
}

// Batches share the same verification slots, so a single cache suffices.
// The last batch releases all remaining mappings and stops any sampler.
func (q *sequenceQueue) attachBuffers() chan mappedBlock {
	q.poolMu.Lock()
	defer q.poolMu.Unlock()
	if q.batches == 0 {
		if q.resources != nil {
			q.startSampling()
		}
		if q.buffers == nil {
			q.buffers = make(chan mappedBlock, q.verify.capacity())
		}
	}
	q.batches++
	return q.buffers
}

func (q *sequenceQueue) detachBuffers() {
	q.poolMu.Lock()
	q.batches--
	if q.batches != 0 {
		q.poolMu.Unlock()
		return
	}
	pool := q.buffers
	q.buffers = nil
	if r := q.resources; r != nil {
		close(r.stop)
		r.stop = nil
		r.stale = 0
	}
	q.poolMu.Unlock()
	close(pool)
	for block := range pool {
		block.free()
	}
}

// Bound retained metadata and the JSON encoding burst on small hosts.
const (
	maxDeferredIndexes = 128
	maxDeferredExtents = 8192
	indexWriters       = 4
)

type pendingIndex struct {
	index    sequentialIndex
	modified time.Time
}

type sequenceBatch struct {
	indexMu         sync.Mutex
	pending         []pendingIndex
	pendingRanges   int
	work            work
	queue           *sequenceQueue
	root            *os.Root
	directory       string
	ready           chan struct{}
	err             error
	file            *os.File
	direct          io.WriterAt
	closeDirect     func()
	allocated, next int64
	buffers         chan mappedBlock
	indexed         atomic.Int64
	received        atomic.Int64
}

func (s Service) openSequentialBatch(ctx context.Context, w work, outputs []downloaders.Output) (func(context.Context, downloaders.RangeStream) error, func() error, error) {
	if !opaqueID.MatchString(w.attempt) {
		return nil, nil, downloaders.ErrInvalidOutput
	}
	allowed := make(map[string]int64, len(outputs))
	var total int64
	for _, out := range outputs {
		name, inside := strings.CutPrefix(out.RelativePath, w.attempt+"/")
		_, err := filepath.Localize(name)
		if !inside || err != nil || name == "." || strings.ContainsAny(name, "\\\x00") {
			return nil, nil, downloaders.ErrInvalidOutput
		}
		if out.Size < minSequentialSize || out.Size > (maxSequentialIndex/256)*(16<<20) {
			continue
		}
		temp := alignedOutput(out.Size)
		if temp > math.MaxInt64-total {
			return nil, nil, downloaders.ErrInvalidOutput
		}
		total += temp
		allowed[out.RelativePath] = out.Size
	}
	if total == 0 {
		return nil, nil, nil
	}
	root, err := os.OpenRoot(s.Persistent)
	if err != nil {
		return nil, nil, err
	}
	run, stop := s.monitorPublish(ctx, w)
	b := &sequenceBatch{work: w, queue: s.sequentialPublish, root: root, directory: filepath.Join(w.attempt, ".fetchlane-v31"), ready: make(chan struct{}), allocated: total, buffers: s.sequentialPublish.attachBuffers()}
	go b.allocate(run)
	sampled := make(chan struct{})
	go func() { defer close(sampled); b.sampleWrites(run) }()
	closeBatch := func() error {
		b.queue.detachBuffers()
		defer func() { <-sampled }()
		if b.indexed.Load() == 0 {
			// No range file used the reservation. Stop any pending placement.
			stop()
		} else {
			defer stop()
		}
		<-b.ready
		if b.closeDirect != nil {
			b.closeDirect()
		}
		return errors.Join(b.finish(run), root.Close())
	}
	stage := func(ctx context.Context, stream downloaders.RangeStream) error {
		if allowed[stream.Output.RelativePath] != stream.Output.Size {
			return placementUnavailable
		}
		select {
		case <-b.ready:
		case <-ctx.Done():
			return ctx.Err()
		}
		if b.err != nil {
			return b.err
		}
		return b.stage(ctx, stream)
	}
	return stage, closeBatch, nil
}

// The directory belongs to this unpublished batch. If a group fails, remove
// even its successful siblings so no partial index set can be reused. Ordinary
// copies live outside this directory and remain valid for recovery.
func (b *sequenceBatch) finish(ctx context.Context) error {
	var err error
	if b.indexed.Load() > 0 {
		err = ctx.Err()
		if err == nil {
			started := time.Now()
			err = errors.Join(b.file.Truncate(b.next), b.file.Sync())
			dataSync := time.Since(started)
			if err == nil {
				err = b.flushIndexes(ctx)
			}
			if err == nil {
				slog.Info("Baidu transfer stage", "task_id", b.work.id, "attempt_id", b.work.attempt, "stage", "sequential_batch_synced", "bytes", b.received.Load(), "files", b.indexed.Load(), "sync_ms", dataSync.Milliseconds(), "index_flush_ms", (time.Since(started) - dataSync).Milliseconds())
			}
		}
	}
	if b.file != nil {
		err = errors.Join(err, b.file.Close())
	}
	if b.indexed.Load() == 0 || err != nil {
		err = errors.Join(err, b.root.RemoveAll(b.directory))
	}
	return err
}

func (b *sequenceBatch) sampleWrites(ctx context.Context) {
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			slog.Info("Baidu transfer stage", "task_id", b.work.id, "attempt_id", b.work.attempt, "stage", "sequential_write_progress", "bytes", b.received.Load(), "write_slots", len(b.queue.writes), "verification_slots", b.queue.verify.count(), "verification_capacity", b.queue.verify.capacity())
		}
	}
}

func (b *sequenceBatch) allocate(ctx context.Context) {
	defer close(b.ready)
	started := time.Now()
	var placement placementResult
	err := b.root.RemoveAll(b.directory)
	if err == nil {
		err = b.root.MkdirAll(b.directory, 0700)
	}
	if err == nil {
		scratch := filepath.Join(b.directory, "placement")
		var temp string
		select {
		case b.queue.placement <- struct{}{}:
			b.file, temp, placement, err = placeSequentialOutput(ctx, b.root, scratch, b.allocated)
			<-b.queue.placement
		case <-ctx.Done():
			err = ctx.Err()
		}
		if err == nil {
			err = b.root.Rename(temp, filepath.Join(b.directory, "data"))
		}
		if err == nil {
			err = syncStoredAncestors(b.root, b.directory)
		}
		if cleanup := b.root.RemoveAll(scratch); err == nil {
			err = cleanup
		}
	}
	if err == nil {
		b.direct, b.closeDirect, err = openSequentialDirect(b.file)
	}
	b.err = err
	stage := "sequential_placed"
	if err != nil {
		stage = "sequential_placement_unavailable"
	}
	for i, candidate := range placement.attempts {
		slog.Info("Baidu transfer stage", "task_id", b.work.id, "attempt_id", b.work.attempt,
			"stage", "sequential_placement_candidate", "candidate", i+1, "outcome", candidate.outcome, placementLog(candidate.stats))
	}
	slog.Info("Baidu transfer stage", "task_id", b.work.id, "attempt_id", b.work.attempt,
		"stage", stage, "allocated_bytes", b.allocated, "duration_ms", time.Since(started).Milliseconds(),
		"placement_outcome", placement.outcome, "best_observed_pct", placement.best.Weighted, "expanded_count", len(placement.attempts), placementLog(placement.selected))
}

func placementLog(s placementStats) slog.Attr {
	return slog.Group("placement", "first_pct", s.First, "last_pct", s.Last, "min_pct", s.Min, "max_pct", s.Max,
		"weighted_pct", s.Weighted, "bytes_in_front_15_pct", s.Front15, "extents", s.Extents, "physical_runs", s.Runs)
}

func (b *sequenceBatch) stage(ctx context.Context, stream downloaders.RangeStream) error {
	rel := filepath.FromSlash(stream.Output.RelativePath)
	index := sequentialIndex{Version: 1, Task: b.work.id, Owner: b.work.owner, Relative: filepath.ToSlash(rel), Size: stream.Output.Size}
	type pieceResult struct {
		extent sequentialExtent
		err    error
	}
	results := make(chan pieceResult, 16)
	run, cancel := context.WithCancel(ctx)
	defer cancel()
	var pending, seen int
	var failure error
	var finished downloaders.RangeCompletion
	var todo []downloaders.RangeChunk
	for {
		if failure == nil && run.Err() != nil {
			failure = run.Err()
		}
		if failure != nil {
			cancel()
		}
		if failure == nil && len(todo) == 0 {
			todo = stream.Snapshot(seen)
		}
		for failure == nil && pending < cap(results) && len(todo) > 0 {
			chunk := todo[0]
			todo = todo[1:]
			seen++
			pending++
			go func() {
				extent, err := b.appendRange(run, stream.Source, chunk, index.Size)
				results <- pieceResult{extent, err}
			}()
		}
		if pending == 0 && (failure != nil || !finished.SourceModified.IsZero() && len(todo) == 0) {
			break
		}
		signal, final, stopped := stream.Changes, stream.Final, run.Done()
		if failure != nil {
			signal, final, stopped = nil, nil, nil
		}
		select {
		case <-stopped:
		case <-signal:
		case finished = <-final:
			if finished.SourceModified.IsZero() {
				failure = downloaders.ErrInvalidOutput
			}
		case result := <-results:
			pending--
			if result.extent.Length > 0 {
				index.Extents = append(index.Extents, result.extent)
			}
			if result.err != nil && failure == nil {
				failure = result.err
			}
		}
	}
	// Reservations for a file that falls back or is rejected must not retain
	// private blocks in a container used by other outputs.
	keep := false
	defer func() {
		if !keep {
			for _, e := range index.Extents {
				_ = punchSequential(b.file, e.Physical, alignedRange(e.Length))
			}
		}
	}()
	if failure != nil {
		return failure
	}
	slices.SortFunc(index.Extents, func(a, b sequentialExtent) int {
		if a.Logical < b.Logical {
			return -1
		}
		if a.Logical > b.Logical {
			return 1
		}
		return 0
	})
	if _, err := index.validate(b.work.id, b.work.owner, rel, index.Size, index.Digest, b.allocated); err != nil {
		return err
	}
	// Avoid competing with direct writes for journal commits on a shared spindle.
	// Bound retained metadata even for unusually large batches. Overflow uses
	// the original synchronous path, with the same fallback on failure.
	item := pendingIndex{index, finished.SourceModified}
	b.indexMu.Lock()
	deferWrite := len(b.pending) < maxDeferredIndexes && b.pendingRanges+cap(index.Extents) <= maxDeferredExtents
	if deferWrite {
		b.pending = append(b.pending, item)
		b.pendingRanges += cap(index.Extents)
	}
	b.indexMu.Unlock()
	if !deferWrite {
		if err := b.persistIndex(item); err != nil {
			return err
		}
	}
	keep = true
	b.indexed.Add(1)
	return nil
}

// Called once, after every stage has returned and the shared data file is durable.
func (b *sequenceBatch) flushIndexes(ctx context.Context) error {
	// Give the filesystem a chance to share journal commits, without
	// removing the file or directory syncs. Drain all writers before close.
	for group := range slices.Chunk(b.pending, indexWriters) {
		if err := ctx.Err(); err != nil {
			return err
		}
		var wg sync.WaitGroup
		var faults [indexWriters]error
		for i, item := range group {
			wg.Go(func() { faults[i] = b.persistIndex(item) })
		}
		wg.Wait()
		if err := errors.Join(faults[:]...); err != nil {
			return err
		}
	}
	b.pending = nil
	b.pendingRanges = 0
	return ctx.Err()
}

func (b *sequenceBatch) persistIndex(item pendingIndex) (err error) {
	index := item.index
	rel := filepath.FromSlash(index.Relative)
	started := time.Now()
	name := sequentialIndexPath(rel)
	// A rename can succeed before a later stat, mkdir or sync fails. An
	// inline overflow then falls back to ordinary copying, whose cleanup
	// must never see this as the last index and unlink the shared data.
	defer func() {
		if err != nil {
			if cleanup := b.root.Remove(name); cleanup != nil && !errors.Is(cleanup, os.ErrNotExist) {
				err = errors.Join(err, cleanup, downloaders.ErrInvalidOutput)
			}
		}
	}()
	if err := writeStoredJSON(b.root, name, index); err != nil {
		return err
	}
	stat, err := b.root.Lstat(name)
	if err != nil {
		return err
	}
	if err := b.root.MkdirAll(filepath.Dir(rel), 0700); err != nil {
		return err
	}
	receipt := preparedOutput{Indexed: true, Bytes: index.Size, SourceModified: item.modified.UnixNano(), TargetModified: stat.ModTime().UnixNano()}
	if err := savePreparedOutput(b.root, rel, receipt); err != nil {
		return err
	}
	slog.Info("Baidu transfer stage", "task_id", b.work.id, "attempt_id", b.work.attempt, "stage", "sequential_index_prepared", "bytes", index.Size, "ranges", len(index.Extents), "index_ms", time.Since(started).Milliseconds())
	return nil
}

// Shared mappings are fully overwritten and padding cleared before each use.
type mappedBlock struct {
	data []byte
	free func()
}

func (b *sequenceBatch) borrow(n int) ([]byte, func(), error) {
	if b.buffers != nil && b.queue.resources != nil {
		return b.queue.borrowMapping(n)
	}
	if b.buffers == nil || n != pooledMappingSize {
		return sequentialBuffer(n)
	}
	var block mappedBlock
	select {
	case block = <-b.buffers:
	default:
		data, release, err := sequentialBuffer(n)
		if err != nil {
			return nil, nil, err
		}
		block = mappedBlock{data, release}
	}
	return block.data, func() {
		select {
		case b.buffers <- block:
		default:
			block.free()
		}
	}, nil
}

func validStagedRange(chunk downloaders.RangeChunk, data []byte) bool {
	if chunk.StagingCRC != nil {
		return crc32.Checksum(data, crc32.MakeTable(crc32.Castagnoli)) == *chunk.StagingCRC
	}
	sum := rangehash.Sum256(data)
	return strings.EqualFold(chunk.SHA256, hex.EncodeToString(sum[:]))
}

func (b *sequenceBatch) appendRange(ctx context.Context, source io.ReaderAt, chunk downloaders.RangeChunk, size int64) (sequentialExtent, error) {
	if chunk.Offset < 0 || chunk.Offset%sequentialAlignment != 0 || chunk.Length <= 0 || chunk.Length > 32<<20 || chunk.Offset > size-chunk.Length {
		return sequentialExtent{}, downloaders.ErrInvalidOutput
	}
	if err := b.queue.verify.acquire(ctx, b.work.attempt, chunk.Length); err != nil {
		return sequentialExtent{}, err
	}
	defer b.queue.verify.release()
	if err := ctx.Err(); err != nil {
		return sequentialExtent{}, err
	}
	padded := alignedOutput(chunk.Length)
	buf, free, err := b.borrow(int(padded))
	if err != nil {
		return sequentialExtent{}, err
	}
	defer free()
	clear(buf[chunk.Length:])
	if n, err := source.ReadAt(buf[:chunk.Length], chunk.Offset); err != nil {
		return sequentialExtent{}, err
	} else if int64(n) != chunk.Length {
		return sequentialExtent{}, io.ErrUnexpectedEOF
	}
	if !validStagedRange(chunk, buf[:chunk.Length]) {
		return sequentialExtent{}, downloaders.ErrInvalidOutput
	}
	b.queue.appendMu.Lock()
	if err := ctx.Err(); err != nil {
		b.queue.appendMu.Unlock()
		return sequentialExtent{}, err
	}
	offset := b.next
	if offset > b.allocated-padded {
		b.queue.appendMu.Unlock()
		return sequentialExtent{}, downloaders.ErrInvalidOutput
	}
	b.next += padded
	extent := sequentialExtent{chunk.Offset, offset, chunk.Length, chunk.SHA256}
	// Reserve offsets after verification. Enqueue adjacent writes in the same
	// order while worker slots issue I/O independently of checksum work.
	var wg sync.WaitGroup
	faults := make([]error, (len(buf)-1)/sequentialBlock+1)
	planner, adaptive := b.direct.(interface{ writePlan() (io.WriterAt, int) })
enqueue:
	for pos := 0; pos < len(buf); {
		start, block := pos, b.queue.blockSize
		writer := b.direct
		if adaptive {
			next, depth := planner.writePlan()
			writer = next
			// Bound new writes to 3 MiB under pressure even in throughput mode.
			// Already issued writes drain with their original size and priority.
			if depth < cap(b.queue.writes) {
				block = sequentialBlock
			}
			// appendMu serializes admission. Only completions can reduce occupancy
			// while we wait. Already issued requests retain their original priority.
			for depth < cap(b.queue.writes) && len(b.queue.writes) >= depth {
				select {
				case <-b.queue.writeDone:
				case <-ctx.Done():
					faults[start/sequentialBlock] = ctx.Err()
					break enqueue
				}
			}
			if err := ctx.Err(); err != nil {
				faults[start/sequentialBlock] = err
				break enqueue
			}
		}
		select {
		case b.queue.writes <- struct{}{}:
		case <-ctx.Done():
			// Wait for issued writes before returning the shared mapping.
			faults[start/sequentialBlock] = ctx.Err()
			break enqueue
		}
		pos += block
		wg.Go(func() {
			defer func() {
				<-b.queue.writes
				select {
				case b.queue.writeDone <- struct{}{}:
				default:
				}
			}()
			data := buf[start:min(len(buf), start+block)]
			n, err := writer.WriteAt(data, offset+int64(start))
			if err == nil && n != len(data) {
				err = io.ErrShortWrite
			}
			faults[start/sequentialBlock] = err
		})
	}
	b.queue.appendMu.Unlock()
	wg.Wait()
	err = errors.Join(faults...)
	if err == nil {
		b.received.Add(chunk.Length)
	}
	return extent, err
}

func savePreparedOutput(root *os.Root, rel string, receipt preparedOutput) error {
	return writeStoredJSON(root, preparedReceipt(rel), receipt)
}
