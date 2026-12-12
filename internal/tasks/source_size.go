package tasks

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"time"

	"github.com/MoMoJee/fetchlane/internal/downloaders"
)

// PublicSourceSize makes no request for a source the dispatch policy would reject.
// The transport verifies DNS again and connects directly to a checked address.
func PublicSourceSize(allowed []string) func(context.Context, downloaders.Source) int64 {
	policy := PublicURLPolicy(allowed)
	dialer := &net.Dialer{}
	transport := &http.Transport{
		DisableCompression:     true,
		DisableKeepAlives:      true,
		MaxResponseHeaderBytes: 32 << 10,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, err
			}
			ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
			if err != nil {
				return nil, err
			}
			for _, ip := range ips {
				if !isPublic(ip) {
					return nil, errors.New("download source resolved to a non-public address")
				}
			}
			for _, ip := range ips {
				if conn, err := dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port)); err == nil {
					return conn, nil
				}
			}
			return nil, errors.New("could not reach an approved download address")
		},
	}
	client := &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	return func(ctx context.Context, source downloaders.Source) int64 {
		ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		if source.Kind != "url" || policy(ctx, source) != nil {
			return 0
		}
		return headSourceSize(ctx, client, source.URL)
	}
}

func headSourceSize(ctx context.Context, client *http.Client, sourceURL string) int64 {
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, sourceURL, nil)
	if err != nil {
		return 0
	}
	req.Header.Set("Accept-Encoding", "identity")
	res, err := client.Do(req)
	if err != nil {
		return 0
	}
	defer res.Body.Close()
	encoding := res.Header.Get("Content-Encoding")
	if res.StatusCode != http.StatusOK || (encoding != "" && encoding != "identity") {
		return 0
	}
	return max(int64(0), res.ContentLength)
}

func (s Service) recordSourceSize(ctx context.Context, w work) error {
	var source downloaders.Source
	if err := json.Unmarshal(w.source, &source); err != nil {
		return err
	}
	size := max(int64(0), s.SourceSize(ctx, source))
	_, err := s.DB.ExecContext(ctx, `UPDATE tasks SET source_bytes=? WHERE id=? AND attempt_id=? AND state='queued' AND source_bytes=-1`, size, w.id, w.attempt)
	return err
}
