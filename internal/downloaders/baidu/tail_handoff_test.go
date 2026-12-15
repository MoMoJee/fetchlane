package baidu

import (
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestSlowTailResumesOnlyUnwrittenBytes(t *testing.T) {
	const chunk = 4 << 20
	data := make([]byte, chunk*5)
	for i := range data {
		data[i] = byte(i*17 + i/257)
	}
	p, req := liveCDNFixture(t, 2)
	defer req.cancel()
	var partial atomic.Int64
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		from, to, ok := sendLiveFixtureRange(w, r, len(data))
		if !ok {
			return
		}
		if r.Host == "slow.baidupcs.com" {
			for i := from; i <= to; i += 64 << 10 {
				if _, e := w.Write(data[i:min(to+1, i+(64<<10))]); e != nil {
					return
				}
				w.(http.Flusher).Flush()
				if waitUntil(r.Context(), time.Now().Add(95*time.Millisecond)) != nil {
					return
				}
			}
			return
		}
		if from%chunk != 0 {
			partial.Add(int64(from % chunk))
		}
		time.Sleep(100 * time.Millisecond)
		_, _ = w.Write(data[from : to+1])
	}))
	defer server.Close()
	p.pool = testPool(t, server, p.budget)
	nodes := liveFixtureNodes(time.Now().Add(20 * time.Second))

	checkLiveFixture(t, p, req.ctx, nodes, data, chunk, 2)
	if partial.Load() <= 0 || partial.Load() >= chunk {
		t.Fatal("expected one suffix request after a saved prefix", partial.Load())
	}
}

func TestTailNeedsFreshFasterPeer(t *testing.T) {
	nodes := liveFixtureNodes(time.Now().Add(20 * time.Second))
	peer := nodeKey(nodes[1])
	m := cdnMeasurement{Requests: 2, Bytes: 10 << 20, DurationMS: 1000, SampledAt: time.Now()}
	try := func() bool {
		return fasterTailNode(nodes, map[string]cdnMeasurement{peer: m}, nodes[0], 1<<20, 3<<20, 2*time.Second) != nil
	}
	if !try() {
		t.Fatal("fast peer not considered")
	}
	m.Failures = 1
	if try() {
		t.Fatal("unreliable peer selected")
	}
	m.Failures = 0
	m.SampledAt = time.Now().Add(-time.Minute)
	if try() {
		t.Fatal("stale peer selected")
	}
	m.SampledAt = time.Now()
	m.Bytes = 1 << 20
	if try() {
		t.Fatal("insufficient speedup")
	}
}

func TestWaveRespectsNodeLifetimes(t *testing.T) {
	now := time.Now()
	nodes := liveFixtureNodes(now.Add(120 * time.Second))
	nodes[0].expires = now.Add(10 * time.Second)
	if !waveDeadline(now, nodes, true).Equal(nodes[1].expires) || !waveDeadline(now, nodes, false).Equal(now.Add(time.Minute)) {
		t.Fatal("unexpected wave deadline")
	}
	live := newLiveCDN(nodes, nil, now)
	if got := live.assign(now.Add(65*time.Second), -1); got != 1 {
		t.Fatal("expired peer selected", got)
	}
	if got := live.assign(now.Add(121*time.Second), -1); got != -1 {
		t.Fatal("expired wave still admitting requests")
	}
	if !waveDeadline(now, nodes[:1], true).Equal(nodes[0].expires) {
		t.Fatal("short deadline extended")
	}
}
