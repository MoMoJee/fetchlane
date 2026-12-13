package baidu

import (
	"context"
	"net"
	"net/http"
	"net/netip"
	"sync"
	"time"
)

const maxDataConnections = 192

var productionBudget = connectionBudget{limit: maxDataConnections}

type connectionBudget struct {
	mu                 sync.Mutex
	limit, inUse, peak int
	waiters            []*connectionWaiter
}

type connectionWaiter struct {
	priority int
	ready    chan struct{}
	granted  bool
}

func (b *connectionBudget) acquire(ctx context.Context, priority int) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	b.mu.Lock()
	if b.inUse < b.limit && len(b.waiters) == 0 {
		b.inUse++
		b.peak = max(b.peak, b.inUse)
		b.mu.Unlock()
		return nil
	}
	w := &connectionWaiter{priority: priority, ready: make(chan struct{})}
	b.waiters = append(b.waiters, w)
	b.mu.Unlock()
	select {
	case <-w.ready:
		return nil
	case <-ctx.Done():
		b.mu.Lock()
		if !w.granted {
			for i, waiter := range b.waiters {
				if waiter == w {
					b.waiters = append(b.waiters[:i], b.waiters[i+1:]...)
					break
				}
			}
			b.mu.Unlock()
		} else {
			b.mu.Unlock()
			b.release()
		}
		return ctx.Err()
	}
}

func (b *connectionBudget) release() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.waiters) == 0 {
		b.inUse--
		return
	}
	best := 0
	for i, w := range b.waiters {
		if w.priority > b.waiters[best].priority {
			best = i
		}
	}
	w := b.waiters[best]
	b.waiters = append(b.waiters[:best], b.waiters[best+1:]...)
	w.granted = true
	close(w.ready)
}

func (b *connectionBudget) higherWaiting(priority int) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, w := range b.waiters {
		if w.priority > priority {
			return true
		}
	}
	return false
}

type budgetConn struct {
	net.Conn
	budget *connectionBudget
	once   sync.Once
}

func (c *budgetConn) Close() error { err := c.Conn.Close(); c.once.Do(c.budget.release); return err }

type dataPool struct {
	http.Client
	transport *http.Transport
}

func newDataPool(b *connectionBudget, priority, connections int, host string, ip netip.Addr) *dataPool {
	dialer := net.Dialer{Timeout: 10 * time.Second, KeepAlive: 20 * time.Second, FallbackDelay: -1}
	t := &http.Transport{DisableCompression: true, MaxIdleConns: connections, MaxIdleConnsPerHost: connections, MaxConnsPerHost: connections,
		IdleConnTimeout: 2 * time.Second, TLSHandshakeTimeout: 10 * time.Second, ResponseHeaderTimeout: 30 * time.Second, MaxResponseHeaderBytes: 64 << 10}
	protocols := new(http.Protocols)
	protocols.SetHTTP1(true)
	t.Protocols = protocols
	t.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		if ip.IsValid() {
			requested, port, err := net.SplitHostPort(address)
			if err != nil || requested != host {
				return nil, net.InvalidAddrError("unexpected CDN host")
			}
			address = net.JoinHostPort(ip.String(), port)
		}
		if err := b.acquire(ctx, priority); err != nil {
			return nil, err
		}
		conn, err := dialer.DialContext(ctx, network, address)
		if err != nil {
			b.release()
			return nil, err
		}
		return &budgetConn{Conn: conn, budget: b}, nil
	}
	return &dataPool{Client: http.Client{Transport: t, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}, transport: t}
}

func (p *dataPool) close() { p.transport.CloseIdleConnections() }

func (p *dataPool) expireDialsAt(expiry time.Time) {
	dial := p.transport.DialContext
	p.transport.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		fresh, cancel := context.WithDeadline(ctx, expiry)
		defer cancel()
		return dial(fresh, network, address)
	}
}
