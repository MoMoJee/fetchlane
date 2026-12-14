package baidu

import (
	"context"
	"io"
	"sync"
	"time"
)

type bandwidth struct {
	mu   sync.Mutex
	rate int64
	next time.Time
}

var sharedBudget bandwidth

// ConfigureBandwidth sets the process budget before workers start.
func ConfigureBandwidth(rate int64) { sharedBudget.rate = rate }

type pacedReader struct {
	src io.Reader
	ctx context.Context
	b   *bandwidth
}

func (b *bandwidth) reader(ctx context.Context, src io.Reader) io.Reader {
	if b.rate == 0 {
		return src
	}
	return &pacedReader{src, ctx, b}
}
func (r *pacedReader) Read(p []byte) (int, error) {
	if e := r.ctx.Err(); e != nil {
		return 0, e
	}
	n, e := r.src.Read(p[:min(len(p), 256<<10)])
	if n == 0 {
		return n, e
	}
	b := r.b
	b.mu.Lock()
	if now := time.Now(); b.next.Before(now) {
		b.next = now
	}
	b.next = b.next.Add(time.Duration(int64(n) * int64(time.Second) / b.rate))
	due := b.next
	b.mu.Unlock()
	timer := time.NewTimer(time.Until(due))
	defer timer.Stop()
	select {
	case <-r.ctx.Done():
		return 0, r.ctx.Err()
	case <-timer.C:
		return n, e
	}
}
