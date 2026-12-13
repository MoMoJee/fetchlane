package xunlei

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/MoMoJee/fetchlane/internal/downloaders"
)

type panelAccount struct {
	ID   json.RawMessage `json:"id"`
	Name string          `json:"name"`
	VIP  struct {
		Active *bool           `json:"is_vip"`
		Type   json.RawMessage `json:"vastype"`
	} `json:"vip"`
	Groups []struct {
		ID      string          `json:"id"`
		Expires json.RawMessage `json:"expires_at"`
	} `json:"group"`
}

func (a Adapter) AccountStatus(ctx context.Context) (downloaders.AccountInfo, error) {
	var device struct {
		User json.RawMessage `json:"user"`
	}
	if err := a.Client.invoke(ctx, http.MethodPost, "/device/info/watch", nil, map[string]string{}, &device); err != nil {
		return downloaders.AccountInfo{}, err
	}
	if len(device.User) == 0 {
		return downloaders.AccountInfo{State: downloaders.AccountUnverified}, nil
	}
	if bytes.Equal(device.User, []byte("null")) {
		return downloaders.AccountInfo{State: downloaders.AccountAuthorizationRequired}, nil
	}
	var user panelAccount
	if err := json.Unmarshal(device.User, &user); err != nil {
		return downloaders.AccountInfo{}, err
	}
	id := nativeScalar(user.ID)
	if id == "" {
		return downloaders.AccountInfo{State: downloaders.AccountUnverified}, nil
	}
	if id == "0" {
		return downloaders.AccountInfo{State: downloaders.AccountAuthorizationRequired}, nil
	}
	identity := user.Name
	if strings.TrimSpace(identity) == "" {
		identity = id
	}
	info := downloaders.AccountInfo{State: downloaders.AccountAuthorized, Identity: identity}
	active, tier := user.VIP.Active != nil && *user.VIP.Active, nativeScalar(user.VIP.Type)
	known := user.VIP.Active != nil
	// The native panel prioritizes the first membership group over the VIP fallback.
	if len(user.Groups) > 0 {
		parts := strings.Split(user.Groups[0].ID, "_")
		if len(parts) >= 4 && (parts[1] == "0" || parts[1] == "1") {
			active, tier, known = parts[1] == "1", parts[3], true
			info.MembershipExpires = membershipExpiry(user.Groups[0].Expires)
		}
	}
	if !active {
		if known {
			info.Membership = downloaders.MembershipStandard
		}
		return info, nil
	}
	switch tier {
	case "3":
		info.Membership = downloaders.MembershipPlatinum
	case "5":
		info.Membership = downloaders.MembershipSuper
	default:
		info.Membership = downloaders.MembershipVIP
	}
	return info, nil
}

func nativeScalar(raw json.RawMessage) string {
	var text string
	if json.Unmarshal(raw, &text) == nil {
		return text
	}
	if value, err := strconv.ParseUint(string(raw), 10, 64); err == nil {
		return strconv.FormatUint(value, 10)
	}
	return ""
}

func membershipExpiry(raw json.RawMessage) time.Time {
	text := nativeScalar(raw)
	if stamp, err := time.Parse(time.RFC3339, text); err == nil {
		return stamp.UTC()
	}
	unix, err := strconv.ParseInt(text, 10, 64)
	if err != nil || unix <= 0 {
		return time.Time{}
	}
	if unix >= 1e12 {
		return time.UnixMilli(unix).UTC()
	}
	return time.Unix(unix, 0).UTC()
}

func (a Adapter) AccountActions() []downloaders.AccountAction {
	return []downloaders.AccountAction{downloaders.AccountReconnect}
}

func (a Adapter) RunAccountAction(ctx context.Context, action downloaders.AccountAction) error {
	if action != downloaders.AccountReconnect {
		return errors.New("unsupported Xunlei account action")
	}
	return a.Client.Refresh(ctx)
}
