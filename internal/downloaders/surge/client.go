package surge

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"sync/atomic"
	"time"
)

const resultVersion = "X-Surge-Result-Version"

// Client controls a dedicated Surge v0.13.1 daemon and checks its proxy readiness.
// The data path must enforce public destinations after resolving every hop.
type Client struct {
	endpoint, token, readiness string
	http                       *http.Client
	readyUntil                 atomic.Int64
	lookup                     lookupIPs
}

func ManagementURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || u.User != nil || u.Fragment != "" || u.RawQuery != "" || u.ForceQuery {
		return false
	}
	addr, _ := netip.ParseAddr(u.Hostname())
	return u.Scheme == "https" || (u.Scheme == "http" && addr.IsLoopback())
}

func NewClient(endpoint, token, readiness string) (*Client, error) {
	if !ManagementURL(endpoint) || !ManagementURL(readiness) || token == "" {
		return nil, errors.New("invalid Surge management endpoint, token or readiness endpoint")
	}
	transport := &http.Transport{ForceAttemptHTTP2: true, IdleConnTimeout: 30 * time.Second}
	return &Client{endpoint: strings.TrimRight(endpoint, "/"), token: token, readiness: readiness, http: &http.Client{
		Transport:     transport,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}, nil
}

type statusError int

func (e statusError) Error() string { return fmt.Sprintf("Surge control returned HTTP %d", int(e)) }

func (c *Client) do(ctx context.Context, method, endpoint string, authenticated bool, request, response any, result bool) error {
	timeout := 4 * time.Second
	if method == http.MethodPost && request != nil {
		timeout = 25 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var body io.Reader
	if request != nil {
		encoded, err := json.Marshal(request)
		if err != nil {
			return err
		}
		body = bytes.NewReader(encoded)
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, body)
	if err != nil {
		return errors.New("invalid Surge request")
	}
	if authenticated {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := c.http.Do(req)
	if err != nil {
		return errors.New("Surge control request interrupted")
	}
	defer res.Body.Close()
	if result && res.Header.Get(resultVersion) != "1" {
		return errors.New("Surge response lacks the finalized result contract")
	}
	if res.StatusCode != http.StatusOK {
		return statusError(res.StatusCode)
	}
	if response == nil {
		return nil
	}
	limit := int64(64 << 10)
	if endpoint == c.endpoint+"/list" {
		// The unpaginated history can be much larger than an individual result.
		limit = 16 << 20
	}
	reader := &io.LimitedReader{R: res.Body, N: limit + 1}
	decoder := json.NewDecoder(reader)
	if err := decoder.Decode(response); err != nil || decoder.Decode(new(any)) != io.EOF || reader.N == 0 {
		return errors.New("invalid Surge control response")
	}
	return nil
}

func (c *Client) Ready() bool { return time.Now().UnixNano() < c.readyUntil.Load() }

func (c *Client) RunHealth(ctx context.Context) {
	ticker := time.NewTicker(3 * time.Second)
	defer ticker.Stop()
	for {
		c.checkHealth(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (c *Client) checkHealth(ctx context.Context) {
	var capabilities struct {
		SchemaVersion int             `json:"schema_version"`
		Features      map[string]bool `json:"features"`
	}
	if err := c.do(ctx, http.MethodGet, c.endpoint+"/capabilities", true, nil, &capabilities, false); err != nil ||
		capabilities.SchemaVersion != 1 || !capabilities.Features["finalized_results"] ||
		!capabilities.Features["artifact_sha256"] || !capabilities.Features["destination_policy"] {
		c.readyUntil.Store(0)
		return
	}
	if err := c.do(ctx, http.MethodGet, c.readiness, false, nil, nil, false); err != nil {
		c.readyUntil.Store(0)
		return
	}
	c.readyUntil.Store(time.Now().Add(7 * time.Second).UnixNano())
}
