package downloaders

import (
	"context"
	"sync/atomic"
	"time"
)

const (
	SessionValid   = "valid"
	SessionReauth  = "reauth_required"
	SessionUnknown = "unknown"
	SessionNA      = "not_applicable"
)

type SessionHealth struct {
	State     string     `json:"state"`
	Reason    string     `json:"reason"`
	SampledAt *time.Time `json:"sampled_at"`
}

type SessionCheck func(context.Context) (state, reason string)

type SessionMonitor struct {
	check SessionCheck
	last  atomic.Pointer[SessionHealth]
}

func NewSessionMonitor(check SessionCheck) *SessionMonitor { return &SessionMonitor{check: check} }

func CheckAccount(provider AccountProvider) SessionCheck {
	return func(ctx context.Context) (string, string) {
		account, err := provider.AccountStatus(ctx)
		if err != nil {
			return SessionUnknown, "check_failed"
		}
		switch account.State {
		case AccountAuthorized:
			return SessionValid, "authenticated"
		case AccountAuthorizationRequired:
			return SessionReauth, "signed_out"
		case AccountExpired:
			return SessionReauth, "expired"
		default:
			return SessionUnknown, "unverified"
		}
	}
}

func (m *SessionMonitor) Run(ctx context.Context) {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for ctx.Err() == nil {
		attempt, cancel := context.WithTimeout(ctx, 8*time.Second)
		state, reason := m.check(attempt)
		if attempt.Err() == context.DeadlineExceeded {
			state, reason = SessionUnknown, "check_timeout"
		}
		cancel()
		now := time.Now().UTC()
		m.last.Store(&SessionHealth{State: state, Reason: reason, SampledAt: &now})
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (m *SessionMonitor) Snapshot() SessionHealth {
	if m == nil {
		return SessionHealth{State: SessionNA, Reason: "not_configured"}
	}
	snapshot := m.last.Load()
	if snapshot == nil {
		return SessionHealth{State: SessionUnknown, Reason: "not_sampled"}
	}
	if time.Since(*snapshot.SampledAt) > 2*time.Minute {
		return SessionHealth{State: SessionUnknown, Reason: "sample_stale", SampledAt: snapshot.SampledAt}
	}
	return *snapshot
}

func (m *SessionMonitor) AllowsDispatch() bool { return m.Snapshot().State != SessionReauth }
