package downloaders

import (
	"context"
	"time"
)

type AccountState string

const (
	AccountAuthorized            AccountState = "authorized"
	AccountAuthorizationRequired AccountState = "authorization_required"
	AccountExpired               AccountState = "expired"
	AccountUnverified            AccountState = "unverified"
)

type MembershipTier string

const (
	MembershipStandard MembershipTier = "standard"
	MembershipVIP      MembershipTier = "vip"
	MembershipPlatinum MembershipTier = "platinum"
	MembershipSuper    MembershipTier = "super"
)

type AccountAction string

const (
	AccountReconnect            AccountAction = "reconnect"
	AccountRefreshAuthorization AccountAction = "refresh_authorization"
)

// AccountInfo contains only fields from the verified account profile. Identity is
// an account identifier or display name, never an authentication value.
// The management API masks it and allowlists all enums before serialization.
type AccountInfo struct {
	State             AccountState
	Identity          string
	Membership        MembershipTier
	MembershipExpires time.Time
}

// AccountProvider is optional on the primary Adapter. Check current authorization
// using the downloader's native backend and classify known authorization failures.
// Return an error for transport and unknown response failures.
type AccountProvider interface {
	AccountStatus(context.Context) (AccountInfo, error)
}

// AccountOperator advertises only operations supported by the configured backend.
// Actions are scoped to the downloader account and take no browser input.
type AccountOperator interface {
	AccountActions() []AccountAction
	RunAccountAction(context.Context, AccountAction) error
}
