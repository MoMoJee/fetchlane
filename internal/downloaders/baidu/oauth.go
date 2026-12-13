package baidu

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/MoMoJee/fetchlane/internal/httpapi"
)

// NewOAuthClient reads an operator-managed credential file for each request so
// rotation needs no restart. A token retrieved for a request stays local to it.
func NewOAuthClient(token, fileName, root, agent string, share ShareProvider) (*Client, error) {
	if fileName == "" {
		return NewClient(token, root, agent, share)
	}
	c, err := NewClient("external-oauth-file", root, agent, share)
	if err != nil {
		return nil, err
	}
	c.token = ""
	c.tokenFile = fileName
	return c, nil
}

func (c *Client) credential() (string, error) {
	if c.tokenFile == "" {
		return c.token, nil
	}
	f, err := os.Open(c.tokenFile)
	if err != nil {
		return "", oauthFileError()
	}
	defer f.Close()
	stat, err := f.Stat()
	if err != nil || !stat.Mode().IsRegular() || stat.Size() > 64<<10 {
		return "", oauthFileError()
	}
	var config struct {
		Token     string          `json:"access_token"`
		ExpiresAt json.RawMessage `json:"expires_at"`
	}
	if err := json.NewDecoder(io.LimitReader(f, 64<<10)).Decode(&config); err != nil || strings.TrimSpace(config.Token) == "" || strings.ContainsAny(config.Token, "\x00\r\n") {
		return "", oauthFileError()
	}
	if len(config.ExpiresAt) > 0 && string(config.ExpiresAt) != "null" {
		var expires time.Time
		raw := nativeNumber(config.ExpiresAt)
		if seconds, err := strconv.ParseInt(raw, 10, 64); err == nil {
			expires = time.Unix(seconds, 0)
		} else if timestamp, err := time.Parse(time.RFC3339, raw); err == nil {
			expires = timestamp
		} else {
			return "", oauthFileError()
		}
		if !time.Now().Before(expires) {
			return "", httpapi.NewProblem(502, "baidu_oauth_file_expired", "Baidu OAuth authorization file has expired")
		}
	}
	return config.Token, nil
}

func oauthFileError() error {
	return httpapi.NewProblem(502, "baidu_oauth_file", "Baidu OAuth authorization file is unavailable or invalid")
}

type linkPacer struct {
	turn     chan struct{}
	interval time.Duration
	next     time.Time
}

func newLinkPacer(interval time.Duration) *linkPacer {
	return &linkPacer{turn: make(chan struct{}, 1), interval: interval}
}

// Serialize ticket issuance, not request bodies. The pacer belongs to the configured authorization.
func (p *linkPacer) wait(ctx context.Context) error {
	select {
	case p.turn <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	defer func() { <-p.turn }()
	if err := waitUntil(ctx, p.next); err != nil {
		return err
	}
	p.next = time.Now().Add(p.interval)
	return nil
}

func waitUntil(ctx context.Context, when time.Time) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if delay := time.Until(when); delay > 0 {
		timer := time.NewTimer(delay)
		defer timer.Stop()
		select {
		case <-timer.C:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

func (p *linkPacer) backoff(ctx context.Context, delay time.Duration) {
	select {
	case p.turn <- struct{}{}:
	case <-ctx.Done():
		return
	}
	defer func() { <-p.turn }()
	if next := time.Now().Add(delay); next.After(p.next) {
		p.next = next
	}
}
