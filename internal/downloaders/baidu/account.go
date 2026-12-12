package baidu

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/MoMoJee/fetchlane/internal/downloaders"
)

func (c CLI) AccountStatus(ctx context.Context) (downloaders.AccountInfo, error) {
	data, err := c.run(ctx, 7*time.Second, nil, "whoami")
	if err != nil {
		return downloaders.AccountInfo{}, err
	}
	return parseCLIAccount(data)
}

func parseCLIAccount(data json.RawMessage) (downloaders.AccountInfo, error) {
	var profile struct {
		Authenticated *bool  `json:"authenticated"`
		Valid         *bool  `json:"has_valid_token"`
		Username      string `json:"username"`
		VIPType       *int   `json:"vip_type"`
		IsSVIP        *bool  `json:"is_svip"`
		Entitlement   string `json:"entitlement_status"`
	}
	if err := json.Unmarshal(data, &profile); err != nil {
		return downloaders.AccountInfo{}, err
	}
	if profile.Authenticated == nil || profile.Valid == nil {
		return downloaders.AccountInfo{State: downloaders.AccountUnverified}, nil
	}
	if !*profile.Authenticated {
		return downloaders.AccountInfo{State: downloaders.AccountAuthorizationRequired}, nil
	}
	if !*profile.Valid {
		return downloaders.AccountInfo{State: downloaders.AccountExpired}, nil
	}
	account := downloaders.AccountInfo{State: downloaders.AccountAuthorized, Identity: profile.Username}
	if profile.Entitlement == "known" {
		switch {
		case profile.IsSVIP != nil && *profile.IsSVIP:
			account.Membership = downloaders.MembershipSuper
		case profile.VIPType != nil && *profile.VIPType == 1:
			account.Membership = downloaders.MembershipVIP
		case profile.VIPType != nil && *profile.VIPType == 0:
			account.Membership = downloaders.MembershipStandard
		}
	}
	return account, nil
}

func (c CLI) AccountActions() []downloaders.AccountAction {
	return []downloaders.AccountAction{downloaders.AccountRefreshAuthorization}
}

func (c CLI) RunAccountAction(ctx context.Context, action downloaders.AccountAction) error {
	if action != downloaders.AccountRefreshAuthorization {
		return errors.New("unsupported Baidu account action")
	}
	// A read-only quota call lets the official CLI claim a pending browser
	// authorization or refresh an existing grant. Never export its response.
	_, err := c.run(ctx, 7*time.Second, nil, "quota")
	return err
}
