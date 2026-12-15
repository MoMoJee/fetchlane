//go:build linux && (amd64 || arm64 || loong64 || riscv64)

package baidu

import (
	"testing"
	"time"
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
	if dataReceiveSize() != 0 {
		t.Fatal("unexpected default override")
	}
}
