package baidu

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"path"
	"strings"
	"time"

	"github.com/MoMoJee/fetchlane/internal/downloaders"
	"github.com/MoMoJee/fetchlane/internal/httpapi"
)

// ShareBroker delegates only to an administrator-operated service with a scoped Baidu application directory.
type ShareBroker struct {
	endpoint, token string
	client          *http.Client
}

func NewShareBroker(endpoint, token string) (ShareBroker, error) {
	u, err := url.Parse(endpoint)
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || token == "" {
		return ShareBroker{}, errors.New("invalid Baidu share broker configuration")
	}
	loopback := net.ParseIP(u.Hostname())
	if u.Scheme != "https" && !(u.Scheme == "http" && loopback != nil && loopback.IsLoopback()) {
		return ShareBroker{}, errors.New("Baidu share broker requires HTTPS or a loopback HTTP endpoint")
	}
	return ShareBroker{endpoint: strings.TrimRight(endpoint, "/"), token: token, client: &http.Client{Timeout: 3 * time.Minute, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}, nil
}

func (b ShareBroker) Transfer(ctx context.Context, source downloaders.Source, dir string) (string, error) {
	var response struct {
		Path string `json:"path"`
	}
	if err := b.call(ctx, http.MethodPost, "/transfer", path.Base(dir), map[string]string{"share_url": source.URL, "extraction_code": source.ExtractionCode, "directory": dir}, &response); err != nil {
		return "", err
	}
	if response.Path == "" {
		return "", httpapi.NewProblem(502, "baidu_transfer_pending", "Baidu transfer has not returned a file")
	}
	return response.Path, nil
}

func (b ShareBroker) Cleanup(ctx context.Context, dir string) error {
	return b.call(ctx, http.MethodPost, "/cleanup", path.Base(dir), map[string]string{"directory": dir}, nil)
}

func (b ShareBroker) call(ctx context.Context, method, route, key string, data, output any) error {
	encoded, err := json.Marshal(data)
	if err != nil {
		return err
	}
	request, err := http.NewRequestWithContext(ctx, method, b.endpoint+route, bytes.NewReader(encoded))
	if err != nil {
		return httpapi.NewProblem(502, "baidu_broker_request", "Baidu share broker request could not be constructed")
	}
	request.Header.Set("Authorization", "Bearer "+b.token)
	request.Header.Set("Idempotency-Key", key)
	request.Header.Set("Content-Type", "application/json")
	response, err := b.client.Do(request)
	if err != nil {
		return httpapi.NewProblem(502, "baidu_broker_transport", "Baidu share broker did not confirm a response")
	}
	defer response.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	if err != nil {
		return err
	}
	if response.StatusCode >= 400 {
		var p struct {
			Errno      json.RawMessage `json:"errno"`
			HTTPStatus int             `json:"http_status"`
			RawMessage string          `json:"raw_message"`
			Retryable  bool            `json:"retryable"`
		}
		_ = json.Unmarshal(raw, &p)
		var code any = response.StatusCode
		if len(p.Errno) > 0 && string(p.Errno) != "null" {
			code = p.Errno
		}
		if p.HTTPStatus == 0 {
			p.HTTPStatus = response.StatusCode
		}
		return &httpapi.Problem{Status: 502, Code: code, Errno: p.Errno, Source: "baidu", HTTPStatus: p.HTTPStatus, RawMessage: strings.ReplaceAll(p.RawMessage, b.token, "[redacted]"), Retryable: p.Retryable}
	}
	if output != nil && json.Unmarshal(raw, output) != nil {
		return httpapi.NewProblem(502, "baidu_broker_response", "Baidu share broker returned invalid data")
	}
	return nil
}
