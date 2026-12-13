package tasks

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/MoMoJee/fetchlane/internal/downloaders"
	"github.com/MoMoJee/fetchlane/internal/downloaders/surge"
)

const (
	routePublic  = "public"
	routeUnknown = "unknown"
	routeSerial  = "serial"
	routeSingle  = "single"
)

type httpRoute struct {
	mode, landing, etag, modified, media, filename, rejection string
	size                                                      int64
}

var publicRouteClient = &http.Client{
	Transport:     &http.Transport{DialContext: surge.DialPublic, DisableCompression: true, DisableKeepAlives: true, MaxResponseHeaderBytes: 32 << 10, ResponseHeaderTimeout: 2200 * time.Millisecond, TLSHandshakeTimeout: 2 * time.Second},
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

func smartHTTP(source downloaders.Source) bool {
	if source.Kind != "url" || isTorrent(source) {
		return false
	}
	u, err := url.Parse(source.URL)
	return err == nil && (u.Scheme == "http" || u.Scheme == "https")
}

func sensitiveURL(u *url.URL) bool {
	if u.User != nil || u.Fragment != "" {
		return true
	}
	query, err := url.ParseQuery(u.RawQuery)
	if err != nil {
		return true
	}
	for key := range query {
		key = strings.ToLower(key)
		switch key {
		case "token", "sig", "signature", "auth", "authorization", "key", "access_key", "access_token", "code", "ticket", "expires", "se", "sp", "sv", "policy", "key-pair-id", "oauth_token":
			return true
		}
		if strings.HasPrefix(key, "x-amz-") || strings.HasPrefix(key, "x-goog-") {
			return true
		}
	}
	for _, component := range strings.Split(strings.ToLower(u.Path), "/") {
		switch component {
		case "token", "ticket", "once", "one-time", "redeem", "login", "auth", "authorize", "oauth", "signed":
			return true
		}
	}
	return false
}

func downloadHeaders(resp *http.Response) (httpRoute, bool) {
	r := httpRoute{size: max(0, resp.ContentLength), etag: resp.Header.Get("ETag"), modified: resp.Header.Get("Last-Modified")}
	r.media, _, _ = mime.ParseMediaType(resp.Header.Get("Content-Type"))
	disposition, params, _ := mime.ParseMediaType(resp.Header.Get("Content-Disposition"))
	if disposition == "attachment" {
		r.filename = path.Base(strings.ReplaceAll(params["filename"], `\`, "/"))
		if r.filename == "." {
			r.filename = ""
		}
	}
	if strings.HasPrefix(r.media, "text/html") || r.media == "application/xhtml+xml" || r.media == "application/problem+json" || r.media == "application/problem+xml" {
		return r, false
	}
	if ct := resp.Header.Get("Content-Encoding"); ct != "" && ct != "identity" {
		r.size = 0
	}
	if resp.StatusCode == http.StatusPartialContent {
		r.size = 0
		if _, total, ok := strings.Cut(resp.Header.Get("Content-Range"), "/"); ok {
			r.size, _ = strconv.ParseInt(total, 10, 64)
			r.size = max(0, r.size)
		}
	}
	return r, true
}

// inspectHTTPRoute only fetches bytes from the last inspected URL. In particular,
// a Range fallback does not replay a redirect entry that can contain a ticket.
func inspectHTTPRoute(ctx context.Context, client *http.Client, source downloaders.Source) httpRoute {
	serial := httpRoute{mode: routeSerial}
	single := httpRoute{mode: routeSingle}
	unknown := httpRoute{mode: routeUnknown}
	u, err := url.Parse(source.URL)
	if err != nil || !surge.AcceptsSource(source) || sensitiveURL(u) {
		return single
	}
	ctx, cancel := context.WithTimeout(ctx, 7*time.Second)
	defer cancel()
	original := u.String()
	opaqueEntry := opaqueHTTPEntry(u)
	request := func(method string, target *url.URL) (*http.Response, error) {
		req, err := http.NewRequestWithContext(ctx, method, target.String(), nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Accept-Encoding", "identity")
		if method == http.MethodGet {
			req.Header.Set("Range", "bytes=0-65535")
		}
		return client.Do(req)
	}
	for hop := 0; hop <= 5; hop++ {
		resp, err := request(http.MethodHead, u)
		if hop > 0 && err != nil && ctx.Err() == nil && !errors.Is(err, surge.ErrNonPublicSource) {
			resp, err = request(http.MethodHead, u)
		}
		if err != nil {
			if errors.Is(err, surge.ErrNonPublicSource) {
				return httpRoute{mode: routeSingle, rejection: "source_non_public"}
			}
			if hop > 0 || opaqueEntry {
				return single
			}
			return unknown
		}
		resp.Body.Close()
		switch resp.StatusCode {
		case 301, 302, 303, 307, 308:
			next, err := resp.Location()
			if hop == 5 || err != nil || sensitiveURL(next) {
				return single
			}
			if (u.Scheme == "https" && next.Scheme != "https") || !surge.AcceptsSource(downloaders.Source{Kind: "url", URL: next.String()}) {
				return httpRoute{mode: routeSingle, rejection: "unsafe_source_redirect"}
			}
			u = next
			continue
		case 401, 403, 407, 410:
			return single
		}
		landed := u.String() != original
		if !landed && opaqueEntry {
			return single
		}
		if resp.StatusCode == http.StatusOK {
			r, ok := downloadHeaders(resp)
			if !ok {
				return httpRoute{mode: routeSingle, rejection: "unexpected_source_body"}
			}
			if r.filename != "" || (r.media != "" && r.media != "application/json" && r.media != "application/xml" && r.media != "text/xml") {
				r.mode = routePublic
				if landed {
					r.landing = u.String()
				}
				return r
			}
		} else if resp.StatusCode != http.StatusMethodNotAllowed && resp.StatusCode != http.StatusNotImplemented {
			if landed {
				return single
			}
			return serial
		}
		// Only use GET to classify an already identified public object or ordinary
		// direct URL. Unknown redirect destinations are left to the first engine.
		if landed && resp.StatusCode != http.StatusOK {
			return single
		}
		ranged, err := request(http.MethodGet, u)
		if err != nil {
			if landed {
				return single
			}
			return unknown
		}
		if ranged.StatusCode != http.StatusOK && ranged.StatusCode != http.StatusPartialContent {
			ranged.Body.Close()
			if ranged.StatusCode == 401 || ranged.StatusCode == 403 || ranged.StatusCode == 410 || (ranged.StatusCode >= 300 && ranged.StatusCode < 400) || landed {
				return single
			}
			return serial
		}
		r, ok := downloadHeaders(ranged)
		prefix, readErr := io.ReadAll(io.LimitReader(ranged.Body, 64<<10))
		ranged.Body.Close()
		sniff := http.DetectContentType(prefix)
		if !ok || strings.HasPrefix(sniff, "text/html") || suspiciousErrorBody(prefix, r.media) {
			return httpRoute{mode: routeSingle, rejection: "unexpected_source_body"}
		}
		if readErr != nil {
			if landed {
				return single
			}
			return unknown
		}
		r.mode = routePublic
		if landed {
			r.landing = u.String()
		}
		return r
	}
	return single
}

func suspiciousErrorBody(prefix []byte, media string) bool {
	body := strings.ToLower(strings.TrimSpace(string(prefix)))
	if strings.HasPrefix(body, "<!doctype html") || strings.HasPrefix(body, "<html") || strings.HasPrefix(body, "<error>") {
		return true
	}
	return media == "application/json" && (strings.HasPrefix(body, `{"error"`) || strings.HasPrefix(body, `{"errors"
 "encoding/json"`))
}

// Titles are visible in the task and admin lists. Use a verified filename or
// the public destination for a redirect, never the original ticket path.
func smartSourceTitle(encoded []byte, landing, name string) string {
	if name != "" {
		return name
	}
	var source downloaders.Source
	if json.Unmarshal(encoded, &source) != nil {
		return "HTTP download"
	}
	if source.Name != "" {
		return source.Name
	}
	if landing != "" {
		source.URL = landing
	}
	u, err := url.Parse(source.URL)
	if err != nil {
		return "HTTP download"
	}
	if landing == "" && opaqueHTTPEntry(u) {
		return u.Hostname()
	}
	return taskTitleEncodedURL(u)
}

func opaqueHTTPEntry(u *url.URL) bool {
	for _, component := range strings.Split(strings.ToLower(u.Path), "/") {
		if component == "fid" {
			return true
		}
	}
	return false
}

func taskTitleEncodedURL(u *url.URL) string {
	if base := path.Base(u.Path); base != "." && base != "/" {
		return base
	}
	return u.Hostname()
}

func safePendingTitle(encoded []byte, title string) string {
	var source downloaders.Source
	if json.Unmarshal(encoded, &source) != nil || !smartHTTP(source) || source.Name != "" {
		return title
	}
	u, err := url.Parse(source.URL)
	if err == nil && opaqueHTTPEntry(u) {
		return u.Hostname()
	}
	return title
}
