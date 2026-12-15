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
	byTask             map[string]int
}

type connectionWaiter struct {
	task     string
	priority int
	ready    chan struct{}
	granted  bool
}

func (b *connectionBudget) acquire(ctx context.Context, priority int) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	task, _ := ctx.Value(requestTaskKey{}).(string)
	b.mu.Lock()
	if b.inUse < b.limit && len(b.waiters) == 0 {
		b.inUse++
		b.trackTask(task, 1)
		b.peak = max(b.peak, b.inUse)
		b.mu.Unlock()
		return nil
	}
	w := &connectionWaiter{task: task, priority: priority, ready: make(chan struct{})}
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
			b.releaseTask(task)
		}
		return ctx.Err()
	}
}

func (b *connectionBudget) release() { b.releaseTask("") }

func (b *connectionBudget) releaseTask(task string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.trackTask(task, -1)
	if len(b.waiters) == 0 {
		b.inUse--
		return
	}
	best := 0
	for i, w := range b.waiters {
		current := b.waiters[best]
		if w.task != "" && current.task != "" && b.byTask[w.task] != b.byTask[current.task] {
			if b.byTask[w.task] < b.byTask[current.task] {
				best = i
			}
		} else if w.priority > current.priority {
			best = i
		}
	}
	w := b.waiters[best]
	b.waiters = append(b.waiters[:best], b.waiters[best+1:]...)
	b.trackTask(w.task, 1)
	w.granted = true
	close(w.ready)
}

func (b *connectionBudget) trackTask(task string, delta int) {
	if task == "" {
		return
	}
	if b.byTask == nil {
		b.byTask = make(map[string]int)
	}
	b.byTask[task] += delta
	if b.byTask[task] == 0 {
		delete(b.byTask, task)
	}
}

func (b *connectionBudget) shouldYield(task string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, w := range b.waiters {
		if w.task != "" && w.task != task && b.byTask[w.task] < b.byTask[task] {
			return true
		}
	}
	return false
}

func (b *connectionBudget) occupancy() (int, int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.inUse, b.peak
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
	task   string
	once   sync.Once
}

func (c *budgetConn) Close() error {
	err := c.Conn.Close()
	c.once.Do(func() { c.budget.releaseTask(c.task) })
	return err
}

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
		task, _ := ctx.Value(requestTaskKey{}).(string)
		conn, err := dialer.DialContext(ctx, network, address)
		if err != nil {
			b.releaseTask(task)
			return nil, err
		}
		// This is a request to the kernel, not a hard memory ceiling.
		// If unsupported, keep the socket defaults.
		if tcp, ok := conn.(*net.TCPConn); ok {
			if size := dataReceiveSize(); size > 0 {
				_ = tcp.SetReadBuffer(size)
			}
		}
		return &budgetConn{Conn: conn, budget: b, task: task}, nil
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
