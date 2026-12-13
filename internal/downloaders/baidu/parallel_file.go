package baidu

import (
	"context"
	"crypto/md5"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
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

	"github.com/MoMoJee/fetchlane/internal/httpapi"
)

type rangeManifest struct {
	ID, Path, MD5 string
	Size, Chunk   int64
	Parts         map[int]string
	First, Last   time.Time
}

type rangeFile struct {
	mu       sync.Mutex
	folder   *os.Root
	data     *os.File
	manifest string
	state    rangeManifest
	dirty    int
	flushed  time.Time
	progress func(int64)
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
		if json.Unmarshal(raw, &saved) != nil || saved.ID != id || saved.Path != meta.Path || saved.Size != meta.Size || !strings.EqualFold(saved.MD5, meta.MD5) || saved.Chunk != chunk {
			return nil, rangeProblem("baidu_checkpoint_identity", "Baidu file differs from the existing download checkpoint")
		}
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
	r.mu.Lock()
	defer r.mu.Unlock()
	r.state.Parts[i] = hash
	r.state.Last = time.Now().UTC()
	r.progress(r.span(i).length())
	r.dirty++
	if r.dirty >= 64 || time.Since(r.flushed) >= 2*time.Second {
		return r.flushLocked()
	}
	return nil
}
func (r *rangeFile) flushLocked() error {
	if err := r.data.Sync(); err != nil {
		return err
	}
	if err := saveAtomicJSON(r.folder, r.manifest, r.state); err != nil {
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
	defer func() {
		if err != nil && f.dirty > 0 {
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
	if err := discover(); err != nil {
		return report, err
	}
	noProgress := 0
	for len(f.state.Parts) < f.count() {
		if err := ctx.Err(); err != nil {
			return report, err
		}
		before := len(f.state.Parts)
		if len(control.signed) == 0 && len(control.refs) >= 2 && noProgress < 2 {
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
		if len(control.signed) > 0 && len(control.refs) == 2 && noProgress < 2 {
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
				if previousLanes == 0 {
					// Ranking already checked file-specific reference bytes on each node.
					waveLanes = initialCDNLanes(meta.Size, len(ranked))
				}
				lanes := min(waveLanes, activity.lanes(pending), pending)
				waveStarted := time.Now()
				waveBefore := len(f.state.Parts)
				failed, err = p.runCDNWithLanes(ctx, f, meta, ranked, priority, history, tried, activity, lanes)
				completed := len(f.state.Parts) - waveBefore
				rate := float64(completed) / max(0.001, time.Since(waveStarted).Seconds())
				if failed > 0 && failed*4 > int64(completed) || previousLanes > 0 && lanes > previousLanes && rate < previousRate*0.85 {
					waveLanes = max(2, lanes/2)
				} else if completed > 0 && (previousRate == 0 || rate >= previousRate*1.10 || lanes == 2 && previousLanes == 2 && rate >= previousRate) {
					waveLanes = max(lanes+1, lanes*2)
				}
				previousLanes, previousRate = lanes, rate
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

	if err := f.flushLocked(); err != nil {
		return report, err
	}
	activity.setPhase(fileVerifying)
	if err := verifyRangeFile(ctx, f.data, meta); err != nil {
		return report, err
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
	return transferReport{Bytes: meta.Size, First: f.state.First, Last: f.state.Last, Verified: time.Now().UTC(), Ranges: f.count(), Retries: control.retries, Nodes: nodes, Measurements: measurements}, nil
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
	run, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	var wg sync.WaitGroup
	var next, failures atomic.Int64
	refresh := time.Now().Add(60 * time.Second)
	// Each group owns its transport and draws intervals from the same queue.
	// Faster connections exhaust more work without changing the file layout.
	lanes := min(budget, len(todo))
	if len(todo) > lanes*3 {
		todo = todo[:lanes*3]
	}
	plan := allocateCDNLanes(lanes, nodes, history)
	var reportMu sync.Mutex
	for i, node := range nodes {
		workers := plan[i]
		if workers == 0 {
			continue
		}
		pool := p.pool(priority, workers, node.url.Hostname(), node.ip)
		pool.expireDialsAt(node.expires)
		defer pool.close()
		for range workers {
			wg.Go(func() {
				consecutive := 0
				for run.Err() == nil && time.Now().Before(minTime(refresh, node.expires)) {
					index := int(next.Add(1) - 1)
					if index >= len(todo) {
						return
					}
					part := todo[index]
					reportMu.Lock()
					retry := tried[part]
					tried[part] = true
					reportMu.Unlock()
					span := f.span(part)
					started := time.Now()
					trial, stop := context.WithDeadline(run, minTime(node.expires, started.Add(90*time.Second)))
					idle := time.AfterFunc(time.Hour, stop)
					idle.Stop()
					// Only measure upstream inactivity after the global TCP budget
					// admits a connection. A queued Dial is not a stalled CDN.
					reset := func() { idle.Reset(p.rangeIdle) }
					trial = httptrace.WithClientTrace(trial, &httptrace.ClientTrace{GotConn: func(httptrace.GotConnInfo) { reset() }})
					dst := activity.observe(io.NewOffsetWriter(f.data, span.start), f.initial, reset, retry)
					hash, redirect, err := p.readRange(trial, pool, node.url, span, f.state.Size, dst)
					idle.Stop()
					stop()
					reportMu.Lock()
					key := nodeKey(node)
					measure := history[key]
					measure.Host, measure.IP = node.url.Hostname(), node.ip
					measure.SampledAt = time.Now().UTC()
					measure.Requests++
					measure.DurationMS += time.Since(started).Milliseconds()
					if err == nil && redirect == nil {
						measure.Bytes += f.span(part).length()
					} else {
						measure.Failures++
						if detail := diagnosticForLog(err); detail != nil {
							measure.LastIssue = detail
						}
					}
					if measure.Requests > 1 || len(history) < 32 {
						history[key] = measure
					}
					reportMu.Unlock()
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
					if err := f.commit(part, hash); err != nil {
						cancel(err)
						return
					}
					if p.budget.higherWaiting(priority) {
						pool.close()
						return
					}
				}
			})
		}
	}
	wg.Wait()
	return failures.Load(), context.Cause(run)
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

func verifyRangeFile(ctx context.Context, data *os.File, meta file) error {
	info, err := data.Stat()
	if err != nil {
		return err
	}
	if info.Size() != meta.Size {
		return rangeProblem("baidu_integrity", "Baidu download size did not match")
	}
	md5Bytes, err := hex.DecodeString(meta.MD5)
	if err != nil || len(md5Bytes) != md5.Size {
		return ctx.Err()
	}
	hash := md5.New()
	reader := io.NewSectionReader(data, 0, meta.Size)
	buf := make([]byte, 1<<20)
	for ctx.Err() == nil {
		n, err := reader.Read(buf)
		_, _ = hash.Write(buf[:n])
		if errors.Is(err, io.EOF) {
			if !strings.EqualFold(hex.EncodeToString(hash.Sum(nil)), meta.MD5) {
				return rangeProblem("baidu_integrity", "Baidu download MD5 did not match")
			}
			return nil
		}
		if err != nil {
			return err
		}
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
