package baidu

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"path"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/MoMoJee/fetchlane/internal/httpapi"
	"github.com/MoMoJee/fetchlane/internal/rangehash"
)

const rangeBytes int64 = 32 << 20
const maxCandidates = 8

var signedURLPattern = regexp.MustCompile(`https?://[^\s"<>]+`)

type parallelEngine struct {
	api       *Client
	budget    *connectionBudget
	requests  *requestBudget
	chunkSize int64
	rangeIdle time.Duration
	resolve   func(context.Context, string) (dnsAnswer, error)
	pool      func(priority, lanes int, host string, ip netip.Addr) *dataPool
}

func newParallelEngine(c *Client, b *connectionBudget) *parallelEngine {
	return &parallelEngine{api: c, budget: b, chunkSize: rangeBytes, rangeIdle: 12 * time.Second, resolve: resolveCDN, pool: func(priority, lanes int, host string, ip netip.Addr) *dataPool {
		return newDataPool(b, priority, lanes, host, ip)
	}}
}

type byteRange struct{ start, end int64 }

func (r byteRange) length() int64  { return r.end - r.start + 1 }
func (r byteRange) header() string { return fmt.Sprintf("bytes=%d-%d", r.start, r.end) }

// The CDN response must prove the exact requested range and total size.
func (p *parallelEngine) readRange(ctx context.Context, client *dataPool, target *url.URL, r byteRange, size int64, dst io.Writer) (digest string, signed *url.URL, err error) {
	if task, _ := ctx.Value(requestTaskKey{}).(string); p.requests != nil && task != "" {
		if err := p.requests.acquire(ctx, task); err != nil {
			return "", nil, err
		}
		defer func() {
			if p.requests.otherWaiting(task) || p.budget.shouldYield(task) {
				client.close()
			}
			p.requests.release(task)
		}()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target.String(), nil)
	if err != nil {
		return "", nil, rangeProblem("baidu_download_link", "Invalid Baidu download URL")
	}
	req.Header.Set("Range", r.header())
	req.Header.Set("Accept-Encoding", "identity")
	req.Header.Set("User-Agent", p.api.agent)
	reply, err := client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return "", nil, ctx.Err()
		}
		return "", nil, rangeProblem("baidu_range_transport", "Baidu Range connection failed")
	}
	defer reply.Body.Close()
	if reply.StatusCode >= 300 && reply.StatusCode < 400 && reply.Header.Get("Location") != "" {
		location, err := reply.Location()
		if err != nil || !baiduHTTPS(location) || officialDownloadHost(location.Hostname()) {
			return "", nil, rangeProblem("baidu_download_link", "Baidu returned an unexpected signed domain")
		}
		return "", location, nil
	}
	if reply.StatusCode != http.StatusPartialContent {
		if reply.StatusCode == http.StatusOK {
			return "", nil, rangeProblem("baidu_range", "Baidu did not honor the requested Range")
		}
		raw, _ := io.ReadAll(io.LimitReader(reply.Body, 64<<10))
		return "", nil, p.api.problem(reply.StatusCode, raw, target.Query().Get("access_token"), target.String())
	}
	expected := fmt.Sprintf("bytes %d-%d/%d", r.start, r.end, size)
	if reply.Header.Get("Content-Range") != expected || (reply.ContentLength >= 0 && reply.ContentLength != r.length()) || (reply.Header.Get("Content-Encoding") != "" && reply.Header.Get("Content-Encoding") != "identity") {
		return "", nil, rangeProblem("baidu_range", "Baidu returned a different byte interval or length")
	}
	hash := rangehash.New()
	n, err := copyRangeBody(dst, sharedBudget.reader(ctx, reply.Body), hash, r.length())
	if err != nil {
		return "", nil, err
	}
	if n != r.length() {
		return "", nil, rangeProblem("baidu_range_length", "Baidu returned a truncated Range")
	}
	var extra [1]byte
	if n, err := io.ReadFull(reply.Body, extra[:]); n != 0 || !errors.Is(err, io.EOF) {
		return "", nil, rangeProblem("baidu_range_length", "Baidu returned more bytes than the requested Range")
	}
	return hex.EncodeToString(hash.Sum(nil)), nil, nil
}

var rangeBuffers = sync.Pool{New: func() any { return new([256 << 10]byte) }}

// Fill a disk block directly from TLS records. The idle clock and progress
// counter must see every read, including a partial block before a stalled peer.
// Flush the prefix on read errors so byte counts used by tail retries stay exact.
func copyRangeBody(dst io.Writer, src io.Reader, digest io.Writer, size int64) (int64, error) {
	observed, tracked := dst.(observedWriter)
	if tracked {
		dst = observed.Writer
	}
	block := rangeBuffers.Get().(*[256 << 10]byte)
	defer rangeBuffers.Put(block)
	var total int64
	for total < size {
		buf := block[:min(int64(len(block)), size-total)]
		used := 0
		var readErr error
		for used < len(buf) && readErr == nil {
			n, err := src.Read(buf[used:])
			if n > 0 && tracked {
				observed.onWrite(n)
			}
			used += n
			readErr = err
		}
		if used > 0 {
			n, err := dst.Write(buf[:used])
			total += int64(n)
			if err != nil {
				return total, err
			}
			if n != used {
				return total, io.ErrShortWrite
			}
			if _, err := digest.Write(buf[:used]); err != nil {
				return total, err
			}
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			return total, readErr
		}
	}
	return total, nil
}

func rangeProblem(code, text string) error {
	return &httpapi.Problem{Status: 502, Code: code, Source: "baidu", RawMessage: text}
}

func (p *parallelEngine) officialLink(ctx context.Context, f file) (*url.URL, error) {
	meta, err := p.api.fileMetadata(ctx, fileID(f), f.Path, strings.HasPrefix(f.Path, p.api.inbox()+"/"), true)
	if err != nil {
		return nil, err
	}
	if !sameBaiduFile(f, meta) || (p.api.protectedOriginal(f.Path) && (!meta.hasSize || meta.IsDir == nil || !matchesOriginalName(path.Base(f.Path), meta.Name, meta.Filename))) {
		return nil, rangeProblem("baidu_file_changed", "Baidu file identity changed during download")
	}
	return parseOfficialLink(meta.Link)
}

func parseOfficialLink(raw string) (*url.URL, error) {
	link, err := url.Parse(raw)
	if err != nil || !baiduHTTPS(link) {
		return nil, rangeProblem("baidu_download_link", "Baidu returned an invalid download link")
	}
	return link, nil
}

func (p *parallelEngine) normal(ctx context.Context, pool *dataPool, entry *url.URL, f file, r byteRange, dst io.Writer) (digest string, signed *url.URL, err error) {
	copy := *entry
	link := &copy
	if !officialDownloadHost(link.Hostname()) {
		signed = link
	}
	// The OAuth credential belongs to the official entry point. Signed redirects
	// already carry their own authorization parameters.
	if officialDownloadHost(link.Hostname()) {
		token, err := p.api.credential()
		if err != nil {
			return "", nil, err
		}
		q := link.Query()
		q.Set("access_token", token)
		link.RawQuery = q.Encode()
	}
	if p.requests == nil || officialDownloadHost(link.Hostname()) {
		if err := p.api.links.wait(ctx); err != nil {
			return "", nil, err
		}
	}
	for i := 0; i < 5; i++ {
		digest, next, err := p.readRange(ctx, pool, link, r, f.Size, dst)
		if err != nil {
			return "", nil, err
		}
		if next == nil {
			return digest, signed, nil
		}
		signed, link = next, next
	}
	return "", nil, rangeProblem("baidu_download_link", "Baidu returned too many download redirects")
}

func sameBaiduFile(a, b file) bool {
	return fileID(a) == fileID(b) && a.Path == b.Path && a.Size == b.Size && strings.EqualFold(a.MD5, b.MD5)
}

type cdnNode struct {
	url     *url.URL
	ip      netip.Addr
	expires time.Time
	speed   float64
}
type rangeReference struct {
	r    byteRange
	hash string
}

func (p *parallelEngine) rank(ctx context.Context, targets []*url.URL, f file, references []rangeReference, priority int, activity *rangeActivity) []cdnNode {
	lookup, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	answers := make([]dnsAnswer, len(targets))
	var lookupGroup sync.WaitGroup
	for i, target := range targets {
		lookupGroup.Go(func() { answers[i], _ = p.resolve(lookup, target.Hostname()) })
	}
	lookupGroup.Wait()
	// Interleave domains, so one long DNS answer cannot hide a second domain.
	seen := map[string]bool{}
	result := make(chan cdnNode, maxCandidates)
	var wg sync.WaitGroup
	for depth := 0; len(seen) < maxCandidates; depth++ {
		found := false
		for i, target := range targets {
			ips := answers[i].ips
			if depth >= len(ips) || time.Now().After(answers[i].expires) {
				continue
			}
			found = true
			ip := ips[depth].Unmap()
			key := target.Hostname() + "/" + ip.String()
			if !ip.IsGlobalUnicast() || ip.IsPrivate() || seen[key] {
				continue
			}
			seen[key] = true
			expires := answers[i].expires
			wg.Go(func() {
				pool := p.pool(priority, 1, target.Hostname(), ip)
				pool.expireDialsAt(expires)
				defer pool.close()
				probe, stop := context.WithDeadline(ctx, minTime(expires, time.Now().Add(20*time.Second)))
				defer stop()
				start := time.Now()
				var bytes int64
				for _, ref := range references {
					digest, redirect, err := p.readRange(probe, pool, target, ref.r, f.Size, observedWriter{Writer: io.Discard, onWrite: func(n int) { activity.probe.Add(int64(n)) }})
					if err != nil || redirect != nil || digest != ref.hash {
						return
					}
					bytes += ref.r.length()
				}
				result <- cdnNode{url: target, ip: ip, expires: expires, speed: float64(bytes) / time.Since(start).Seconds()}
			})
			if len(seen) == maxCandidates {
				break
			}
		}
		if !found {
			break
		}
	}
	wg.Wait()
	close(result)
	var ranked []cdnNode
	for node := range result {
		if time.Now().Before(node.expires) {
			ranked = append(ranked, node)
		}
	}
	sort.Slice(ranked, func(i, j int) bool { return ranked[i].speed > ranked[j].speed })
	return ranked[:min(len(ranked), 3)]
}

func minTime(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}
