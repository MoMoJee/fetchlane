package baidu

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"strconv"
	"sync/atomic"
	"testing"
	"time"
)

func TestCDNWaveReassignsNewRangesWithoutInterruptingFlow(t *testing.T) {
	const chunk = 128 << 10
	const count = 24
	data := bytes.Repeat([]byte("ABCD"), chunk*count/4)
	p, requestCtx := liveCDNFixture(t, 2)
	defer requestCtx.cancel()
	var slow, fast, fastActive, peakFast atomic.Int32
	var interrupted atomic.Bool
	origin := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		from, to, ok := sendLiveFixtureRange(w, r, len(data))
		if !ok {
			return
		}
		if r.Host == "slow.baidupcs.com" {
			slow.Add(1)
			for i := from; i <= to; i += 4 << 10 {
				if _, err := w.Write(data[i:min(i+(4<<10), to+1)]); err != nil {
					interrupted.Store(true)
					return
				}
				w.(http.Flusher).Flush()
				if i+(4<<10) > to {
					return
				}
				if err := waitUntil(r.Context(), time.Now().Add(55*time.Millisecond)); err != nil {
					interrupted.Store(true)
					return
				}
			}
			return
		}
		fast.Add(1)
		active := fastActive.Add(1)
		defer fastActive.Add(-1)
		for peak := peakFast.Load(); active > peak && !peakFast.CompareAndSwap(peak, active); peak = peakFast.Load() {
		}
		if waitUntil(r.Context(), time.Now().Add(175*time.Millisecond)) == nil {
			_, _ = w.Write(data[from : to+1])
		}
	}))
	defer origin.Close()
	p.pool = testPool(t, origin, p.budget)
	nodes := liveFixtureNodes(time.Now().Add(20 * time.Second))
	// The short probes initially prefer the node that subsequently degrades.
	nodes[0].speed = nodes[1].speed * 1.2
	checkLiveFixture(t, p, requestCtx.ctx, nodes, data, chunk, 2)
	if slow.Load() != 1 || fast.Load() != count-1 || peakFast.Load() != 2 || interrupted.Load() {
		t.Fatalf("requests slow=%d fast=%d fast concurrency=%d interrupted=%t", slow.Load(), fast.Load(), peakFast.Load(), interrupted.Load())
	}
}

func TestCDNBodyContinuesAcrossAdmissionDeadline(t *testing.T) {
	const chunk = 32 << 10
	data := bytes.Repeat([]byte("ok"), chunk/2)
	p, requestCtx := liveCDNFixture(t, 1)
	defer requestCtx.cancel()
	origin := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		from, to, ok := sendLiveFixtureRange(w, r, len(data))
		if !ok {
			return
		}
		for i := from; i <= to; i += 4 << 10 {
			if _, err := w.Write(data[i:min(i+(4<<10), to+1)]); err != nil {
				return
			}
			w.(http.Flusher).Flush()
			if i+(4<<10) <= to && waitUntil(r.Context(), time.Now().Add(150*time.Millisecond)) != nil {
				return
			}
		}
	}))
	defer origin.Close()
	p.pool = testPool(t, origin, p.budget)
	nodes := liveFixtureNodes(time.Now().Add(450 * time.Millisecond))[:1]
	checkLiveFixture(t, p, requestCtx.ctx, nodes, data, chunk, 1)
}

type fixtureContext struct {
	ctx    context.Context
	cancel context.CancelFunc
}

func liveCDNFixture(t *testing.T, limit int) (*parallelEngine, fixtureContext) {
	t.Helper()
	client, err := NewClient("token", cliInbox, "pan.baidu.com test", nil)
	if err != nil {
		t.Fatal(err)
	}
	engine := newParallelEngine(client, &connectionBudget{limit: limit})
	engine.requests = &requestBudget{limit: limit, byTask: make(map[string]int)}
	engine.rangeIdle = 700 * time.Millisecond
	ctx, cancel := context.WithTimeout(context.WithValue(t.Context(), requestTaskKey{}, "file-test"), 8*time.Second)
	return engine, fixtureContext{ctx, cancel}
}

func liveFixtureNodes(expires time.Time) []cdnNode {
	ip := netip.MustParseAddr("192.0.2.123")
	return []cdnNode{
		{url: &url.URL{Scheme: "https", Host: "slow.baidupcs.com"}, ip: ip, speed: 100 << 10, expires: expires},
		{url: &url.URL{Scheme: "https", Host: "fast.baidupcs.com"}, ip: ip, speed: 100 << 10, expires: expires},
	}
}

func sendLiveFixtureRange(w http.ResponseWriter, r *http.Request, size int) (from, to int, ok bool) {
	if n, err := fmt.Sscanf(r.Header.Get("Range"), "bytes=%d-%d", &from, &to); err != nil || n != 2 || from < 0 || from > to || to >= size {
		w.WriteHeader(416)
		return 0, 0, false
	}
	w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", from, to, size))
	w.Header().Set("Content-Length", strconv.Itoa(to-from+1))
	w.WriteHeader(http.StatusPartialContent)
	return from, to, true
}

func checkLiveFixture(t *testing.T, p *parallelEngine, ctx context.Context, nodes []cdnNode, data []byte, chunk, lanes int) {
	t.Helper()
	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	meta := file{ID: json.RawMessage(`42`), Path: "/fixture", Size: int64(len(data))}
	f, err := openRangeFile(ctx, root, meta, int64(chunk), func(int64) {})
	if err != nil {
		t.Fatal(err)
	}
	defer f.data.Close()
	defer func() {
		if err := f.flushLocked(); err != nil {
			t.Error(err)
		}
	}()
	activity := &fileTransfer{activity: &rangeActivity{}, phase: fileIdle}
	failures, err := p.runCDNWithLanes(ctx, f, meta, nodes, 0, make(map[string]cdnMeasurement), make(map[int]bool), activity, lanes)
	if err != nil || failures != 0 || len(f.state.Parts) != f.count() {
		t.Fatalf("missing ranges: %d/%d, %d failures, %v", len(f.state.Parts), f.count(), failures, err)
	}
	got := make([]byte, len(data))
	if _, err := f.data.ReadAt(got, 0); err != nil || !bytes.Equal(got, data) {
		t.Fatalf("range contents differ: %v", err)
	}
	_, peak := p.budget.occupancy()
	_, used, wait := p.requests.occupancy("file-test")
	if peak > lanes || used != 0 || wait != 0 {
		t.Fatalf("peak TCP=%d requests=%d waiting=%d", peak, used, wait)
	}
}
