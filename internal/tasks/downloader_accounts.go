package tasks

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/MoMoJee/fetchlane/internal/downloaders"
	"github.com/MoMoJee/fetchlane/internal/httpapi"
	"github.com/MoMoJee/fetchlane/internal/identity"
)

type downloaderAccount struct {
	State             string                      `json:"status"`
	Identity          string                      `json:"masked_identity,omitempty"`
	Membership        downloaders.MembershipTier  `json:"membership,omitempty"`
	MembershipExpires *time.Time                  `json:"membership_expires_at,omitempty"`
	CheckedAt         *time.Time                  `json:"checked_at,omitempty"`
	Actions           []downloaders.AccountAction `json:"actions"`
}

func (s Service) accountEngine(id string) (Engine, bool) {
	for _, engine := range s.Engines {
		if engine.ID == id {
			return engine, true
		}
	}
	if id == "aria2" {
		return Engine{ID: id}, true
	}
	return Engine{}, false
}

func accountProvider(engine Engine) downloaders.AccountProvider {
	if engine.Account != nil {
		return engine.Account
	}
	provider, _ := engine.Adapter.(downloaders.AccountProvider)
	return provider
}

func accountActions(provider downloaders.AccountProvider) []downloaders.AccountAction {
	out := []downloaders.AccountAction{}
	operator, ok := provider.(downloaders.AccountOperator)
	if !ok {
		return out
	}
	supported := operator.AccountActions()
	for _, action := range []downloaders.AccountAction{downloaders.AccountReconnect, downloaders.AccountRefreshAuthorization} {
		if slices.Contains(supported, action) {
			out = append(out, action)
		}
	}
	return out
}

func (s Service) adminDownloaderAccount(w http.ResponseWriter, r *http.Request, _ identity.Principal) error {
	engine, ok := s.accountEngine(r.PathValue("id"))
	if !ok {
		return httpapi.NewProblem(404, "downloader_not_found", "Downloader not found")
	}
	provider := accountProvider(engine)
	view := downloaderAccount{State: "not_configured", Actions: accountActions(provider)}
	if engine.ID == "aria2" {
		view.State = "not_applicable"
	} else if provider != nil {
		ctx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
		defer cancel()
		info, err := provider.AccountStatus(ctx)
		stamp := time.Now().UTC()
		view.CheckedAt = &stamp
		view.State = "unavailable"
		if err == nil {
			view.State = string(downloaders.AccountUnverified)
			switch info.State {
			case downloaders.AccountAuthorized, downloaders.AccountAuthorizationRequired, downloaders.AccountExpired:
				view.State = string(info.State)
			}
			if info.State == downloaders.AccountAuthorized {
				view.Identity = maskDownloaderIdentity(info.Identity)
				switch info.Membership {
				case downloaders.MembershipStandard, downloaders.MembershipVIP, downloaders.MembershipPlatinum, downloaders.MembershipSuper:
					view.Membership = info.Membership
				}
				if !info.MembershipExpires.IsZero() && info.MembershipExpires.Year() >= 2000 && info.MembershipExpires.Year() < 2200 {
					expiry := info.MembershipExpires.UTC()
					view.MembershipExpires = &expiry
				}
			}
		}
	} else if engine.Adapter != nil {
		view.State = string(downloaders.AccountUnverified)
	}
	httpapi.WriteJSON(w, 200, view)
	return nil
}

func maskDownloaderIdentity(value string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return ""
	}
	runes := []rune(value)
	if len(runes) > 64 || len(runes) < 3 || strings.ContainsAny(value, ".@:/\\=+ \t") || !unicode.IsLetter(runes[0]) && !unicode.IsDigit(runes[0]) {
		return "••••"
	}
	return string(runes[0]) + "•••"
}

func (s Service) adminDownloaderAccountAction(w http.ResponseWriter, r *http.Request, p identity.Principal) error {
	engine, ok := s.accountEngine(r.PathValue("id"))
	if !ok {
		return httpapi.NewProblem(404, "downloader_not_found", "Downloader not found")
	}
	var input struct {
		Action downloaders.AccountAction `json:"action"`
	}
	if err := httpapi.ReadJSON(w, r, &input); err != nil {
		return httpapi.NewProblem(400, "invalid_account_action", "Invalid downloader account action")
	}
	provider := accountProvider(engine)
	operator, ok := provider.(downloaders.AccountOperator)
	if !ok || !slices.Contains(accountActions(provider), input.Action) {
		return httpapi.NewProblem(409, "unsupported_account_action", "The downloader does not provide this account action")
	}
	// Persist the request before invoking the provider, and record its result
	// separately so a lost HTTP response does not erase the audit evidence.
	audit := func(ctx context.Context, outcome string) error {
		detail, err := json.Marshal(map[string]string{"action": string(input.Action), "outcome": outcome})
		if err != nil {
			return err
		}
		_, err = s.DB.ExecContext(ctx, `INSERT INTO audit_events(actor_id,action,subject_id,created_at,detail_json) VALUES(?,'downloader_account_action',?,?,?)`, p.ID, engine.ID, time.Now().Unix(), string(detail))
		return err
	}
	if err := audit(r.Context(), "requested"); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
	err := operator.RunAccountAction(ctx, input.Action)
	cancel()
	outcome := "succeeded"
	if err != nil {
		outcome = "failed"
	}
	auditCtx, stop := context.WithTimeout(context.WithoutCancel(r.Context()), 2*time.Second)
	defer stop()
	if err := audit(auditCtx, outcome); err != nil {
		return err
	}
	if outcome == "failed" {
		var problem *httpapi.Problem
		if errors.As(err, &problem) {
			return problem
		}
		return httpapi.NewProblem(502, "downloader_account_action_failed", "Downloader account action failed")
	}
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusNoContent)
	return nil
}
