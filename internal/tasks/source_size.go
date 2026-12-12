package tasks

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"time"

	"github.com/MoMoJee/fetchlane/internal/downloaders"
)

// HTTPSourceSize obtains an optional allocation hint without app credentials.
func HTTPSourceSize() func(context.Context, downloaders.Source) int64 {
	transport := &http.Transport{DisableCompression: true, DisableKeepAlives: true, MaxResponseHeaderBytes: 32 << 10}
	client := &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	return func(ctx context.Context, source downloaders.Source) int64 {
		parsed, err := url.Parse(source.URL)
		if source.Kind != "url" || err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") {
			return 0
		}
		ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		parsed.User = nil
		return headSourceSize(ctx, client, parsed.String())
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
