package tasks

import (
	"context"
	"slices"
	"sync"
)

// Limit cross-file seeks when several independent RAID files have a backlog.
// Admit a short run from one attempt, then rotate to the oldest other attempt.
// There is no wait for future chunks when only one attempt is ready.
type writeAdmission struct {
	mu      sync.Mutex
	active  int
	limit   int
	last    string
	bytes   int64
	pending []*writeRequest
}
type writeRequest struct {
	attempt string
	size    int64
	ready   chan struct{}
}

const writeQuantum = 512 << 20
const verifySlots = 16

func (q *writeAdmission) capacity() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.capacityLocked()
}

func (q *writeAdmission) capacityLocked() int {
	if q.limit > 0 {
		return q.limit
	}
	return verifySlots
}

// A smaller budget drains naturally. A larger one must wake waiters even if
// every current holder is blocked in device I/O.
func (q *writeAdmission) resize(limit int) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.limit = max(1, min(limit, verifySlots))
	q.dispatch()
}

func (q *writeAdmission) acquire(ctx context.Context, attempt string, size int64) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	req := &writeRequest{attempt, size, make(chan struct{})}
	q.mu.Lock()
	q.pending = append(q.pending, req)
	q.dispatch()
	q.mu.Unlock()
	select {
	case <-req.ready:
		if err := ctx.Err(); err != nil {
			q.release()
			return err
		}
		return nil
	case <-ctx.Done():
		q.mu.Lock()
		defer q.mu.Unlock()
		if i := slices.Index(q.pending, req); i >= 0 {
			q.pending = slices.Delete(q.pending, i, i+1)
		} else {
			// Dispatch won the race with cancellation. Return its slot here.
			q.active--
			q.dispatch()
		}
		return ctx.Err()
	}
}

func (q *writeAdmission) release() {
	q.mu.Lock()
	q.active--
	q.dispatch()
	q.mu.Unlock()
}
func (q *writeAdmission) count() int { q.mu.Lock(); defer q.mu.Unlock(); return q.active }
func (q *writeAdmission) dispatch() {
	for q.active < q.capacityLocked() && len(q.pending) > 0 {
		i := 0
		for j, r := range q.pending {
			same := q.last == r.attempt
			if (same && q.bytes < writeQuantum) || (!same && q.bytes >= writeQuantum) {
				i = j
				break
			}
		}
		req := q.pending[i]
		q.pending = slices.Delete(q.pending, i, i+1)
		if q.last != req.attempt {
			q.last = req.attempt
			q.bytes = 0
		}
		q.bytes += req.size
		q.active++
		close(req.ready)
	}
}
