package aria2

import (
	"context"
	"encoding/base64"
	"io"
	"net/http"
	"net/url"
	"time"

	"github.com/MoMoJee/fetchlane/internal/downloaders"
	"github.com/MoMoJee/fetchlane/internal/httpapi"
)

var metainfoClient = &http.Client{Timeout: 15 * time.Second, Transport: &http.Transport{DisableKeepAlives: true, MaxResponseHeaderBytes: 32 << 10}, CheckRedirect: func(r *http.Request, prior []*http.Request) error {
	if len(prior) > 5 {
		return http.ErrUseLastResponse
	}
	r.URL.User = nil
	r.Header.Del("Authorization")
	return nil
}}

func torrentData(ctx context.Context, source downloaders.Source) (string, error) {
	const maximum = downloaders.MaxTorrentBytes
	if source.Kind == "torrent_file" {
		raw, err := base64.StdEncoding.DecodeString(source.Torrent)
		if err != nil || len(raw) == 0 || len(raw) > maximum {
			return "", httpapi.NewProblem(422, "torrent_data", "Invalid torrent encoding or size")
		}
		return source.Torrent, nil
	}
	target, err := url.Parse(source.URL)
	if err != nil || (target.Scheme != "http" && target.Scheme != "https") || target.Hostname() == "" {
		return "", httpapi.NewProblem(422, "torrent_link", "Invalid HTTP(S) torrent link")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target.String(), nil)
	if err != nil {
		return "", err
	}
	response, err := metainfoClient.Do(req)
	if err != nil {
		return "", httpapi.NewProblem(502, "torrent_transport", "Torrent source did not return a response")
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return "", &httpapi.Problem{Status: 502, Code: response.StatusCode, Source: "torrent_http", HTTPStatus: response.StatusCode, RawMessage: http.StatusText(response.StatusCode)}
	}
	raw, err := io.ReadAll(io.LimitReader(response.Body, maximum+1))
	if err != nil {
		return "", err
	}
	if len(raw) == 0 || len(raw) > maximum {
		return "", httpapi.NewProblem(422, "torrent_data", "Invalid torrent size")
	}
	return base64.StdEncoding.EncodeToString(raw), nil
}
