package tasks

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"path"
	"time"

	"github.com/MoMoJee/fetchlane/internal/downloaders"
	"github.com/MoMoJee/fetchlane/internal/downloaders/surge"
)

// HTTPSourceSize obtains an optional allocation hint without app credentials.
func HTTPSourceSize() func(context.Context, downloaders.Source) int64 {
	return httpSourceSize(&http.Transport{DisableCompression: true, DisableKeepAlives: true, MaxResponseHeaderBytes: 32 << 10})
}

var publicHTTPSourceSize = httpSourceSize(&http.Transport{DialContext: surge.DialPublic, DisableCompression: true, DisableKeepAlives: true, MaxResponseHeaderBytes: 32 << 10})

func httpSourceSize(transport *http.Transport) func(context.Context, downloaders.Source) int64 {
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
	var size int64
	var magnet string
	if isTorrent(source) {
		encoded, err := downloaders.LoadTorrent(ctx, source)
		if err != nil {
			_, updateErr := s.DB.ExecContext(ctx, `UPDATE tasks SET state='failed',error_json=?,updated_at=?,revision=revision+1 WHERE id=? AND attempt_id=? AND state='queued'`, encodeDiagnostic(err, w.id), time.Now().Unix(), w.id, w.attempt)
			return updateErr
		}
		magnet, size = downloaders.InspectPublicTorrent(encoded)
		// Freeze the retrieved metainfo for the selected attempt and any aria2 fallback.
		if source.Name == "" {
			if parsed, err := url.Parse(source.URL); err == nil {
				source.Name = path.Base(parsed.Path)
			}
		}
		source.Torrent = encoded
	} else if w.requested == "surge" || (w.requested == "" && s.SurgeRouting != nil) {
		if s.SurgeRouting.replayable(source) {
			size = publicHTTPSourceSize(ctx, source)
		}
	} else if s.SourceSize != nil {
		size = max(int64(0), s.SourceSize(ctx, source))
	}
	ready, err := json.Marshal(source)
	if err != nil {
		return err
	}
	_, err = s.DB.ExecContext(ctx, `UPDATE tasks SET source_bytes=?,torrent_magnet=?,source_json=? WHERE id=? AND attempt_id=? AND state='queued' AND source_bytes=-1`, size, magnet, ready, w.id, w.attempt)
	return err
}

func isTorrent(source downloaders.Source) bool {
	return source.Kind == "torrent_file" || source.Kind == "torrent_url"
}
