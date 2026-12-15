package baidu

import (
	"cmp"
	"context"
	"errors"
	"math"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/MoMoJee/fetchlane/internal/downloaders"
)

const maxParallelFiles = 8
const maxLargeFiles = 3

type preparedFile struct {
	cliFile
	local string
}

type fileResult struct {
	index  int
	id     string
	report transferReport
	err    error
}

type fileSchedule struct {
	mu        sync.Mutex
	limit     int
	remaining map[int]int
	claimed   map[string]bool
	smallPool *dataPool
	linksMu   sync.Mutex
	links     map[string]queuedLink
}

func (s *fileSchedule) lanes(index, pending int) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.remaining[index] = pending
	return distributeFileLanes(s.limit, s.remaining)[index]
}

func distributeFileLanes(limit int, remaining map[int]int) map[int]int {
	allocated := make(map[int]int, len(remaining))
	for index := range remaining {
		// Each file can queue a request even if every TCP slot is busy.
		allocated[index] = 1
	}
	for slots := len(allocated); slots < limit; slots++ {
		best, score := -1, 0.0
		for index, pending := range remaining {
			lanes := allocated[index]
			if lanes >= pending {
				continue
			}
			weight := math.Sqrt(float64(pending)) / float64(lanes+1)
			if weight > score || (weight == score && index < best) {
				best, score = index, weight
			}
		}
		if best < 0 {
			break
		}
		allocated[best]++
	}
	return allocated
}

func (s *fileSchedule) start(index, ranges int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.remaining[index] = ranges
}

func (s *fileSchedule) finish(index int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.remaining, index)
}

func (s *fileSchedule) claim(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.claimed[id] {
		return false
	}
	s.claimed[id] = true
	return true
}

// Alternate large and small files so the first slots are not all occupied by
// large files when a share contains both kinds.
func fileStartOrder(files []preparedFile) []int {
	indices := make([]int, len(files))
	for i := range indices {
		indices[i] = i
	}
	slices.SortStableFunc(indices, func(i, j int) int { return cmp.Compare(files[i].Size, files[j].Size) })
	order := make([]int, 0, len(indices))
	for low, high := 0, len(indices)-1; low <= high; {
		order = append(order, indices[high])
		high--
		if low <= high {
			order = append(order, indices[low])
			low++
		}
	}
	return order
}

func (a *CLIAdapter) downloadOfficialFiles(ctx context.Context, attempt downloaders.Attempt, j *cliJob, folder *os.Root, files []preparedFile, m *cliManifest, share bool) error {
	run, cancel := context.WithCancel(ctx)
	defer cancel()
	largeLimit := maxLargeFiles
	if a.official.requests != nil {
		run = context.WithValue(run, requestTaskKey{}, attempt.ID)
		largeLimit = 5
		throttledLog := make(chan struct{})
		go func() { defer close(throttledLog); a.logRangePressure(run, attempt, j) }()
		defer func() { cancel(); <-throttledLog }()
	}
	var finishBatch func() error
	if attempt.OpenRangeBatch != nil && m.SelfShareRefusal == nil {
		outputs := make([]downloaders.Output, 0, len(files))
		for _, f := range files {
			outputs = append(outputs, downloaders.Output{RelativePath: attempt.Folder + "/" + filepath.ToSlash(f.local), Size: f.Size, ExactSize: true})
		}
		stage, closeBatch, err := attempt.OpenRangeBatch(run, outputs)
		if err != nil {
			return err
		}
		finishBatch = closeBatch
		defer func() {
			if finishBatch != nil {
				_ = finishBatch()
			}
		}()
		j.stageRanges = stage
	}
	order := fileStartOrder(files)
	readyAt := time.Now()
	schedule := &fileSchedule{limit: a.official.budget.limit, remaining: make(map[int]int), claimed: make(map[string]bool), links: make(map[string]queuedLink)}
	schedule.smallPool = a.official.pool(attempt.Priority, min(maxParallelFiles, a.official.budget.limit), "", netip.Addr{})
	defer schedule.smallPool.close()
	maxOpen := maxParallelFiles
	earlyRelease := a.official.requests != nil || j.stageRanges != nil
	if earlyRelease {
		maxOpen += maxParallelFiles
	}
	results := make(chan fileResult, maxOpen)
	bodyFinished := make(chan int, maxOpen)
	receiving := make(map[int]bool, maxParallelFiles)
	active, large := 0, 0
	refusal := m.SelfShareRefusal
	isLarge := func(index int) bool { return files[index].Size > 4*a.official.chunkSize }
	leaveReceiving := func(index int) {
		if receiving[index] {
			delete(receiving, index)
			if isLarge(index) {
				large--
			}
		}
	}
	watermark := 0
	var prefetch <-chan struct{}
	topUp := func() {
		if refusal != nil || watermark >= len(order) || run.Err() != nil {
			return
		}
		end := min(len(order), watermark+prefetchBatch)
		prefetch = a.official.prefetchLinks(run, files, slices.Clone(order[watermark:end]), share, schedule)
		watermark = end
	}
	// The first batch is prepared at one API admission. Refill below the
	// watermark while the current group is receiving data.
	topUp()
	if prefetch != nil {
		<-prefetch
	}
	startNext := func() bool {
		position := slices.IndexFunc(order, func(i int) bool { return large < largeLimit || !isLarge(i) })
		if position < 0 {
			return false
		}
		index := order[position]
		order = slices.Delete(order, position, position+1)
		if position < watermark {
			watermark--
		}
		if isLarge(index) {
			large++
		}
		if watermark <= largeLimit {
			select {
			case <-prefetch:
				topUp()
			default:
			}
		}
		entry := files[index]
		verified := m.VerifiedFiles[entry.local]
		ranges := int((max(entry.Size, 1)-1)/a.official.chunkSize + 1)
		fileQueuedMS := time.Since(readyAt).Milliseconds()
		schedule.start(index, ranges)
		receiving[index] = true
		active++
		go func() {
			result := fileResult{index: index}
			if matchesCLIFile(run, folder, entry.local, entry.cliFile) && (refusal == nil || verified || isMD5(entry.MD5)) {
				schedule.prefetched(entry, entryID(entry))
				j.bytes.Add(entry.Size)
			} else {
				var onBody func()
				if earlyRelease {
					onBody = func() {
						schedule.finish(index)
						bodyFinished <- index
					}
				}
				result.report, result.id, result.err = a.fetchOfficial(run, attempt, j, folder, entry, index, share, refusal, schedule, onBody)
				if result.err == nil {
					detail := map[string]any{"file_index": index, "bytes": entry.Size, "file_queue_ms": fileQueuedMS}
					if !result.report.First.Before(readyAt) && !result.report.First.IsZero() {
						detail["file_wait_ms"] = result.report.First.Sub(readyAt).Milliseconds()
					}
					if !result.report.First.IsZero() {
						detail["body_ms"] = result.report.Last.Sub(result.report.First).Milliseconds()
						detail["post_body_verify_ms"] = result.report.Verified.Sub(result.report.Last).Milliseconds()
					}
					logBaiduStage(attempt, "file_verified", detail)
				}
			}
			schedule.finish(index)
			results <- result
		}()
		return true
	}
	fill := func() {
		for run.Err() == nil && active < maxOpen && len(receiving) < maxParallelFiles && startNext() {
		}
	}
	fill()
	var staged chan struct{}
	var stageQueue chan downloaders.Output
	if attempt.StageOutput != nil && refusal == nil {
		stageQueue = make(chan downloaders.Output, 2)
		staged = make(chan struct{})
		go func() {
			defer close(staged)
			for output := range stageQueue {
				if err := attempt.StageOutput(run, output); err != nil {
					// A slow or unavailable persistent volume can be retried by the
					// finalizer. Verified SSD outputs remain the source of truth.
					if run.Err() != nil {
						break
					}
					logBaiduStage(attempt, "prepare_output_deferred", map[string]any{"error": diagnosticForLog(err)})
				}
			}
		}()
	}
	var firstErr error
	var fallbacks []fileResult
	for active > 0 {
		var result fileResult
		select {
		case index := <-bodyFinished:
			if !receiving[index] {
				continue
			}
			leaveReceiving(index)
			if firstErr == nil {
				fill()
			}
			logBaiduStage(attempt, "file_body_complete", map[string]any{
				"file_index": index, "bytes": files[index].Size, "receiving_files": len(receiving),
				"receiving_large_files": large, "awaiting_verification_or_storage": active - len(receiving),
			})
			continue
		case result = <-results:
		}
		active--
		leaveReceiving(result.index)
		if result.err == nil {
			if !result.report.Verified.IsZero() {
				key := files[result.index].local
				if !m.VerifiedFiles[key] {
					mergeTransferReport(&m.Report, result.report)
				}
				if m.VerifiedFiles == nil {
					m.VerifiedFiles = make(map[string]bool)
				}
				m.VerifiedFiles[key] = true
				if err := saveCLIManifest(folder, *m); err != nil && firstErr == nil {
					firstErr = err
					cancel()
				}
			}
		} else if share && refusal == nil && a.fallback && mayCLIFallback(result.err) && run.Err() == nil {
			fallbacks = append(fallbacks, result)
		} else if firstErr == nil {
			firstErr = result.err
			cancel()
		}
		if firstErr == nil {
			fill()
			if stageQueue != nil && result.err == nil && !result.report.staged {
				select {
				case stageQueue <- downloaders.Output{RelativePath: attempt.Folder + "/" + filepath.ToSlash(files[result.index].local), Size: files[result.index].Size}:
				default:
					// A busy publisher can leave this verified SSD file to finalization.
					// Never let the bounded copy queue stop refilling download slots.
					logBaiduStage(attempt, "prepare_output_deferred", map[string]any{"file_index": result.index, "reason": "queue_full"})
				}
			}
		}
	}
	if stageQueue != nil {
		close(stageQueue)
		<-staged
	}
	// Keep a successful batch live through its final sync and index writes.
	// Failed downloads already canceled run, and the caller can still cancel.
	if finishBatch != nil {
		err := finishBatch()
		finishBatch = nil
		if firstErr == nil {
			firstErr = err
		}
	}
	cancel()
	if prefetch != nil {
		<-prefetch
	}
	if firstErr != nil {
		return firstErr
	}
	// The CLI uses a single temporary output. Run it after all Range writers
	// have exited, and reclaim only the unsuccessful file's checkpoint.
	for _, result := range fallbacks {
		f := files[result.index]
		m.UsedCLI = true
		j.state.Store(new("cli_downloading"))
		logBaiduStage(attempt, "cli_fallback", map[string]any{"error": diagnosticForLog(result.err)})
		if err := dropRangePartial(folder, result.id); err != nil {
			return errors.Join(result.err, err)
		}
		if err := a.fetchFile(ctx, folder, filepath.Join(a.ssd, attempt.Folder, cliPart), f.local, f.cliFile); err != nil {
			return errors.Join(err, result.err)
		}
		j.bytes.Add(f.Size)
	}
	return ctx.Err()
}

func (a *CLIAdapter) logRangePressure(ctx context.Context, attempt downloaders.Attempt, j *cliJob) {
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			task, active, waiting := a.official.requests.occupancy(attempt.ID)
			tcp, peak := a.official.budget.occupancy()
			logBaiduStage(attempt, "range_scheduler", map[string]any{
				"task_requests": task, "active_requests": active, "waiting_requests": waiting, "tcp": tcp, "process_peak_tcp": peak,
				"range_received_bytes": j.activity.body.Load(), "retry_received_bytes": j.activity.retry.Load(), "probe_received_bytes": j.activity.probe.Load(), "verified_bytes": j.bytes.Load(),
			})
		}
	}
}

func dropRangePartial(folder *os.Root, id string) error {
	if id == "" {
		return nil
	}
	for _, suffix := range []string{".part", ".json", ".json.tmp"} {
		err := folder.Remove(".fetchlane-baidu-range-" + id + suffix)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}
