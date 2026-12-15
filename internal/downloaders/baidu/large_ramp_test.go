package baidu

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestInitialCDNLanesRequiresLargeFileAndTwoVerifiedNodes(t *testing.T) {
	for _, tc := range []struct {
		size        int64
		nodes, want int
	}{
		{(1 << 30) - 1, 2, 2},
		{1 << 30, 0, 2},
		{1 << 30, 1, 2},
		{1 << 30, 2, 24},
	} {
		if got := initialCDNLanes(tc.size, tc.nodes); got != tc.want {
			t.Errorf("size=%d nodes=%d: got %d, want %d", tc.size, tc.nodes, got, tc.want)
		}
	}
}

func TestLargeFileUsesHealthyCDNConcurrencyInFirstWave(t *testing.T) {
	const size int64 = 4_280_000_000
	const ranges = (size + rangeBytes - 1) / rangeBytes
	const initialSamples = 3 + ranges/32
	const want = 18 // The file scheduler already assigned the other lanes elsewhere.
	sampleOffsets := make(map[int64]bool)
	for i := int64(0); i < initialSamples; i++ {
		sampleOffsets[i*(ranges-1)/(initialSamples-1)*rangeBytes] = true
	}
	c, err := NewClient("fixture", cliInbox, "pan.baidu.com test", nil)
	if err != nil {
		t.Fatal(err)
	}
	c.links = newLinkPacer(time.Millisecond)
	budget := &connectionBudget{limit: 24}
	p := newParallelEngine(c, budget)
	p.resolve = func(_ context.Context, host string) (dnsAnswer, error) {
		ip := "192.0.2.1"
		if host == "b.baidupcs.com" {
			ip = "192.0.2.2"
		}
		return dnsAnswer{ips: []netip.Addr{netip.MustParseAddr(ip)}, expires: time.Now().Add(time.Minute)}, nil
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	var active, peak atomic.Int32
	var reached sync.Once
	ready := make(chan struct{})
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var from, to int64
		if _, err := fmt.Sscanf(r.Header.Get("Range"), "bytes=%d-%d", &from, &to); err != nil || from < 0 || to < from || to >= size {
			t.Error("unexpected Range", r.Header.Get("Range"))
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if r.Host == "d.pcs.baidu.com" {
			host := "a.baidupcs.com"
			if from > size/2 {
				host = "b.baidupcs.com"
			}
			http.Redirect(w, r, "https://"+host+"/data", http.StatusFound)
			return
		}
		if !sampleOffsets[from] {
			n := active.Add(1)
			defer active.Add(-1)
			for old := peak.Load(); n > old; old = peak.Load() {
				if peak.CompareAndSwap(old, n) {
					break
				}
			}
			if n >= want {
				reached.Do(func() { close(ready) })
			}
			// Hold the first wave before any of its Ranges can finish and cause ramp-up.
			<-r.Context().Done()
			return
		}
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", from, to, size))
		w.Header().Set("Content-Length", strconv.FormatInt(to-from+1, 10))
		w.WriteHeader(http.StatusPartialContent)
		var zeros [256 << 10]byte
		for left := to - from + 1; left > 0; {
			n, err := w.Write(zeros[:min(int64(len(zeros)), left)])
			if err != nil || n == 0 {
				return
			}
			left -= int64(n)
		}
	}))
	defer srv.Close()
	p.pool = testPool(t, srv, budget)
	folder, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer folder.Close()
	meter := &rangeActivity{}
	transfer := &fileTransfer{phase: fileIdle, activity: meter, lanes: func(_ int) int { return want }}
	meta := file{ID: json.RawMessage(`42`), Path: cliInbox + "/test", Size: size, Link: "https://d.pcs.baidu.com/file"}
	finished := make(chan struct{})
	var downloadErr error
	go func() {
		defer close(finished)
		_, downloadErr = p.downloadFile(ctx, folder, "test", meta, 0, func(int64) {}, transfer)
	}()
	defer func() { cancel(); <-finished }()
	select {
	case <-ready:
	case <-ctx.Done():
		t.Fatalf("first wave held only %d simultaneous requests, want %d", peak.Load(), want)
	case <-finished:
		t.Fatalf("download ended early: %v", downloadErr)
	}
	budget.mu.Lock()
	inUse := budget.inUse
	budget.mu.Unlock()
	if peak.Load() != want || inUse != want {
		t.Fatalf("got %d requests on %d TCP connections, want %d", peak.Load(), inUse, want)
	}
	cancel()
	<-finished
	if !errors.Is(downloadErr, context.Canceled) {
		t.Fatalf("cancel did not stop the first wave: %v", downloadErr)
	}
	deadline := time.Now().Add(2 * time.Second)
	for inUse != 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
		budget.mu.Lock()
		inUse = budget.inUse
		budget.mu.Unlock()
	}
	if inUse != 0 {
		t.Fatalf("cancel left %d TCP connections", inUse)
	}
}
