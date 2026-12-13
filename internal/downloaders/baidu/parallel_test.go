package baidu

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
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
	"github.com/MoMoJee/fetchlane/internal/httpapi"
)

func TestOfficialShareUsesMultipleSignedDomainsAndRecoversExpiry(t *testing.T) {
	const id = "1234567890abcdef1234567890abcdef"
	const size = 64 << 10
	const chunk = 1024
	const initialDiscoveryRequests = 5
	cloud := cliInbox + "/" + id + "/iso.bin"
	data := make([]byte, size)
	for i := range data {
		data[i] = byte(i*41 + i/256)
	}
	md5sum := fmt.Sprintf("%x", md5.Sum(data))
	var redirected, expired, transfers atomic.Int32
	var completed sync.Map
	var healthyUse sync.Map
	var signedProbe sync.Map
	var admission atomic.Bool
	var requestsMu sync.Mutex
	var requestTimes []time.Time
	tls := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var from, to int
		if _, err := fmt.Sscanf(r.Header.Get("Range"), "bytes=%d-%d", &from, &to); err != nil || from < 0 || to >= len(data) || to < from || !admission.Load() {
			t.Error("invalid or unreserved Range")
			w.WriteHeader(400)
			return
		}
		if r.Host == "d.pcs.baidu.com" {
			if r.URL.Query().Get("access_token") != "fixture-oauth" {
				t.Error("missing OAuth")
				w.WriteHeader(401)
				return
			}
			requestsMu.Lock()
			requestTimes = append(requestTimes, time.Now())
			requestsMu.Unlock()
			redirected.Add(1)
			host := "a.baidupcs.com"
			if from >= size/2 || redirected.Load() > initialDiscoveryRequests && from/chunk%2 == 1 {
				host = "b.baidupcs.com"
			}
			signature := "initial"
			if redirected.Load() > initialDiscoveryRequests {
				signature = "renewed"
			}
			w.Header().Set("Location", "https://"+host+"/data?sig="+signature)
			w.WriteHeader(302)
			return
		}
		if r.URL.Query().Has("access_token") {
			t.Error("credential sent to signed CDN")
		}
		signedProbe.Store(r.Host, true)
		if _, sample := completed.Load(from); !sample {
			if r.URL.Query().Get("sig") == "initial" && redirected.Load() == initialDiscoveryRequests {
				expired.Add(1)
				w.WriteHeader(403)
				fmt.Fprint(w, `{"errno":31326,"hitcode":3,"request_id":9223372036854775900,"errmsg":"signature expired"}`)
				return
			}
			if from != 0 && r.URL.Query().Get("sig") == "renewed" {
				healthyUse.Store(r.Host, true)
			}
		}
		completed.Store(from, true)
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", from, to, len(data)))
		w.Header().Set("Content-Length", strconv.Itoa(to-from+1))
		w.WriteHeader(206)
		_, _ = w.Write(data[from : to+1])
	}))
	defer tls.Close()
	control := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("access_token") != "fixture-oauth" {
			t.Error("invalid API credentials")
		}
		fmt.Fprintf(w, `{"errno":0,"list":[{"fs_id":9007199254740997,"path":%q,"size":%d,"md5":%q,"dlink":"https://d.pcs.baidu.com/file/fixture"}]}`, cloud, size, md5sum)
	}))
	defer control.Close()
	c, err := NewClient("fixture-oauth", selfShareTestRoot, "pan.baidu.com test", nil)
	if err != nil {
		t.Fatal(err)
	}
	c.base = control.URL
	c.links = newLinkPacer(8 * time.Millisecond)
	c.ProtectSelfShareRoot(selfShareTestRoot)
	a := NewParallelAdapter(c, "test", "", t.TempDir(), true, false)
	a.official.budget = &connectionBudget{limit: 12}
	a.official.chunkSize = chunk
	a.official.resolve = func(_ context.Context, host string) (dnsAnswer, error) {
		var ip string
		switch host {
		case "a.baidupcs.com":
			ip = "192.0.2.1"
		case "b.baidupcs.com":
			ip = "192.0.2.2"
		default:
			t.Error("resolved unexpected host", host)
		}
		return dnsAnswer{ips: []netip.Addr{netip.MustParseAddr(ip)}, expires: time.Now().Add(time.Minute)}, nil
	}
	a.official.pool = testPool(t, tls, a.official.budget)
	a.execute = func(_ context.Context, _ time.Duration, sensitive []string, args ...string) (json.RawMessage, error) {
		switch args[0] {
		case "transfer":
			transfers.Add(1)
			if args[2] != cliInbox+"/"+id || args[3] != "--pwd=fixture" || len(sensitive) != 2 {
				t.Error("incorrect isolated transfer")
			}
			return json.RawMessage(`{"status":"completed"}`), nil
		case "ls":
			return json.RawMessage(fmt.Sprintf(`[{"fsid":"9007199254740997","path":%q,"size":%d,"md5":%q}]`, cloud, size, md5sum)), nil
		case "rm":
			if args[2] != cliInbox+"/"+id {
				t.Error("incorrect isolated cleanup")
			}
			return json.RawMessage(`{}`), nil
		default:
			t.Error("unexpected CLI body fallback")
			return nil, errors.New("unexpected CLI request")
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	at := downloaders.Attempt{ID: id, Folder: id, TaskID: id, Source: downloaders.Source{Kind: "baidu_share", URL: "https://pan.baidu.com/s/test", ExtractionCode: "fixture"}, ReserveBytes: func(_ context.Context, n int64) error {
		if n != size {
			t.Error(n)
		}
		admission.Store(true)
		return nil
	}}
	job := &cliJob{}
	if err := a.downloadShare(ctx, at, job); err != nil {
		t.Fatal(err)
	}
	if job.bytes.Load() != size || transfers.Load() != 1 || redirected.Load() <= initialDiscoveryRequests || expired.Load() == 0 {
		t.Fatal(job.bytes.Load(), transfers.Load(), redirected.Load(), expired.Load())
	}
	for _, domain := range []string{"a.baidupcs.com", "b.baidupcs.com"} {
		if _, ok := signedProbe.Load(domain); !ok {
			t.Fatal("missing signed domain", domain)
		}
	}
	got, err := os.ReadFile(filepath.Join(a.ssd, id, "iso.bin"))
	if err != nil || !bytes.Equal(got, data) {
		t.Fatal("published bytes differ", err)
	}
	if err := a.downloadShare(ctx, at, &cliJob{}); err != nil || transfers.Load() != 1 {
		t.Fatal("restart repeated native transfer", err)
	}
	if err := a.CleanupAttempt(ctx, id); err != nil {
		t.Fatal(err)
	}
	for i := 1; i < len(requestTimes); i++ {
		// Starts are paced client-side. Server arrival may vary slightly locally.
		if requestTimes[i].Sub(requestTimes[i-1]) < 4*time.Millisecond {
			t.Fatal("dlink requests were not paced")
		}
	}
}

func testPool(t *testing.T, srv *httptest.Server, budget *connectionBudget) func(int, int, string, netip.Addr) *dataPool {
	t.Helper()
	_, port, err := net.SplitHostPort(srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	return func(priority, lanes int, host string, ip netip.Addr) *dataPool {
		if host == "" {
			host = "d.pcs.baidu.com"
		}
		p := newDataPool(budget, priority, lanes, host, netip.MustParseAddr("127.0.0.1"))
		dial := p.transport.DialContext
		p.transport.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
			name, _, err := net.SplitHostPort(address)
			if err != nil {
				return nil, err
			}
			if ip.IsValid() && name != host {
				return nil, errors.New("signed pool crossed hosts")
			}
			return dial(ctx, network, net.JoinHostPort(host, port))
		}
		p.transport.TLSClientConfig = srv.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
		p.transport.TLSClientConfig.ServerName = "example.com"
		return p
	}
}

func TestRangeCheckpointRechecksPartialBytes(t *testing.T) {
	folder, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer folder.Close()
	f := file{ID: json.RawMessage(`42`), Path: "/apps/test/file", Size: 8}
	buf := []byte("12345678")
	p, err := openRangeFile(t.Context(), folder, f, 4, func(int64) {})
	if err != nil {
		t.Fatal(err)
	}
	p.initial()
	if _, err = p.data.WriteAt(buf, 0); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		hash := fmt.Sprintf("%x", sha256.Sum256(buf[i*4:(i+1)*4]))
		if err := p.commit(i, hash); err != nil {
			t.Fatal(err)
		}
	}
	if err := p.flushLocked(); err != nil {
		t.Fatal(err)
	}
	if _, err = p.data.WriteAt([]byte("x"), 6); err != nil {
		t.Fatal(err)
	}
	p.data.Close()
	var restored int64
	reopened, err := openRangeFile(t.Context(), folder, f, 4, func(n int64) { restored += n })
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.data.Close()
	if restored != 4 || len(reopened.state.Parts) != 1 || reopened.state.Parts[0] == "" || reopened.state.First.IsZero() {
		t.Fatal(reopened.state, restored)
	}
	f.Size = 9
	if _, err := openRangeFile(t.Context(), folder, f, 4, func(int64) {}); err == nil {
		t.Fatal("changed file accepted")
	}
}

func TestDataBudgetCountsIdleAcrossTaskPoolsAndCancel(t *testing.T) {
	b := &connectionBudget{limit: maxDataConnections}
	gate := make(chan struct{})
	arrived := make(chan struct{}, 220)
	var live, peak atomic.Int32
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		arrived <- struct{}{}
		select {
		case <-gate:
			fmt.Fprint(w, "a")
		case <-r.Context().Done():
		}
	}))
	srv.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		switch state {
		case http.StateNew:
			for n := live.Add(1); ; {
				observed := peak.Load()
				if n <= observed || peak.CompareAndSwap(observed, n) {
					break
				}
			}
		case http.StateClosed:
			live.Add(-1)
		}
	}
	srv.Start()
	defer srv.Close()
	task1 := newDataPool(b, 1, 128, "", netip.Addr{})
	task2 := newDataPool(b, 10, 128, "", netip.Addr{})
	defer task1.close()
	defer task2.close()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	var workers sync.WaitGroup
	for i := 0; i < 208; i++ {
		pool := task1
		if i%2 == 0 {
			pool = task2
		}
		workers.Go(func() {
			request, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL, nil)
			response, err := pool.Do(request)
			if err == nil {
				_, _ = io.Copy(io.Discard, response.Body)
				_ = response.Body.Close()
			}
		})
	}
	for i := 0; i < maxDataConnections; i++ {
		select {
		case <-arrived:
		case <-ctx.Done():
			t.Fatal("connections did not fill", i)
		}
	}
	select {
	case <-arrived:
		t.Fatal("connection budget exceeded")
	case <-time.After(30 * time.Millisecond):
	}
	close(gate)
	workers.Wait()
	b.mu.Lock()
	high, open := b.peak, b.inUse
	b.mu.Unlock()
	if high != 192 || peak.Load() != 192 || open == 0 {
		t.Fatal(high, peak.Load(), open)
	}
	task1.close()
	task2.close()
	b.mu.Lock()
	open = b.inUse
	b.mu.Unlock()
	if open != 0 {
		t.Fatal("open connections not released", open)
	}
}

func TestBaiduOriginalThrottleAndOAuthRotation(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "authorization.json")
	write := func(body string) {
		t.Helper()
		if err := os.WriteFile(p, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(`{"access_token":"first","refresh_token":"private"}`)
	c, err := NewOAuthClient("", p, "/apps/test", "pan.baidu.com", nil)
	if err != nil {
		t.Fatal(err)
	}
	if token, err := c.credential(); err != nil || token != "first" {
		t.Fatal(err)
	}
	write(`{"access_token":"second"}`)
	if token, err := c.credential(); err != nil || token != "second" {
		t.Fatal(err)
	}
	err = c.problem(403, []byte(`{"errno":31326,"hitcode":102,"request_id":9223372036854776000,"errmsg":"throttled second https://example.test/?sig=private"}`), "second")
	var native *httpapi.Problem
	if !errors.As(err, &native) || !throttled(native) || string(native.UpstreamRequestID) != "9223372036854776000" || strings.Contains(native.RawMessage, "second") || strings.Contains(native.RawMessage, "private") || mayCLIFallback(err) {
		t.Fatal("incorrect upstream diagnostics")
	}
	if retryableRange(c.problem(403, []byte(`{"errno":31326,"hitcode":7}`))) {
		t.Fatal("unrelated denial classified as throttling")
	}
}

func TestInvalidRangeDoesNotWriteToStaging(t *testing.T) {
	for _, sample := range []struct {
		status             int
		contentRange, body string
		wantWritten        int
	}{
		{status: 200, body: "bad!"},
		{status: 206, contentRange: "bytes 4-7/8", body: "bad!"},
		{status: 206, contentRange: "bytes 0-3/99", body: "bad!"},
		{status: 206, contentRange: "bytes 0-3/8", body: "bad!!"},
	} {
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Range", sample.contentRange)
			w.Header().Set("Content-Length", strconv.Itoa(len(sample.body)))
			w.WriteHeader(sample.status)
			fmt.Fprint(w, sample.body)
		}))
		c, _ := NewClient("fixture", "/apps/test", "pan.baidu.com", nil)
		engine := newParallelEngine(c, &connectionBudget{limit: 1})
		pool := testPool(t, srv, engine.budget)(0, 1, "a.baidupcs.com", netip.MustParseAddr("192.0.2.1"))
		target, _ := url.Parse("https://a.baidupcs.com/file")
		var dst bytes.Buffer
		_, _, err := engine.readRange(t.Context(), pool, target, byteRange{start: 0, end: 3}, 8, &dst)
		pool.close()
		srv.Close()
		if err == nil || dst.Len() != sample.wantWritten {
			t.Fatal(sample, err, dst.Len())
		}
	}
}

func TestCancelledConnectionWaitReleasesCapacityAndHonorsPriority(t *testing.T) {
	budget := &connectionBudget{limit: 1}
	if err := budget.acquire(t.Context(), 0); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	low, high := make(chan error, 1), make(chan error, 1)
	go func() { low <- budget.acquire(ctx, 1) }()
	go func() { high <- budget.acquire(t.Context(), 9) }()
	deadline := time.Now().Add(time.Second)
	for {
		budget.mu.Lock()
		waiting := len(budget.waiters)
		budget.mu.Unlock()
		if waiting == 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("two dialers did not queue")
		}
		time.Sleep(time.Millisecond)
	}
	budget.release()
	select {
	case err := <-high:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("higher priority did not acquire first")
	}
	cancel()
	if err := <-low; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	budget.release()
	if err := budget.acquire(t.Context(), 0); err != nil {
		t.Fatal(err)
	}
	budget.release()
}
