package tasks

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/MoMoJee/fetchlane/internal/downloaders"
	"github.com/MoMoJee/fetchlane/internal/downloaders/surge"
)

// Capture only timings and counts, never response bytes or access URLs.
type measurement struct {
	Bytes             int64
	First, Elapsed    time.Duration
	Complete, Timeout bool
	Invalid           string
	Size              int64
}
type comparison struct {
	Method   string `json:"method"`
	Actual   int64  `json:"actual_ms"`
	Baseline int64  `json:"baseline_ms"`
	Saved    int64  `json:"saved_ms"`
	Backend  string `json:"backend"`
	Bytes    int64  `json:"bytes"`
	Version  int    `json:"version"`
}

func compareDelivery(backend string, isHTTP, transferred bool, size, actual int64, m measurement) *comparison {
	c := &comparison{Actual: actual, Backend: backend, Bytes: size, Version: 1}
	switch {
	case actual < 0 || size <= 0:
		return nil
	case backend == "baidu" && transferred:
		c.Method = "baidu_transfer"
		c.Baseline = size / 100
	case backend == "baidu":
		return nil
	case !isHTTP && (backend == "aria2" || backend == "xunlei"):
		c.Method = "standard"
		c.Baseline = size / 30000
	case !isHTTP || m.Invalid != "" || m.Size > 0 && m.Size != size:
		return nil
	case m.Timeout && m.Bytes == 0:
		c.Method = "zero_rate"
		c.Baseline = 86400000
	case m.Bytes == size:
		c.Method = "direct"
		c.Baseline = m.Elapsed.Milliseconds()
	case m.Complete || m.Bytes < 2 || m.Bytes > size || m.Elapsed-m.First < time.Millisecond:
		return nil
	default:
		c.Method = "direct"
		c.Baseline = m.First.Milliseconds() + int64(float64(m.Elapsed-m.First)/1e6*float64(size)/float64(m.Bytes))
	}
	c.Saved = max(0, c.Baseline-actual)
	return c
}

type probe struct {
	sync.Mutex
	m      measurement
	cancel context.CancelFunc
	round  int
}

func (p *probe) snapshot() measurement { p.Lock(); defer p.Unlock(); return p.m }

type probes struct {
	testTransport http.RoundTripper
	active        sync.Map
	slots         chan struct{}
}

func (s Service) cancelEndedProbes(ctx context.Context) {
	s.probes.active.Range(func(key, value any) bool {
		p := value.(*probe)
		var active bool
		if err := s.DB.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM tasks WHERE id=? AND retries=? AND state NOT IN ('ready','cancelled','failed') AND NOT(state='cancel_requested' AND reason=''))", key, p.round).Scan(&active); err == nil && !active {
			p.cancel()
		}
		return true
	})
}

// Route eligibility and the baseline are independent. For a nonstandard
// port, only the already transferring public IP and port are eligible.
func comparisonTarget(src downloaders.Source, mode string, receiving bool) (*url.URL, *http.Transport) {
	if !smartHTTP(src) {
		return nil, nil
	}
	u, err := url.Parse(src.URL)
	if err != nil || sensitiveURL(u) || opaqueHTTPEntry(u) || strings.Contains(src.URL, ",") {
		return nil, nil
	}
	if mode != routePublic && u.RawQuery != "" {
		return nil, nil
	}
	if surge.AcceptsSource(src) {
		switch mode {
		case routePublic, "":
			return u, comparisonTransport
		case routeUnknown:
			if path.Ext(u.Path) != "" {
				return u, comparisonTransport
			}
		}
		return nil, nil
	}
	if !receiving || (mode != routeSingle && mode != "") || path.Ext(u.Path) == "" || u.RawQuery != "" {
		return nil, nil
	}
	ip, err := netip.ParseAddr(u.Hostname())
	if err != nil || !surge.PublicAddress(ip) {
		return nil, nil
	}
	port, err := strconv.ParseUint(u.Port(), 10, 16)
	if err != nil || port < 1024 {
		return nil, nil
	}
	pinned := netip.AddrPortFrom(ip, uint16(port)).String()
	tr := comparisonTransport.Clone()
	tr.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		if address != pinned {
			return nil, errors.New("unexpected comparison destination")
		}
		return (&net.Dialer{}).DialContext(ctx, network, pinned)
	}
	return u, tr
}

func (s Service) startComparison(ctx context.Context, w work, src downloaders.Source, receiving bool) {
	if !s.SmartHTTP || w.backend == "baidu" {
		return
	}
	u, transport := comparisonTarget(src, w.routingMode, receiving)
	if u == nil {
		return
	}

	select {
	case s.probes.slots <- struct{}{}:
	default:
		return
	}
	var round int
	err := s.DB.QueryRowContext(ctx, `UPDATE delivery_runs SET sample='{"Invalid":"interrupted"}' WHERE task_id=? AND round=(SELECT retries FROM tasks WHERE id=? AND attempt_id=? AND state IN ('dispatching','running')) AND sample IS NULL RETURNING round`, w.id, w.id, w.attempt).Scan(&round)
	if err != nil {
		<-s.probes.slots
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	p := &probe{cancel: cancel, round: round}
	s.probes.active.Store(w.id, p)
	go func() {
		defer func() { cancel(); s.probes.active.CompareAndDelete(w.id, p); <-s.probes.slots }()
		client := &http.Client{Transport: transport, CheckRedirect: func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse }}
		if s.probes.testTransport != nil {
			client.Transport = s.probes.testTransport
		}
		p.run(ctx, client, u.String())
		b, _ := json.Marshal(p.snapshot())
		_, _ = s.DB.ExecContext(context.Background(), `UPDATE delivery_runs SET sample=? WHERE task_id=? AND round=? AND result IS NULL`, string(b), w.id, round)
	}()
}

var comparisonTransport = func() *http.Transport {
	tr := publicRouteClient.Transport.(*http.Transport).Clone()
	tr.ResponseHeaderTimeout = 0
	tr.TLSHandshakeTimeout = 0
	return tr
}()

func (p *probe) run(ctx context.Context, client *http.Client, target string) {
	start := time.Now()
	req, err := http.NewRequestWithContext(ctx, "GET", target, nil)
	if err != nil {
		return
	}
	req.Header.Set("Accept-Encoding", "identity")
	resp, err := client.Do(req)
	defer func() {
		p.Lock()
		defer p.Unlock()
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			p.m.Timeout = true
		} else if err != nil && ctx.Err() == nil {
			p.m.Invalid = "request_failed"
		}
	}()
	if err != nil {
		return
	}
	defer resp.Body.Close()
	h, ok := downloadHeaders(resp)
	if !ok || resp.StatusCode != 200 || resp.Uncompressed || resp.Header.Get("Content-Encoding") != "" && resp.Header.Get("Content-Encoding") != "identity" {
		p.Lock()
		p.m.Invalid = "response"
		p.Unlock()
		return
	}
	buf := make([]byte, 32768)
	var n int
	for left := int64(32 << 20); left > 0; {
		n, err = resp.Body.Read(buf[:min(left, int64(len(buf)))])
		p.Lock()
		if n > 0 {
			if p.m.Bytes == 0 {
				if suspiciousErrorBody(buf[:n], h.media) {
					p.m.Invalid = "body"
					p.Unlock()
					return
				}
				p.m.First = time.Since(start)
				p.m.Size = h.size
			}
			p.m.Bytes += int64(n)
			left -= int64(n)
			p.m.Elapsed = time.Since(start)
		}
		if err == io.EOF {
			p.m.Complete = true
			err = nil
			p.Unlock()
			return
		}
		p.Unlock()
		if err != nil {
			return
		}
	}
}
func (s Service) settle(ctx context.Context, tx *sql.Tx, w work, total int64, transferred bool) error {
	var start int64
	var round int
	var raw string
	err := tx.QueryRowContext(ctx, `SELECT d.start_ms,d.round,coalesce(d.sample,'{}') FROM tasks t JOIN delivery_runs d ON t.id=d.task_id AND t.retries=d.round WHERE t.id=?`, w.id).Scan(&start, &round, &raw)
	if err == sql.ErrNoRows {
		return nil
	}
	if err != nil {
		return err
	}
	var src downloaders.Source
	if err := json.Unmarshal(w.source, &src); err != nil {
		return nil
	}
	var m measurement
	_ = json.Unmarshal([]byte(raw), &m)
	if raw == "{}" && smartHTTP(src) && w.backend != "baidu" {
		m.Invalid = "not_started"
	}
	if v, ok := s.probes.active.Load(w.id); ok && v.(*probe).round == round {
		p := v.(*probe)
		p.cancel()
		m = p.snapshot()
	}
	c := compareDelivery(w.backend, smartHTTP(src), transferred, total, time.Now().UnixMilli()-start, m)
	b, _ := json.Marshal(c)
	sample, _ := json.Marshal(m)
	_, err = tx.ExecContext(ctx, `UPDATE delivery_runs SET sample=?,result=? WHERE task_id=? AND round=?`, string(sample), string(b), w.id, round)
	return err
}
