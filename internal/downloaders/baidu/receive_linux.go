//go:build linux && (amd64 || arm64 || loong64 || riscv64)

package baidu

import (
	"os"
	"sync"
	"time"

	"github.com/MoMoJee/fetchlane/internal/hostlimits"
)

type receivePolicy struct {
	mu   sync.Mutex
	next time.Time
	size int
}

var dataReceivePolicy receivePolicy

// A burst of 192 dials needs a single cgroup sample. Revisit the limit on
// new connections only. Don't change the window on active streams.
func (p *receivePolicy) bufferSize(now time.Time, memory func() uint64) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !now.Before(p.next) {
		p.size = 0
		if ram := memory(); ram > 0 && ram <= 384<<20 {
			p.size = 64 << 10
		}
		p.next = now.Add(2 * time.Second)
	}
	return p.size
}

func dataReceiveSize() int {
	// Preserve the original low-memory safeguard unless explicitly overridden.
	mode := os.Getenv("FETCHLANE_BAIDU_SMALL_RCVBUF")
	if mode == "0" || (mode != "1" && os.Getenv("FETCHLANE_ADAPTIVE_RESOURCES") != "1") {
		return 0
	}
	return dataReceivePolicy.bufferSize(time.Now(), hostlimits.CurrentMemory)
}
