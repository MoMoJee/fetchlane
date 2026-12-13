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
	"github.com/MoMoJee/fetchlane/internal/httpapi"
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
	if s.SmartHTTP && w.requested == "" && smartHTTP(source) && w.routingMode == "" {
		probe := s.httpRouteProbe
		if probe == nil {
			probe = func(ctx context.Context, src downloaders.Source) httpRoute {
				return inspectHTTPRoute(ctx, publicRouteClient, src)
			}
		}
		route := probe(ctx, source)
		if route.rejection != "" {
			now := time.Now().Unix()
			_, err := s.DB.ExecContext(ctx, `UPDATE tasks SET state='failed',routing_mode=?,error_json=?,updated_at=?,finished_at=?,revision=revision+1 WHERE id=? AND attempt_id=? AND state='queued' AND routing_mode=''`, route.mode, encodeDiagnostic(httpapi.NewProblem(422, route.rejection, "Source could not be verified as a public download"), w.id), now, now, w.id, w.attempt)
			return err
		}
		effective := source
		if route.landing != "" {
			effective.URL = route.landing
		}
		ipHint := s.SurgeRouting.addressHint(ctx, effective)
		_, err := s.DB.ExecContext(ctx, `UPDATE tasks SET source_bytes=?,routing_mode=?,effective_url=?,source_etag=?,source_modified=?,source_media_type=?,source_filename=?,source_host=?,surge_ip_hint=? WHERE id=? AND attempt_id=? AND state='queued' AND routing_mode=''`, route.size, route.mode, route.landing, route.etag, route.modified, route.media, route.filename, sourceHost(effective), ipHint, w.id, w.attempt)
		return err
	}
	var size int64
	var magnet string
	var ipHint routeHint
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
	} else {
		if w.requested == "" {
			ipHint = s.SurgeRouting.addressHint(ctx, source)
		}
		if probe := s.sourceSizeProbe(w.requested, source); probe != nil {
			size = max(int64(0), probe(ctx, source))
		}
	}
	ready, err := json.Marshal(source)
	if err != nil {
		return err
	}
	_, err = s.DB.ExecContext(ctx, `UPDATE tasks SET source_bytes=?,torrent_magnet=?,source_json=?,surge_ip_hint=? WHERE id=? AND attempt_id=? AND state='queued' AND source_bytes=-1`, size, magnet, ready, ipHint, w.id, w.attempt)
	return err
}

// An explicit Surge choice sends source traffic through the selected backend.
// Without a guarded proxy probe, admit the task with an unknown length.
func (s Service) sourceSizeProbe(backend string, source downloaders.Source) func(context.Context, downloaders.Source) int64 {
	if backend == "surge" || s.SourceSize == nil {
		return nil
	}
	if backend == "" && s.SurgeRouting != nil {
		if s.SurgeRouting.replayable(source) {
			return publicHTTPSourceSize
		}
		return nil
	}
	return s.SourceSize
}

func isTorrent(source downloaders.Source) bool {
	return source.Kind == "torrent_file" || source.Kind == "torrent_url"
}
