package xunlei

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/MoMoJee/fetchlane/internal/httpapi"
)

var authPattern = regexp.MustCompile(`function\s+uiauth\s*\(\s*value\s*\)\s*\{\s*return\s*("(?:[^"\\]|\\.)*")`)

const maxBody = 4 << 20

type Client struct {
	base     *url.URL
	username string
	password string
	http     *http.Client
	mu       sync.Mutex
	auth     string
	target   string
}

func NewClient(base, username, password string, transport http.RoundTripper) (*Client, error) {
	u, err := url.Parse(base)
	if err != nil || u.Host == "" || u.User != nil || (u.Scheme != "https" && u.Scheme != "http") || u.RawQuery != "" || u.Fragment != "" || username == "" || password == "" {
		return nil, errors.New("invalid Xunlei management configuration")
	}
	u.Path = strings.TrimRight(u.Path, "/")
	return &Client{base: u, username: username, password: password, http: &http.Client{Transport: transport, Timeout: 15 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}, nil
}

func (c *Client) session(ctx context.Context) (string, string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.auth != "" {
		return c.auth, c.target, nil
	}
	body, err := c.request(ctx, http.MethodGet, "/", nil, nil, "", "", false)
	if err != nil {
		return "", "", err
	}
	match := authPattern.FindSubmatch(body)
	var token string
	if len(match) != 2 || json.Unmarshal(match[1], &token) != nil || token == "" || strings.ContainsAny(token, "\r\n") {
		return "", "", httpapi.NewProblem(502, "xunlei_session_unavailable", "Xunlei panel did not provide a usable session")
	}
	body, err = c.request(ctx, http.MethodPost, "/device/info/watch", nil, map[string]string{}, token, "", false)
	if err != nil {
		return "", "", err
	}
	var info struct {
		Target string `json:"target"`
	}
	if json.Unmarshal(body, &info) != nil || info.Target == "" {
		return "", "", httpapi.NewProblem(502, "xunlei_missing_target", "Xunlei panel returned no target")
	}
	c.auth, c.target = token, info.Target
	return token, info.Target, nil
}

func (c *Client) Refresh(ctx context.Context) error {
	c.mu.Lock()
	c.auth, c.target = "", ""
	c.mu.Unlock()
	_, _, err := c.session(ctx)
	return err
}

func (c *Client) invoke(ctx context.Context, method, path string, query url.Values, input any, output any, nativeQueryAuth bool) error {
	token, target, err := c.session(ctx)
	if err != nil {
		return err
	}
	raw, err := c.request(ctx, method, path, query, input, token, target, nativeQueryAuth)
	var p *httpapi.Problem
	if errors.As(err, &p) && (p.HTTPStatus == 401 || p.HTTPStatus == 402 || p.HTTPStatus == 403) {
		c.mu.Lock()
		if c.auth == token {
			c.auth, c.target = "", ""
		}
		c.mu.Unlock()
		if method == http.MethodGet {
			token, target, err = c.session(ctx)
			if err != nil {
				return err
			}
			raw, err = c.request(ctx, method, path, query, input, token, target, nativeQueryAuth)
		}
	}
	if err != nil {
		return err
	}
	if output != nil && json.Unmarshal(raw, output) != nil {
		return httpapi.NewProblem(502, "xunlei_invalid_response", "Xunlei returned an unexpected response")
	}
	return nil
}

func (c *Client) request(ctx context.Context, method, path string, query url.Values, input any, token, target string, nativeQueryAuth bool) ([]byte, error) {
	u := *c.base
	u.Path += path
	params := make(url.Values, len(query)+2)
	for key, values := range query {
		params[key] = values
	}
	if nativeQueryAuth {
		params.Set("pan_auth", token)
		params.Set("device_space", target)
	}
	u.RawQuery = params.Encode()
	var reader io.Reader
	if input != nil {
		encoded, err := json.Marshal(input)
		if err != nil {
			return nil, err
		}
		reader = bytes.NewReader(encoded)
	}
	req, err := http.NewRequestWithContext(ctx, method, u.String(), reader)
	if err != nil {
		return nil, httpapi.NewProblem(502, "xunlei_request", "Could not build Xunlei request")
	}
	req.SetBasicAuth(c.username, c.password)
	if input != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("pan-auth", token)
	}
	if target != "" {
		req.Header.Set("device-space", target)
	}
	res, err := c.http.Do(req)
	if err != nil {
		return nil, &httpapi.Problem{Status: 502, Code: "xunlei_transport", Source: "xunlei", RawMessage: "Xunlei transport did not confirm a response", Retryable: method == http.MethodGet}
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(res.Body, maxBody+1))
	if err != nil || len(raw) > maxBody {
		return nil, httpapi.NewProblem(502, "xunlei_response_size", "Xunlei response unavailable or too large")
	}
	var body struct {
		Code        json.RawMessage `json:"error_code"`
		Description string          `json:"error_description"`
		Message     string          `json:"message"`
		Detail      string          `json:"error"`
		RawText     string          `json:"error_message"`
	}
	_ = json.Unmarshal(raw, &body)
	if res.StatusCode < 200 || res.StatusCode >= 300 || (len(body.Code) > 0 && string(body.Code) != "0" && string(body.Code) != `"0"` && string(body.Code) != "null") {
		code := any(res.StatusCode)
		if len(body.Code) > 0 && string(body.Code) != "null" {
			code = body.Code
		}
		message := body.Description
		if message == "" {
			message = body.Message
		}
		if message == "" {
			message = body.Detail
			if message == "" {
				message = body.RawText
			}
		}
		if message == "" {
			message = http.StatusText(res.StatusCode)
		}
		if token != "" {
			message = strings.ReplaceAll(message, token, "[redacted]")
		}
		message = strings.ReplaceAll(message, c.password, "[redacted]")
		return nil, &httpapi.Problem{Status: 502, Code: code, Source: "xunlei", HTTPStatus: res.StatusCode, RawMessage: message}
	}
	return raw, nil
}

type flexibleInt int64

func (n *flexibleInt) UnmarshalJSON(raw []byte) error {
	text := strings.Trim(string(raw), `"`)
	if text == "" || text == "null" {
		return nil
	}
	value, err := strconv.ParseInt(text, 10, 64)
	if err != nil {
		return fmt.Errorf("invalid Xunlei byte size: %w", err)
	}
	*n = flexibleInt(value)
	return nil
}
