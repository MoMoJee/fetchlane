package baidu

import (
	"context"
	"sync"
)

// requestBudget counts requests through the end of their response bodies. The
// connection budget independently counts open sockets, including idle ones.
type requestBudget struct {
	mu      sync.Mutex
	limit   int
	active  int
	byTask  map[string]int
	waiting []*requestWaiter
	changed chan struct{}
}

type requestWaiter struct {
	task    string
	ready   chan struct{}
	granted bool
}

type requestTaskKey struct{}

var productionRequests = requestBudget{limit: maxDataConnections, byTask: make(map[string]int)}

func (b *requestBudget) acquire(ctx context.Context, task string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	w := &requestWaiter{task: task, ready: make(chan struct{})}
	b.mu.Lock()
	b.waiting = append(b.waiting, w)
	b.admit()
	b.notify()
	b.mu.Unlock()
	select {
	case <-w.ready:
		return nil
	case <-ctx.Done():
		b.mu.Lock()
		if w.granted {
			b.returnPermit(task)
		} else {
			for i, queued := range b.waiting {
				if queued == w {
					b.remove(i)
					break
				}
			}
		}
		b.admit()
		b.notify()
		b.mu.Unlock()
		return ctx.Err()
	}
}

func (b *requestBudget) admit() {
	for b.active < b.limit && len(b.waiting) > 0 {
		best := 0
		for i, w := range b.waiting[1:] {
			if b.byTask[w.task] < b.byTask[b.waiting[best].task] {
				best = i + 1
			}
		}
		w := b.remove(best)
		b.active++
		b.byTask[w.task]++
		w.granted = true
		close(w.ready)
	}
}

func (b *requestBudget) remove(i int) *requestWaiter {
	w := b.waiting[i]
	copy(b.waiting[i:], b.waiting[i+1:])
	b.waiting[len(b.waiting)-1] = nil
	b.waiting = b.waiting[:len(b.waiting)-1]
	return w
}

func (b *requestBudget) release(task string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.returnPermit(task)
	b.admit()
	b.notify()
}

func (b *requestBudget) returnPermit(task string) {
	b.active--
	b.byTask[task]--
	if b.byTask[task] == 0 {
		delete(b.byTask, task)
	}
}

// waitWorker parks surplus workers at a range boundary while peers have
// queued work. Node workers resume when demand changes, without polling.
func (b *requestBudget) waitWorker(ctx context.Context, task string, index, workers int) error {
	for {
		b.mu.Lock()
		demand := map[string]struct{}{task: {}}
		for _, w := range b.waiting {
			demand[w.task] = struct{}{}
		}
		groups := len(demand)
		if groups < 2 || b.byTask[task] < b.limit/groups || index < (workers+groups-1)/groups {
			b.mu.Unlock()
			return ctx.Err()
		}
		if b.changed == nil {
			b.changed = make(chan struct{})
		}
		changed := b.changed
		b.mu.Unlock()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-changed:
		}
	}
}

func (b *requestBudget) notify() {
	if b.changed != nil {
		close(b.changed)
		b.changed = nil
	}
}

func (b *requestBudget) occupancy(task string) (int, int, int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.byTask[task], b.active, len(b.waiting)
}

func (b *requestBudget) otherWaiting(task string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, w := range b.waiting {
		if w.task != task {
			return true
		}
	}
	return false
}
