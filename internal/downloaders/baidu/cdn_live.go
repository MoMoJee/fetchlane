package baidu

import (
	"sync"
	"sync/atomic"
	"time"
)

const cdnSampleInterval = time.Second

type liveCDN struct {
	mu      sync.Mutex
	nodes   []liveCDNNode
	sampled time.Time
}

type liveCDNNode struct {
	signed                        cdnNode
	rate                          float64
	assigned, receiving, failures int
	mutedUntil, changed           time.Time
	laneTime                      time.Duration
	received                      atomic.Int64
	previous                      int64
}

func newLiveCDN(nodes []cdnNode, history map[string]cdnMeasurement, now time.Time) *liveCDN {
	c := &liveCDN{nodes: make([]liveCDNNode, len(nodes)), sampled: now}
	for i, node := range nodes {
		n := &c.nodes[i]
		n.signed, n.rate, n.changed = node, cdnRate(node, history), now
	}
	return c
}

func (n *liveCDNNode) tally(now time.Time) {
	n.laneTime += time.Duration(n.receiving) * now.Sub(n.changed)
	n.changed = now
}

// assign only decides the destination of a new interval. In-flight intervals
// keep their original pool. Rates exclude time spent waiting for admission.
func (c *liveCDN) assign(now time.Time, previous int) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	if now.Sub(c.sampled) >= cdnSampleInterval {
		for i := range c.nodes {
			n := &c.nodes[i]
			n.tally(now)
			bytes := n.received.Load()
			if n.laneTime >= 100*time.Millisecond {
				measured := float64(bytes-n.previous) / n.laneTime.Seconds()
				n.rate = max(1, 0.25*n.rate+0.75*measured)
				n.previous, n.laneTime = bytes, 0
			}
		}
		c.sampled = now
	}
	best := -1
	var high float64
	for i := range c.nodes {
		n := &c.nodes[i]
		if !now.Before(n.signed.expires) || now.Before(n.mutedUntil) {
			continue
		}
		score := n.rate / float64(n.assigned+1)
		if best < 0 || score > high {
			best, high = i, score
		}
	}
	// Reuse a healthy existing connection when the estimated gain is small.
	if previous >= 0 && best >= 0 {
		n := &c.nodes[previous]
		if now.Before(n.signed.expires) && !now.Before(n.mutedUntil) && n.rate/float64(n.assigned+1) >= 0.95*high {
			best = previous
		}
	}
	if best >= 0 {
		c.nodes[best].assigned++
	}
	return best
}

func (c *liveCDN) startBody(index int, now time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := &c.nodes[index]
	n.tally(now)
	n.receiving++
}

func (c *liveCDN) finish(index int, receiving, failed bool, now time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := &c.nodes[index]
	if receiving {
		n.tally(now)
		n.receiving--
	}
	n.assigned--
	if !failed {
		n.failures = 0
		n.mutedUntil = time.Time{}
		return
	}
	n.failures++
	if n.failures >= 2 {
		// Give working peers the next intervals after repeated upstream
		// failures, while allowing this node to recover within the wave.
		n.mutedUntil = now.Add(2 * cdnSampleInterval)
	}
}
