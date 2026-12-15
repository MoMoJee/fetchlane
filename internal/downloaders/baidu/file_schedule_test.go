package baidu

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MoMoJee/fetchlane/internal/downloaders"
)

func TestFileLanesFollowSizeAndReturnToRemainingFile(t *testing.T) {
	s := fileSchedule{limit: 192, remaining: map[int]int{1: 1, 2: 15, 3: 1000}}
	plan := distributeFileLanes(s.limit, s.remaining)
	if plan[1] != 1 || plan[2] != 15 || plan[3] != 176 {
		t.Fatalf("unexpected initial allocation %v", plan)
	}
	s.finish(1)
	s.finish(2)
	if lanes := s.lanes(3, 800); lanes != 192 {
		t.Fatalf("remaining file cannot recover capacity: %d", lanes)
	}
	if lanes := s.lanes(3, 10); lanes != 10 {
		t.Fatalf("tail is over-allocated: %d", lanes)
	}
	nodes := []cdnNode{{url: &url.URL{Host: "fast"}, speed: 1000}, {url: &url.URL{Host: "slow"}, speed: 25}}
	if lanes := allocateCDNLanes(64, nodes, nil); lanes[0] <= 60 {
		t.Fatalf("slow CDN holds too many ranges: %v", lanes)
	}
}

func TestMultiFileOfficialFlowReportsBodyBeforeRangeCommit(t *testing.T) {
	const attemptID = "1234567890abcdef1234567890abcdef"
	base := cliInbox + "/" + attemptID
	bodies := map[string][]byte{"100": bytes.Repeat([]byte("a"), 8192), "200": bytes.Repeat([]byte("b"), 512)}
	started, release := make(chan struct{}), make(chan struct{})
	smallStaged := make(chan struct{})
	var stageOnce sync.Once
	var once sync.Once
	var batchCalls atomic.Int32
	var resume sync.Once
	finishLarge := func() { resume.Do(func() { close(release) }) }
	control := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ids := strings.Split(strings.Trim(r.URL.Query().Get("fsids"), "[]"), ",")
		if len(ids) > 1 {
			batchCalls.Add(1)
		}
		results := make([]string, 0, len(ids))
		for _, id := range ids {
			data := bodies[id]
			if data == nil {
				t.Error("unknown OAuth file ID")
				w.WriteHeader(400)
				return
			}
			results = append(results, fmt.Sprintf(`{"fs_id":%s,"path":%q,"size":%d,"isdir":0,"md5":"%x","dlink":"https://d.pcs.baidu.com/file/%s"}`, id, base+"/"+id, len(data), md5.Sum(data), id))
		}
		fmt.Fprintf(w, `{"errno":0,"list":[%s]}`, strings.Join(results, ","))
	}))
	defer control.Close()
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := strings.TrimPrefix(r.URL.Path, "/file/")
		data := bodies[id]
		var from, to int
		if _, err := fmt.Sscanf(r.Header.Get("Range"), "bytes=%d-%d", &from, &to); err != nil || to >= len(data) || from > to || from < 0 {
			t.Error("invalid byte range or download for wrong file")
			w.WriteHeader(400)
			return
		}
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", from, to, len(data)))
		w.Header().Set("Content-Length", strconv.Itoa(to-from+1))
		w.WriteHeader(http.StatusPartialContent)
		if id == "100" && from == 0 {
			_, _ = w.Write(data[:32])
			w.(http.Flusher).Flush()
			once.Do(func() { close(started) })
			select {
			case <-r.Context().Done():
				return
			case <-release:
			}
			from = 32
		}
		_, _ = w.Write(data[from : to+1])
	}))
	defer srv.Close()
	defer finishLarge()
	c, err := NewClient("token", cliInbox, "pan.baidu.com test", nil)
	if err != nil {
		t.Fatal(err)
	}
	c.base, c.links = control.URL, newLinkPacer(time.Millisecond)
	a := NewParallelAdapter(c, "fixture", "", t.TempDir(), false, false)
	a.official.budget = &connectionBudget{limit: 2}
	a.official.pool = testPool(t, srv, a.official.budget)
	a.official.chunkSize = 1024
	a.execute = func(_ context.Context, _ time.Duration, _ []string, args ...string) (json.RawMessage, error) {
		switch args[0] {
		case "transfer":
			return json.RawMessage(`{"status":"completed"}`), nil
		case "ls":
			return json.RawMessage(fmt.Sprintf(`[{"fsid":"100","path":%q,"size":8192},{"fsid":"200","path":%q,"size":512}]`, base+"/100", base+"/200")), nil
		default:
			return nil, fmt.Errorf("unexpected CLI command %s", args[0])
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	attempt := downloaders.Attempt{ID: attemptID, Folder: attemptID, Source: downloaders.Source{Kind: "baidu_share", URL: "https://pan.baidu.com/s/test"}}
	attempt.StageOutput = func(_ context.Context, output downloaders.Output) error {
		if strings.HasSuffix(output.RelativePath, "/200") {
			stageOnce.Do(func() { close(smallStaged) })
		}
		return nil
	}
	if _, err := a.Submit(ctx, attempt); err != nil {
		t.Fatal(err)
	}
	a.mu.Lock()
	j := a.jobs[attemptID]
	a.mu.Unlock()
	// Establish a receiver sample before the body read while the slow file is held.
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("large file never started")
	}
	for j.activity.body.Load() < 544 || j.bytes.Load() < 512 {
		if ctx.Err() != nil {
			t.Fatal("small file was stuck behind the large file or bytes were not counted")
		}
		time.Sleep(5 * time.Millisecond)
	}
	select {
	case <-smallStaged:
	case <-ctx.Done():
		t.Fatal("small file did not start the publishing pipeline while the large file was blocked")
	}
	if batchCalls.Load() != 1 {
		t.Fatalf("first files did not share one batched lookup: %d", batchCalls.Load())
	}
	if got := j.bytes.Load(); got != 512 {
		t.Fatalf("partial Range counted as verified: %d", got)
	}
	j.sampleMu.Lock()
	j.sampleSource, j.sampleBytes, j.sampleTime = "baidu_range_stream", 512, time.Now().Add(-time.Second)
	j.sampleMu.Unlock()
	o, err := a.Query(ctx, attemptID)
	if err != nil || o.SpeedSource != "baidu_range_stream" || o.Speed == nil || *o.Speed <= 0 || o.Bytes != 512 {
		t.Fatalf("expected actual wire speed with unchanged verified progress: %+v %v", o, err)
	}
	if err := a.Cancel(ctx, attemptID); err != nil {
		t.Fatal(err)
	}
	if status, err := a.Query(ctx, attemptID); err != nil || status.Phase != "cancelled" {
		t.Fatalf("did not drain stopped Range writers: %+v %v", status, err)
	}
	if _, err := a.Outputs(ctx, attempt, attemptID); err == nil {
		t.Fatal("published a partial multifile attempt")
	}
	finishLarge()
	if _, err := a.Reconcile(ctx, attempt); err != nil {
		t.Fatal(err)
	}
	a.mu.Lock()
	j = a.jobs[attemptID]
	a.mu.Unlock()
	select {
	case <-j.done:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if j.err != nil || j.activity.body.Load() != int64(len(bodies["100"])) {
		t.Fatalf("resume should reuse the delivered small file: %d bytes %v", j.activity.body.Load(), j.err)
	}
	for id, data := range bodies {
		got, err := os.ReadFile(filepath.Join(a.ssd, attemptID, id))
		if err != nil || !bytes.Equal(got, data) {
			t.Fatalf("bad published file %s: %v", id, err)
		}
	}
	if outputs, err := a.Outputs(ctx, attempt, attemptID); err != nil || len(outputs) != 2 {
		t.Fatalf("bad outputs: %v %v", outputs, err)
	}
	a.official.budget.mu.Lock()
	defer a.official.budget.mu.Unlock()
	if a.official.budget.peak != 2 {
		t.Fatalf("expected both files within shared budget, peak=%d", a.official.budget.peak)
	}
}

func TestCDNTimeoutRequeuesTailAfterWriterStops(t *testing.T) {
	data := bytes.Repeat([]byte("content"), 512)
	const chunk = 1024
	c, err := NewClient("token", cliInbox, "pan.baidu.com test", nil)
	if err != nil {
		t.Fatal(err)
	}
	budget := &connectionBudget{limit: 2}
	p := newParallelEngine(c, budget)
	p.chunkSize, p.rangeIdle = chunk, 150*time.Millisecond
	var stalled atomic.Bool
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var from, to int
		if _, err := fmt.Sscanf(r.Header.Get("Range"), "bytes=%d-%d", &from, &to); err != nil {
			t.Error(err)
			return
		}
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", from, to, len(data)))
		w.Header().Set("Content-Length", strconv.Itoa(to-from+1))
		w.WriteHeader(http.StatusPartialContent)
		if r.Host == "slow.baidupcs.com" {
			stalled.Store(true)
			_, _ = w.Write(data[from : from+12])
			w.(http.Flusher).Flush()
			<-r.Context().Done()
			return
		}
		_, _ = w.Write(data[from : to+1])
	}))
	defer srv.Close()
	p.pool = testPool(t, srv, budget)
	folder, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer folder.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	meta := file{ID: json.RawMessage(`42`), Path: "/test", Size: int64(len(data))}
	var received int64
	f, err := openRangeFile(ctx, folder, meta, chunk, func(n int64) { received += n })
	if err != nil {
		t.Fatal(err)
	}
	defer f.data.Close()
	defer func() {
		if err := f.flushLocked(); err != nil {
			t.Error(err)
		}
	}()
	ip := netip.MustParseAddr("192.0.2.1")
	nodes := []cdnNode{
		{url: &url.URL{Scheme: "https", Host: "fast.baidupcs.com"}, ip: ip, speed: 1000, expires: time.Now().Add(time.Minute)},
		{url: &url.URL{Scheme: "https", Host: "slow.baidupcs.com"}, ip: ip, speed: 1000, expires: time.Now().Add(time.Minute)},
	}
	meter := &rangeActivity{}
	activity := &fileTransfer{phase: fileIdle, activity: meter, lanes: func(_ int) int { return 2 }}
	history, tried := make(map[string]cdnMeasurement), make(map[int]bool)
	failed, err := p.runCDNWithLanes(ctx, f, meta, nodes, 0, history, tried, activity, 2)
	if err != nil || !stalled.Load() || failed == 0 || received == int64(len(data)) {
		t.Fatalf("first wave failed=%d received=%d err=%v", failed, received, err)
	}
	failed, err = p.runCDNWithLanes(ctx, f, meta, nodes, 0, history, tried, activity, 2)
	if err != nil || failed != 0 || received != int64(len(data)) || len(f.state.Parts) != f.count() || meter.retry.Load() == 0 {
		t.Fatalf("tail not recovered: failed=%d received=%d retried=%d err=%v", failed, received, meter.retry.Load(), err)
	}
	actual := make([]byte, len(data))
	if _, err := f.data.ReadAt(actual, 0); err != nil || !bytes.Equal(actual, data) {
		t.Fatal("tail bytes differ", err)
	}
}

func TestSmallFilesKeepDownloadingWhenEarlyPublishQueueIsFull(t *testing.T) {
	const id = "1234567890abcdef1234567890abcdef"
	const fileCount = 20 // Longer than the initial download slots plus the copy queue.
	const data = "small payload"
	remote := cliInbox + "/" + id
	entries := make([]map[string]any, 0, fileCount)
	for i := range fileCount {
		fileID := strconv.Itoa(i + 1)
		entries = append(entries, map[string]any{"fsid": fileID, "path": remote + "/" + fileID, "size": len(data)})
	}
	control := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ids := strings.Split(strings.Trim(r.URL.Query().Get("fsids"), "[]"), ",")
		files := make([]map[string]any, 0, len(ids))
		for _, fileID := range ids {
			files = append(files, map[string]any{"fs_id": fileID, "path": remote + "/" + fileID,
				"size": len(data), "isdir": 0, "dlink": "https://d.pcs.baidu.com/file/" + fileID})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"errno": 0, "list": files})
	}))
	defer control.Close()
	body := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		end := len(data) - 1
		if r.Header.Get("Range") != fmt.Sprintf("bytes=0-%d", end) {
			t.Error("a small file did not use a single Range")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", end, len(data)))
		w.Header().Set("Content-Length", strconv.Itoa(len(data)))
		w.WriteHeader(http.StatusPartialContent)
		_, _ = fmt.Fprint(w, data)
	}))
	defer body.Close()
	c, err := NewClient("fixture-token", cliInbox, "pan.baidu.com test", nil)
	if err != nil {
		t.Fatal(err)
	}
	c.base, c.links = control.URL, newLinkPacer(time.Millisecond)
	a := NewParallelAdapter(c, "fixture", "", t.TempDir(), false, false)
	a.official.budget = &connectionBudget{limit: 4}
	a.official.pool = testPool(t, body, a.official.budget)
	a.execute = func(_ context.Context, _ time.Duration, _ []string, args ...string) (json.RawMessage, error) {
		switch args[0] {
		case "transfer":
			return json.RawMessage(`{"status":"completed"}`), nil
		case "ls":
			return json.Marshal(entries)
		default:
			return nil, fmt.Errorf("unexpected CLI command %s", args[0])
		}
	}

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	publishing, release := make(chan struct{}), make(chan struct{})
	var stageCalls atomic.Int32
	attempt := downloaders.Attempt{ID: id, Folder: id,
		Source: downloaders.Source{Kind: "baidu_share", URL: "https://pan.baidu.com/s/fixture"},
		StageOutput: func(ctx context.Context, _ downloaders.Output) error {
			if stageCalls.Add(1) == 1 {
				close(publishing)
			}
			select {
			case <-release:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		}}
	j := &cliJob{}
	finished := make(chan struct{})
	var downloadErr error
	go func() {
		defer close(finished)
		downloadErr = a.downloadShare(ctx, attempt, j)
	}()
	defer func() { cancel(); <-finished }()
	select {
	case <-publishing:
	case <-ctx.Done():
		t.Fatal("the early copy did not start")
	}
	for j.bytes.Load() != int64(fileCount*len(data)) {
		select {
		case <-time.After(5 * time.Millisecond):
		case <-ctx.Done():
			t.Fatalf("slow persistent storage stopped downloads at %d verified files", j.bytes.Load()/int64(len(data)))
		}
	}
	if calls := stageCalls.Load(); calls != 1 {
		t.Fatalf("expected one blocked copy, got %d", calls)
	}
	if outputs, err := a.Outputs(ctx, attempt, id); err == nil || len(outputs) != 0 {
		t.Fatalf("got outputs before publishing was drained: %v %v", outputs, err)
	}
	close(release)
	select {
	case <-finished:
		if downloadErr != nil {
			t.Fatal(downloadErr)
		}
	case <-ctx.Done():
		t.Fatal("the verified batch did not finish")
	}
	outputs, err := a.Outputs(ctx, attempt, id)
	if err != nil || len(outputs) != fileCount {
		t.Fatalf("deferred outputs lost: %v %v", outputs, err)
	}
	if stageCalls.Load() >= fileCount {
		t.Fatal("the test did not exercise deferral")
	}
	for _, out := range outputs {
		got, err := os.ReadFile(filepath.Join(a.ssd, filepath.FromSlash(out.RelativePath)))
		if err != nil || string(got) != data {
			t.Fatalf("verified output %s is unavailable: %v", out.RelativePath, err)
		}
	}
}

func TestLargeBodiesRefillFiveSlotsWhilePersistenceWaits(t *testing.T) {
	const fileCount = 7
	const size = 16 << 20
	const chunk = 3 << 20
	const attemptID = "1234567890abcdef1234567890abcdef"
	remote := cliInbox + "/" + attemptID
	body := make([]byte, size)
	started := make(chan string, fileCount)
	firstWave := make(chan struct{})
	var receivers sync.Map
	control := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var files []map[string]any
		for _, id := range strings.Split(strings.Trim(r.URL.Query().Get("fsids"), "[]"), ",") {
			files = append(files, map[string]any{"fs_id": id, "path": remote + "/" + id, "size": size, "isdir": 0, "dlink": "https://d.pcs.baidu.com/file/" + id})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"errno": 0, "list": files})
	}))
	defer control.Close()
	origin := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var low, high int
		if n, err := fmt.Sscanf(r.Header.Get("Range"), "bytes=%d-%d", &low, &high); n != 2 || err != nil || low < 0 || high < low || high >= len(body) {
			w.WriteHeader(416)
			return
		}
		if _, found := receivers.LoadOrStore(r.URL.Path, true); !found {
			started <- r.URL.Path
		}
		select {
		case <-firstWave:
		case <-r.Context().Done():
			return
		}
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", low, high, size))
		w.Header().Set("Content-Length", strconv.Itoa(high-low+1))
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(body[low : high+1])
	}))
	defer origin.Close()
	client, err := NewClient("fixture-token", cliInbox, "pan.baidu.com test", nil)
	if err != nil {
		t.Fatal(err)
	}
	client.base, client.links = control.URL, newLinkPacer(time.Millisecond)
	a := NewParallelAdapter(client, "fixture", "", t.TempDir(), false, false)
	a.official.budget = &connectionBudget{limit: 8}
	a.official.requests = &requestBudget{limit: 8, byTask: make(map[string]int)}
	a.official.chunkSize = chunk
	a.official.pool = testPool(t, origin, a.official.budget)
	folder, err := os.OpenRoot(a.ssd)
	if err != nil {
		t.Fatal(err)
	}
	defer folder.Close()
	files := make([]preparedFile, 0, fileCount)
	for i := range fileCount {
		id := strconv.Itoa(i + 1)
		files = append(files, preparedFile{cliFile: cliFile{StringID: id, Path: remote + "/" + id, Size: size}, local: id})
	}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	final := make(chan string, fileCount)
	release := make(chan struct{})
	attempt := downloaders.Attempt{ID: attemptID, Folder: attemptID, OpenRangeBatch: func(context.Context, []downloaders.Output) (func(context.Context, downloaders.RangeStream) error, func() error, error) {
		return func(ctx context.Context, stream downloaders.RangeStream) error {
			select {
			case <-stream.Final:
				final <- stream.Output.RelativePath
			case <-ctx.Done():
				return ctx.Err()
			}
			select {
			case <-release:
				if stream.Output.RelativePath == attemptID+"/1" {
					return fmt.Errorf("sequential placement unavailable")
				}
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		}, func() error { return nil }, nil
	}}
	var fallback atomic.Int32
	attempt.StageOutput = func(_ context.Context, output downloaders.Output) error {
		if output.RelativePath != attemptID+"/1" {
			t.Error("duplicate copy scheduled for a successfully staged range file")
		}
		fallback.Add(1)
		return nil
	}
	m := cliManifest{}
	done := make(chan error, 1)
	go func() { done <- a.downloadOfficialFiles(ctx, attempt, &cliJob{}, folder, files, &m, true) }()
	for range 5 {
		select {
		case <-started:
		case <-ctx.Done():
			cancel()
			<-done
			t.Fatal("the first five large files did not start")
		}
	}
	select {
	case extra := <-started:
		cancel()
		<-done
		t.Fatalf("sixth large body started with five occupied slots: %s", extra)
	case <-time.After(50 * time.Millisecond):
	}
	close(firstWave)
	seen := make(map[string]bool)
	for range fileCount {
		select {
		case name := <-final:
			seen[name] = true
		case err := <-done:
			t.Fatalf("batch finished before releasing the blocked publisher: %v", err)
		case <-ctx.Done():
			cancel()
			<-done
			t.Fatalf("only %d/%d files completed their body while publishing was blocked", len(seen), fileCount)
		}
	}
	close(release)
	if err := <-done; err != nil || len(m.VerifiedFiles) != fileCount || len(seen) != fileCount || fallback.Load() != 1 {
		t.Fatalf("batch failed after release: %v, verified=%d", err, len(m.VerifiedFiles))
	}
}
