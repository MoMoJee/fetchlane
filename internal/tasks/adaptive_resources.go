package tasks

import (
	"log/slog"
	"time"
)

const resourceInterval = 2 * time.Second
const pooledMappingSize = 16 << 20

type resourceLimits struct {
	cpu, memory int // verification slots
}

// One sampler per active queue, independent of the number of files or ranges.
// poolMu protects the sampler lifecycle, the idle FIFO and the loan count.
type adaptiveResources struct {
	sample func() resourceLimits
	limits resourceLimits
	next   time.Time
	stop   chan struct{}
	loans  int
	stale  int // oldest idle blocks still unused since the preceding sample
}

func (q *sequenceQueue) startSampling() {
	r := q.resources
	if !time.Now().Before(r.next) {
		q.applyLimits(r.sample())
	}
	stop := make(chan struct{})
	r.stop = stop
	go func(next time.Time) {
		timer := time.NewTimer(time.Until(next))
		defer timer.Stop()
		for {
			select {
			case <-stop:
				return
			case <-timer.C:
				limits := r.sample()
				q.poolMu.Lock()
				if r.stop != stop {
					q.poolMu.Unlock()
					return
				}
				q.applyLimits(limits)
				timer.Reset(time.Until(r.next))
				q.poolMu.Unlock()
			}
		}
	}(r.next)
}

// Called under poolMu. Borrowers always use the current FIFO, so even batches
// attached before a growth can reuse the newly available mappings.
func (q *sequenceQueue) applyLimits(limits resourceLimits) {
	r := q.resources
	limit := min(limits.cpu, limits.memory, q.maxVerify)
	changed := limits != r.limits
	r.limits = limits
	r.next = time.Now().Add(resourceInterval)
	q.verify.resize(limit)
	// Reclaim surplus immediately. Otherwise keep a block through one
	// complete idle interval so gaps between range arrivals allow reuse.
	for r.stale > 0 || len(q.buffers) > max(0, limit-r.loans) {
		q.takeIdle().free()
	}
	r.stale = len(q.buffers)
	if cap(q.buffers) != limit {
		pool := make(chan mappedBlock, limit)
		for len(q.buffers) > 0 {
			pool <- <-q.buffers
		}
		q.buffers = pool
	}
	if changed {
		slog.Info("Baidu transfer stage", "stage", "sequential_resource_limits",
			"verification_capacity", limit, "cpu_slots", limits.cpu, "memory_slots", limits.memory,
			"mapping_idle", len(q.buffers), "mapping_in_use", r.loans)
	}
}

// Caller holds poolMu and has checked that the FIFO is nonempty.
func (q *sequenceQueue) takeIdle() mappedBlock {
	r := q.resources
	r.stale = max(0, r.stale-1)
	return <-q.buffers
}

func (q *sequenceQueue) borrowMapping(n int) ([]byte, func(), error) {
	r := q.resources
	q.poolMu.Lock()
	r.loans++
	var block mappedBlock
	if n == pooledMappingSize && len(q.buffers) > 0 {
		block = q.takeIdle()
	} else if len(q.buffers) > 0 && r.loans+len(q.buffers) > cap(q.buffers) {
		// Tails and legacy ranges need their own mapping but still consume
		// a slot. Don't keep the displaced normal block idle alongside it.
		q.takeIdle().free()
	}
	q.poolMu.Unlock()
	if block.data == nil {
		data, free, err := sequentialBuffer(n)
		if err != nil {
			q.poolMu.Lock()
			r.loans--
			q.poolMu.Unlock()
			return nil, nil, err
		}
		block = mappedBlock{data, free}
	}
	return block.data, func() {
		q.poolMu.Lock()
		r.loans--
		keep := n == pooledMappingSize && len(q.buffers)+r.loans < cap(q.buffers)
		if keep {
			q.buffers <- block
		}
		q.poolMu.Unlock()
		if !keep {
			block.free()
		}
	}, nil
}
