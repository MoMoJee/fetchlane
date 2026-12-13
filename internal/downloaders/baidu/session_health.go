package baidu

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"strconv"

	"github.com/MoMoJee/fetchlane/internal/downloaders"
	"github.com/MoMoJee/fetchlane/internal/httpapi"
)

// SessionHealth checks the same scoped credential and rotation source as downloads.
func (c *Client) SessionHealth(ctx context.Context) (string, string) {
	var profile struct {
		UK json.RawMessage `json:"uk"`
	}
	err := c.call(ctx, "/nas", url.Values{"method": {"uinfo"}}, &profile)
	if err == nil {
		if id, parseErr := strconv.ParseUint(nativeNumber(profile.UK), 10, 64); parseErr == nil && id > 0 {
			return downloaders.SessionValid, "authenticated"
		}
		return downloaders.SessionUnknown, "unverified"
	}
	var issue *httpapi.Problem
	if errors.As(err, &issue) {
		if issue.Code == "baidu_oauth_file_expired" {
			return downloaders.SessionReauth, "expired"
		}
		if issue.HTTPStatus == 429 {
			return downloaders.SessionUnknown, "rate_limited"
		}
		if issue.HTTPStatus < 500 && nativeNumber(issue.Errno) == "-6" {
			return downloaders.SessionReauth, "authorization_rejected"
		}
	}
	return downloaders.SessionUnknown, "check_failed"
}
