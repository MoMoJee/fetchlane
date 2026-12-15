//go:build linux && (amd64 || arm64 || loong64 || riscv64)

package baidu

import (
	"context"
	"crypto/sha256"
	"encoding/json"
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

	"github.com/MoMoJee/fetchlane/internal/hostlimits"
	"golang.org/x/sys/unix"
)

// Include both TLS endpoints in the same test scope. The socket counter is
// cgroup-wide, not an estimate based on the requested receive window.
func rolloutSocketBytes() int64 {
	group, err := os.ReadFile("/proc/self/cgroup")
	if err != nil {
		return -1
	}
	path, ok := strings.CutPrefix(strings.TrimSpace(string(group)), "0::/")
	if !ok {
		return -1
	}
	raw, err := os.ReadFile(filepath.Join("/sys/fs/cgroup", path, "memory.stat"))
	if err != nil {
		return -1
	}
	for line := range strings.SplitSeq(string(raw), "\n") {
		if s, ok := strings.CutPrefix(line, "sock "); ok {
			if n, err := strconv.ParseInt(s, 10, 64); err == nil {
				return n
			}
		}
	}
	return -1
}

func TestRolloutNetwork(t *testing.T) {
	if os.Getenv("FETCHLANE_ROLLOUT_DIR") == "" {
		t.Skip("opt-in loopback replay")
	}
	const lanes = 12
	const size = 4 << 20
	payload := make([]byte, size)
	for i := range payload {
		payload[i] = byte(i*71 + i/65536)
	}
	want := fmt.Sprintf("%x", sha256.Sum256(payload))
	var requests atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.Header.Get("Range") != fmt.Sprintf("bytes=0-%d", size-1) {
			http.Error(w, "range", 400)
			return
		}
		w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", size-1, size))
		w.Header().Set("Content-Length", strconv.Itoa(size))
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(payload)
	}))
	defer server.Close()
	link, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	p := newParallelEngine(&Client{}, &productionBudget)
	p.requests = &productionRequests
	pool := p.pool(0, lanes, "", netip.Addr{})
	defer pool.close()
	pool.transport.TLSClientConfig = server.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	dial := pool.transport.DialContext
	var rcv atomic.Int64
	pool.transport.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		c, err := dial(ctx, network, address)
		if err != nil {
			return nil, err
		}
		tcp := c.(*budgetConn).Conn.(*net.TCPConn)
		raw, err := tcp.SyscallConn()
		if err == nil {
			var optErr error
			err = raw.Control(func(fd uintptr) {
				var n int
				n, optErr = unix.GetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_RCVBUF)
				rcv.Store(int64(n))
			})
			if err == nil {
				err = optErr
			}
		}
		if err != nil {
			c.Close()
			return nil, err
		}
		return c, nil
	}
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	var wg sync.WaitGroup
	sock := rolloutSocketBytes()
	start := time.Now()
	for i := range lanes {
		wg.Go(func() {
			task := context.WithValue(ctx, requestTaskKey{}, strconv.Itoa(i%3))
			hash, redirect, err := p.readRange(task, pool, link, byteRange{0, size - 1}, size, io.Discard)
			if err != nil || redirect != nil || hash != want {
				t.Errorf("lane %d: digest=%s err=%v", i, hash, err)
			}
		})
	}
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-tick.C:
			sock = max(sock, rolloutSocketBytes())
		case <-done:
			elapsed := time.Since(start).Seconds()
			sock = max(sock, rolloutSocketBytes())
			_, peak := productionBudget.occupancy()
			var usage unix.Rusage
			if err := unix.Getrusage(unix.RUSAGE_SELF, &usage); err != nil {
				t.Fatal(err)
			}
			if peak > maxDataConnections || requests.Load() != lanes {
				t.Fatalf("peak=%d requests=%d", peak, requests.Load())
			}
			raw, err := json.Marshal(map[string]any{
				"summary":          "network",
				"MBps":             lanes * size / elapsed / 1e6,
				"rss_kib":          usage.Maxrss,
				"sock_peak":        sock,
				"tcp_peak":         peak,
				"elapsed_s":        elapsed,
				"extra_requests":   requests.Load() - lanes,
				"requested_rcvbuf": dataReceiveSize(),
				"kernel_rcvbuf":    rcv.Load(),
				"memory":           hostlimits.CurrentMemory(),
			})
			if err != nil {
				t.Fatal(err)
			}
			fmt.Printf("ROLLOUT %s\n", raw)
			return
		}
	}
}
