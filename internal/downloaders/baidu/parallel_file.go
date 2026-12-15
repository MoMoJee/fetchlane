package baidu

import (
	"context"
	"crypto/md5"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"hash"
	"hash/crc32"
	"io"
	"maps"
	"net/http/httptrace"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/MoMoJee/fetchlane/internal/downloaders"
	"github.com/MoMoJee/fetchlane/internal/httpapi"
)

type rangeManifest struct {
	ID, Path, MD5 string
	Size, Chunk   int64
	Parts         map[int]string
	First, Last   time.Time
}

type rangeFile struct {
	mu          sync.Mutex
	writeMu     sync.Mutex
	folder      *os.Root
	data        *os.File
	manifest    string
	state       rangeManifest
	dirty       int
	pending     chan error
	checkErr    error
	flushed     time.Time
	progress    func(int64)
	completed   []downloaders.RangeChunk
	notify      chan struct{}
	digestReady chan struct{}
}

func openRangeFile(ctx context.Context, folder *os.Root, meta file, chunk int64, progress func(int64)) (*rangeFile, error) {
	id := fileID(meta)
	if meta.Size < 0 || meta.Size/chunk > 4_000_000 {
		return nil, rangeProblem("baidu_file_size", "Baidu file exceeds supported range count")
	}
	if id == "" || strings.IndexFunc(id, func(r rune) bool { return r < '0' || r > '9' }) >= 0 {
		return nil, rangeProblem("baidu_file_id", "Baidu did not return a usable file identifier")
	}
	base := ".fetchlane-baidu-range-" + id
	state := rangeManifest{ID: id, Path: meta.Path, MD5: meta.MD5, Size: meta.Size, Chunk: chunk, Parts: make(map[int]string)}
	var saved rangeManifest
	if raw, err := folder.ReadFile(base + ".json"); err == nil {
		if json.Unmarshal(raw, &saved) != nil || saved.ID != id || saved.Path != meta.Path || saved.Size != meta.Size || !strings.EqualFold(saved.MD5, meta.MD5) || (saved.Chunk != chunk && !(chunk == 16<<20 && saved.Chunk == rangeBytes || chunk == rangeBytes && saved.Chunk == 16<<20)) {
			return nil, rangeProblem("baidu_checkpoint_identity", "Baidu file differs from the existing download checkpoint")
		}
		state.Chunk = saved.Chunk
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	data, err := folder.OpenFile(base+".part", os.O_RDWR|os.O_CREATE, 0600)
	if err != nil {
		return nil, err
	}
	r := &rangeFile{folder: folder, data: data, manifest: base + ".json", state: state, flushed: time.Now(), progress: progress}
	// Verify the bytes behind each durable receipt. An incomplete or altered
	// interval becomes pending again even if the file has its full sparse size.
	var restored int64
	for i, expected := range saved.Parts {
		if err := ctx.Err(); err != nil {
			data.Close()
			return nil, err
		}
		if i < 0 || i >= r.count() {
			continue
		}
		span := r.span(i)
		hash := sha256.New()
		n, err := io.Copy(hash, io.NewSectionReader(data, span.start, span.length()))
		if err == nil && n == span.length() && hex.EncodeToString(hash.Sum(nil)) == expected {
			r.state.Parts[i] = expected
			restored += n
		}
	}
	if restored > 0 {
		r.state.First = saved.First
		r.state.Last = saved.Last
		progress(restored)
	}
	if err := data.Truncate(meta.Size); err != nil {
		data.Close()
		return nil, err
	}
	return r, nil
}

func (r *rangeFile) count() int {
	if r.state.Size == 0 {
		return 0
	}
	return int((r.state.Size-1)/r.state.Chunk + 1)
}
func (r *rangeFile) span(i int) byteRange {
	start := int64(i) * r.state.Chunk
	return byteRange{start: start, end: start + min(r.state.Chunk, r.state.Size-start) - 1}
}
func (r *rangeFile) initial() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.state.First.IsZero() {
		r.state.First = time.Now().UTC()
	}
}
func (r *rangeFile) commit(i int, hash string) error {
	return r.commitChecked(i, hash, nil)
}
func (r *rangeFile) commitChecked(i int, hash string, check *uint32) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.pending != nil {
		select {
		case r.checkErr = <-r.pending:
			r.pending = nil
		default:
		}
	}
	if r.checkErr != nil {
		return r.checkErr
	}
	r.state.Parts[i] = hash
	if r.digestReady != nil {
		select {
		case r.digestReady <- struct{}{}:
		default:
		}
	}
	if r.notify != nil {
		span := r.span(i)
		r.completed = append(r.completed, downloaders.RangeChunk{Offset: span.start, Length: span.length(), SHA256: hash, StagingCRC: check})
		select {
		case r.notify <- struct{}{}:
		default:
		}
	}
	r.state.Last = time.Now().UTC()
	r.progress(r.span(i).length())
	r.dirty++
	if r.pending == nil && (r.dirty >= 64 || time.Since(r.flushed) >= 2*time.Second) {
		// Only completed, immutable ranges enter this snapshot. Data must be
		// durable before its receipt. Coalesce later commits behind one writer.
		snapshot := r.state
		snapshot.Parts = maps.Clone(snapshot.Parts)
		done := make(chan error, 1)
		r.pending = done
		r.dirty = 0
		r.flushed = time.Now()
		go func() { done <- r.persist(snapshot) }()
	}
	return nil
}

func (r *rangeFile) persist(snapshot rangeManifest) error {
	if err := r.data.Sync(); err != nil {
		return err
	}
	return saveAtomicJSON(r.folder, r.manifest, snapshot)
}

// Called after all range writers have joined, before closing or renaming data.
func (r *rangeFile) flushLocked() error {
	if r.pending != nil {
		r.checkErr = <-r.pending
		r.pending = nil
		if r.checkErr == nil && r.dirty == 0 {
			return nil
		}
	}
	if r.checkErr != nil {
		return r.checkErr
	}
	if err := r.persist(r.state); err != nil {
		return err
	}
	r.dirty = 0
	r.flushed = time.Now()
	return nil
}

func saveAtomicJSON(folder *os.Root, name string, value any) error {
	raw, err := json.Marshal(value)
	if err != nil {
		return err
	}
	tmp := name + ".tmp"
	f, err := folder.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0600)
	if err != nil {
		return err
	}
	_, err = f.Write(raw)
	if err == nil {
		err = f.Sync()
	}
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	if err := folder.Rename(tmp, name); err != nil {
		return err
	}
	return syncDirectory(folder)
}

type transferReport struct {
	staged       bool             // this live batch owns the prepared output; never persisted
	Bytes        int64            `json:"bytes"`
	First        time.Time        `json:"body_started_at"`
	Last         time.Time        `json:"body_finished_at"`
	Verified     time.Time        `json:"verified_at"`
	Ranges       int              `json:"ranges"`
	Retries      int64            `json:"range_retries"`
	Nodes        []netip.Addr     `json:"cdn_ips,omitempty"`
	Measurements []cdnMeasurement `json:"cdn_measurements,omitempty"`
}

type cdnMeasurement struct {
	Host       string         `json:"host"`
	IP         netip.Addr     `json:"ip"`
	Bytes      int64          `json:"bytes"`
	DurationMS int64          `json:"connection_ms"`
	Requests   int64          `json:"requests"`
	Failures   int64          `json:"failures"`
	SampledAt  time.Time      `json:"sampled_at"`
	LastIssue  map[string]any `json:"last_issue,omitempty"`
}

func nodeKey(node cdnNode) string { return node.url.Hostname() + "/" + node.ip.String() }

func cdnRate(node cdnNode, history map[string]cdnMeasurement) float64 {
	m := history[nodeKey(node)]
	if m.Requests == 0 || m.DurationMS <= 0 || time.Since(m.SampledAt) > 2*time.Minute {
		return max(1, node.speed)
	}
	return max(1, float64(m.Bytes)*1000/float64(m.DurationMS))
}

func allocateCDNLanes(total int, nodes []cdnNode, history map[string]cdnMeasurement) []int {
	lanes := make([]int, len(nodes))
	if len(nodes) == 0 {
		return lanes
	}
	weights := make([]float64, len(nodes))
	for i, node := range nodes {
		weights[i] = cdnRate(node, history)
	}
	peak := slices.Max(weights)
	fastest := slices.Index(weights, peak)
	for i := range weights {
		weights[i] = max(1.0/32, weights[i]/peak)
	}
	for assigned := 0; assigned < total; assigned++ {
		best := 0
		for i := 1; i < len(nodes); i++ {
			if weights[i]/float64(lanes[i]+1) > weights[best]/float64(lanes[best]+1) {
				best = i
			}
		}
		// Cap the slower node's share further near completion. Remaining
		// lanes go to the better measured connection, not idle reservation.
		if weights[best] < 0.25 && lanes[best] >= max(1, total/12) {
			best = fastest
		}
		lanes[best]++
	}
	return lanes
}

func initialCDNLanes(size int64, healthyNodes int) int {
	if size >= 1<<30 && healthyNodes >= 2 {
		return 24
	}
	return 2
}

func (p *parallelEngine) downloadFile(ctx context.Context, folder *os.Root, name string, meta file, priority int, progress func(int64), activity *fileTransfer) (report transferReport, err error) {
	f, err := openRangeFile(ctx, folder, meta, p.chunkSize, progress)
	if err != nil {
		return report, err
	}
	defer f.data.Close()
	waitDigest, stopDigest := f.startDigest(ctx, meta)
	defer stopDigest()
	var final chan downloaders.RangeCompletion
	var staged <-chan error
	var stageErr error
	if activity.stageRanges != nil && meta.Size >= 16<<20 {
		stageCtx, cancelStage := context.WithCancel(ctx)
		defer cancelStage()
		final = make(chan downloaders.RangeCompletion, 1)
		f.notify = make(chan struct{}, 1)
		for i, digest := range f.state.Parts {
			span := f.span(i)
			f.completed = append(f.completed, downloaders.RangeChunk{Offset: span.start, Length: span.length(), SHA256: digest})
		}
		done := make(chan error, 1)
		staged = done
		stream := downloaders.RangeStream{
			Output: downloaders.Output{RelativePath: activity.output, Size: meta.Size, ExactSize: true}, Source: f.data, Changes: f.notify, Final: final,
			Snapshot: func(from int) []downloaders.RangeChunk {
				f.mu.Lock()
				defer f.mu.Unlock()
				return slices.Clone(f.completed[from:])
			},
		}
		go func() { done <- activity.stageRanges(stageCtx, stream) }()
		defer func() {
			cancelStage()
			if staged != nil {
				<-staged
			}
		}()
	}
	defer func() {
		if err != nil && (f.dirty > 0 || f.pending != nil) {
			err = errors.Join(err, f.flushLocked())
		}
	}()
	if err := folder.MkdirAll(filepath.Dir(name), 0700); err != nil {
		return report, err
	}
	normal := activity.sharedPool
	if normal == nil {
		normal = p.pool(priority, 1, "", netip.Addr{})
		defer normal.close()
	}
	var control struct {
		refs    []rangeReference
		signed  []*url.URL
		entry   *url.URL
		retries int64
	}
	if meta.Link != "" {
		control.entry, _ = parseOfficialLink(meta.Link)
	}
	remember := func(link *url.URL) {
		if link == nil {
			return
		}
		for i, old := range control.signed {
			if old.Hostname() == link.Hostname() {
				control.signed[i] = link
				return
			}
		}
		if len(control.signed) < maxCandidates {
			control.signed = append(control.signed, link)
		}
	}

	var nodes []netip.Addr
	var ranked []cdnNode
	waveLanes, previousLanes := 2, 0
	var previousRate float64
	history := map[string]cdnMeasurement{}
	tried := make(map[int]bool)
	fetch := func(i int) (string, *url.URL, error) {
		var last error
		for n := 0; n < 4; n++ {
			if err := ctx.Err(); err != nil {
				return "", nil, err
			}
			trial, cancel := context.WithTimeout(ctx, 90*time.Second)
			if control.entry == nil {
				activity.setPhase(fileLink)
				entry, err := p.officialLink(trial, meta)
				if err != nil {
					cancel()
					last = err
					if !retryableRange(err) || n == 3 {
						break
					}
					control.retries++
					if err := p.backoff(ctx, err, n); err != nil {
						return "", nil, err
					}
					continue
				}
				control.entry = entry
			}
			dst := activity.observe(io.NewOffsetWriter(f.data, f.span(i).start), func() {
				activity.setPhase(fileReceiving)
				f.initial()
			}, nil, tried[i])
			tried[i] = true
			digest, link, err := p.normal(trial, normal, control.entry, meta, f.span(i), dst)
			cancel()
			if err == nil {
				return digest, link, nil
			}
			last = err
			var native *httpapi.Problem
			expired := errors.As(err, &native) && (native.HTTPStatus == 401 || native.HTTPStatus == 403 && !throttled(native))
			if expired {
				control.entry = nil
			}
			if !(retryableRange(err) || expired && n == 0) || n == 3 {
				break
			}
			control.retries++
			if err := p.backoff(ctx, err, n); err != nil {
				return "", nil, err
			}
		}
		return "", nil, last
	}
	// Initial discovery samples distinct offsets spread across the entire file.
	// For small fixtures/files at least one range remains for the selected pools.
	sampleCount := min(8, 3+f.count()/32, f.count())
	if f.count() <= 4 {
		sampleCount = f.count()
	}
	if p.requests != nil && f.count() > 1 {
		sampleCount = 2
	}
	samples := make([]int, 0, sampleCount)
	for step := 0; step < sampleCount; step++ {
		samples = append(samples, step*(f.count()-1)/max(1, sampleCount-1))
	}
	discover := func() error {
		control.refs = nil
		for _, i := range samples {
			if hash, ok := f.state.Parts[i]; ok {
				if len(control.refs) < 2 {
					control.refs = append(control.refs, rangeReference{f.span(i), hash})
				}
				continue
			}
			digest, link, err := fetch(i)
			if err != nil {
				return err
			}
			if err := f.commit(i, digest); err != nil {
				return err
			}
			remember(link)
			if len(control.refs) < 2 {
				control.refs = append(control.refs, rangeReference{f.span(i), digest})
			}
		}
		return nil
	}
	requiredRefs := 2
	if p.requests != nil && f.count() > 2 {
		requiredRefs = 1
		activity.setPhase(fileProbing)
		// One short trusted reference starts the first wave. After expiry,
		// the normal path can discover additional signed domains by offset.
		if control.entry == nil {
			control.entry, _ = p.officialLink(ctx, meta)
		}
		if control.entry != nil {
			span := f.span(f.count() / 2)
			span.end = min(span.end, span.start+(256<<10)-1)
			trial, stop := context.WithTimeout(ctx, 10*time.Second)
			dst := observedWriter{Writer: io.Discard, onWrite: func(n int) { activity.activity.probe.Add(int64(n)) }}
			digest, signed, err := p.normal(trial, normal, control.entry, meta, span, dst)
			stop()
			if err == nil {
				remember(signed)
				control.refs = append(control.refs, rangeReference{span, digest})
			}
		}
		if len(control.refs) < requiredRefs || len(control.signed) == 0 {
			control.entry = nil
			if err := discover(); err != nil {
				return report, err
			}
		}
	} else if err := discover(); err != nil {
		return report, err
	}

	noProgress := 0
	for len(f.state.Parts) < f.count() {
		if err := ctx.Err(); err != nil {
			return report, err
		}
		before := len(f.state.Parts)
		if len(control.signed) == 0 && len(control.refs) >= requiredRefs && noProgress < 2 {
			// After a restart or expiry, renew through normal requests on distinct pending offsets.
			for i := 0; i < f.count() && len(f.state.Parts)-before < min(sampleCount, 4); i++ {
				candidate := (i + f.count()/2) % f.count()
				if _, ok := f.state.Parts[candidate]; ok {
					continue
				}
				digest, link, err := fetch(candidate)
				if err != nil {
					return report, err
				}
				if err := f.commit(candidate, digest); err != nil {
					return report, err
				}
				remember(link)
			}
		}
		failed := int64(0)
		if len(control.signed) > 0 && len(control.refs) >= requiredRefs && noProgress < 2 {
			ranked = slices.DeleteFunc(ranked, func(node cdnNode) bool { return time.Now().After(node.expires) })
			if len(ranked) == 0 {
				normal.close()
				activity.setPhase(fileProbing)
				ranked = p.rank(ctx, control.signed, meta, control.refs, priority, activity.activity)
			}
			if len(ranked) > 0 {
				for _, node := range ranked {
					if len(nodes) < 32 && !containsNode(nodes, node.ip) {
						nodes = append(nodes, node.ip)
					}
				}
				var err error
				activity.setPhase(fileReceiving)
				pending := f.count() - len(f.state.Parts)
				// V32 observes each CDN during the wave. Keep the remaining
				// lanes available to faster peers when one node slows down.
				if p.requests != nil {
					waveLanes = p.requests.limit
				} else if previousLanes == 0 {
					waveLanes = initialCDNLanes(meta.Size, len(ranked))
				}
				lanes := min(waveLanes, activity.lanes(pending), pending)
				waveStarted := time.Now()
				waveBefore := len(f.state.Parts)
				failed, err = p.runCDNWithLanes(ctx, f, meta, ranked, priority, history, tried, activity, lanes)
				if p.requests == nil {
					completed := len(f.state.Parts) - waveBefore
					rate := float64(completed) / max(0.001, time.Since(waveStarted).Seconds())
					if failed > 0 && failed*4 > int64(completed) || previousLanes > 0 && lanes > previousLanes && rate < previousRate*0.85 {
						waveLanes = max(2, lanes/2)
					} else if completed > 0 && (previousRate == 0 || rate >= previousRate*1.10 || lanes == 2 && previousLanes == 2 && rate >= previousRate) {
						waveLanes = max(lanes+1, lanes*2)
					}
					previousLanes, previousRate = lanes, rate
				}
				control.retries += failed
				if err != nil {
					return report, err
				}
			}
		}
		if len(f.state.Parts) == before {
			noProgress++
			control.signed, ranked = nil, nil
			// Keep using the paced official path if no signed candidate is usable.
			for i := 0; i < f.count(); i++ {
				if _, ok := f.state.Parts[i]; ok {
					continue
				}
				digest, link, err := fetch(i)
				if err != nil {
					return report, err
				}
				if err := f.commit(i, digest); err != nil {
					return report, err
				}
				if noProgress < 2 {
					remember(link)
				}
				break
			}
		} else if noProgress < 2 {
			if failed > 0 {
				control.entry = nil
				// A successful wave can still expose a stalled node. Its live
				// rate lowers its next allocation without discarding good URLs.
			}
			noProgress = 0
		}
	}

	if activity.bodyComplete != nil {
		activity.bodyComplete()
	}

	if err := f.flushLocked(); err != nil {
		return report, err
	}
	activity.setPhase(fileVerifying)
	if err := waitDigest(); err != nil {
		return report, err
	}
	if staged != nil {
		info, err := f.data.Stat()
		if err != nil {
			return report, err
		}
		final <- downloaders.RangeCompletion{SourceModified: info.ModTime()}
		stageErr = <-staged
		staged = nil
		if stageErr != nil && errors.Is(stageErr, downloaders.ErrInvalidOutput) {
			return report, stageErr
		}
	}
	if err := f.data.Close(); err != nil {
		return report, err
	}
	if err := folder.Rename(strings.TrimSuffix(f.manifest, ".json")+".part", name); err != nil {
		return report, err
	}
	if err := syncDirectory(folder); err != nil {
		return report, err
	}
	measurements := make([]cdnMeasurement, 0, len(history))
	for _, value := range history {
		measurements = append(measurements, value)
	}
	return transferReport{staged: final != nil && stageErr == nil, Bytes: meta.Size, First: f.state.First, Last: f.state.Last, Verified: time.Now().UTC(), Ranges: f.count(), Retries: control.retries, Nodes: nodes, Measurements: measurements}, nil
}

func containsNode(list []netip.Addr, ip netip.Addr) bool {
	for _, other := range list {
		if ip == other {
			return true
		}
	}
	return false
}

func (p *parallelEngine) runCDNWithLanes(ctx context.Context, f *rangeFile, meta file, nodes []cdnNode, priority int, history map[string]cdnMeasurement, tried map[int]bool, activity *fileTransfer, budget int) (int64, error) {
	var todo []int
	for i := 0; i < f.count(); i++ {
		if _, ok := f.state.Parts[i]; !ok {
			todo = append(todo, i)
		}
	}
	lanes := min(budget, len(todo))
	if lanes <= 0 || len(nodes) == 0 {
		return 0, nil
	}
	if p.requests == nil && len(todo) > lanes*3 {
		todo = todo[:lanes*3]
	}
	run, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	var wg sync.WaitGroup
	var next, failures atomic.Int64
	refresh := waveDeadline(time.Now(), nodes, p.requests != nil)
	task, _ := ctx.Value(requestTaskKey{}).(string)
	plan := allocateCDNLanes(lanes, nodes, history)
	var live *liveCDN
	if p.requests != nil && len(nodes) > 1 {
		live = newLiveCDN(nodes, history, time.Now())
	}
	pools := make([]*dataPool, len(nodes))
	for i, node := range nodes {
		workers := plan[i]
		if live != nil {
			workers = lanes
		}
		if workers == 0 {
			continue
		}
		pool := p.pool(priority, workers, node.url.Hostname(), node.ip)
		pool.expireDialsAt(node.expires)
		defer pool.close()
		pools[i] = pool
	}
	var reportMu sync.Mutex
	workerLoop := func(worker, workers, fixed int) {
		consecutive, previous := 0, -1
		for run.Err() == nil && time.Now().Before(refresh) && next.Load() < int64(len(todo)) {
			if p.requests != nil && task != "" && worker > 0 {
				wait, done := context.WithDeadline(run, minTime(refresh, time.Now().Add(time.Minute)))
				err := p.requests.waitWorker(wait, task, worker, workers)
				done()
				if err != nil {
					return
				}
			}
			index := int(next.Add(1) - 1)
			if index >= len(todo) {
				return
			}
			assigned := fixed
			if live != nil {
				assigned = live.assign(time.Now(), previous)
				if assigned < 0 {
					return
				}
				if previous >= 0 && assigned != previous {
					if active, _ := p.budget.occupancy(); active >= p.budget.limit {
						pools[previous].close()
					}
				}
				previous = assigned
			} else if !time.Now().Before(nodes[assigned].expires) {
				return
			}
			node, pool := nodes[assigned], pools[assigned]
			part := todo[index]
			reportMu.Lock()
			retry := tried[part]
			tried[part] = true
			reportMu.Unlock()
			span := f.span(part)
			started := time.Now()
			until := node.expires
			if p.requests != nil {
				until = minTime(started.Add(time.Minute), until)
			}
			var connected atomic.Bool
			trial, stop, reset, idled := p.cdnRangeContext(run, until, func() {
				if live != nil && connected.CompareAndSwap(false, true) {
					live.startBody(assigned, time.Now())
				}
			})
			writer := io.NewOffsetWriter(f.data, span.start)
			counter := &countingRangeWriter{dst: writer, writeMu: &f.writeMu}
			var watched io.Writer = counter
			var alternate *cdnNode
			if live != nil {
				watched = observedWriter{Writer: watched, onWrite: func(n int) { live.nodes[assigned].received.Add(int64(n)) }}
				if !retry && span.length() >= 4<<20 {
					counter.move = func(saved int64, elapsed time.Duration) bool {
						if next.Load() < int64(len(todo)) || elapsed < 2*time.Second || span.length()-saved < 1<<20 {
							return false
						}
						_, active, waiting := p.requests.occupancy(task)
						if active > max(1, lanes/4) || waiting != 0 {
							return false
						}
						reportMu.Lock()
						alternate = fasterTailNode(nodes, history, node, saved, span.length()-saved, elapsed)
						reportMu.Unlock()
						return alternate != nil
					}
				}
			}
			var dst io.Writer = watched
			// Keep SHA-256 for the checkpoint and publication index. Reuse that digest
			// when a transient CRC32C confirms that SSD staging preserved the bytes.
			var check hash.Hash32
			if f.notify != nil {
				check = crc32.New(crc32.MakeTable(crc32.Castagnoli))
				dst = io.MultiWriter(watched, check)
			}
			hash, redirect, err := p.readRange(trial, pool, node.url, span, f.state.Size, activity.observe(dst, f.initial, reset, retry))
			stop()
			failed := err != nil || redirect != nil
			moving := errors.Is(err, errMoveTail)
			if live != nil {
				live.finish(assigned, connected.Load(), failed && !moving, time.Now())
			}
			saved := counter.bytes
			reportMu.Lock()
			key := nodeKey(node)
			measure := history[key]
			measure.Host, measure.IP = node.url.Hostname(), node.ip
			measure.SampledAt = time.Now().UTC()
			measure.Requests++
			measure.DurationMS += time.Since(started).Milliseconds()
			if failed && !moving {
				measure.Failures++
				if detail := diagnosticForLog(err); detail != nil {
					measure.LastIssue = detail
				}
			}
			if !failed || p.requests != nil {
				measure.Bytes += saved
			}
			if measure.Requests > 1 || len(history) < 32 {
				history[key] = measure
			}
			reportMu.Unlock()
			if failed && (moving || idled.Load()) && p.requests != nil && run.Err() == nil && saved > 0 && saved < span.length() {
				for _, alt := range nodes {
					if moving && nodeKey(alt) != nodeKey(*alternate) {
						continue
					}
					if nodeKey(alt) == key || time.Until(alt.expires) < time.Second {
						continue
					}
					hash, redirect, err = p.finishRangeTail(run, f, span, saved, alt, priority, activity)
					if err == nil && redirect == nil {
						activity.activity.resumed.Add(saved)
						if moving {
							activity.activity.handoffs.Add(1)
						}
					}
					break
				}
			}
			if err != nil || redirect != nil {
				if err != nil && isWriteFailure(err) {
					cancel(err)
					return
				}
				failures.Add(1)
				consecutive++
				if consecutive >= 2 {
					return
				}
				continue
			}
			consecutive = 0
			var stagingCRC *uint32
			if !failed && check != nil {
				value := check.Sum32()
				stagingCRC = &value
			}
			if err := f.commitChecked(part, hash, stagingCRC); err != nil {
				cancel(err)
				return
			}
			if p.requests == nil && p.budget.higherWaiting(priority) {
				pool.close()
				return
			}
		}
	}
	if live != nil {
		for i := range lanes {
			wg.Go(func() { workerLoop(i, lanes, -1) })
		}
	} else {
		for i, workers := range plan {
			for j := range workers {
				wg.Go(func() { workerLoop(j, workers, i) })
			}
		}
	}
	wg.Wait()
	return failures.Load(), context.Cause(run)
}

// Dynamic scheduling can keep feeding healthy peers while an older range
// finishes. Each assignment still checks its own node expiry; only the wave
// uses the latest expiry. The legacy scheduler retains its sampling interval.
func waveDeadline(now time.Time, nodes []cdnNode, dynamic bool) time.Time {
	if !dynamic {
		return now.Add(time.Minute)
	}
	last := now
	for _, node := range nodes {
		if node.expires.After(last) {
			last = node.expires
		}
	}
	return last
}

// A signed link has a deadline for starting a request. Once a connection is
// admitted, expiry does not cancel a responsive body. An idle timeout or a
// deliberate tail handoff can preserve the prefix already written.
func (p *parallelEngine) cdnRangeContext(ctx context.Context, admitUntil time.Time, admitted func()) (context.Context, func(), func(), *atomic.Bool) {
	var trial context.Context
	var cancel context.CancelFunc
	var admission *time.Timer
	if p.requests == nil {
		trial, cancel = context.WithDeadline(ctx, minTime(admitUntil, time.Now().Add(90*time.Second)))
	} else {
		trial, cancel = context.WithCancel(ctx)
		admission = time.AfterFunc(time.Until(admitUntil), cancel)
	}
	idled := new(atomic.Bool)
	idle := time.AfterFunc(time.Hour, func() { idled.Store(true); cancel() })
	idle.Stop()
	reset := func() { idle.Reset(p.rangeIdle) }
	trial = httptrace.WithClientTrace(trial, &httptrace.ClientTrace{GotConn: func(httptrace.GotConnInfo) {
		if admission != nil {
			admission.Stop()
		}
		admitted()
		reset()
	}})
	stop := func() {
		cancel()
		if admission != nil {
			admission.Stop()
		}
		idle.Stop()
	}
	return trial, stop, reset, idled
}

var errMoveTail = errors.New("resume slow suffix on a faster node")

// Require recent completed transfers, not just a fast initial probe. A handoff
// closes the original request before reserving a new slot for the exact suffix.
func fasterTailNode(nodes []cdnNode, history map[string]cdnMeasurement, current cdnNode, saved, left int64, elapsed time.Duration) *cdnNode {
	rate := float64(saved) / elapsed.Seconds()
	if float64(left) < 2.5*rate {
		return nil
	}
	best := 4 * rate
	var candidate *cdnNode
	for i, n := range nodes {
		m := history[nodeKey(n)]
		if nodeKey(n) == nodeKey(current) || time.Until(n.expires) < 5*time.Second || m.Requests < 2 || m.Failures != 0 || m.DurationMS <= 0 || time.Since(m.SampledAt) > 15*time.Second {
			continue
		}
		if speed := cdnRate(n, history); speed > best {
			candidate, best = &nodes[i], speed
		}
	}
	return candidate
}

type countingRangeWriter struct {
	dst     io.Writer
	writeMu *sync.Mutex
	bytes   int64
	first   time.Time
	move    func(int64, time.Duration) bool
}

func (w *countingRangeWriter) Write(data []byte) (int, error) {
	// Serialize only the per-inode staging syscall. Keep TLS, hashing and
	// callbacks parallel and never hold the metadata lock during a write.
	w.writeMu.Lock()
	n, err := w.dst.Write(data)
	w.writeMu.Unlock()
	w.bytes += int64(n)
	if w.move != nil && err == nil && n == len(data) {
		if w.first.IsZero() {
			w.first = time.Now()
		} else if w.bytes%(512<<10) == 0 && w.move(w.bytes, time.Since(w.first)) {
			return n, errMoveTail
		}
	}
	return n, err
}

func (p *parallelEngine) finishRangeTail(ctx context.Context, f *rangeFile, span byteRange, saved int64, alt cdnNode, priority int, activity *fileTransfer) (string, *url.URL, error) {
	tail := byteRange{span.start + saved, span.end}
	pool := p.pool(priority, 1, alt.url.Hostname(), alt.ip)
	defer pool.close()
	pool.expireDialsAt(alt.expires)
	trial, stop, reset, _ := p.cdnRangeContext(ctx, minTime(alt.expires, time.Now().Add(30*time.Second)), func() {})
	defer stop()
	_, redirect, err := p.readRange(trial, pool, alt.url, tail, f.state.Size, activity.observe(io.NewOffsetWriter(f.data, tail.start), f.initial, reset, true))
	if err != nil || redirect != nil {
		return "", redirect, err
	}
	h := sha256.New()
	if n, err := io.Copy(h, io.NewSectionReader(f.data, span.start, span.length())); err != nil || n != span.length() {
		return "", nil, errors.Join(err, io.ErrUnexpectedEOF)
	}
	return hex.EncodeToString(h.Sum(nil)), nil, nil
}

func isWriteFailure(err error) bool { var pathError *os.PathError; return errors.As(err, &pathError) }

func retryableRange(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	var p *httpapi.Problem
	if !errors.As(err, &p) {
		return false
	}
	return throttled(p) || p.HTTPStatus == 429 || p.HTTPStatus == 502 || p.HTTPStatus == 503 || p.HTTPStatus == 504 || p.Code == "baidu_range_transport" || p.Code == "baidu_range_length"
}

func throttled(p *httpapi.Problem) bool {
	return p.HTTPStatus == 403 && nativeNumber(p.Code) == "31326" && nativeNumber(p.HitCode) == "102"
}

func (p *parallelEngine) backoff(ctx context.Context, err error, n int) error {
	delay := time.Second << n
	var native *httpapi.Problem
	if errors.As(err, &native) && throttled(native) {
		delay *= 2
		p.api.links.backoff(ctx, delay)
	}
	return waitUntil(ctx, time.Now().Add(delay))
}

// Hash immutable contiguous prefixes while later ranges are still downloading.
// Only the commit map is inspected under mu. Never read across a sparse gap.
func (r *rangeFile) startDigest(ctx context.Context, meta file) (wait func() error, stop func()) {
	var done chan struct{}
	var cancel context.CancelFunc
	var result error
	if isMD5(meta.MD5) {
		var run context.Context
		run, cancel = context.WithCancel(ctx)
		r.digestReady = make(chan struct{}, 1)
		done = make(chan struct{})
		go func() {
			defer close(done)
			result = r.hashCommitted(run, meta)
		}()
	}
	return func() error {
			if done != nil {
				close(r.digestReady)
				<-done
				if result != nil {
					return result
				}
			}
			return verifyRangeSize(ctx, r.data, meta)
		}, func() {
			if done != nil {
				cancel()
				<-done
			}
		}
}

func verifyRangeSize(ctx context.Context, data *os.File, meta file) error {
	info, err := data.Stat()
	if err != nil {
		return err
	}
	if info.Size() != meta.Size {
		return rangeProblem("baidu_integrity", "Baidu download size did not match")
	}
	return ctx.Err()
}

// In FIPS-only mode Write returns an error but Sum panics. Probe even for
// empty files, where there may be no content writes before Sum.
func newSourceMD5() (hash.Hash, error) {
	h := md5.New()
	if _, err := h.Write(nil); err != nil {
		return nil, err
	}
	return h, nil
}

func (r *rangeFile) hashCommitted(ctx context.Context, meta file) error {
	md5Hash, err := newSourceMD5()
	if err != nil {
		return err
	}
	buf := make([]byte, 1<<20)
	var offset int64
	finished := false
	for i := 0; i < r.count(); {
		r.mu.Lock()
		_, ready := r.state.Parts[i]
		r.mu.Unlock()
		if !ready {
			if finished {
				return io.ErrUnexpectedEOF
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case _, ok := <-r.digestReady:
				finished = !ok
			}
			continue
		}
		end := r.span(i).end + 1
		for offset < end {
			if err := ctx.Err(); err != nil {
				return err
			}
			n, err := r.data.ReadAt(buf[:min(int64(len(buf)), end-offset)], offset)
			if err != nil {
				return err
			}
			if _, err := md5Hash.Write(buf[:n]); err != nil {
				return err
			}
			offset += int64(n)
		}
		i++
	}
	if !strings.EqualFold(hex.EncodeToString(md5Hash.Sum(nil)), meta.MD5) {
		return rangeProblem("baidu_integrity", "Baidu download MD5 did not match")
	}
	return ctx.Err()
}

func nativeNumber(v any) string {
	if raw, ok := v.(json.RawMessage); ok {
		return strings.Trim(string(raw), `"`)
	}
	buf, _ := json.Marshal(v)
	return strings.Trim(string(buf), `"`)
}

func syncDirectory(root *os.Root) error {
	if runtime.GOOS == "windows" {
		return nil
	}
	dir, err := root.Open(".")
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}
