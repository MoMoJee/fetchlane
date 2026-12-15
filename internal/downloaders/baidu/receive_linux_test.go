//go:build linux && (amd64 || arm64 || loong64 || riscv64)

package baidu

import (
	"net"
	"net/netip"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestAdaptiveReceivePolicy(t *testing.T) {
	var p receivePolicy
	now := time.Unix(10, 0)
	var calls int
	ram := uint64(256 << 20)
	read := func() uint64 { calls++; return ram }
	for range 192 {
		if got := p.bufferSize(now, read); got != 64<<10 {
			t.Fatal(got)
		}
	}
	if calls != 1 {
		t.Fatal("sampled per connection", calls)
	}
	for _, tt := range []struct {
		mb   uint64
		want int
	}{{384, 64 << 10}, {385, 0}, {512, 0}, {128, 64 << 10}, {0, 0}} {
		ram = tt.mb << 20
		now = now.Add(2 * time.Second)
		if got := p.bufferSize(now, read); got != tt.want {
			t.Fatalf("%d MiB: got %d", tt.mb, got)
		}
	}
	t.Setenv("FETCHLANE_ADAPTIVE_RESOURCES", "0")
	t.Setenv("FETCHLANE_BAIDU_SMALL_RCVBUF", "")
	if dataReceiveSize() != 0 {
		t.Fatal("unexpected default override")
	}
}

func TestReceiveOverrideOnlyOnNewConnections(t *testing.T) {
	// Pin a small memory sample without changing the host cgroup.
	cache := func(size int) {
		dataReceivePolicy.mu.Lock()
		defer dataReceivePolicy.mu.Unlock()
		dataReceivePolicy.next = time.Now().Add(time.Minute)
		dataReceivePolicy.size = size
	}
	defer func() {
		dataReceivePolicy.mu.Lock()
		defer dataReceivePolicy.mu.Unlock()
		dataReceivePolicy.next = time.Time{}
		dataReceivePolicy.size = 0
	}()
	cache(64 << 10)
	for _, tc := range []struct {
		resource, override string
		want               int
	}{
		{"", "", 0}, {"0", "1", 65536}, {"1", "0", 0}, {"1", "", 65536},
	} {
		t.Setenv("FETCHLANE_ADAPTIVE_RESOURCES", tc.resource)
		t.Setenv("FETCHLANE_BAIDU_SMALL_RCVBUF", tc.override)
		if got := dataReceiveSize(); got != tc.want {
			t.Fatalf("%+v got %d", tc, got)
		}
	}
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	budget := &connectionBudget{limit: 2}
	pool := newDataPool(budget, 0, 2, "", netip.Addr{})
	dial := func() *net.TCPConn {
		c, err := pool.transport.DialContext(t.Context(), "tcp4", listener.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Close() })
		return c.(*budgetConn).Conn.(*net.TCPConn)
	}
	readSize := func(c *net.TCPConn) int {
		raw, err := c.SyscallConn()
		if err != nil {
			t.Fatal(err)
		}
		var n int
		if e := raw.Control(func(fd uintptr) { n, err = unix.GetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_RCVBUF) }); e != nil || err != nil {
			t.Fatal(e, err)
		}
		return n
	}
	old := dial()
	before := readSize(old)
	cache(0)
	next := dial()
	if dataReceiveSize() != 0 || readSize(old) != before || readSize(next) <= 0 {
		t.Fatal("receive policy changed a live socket")
	}
}
