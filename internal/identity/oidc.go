package identity

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/MoMoJee/fetchlane/internal/httpapi"
	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"
)

type OIDCProvider struct {
	config   oauth2.Config
	verifier *oidc.IDTokenVerifier
}

func DiscoverOIDC(ctx context.Context, issuer, client, secret, origin string) (*OIDCProvider, error) {
	provider, err := oidc.NewProvider(ctx, issuer)
	if err != nil {
		return nil, err
	}
	cfg := oauth2.Config{ClientID: client, ClientSecret: secret, Endpoint: provider.Endpoint(), RedirectURL: origin + "/auth/oidc/callback", Scopes: []string{oidc.ScopeOpenID, "profile"}}
	return &OIDCProvider{config: cfg, verifier: provider.Verifier(&oidc.Config{ClientID: client})}, nil
}

func returnPath(raw string) string {
	parsed, err := url.ParseRequestURI(raw)
	if err != nil || parsed.IsAbs() || parsed.Host != "" || !strings.HasPrefix(parsed.Path, "/") || strings.HasPrefix(parsed.Path, "//") || strings.Contains(parsed.Path, `\`) || strings.HasPrefix(parsed.Path, "/auth/") || strings.HasPrefix(parsed.Path, "/api/") {
		return "/tasks"
	}
	return parsed.RequestURI()
}

type oidcRequest struct {
	verifier, nonce, target string
	expires                 int64
}

func (o *OIDCProvider) register(mux *http.ServeMux, s Service) {
	mux.HandleFunc("GET /auth/oidc/start", func(w http.ResponseWriter, r *http.Request) {
		state, browser := Secret(), Secret()
		pending := oidcRequest{oauth2.GenerateVerifier(), Secret(), returnPath(r.URL.Query().Get("return")), time.Now().Add(5 * time.Minute).Unix()}
		blob, _ := json.Marshal([]string{pending.verifier, pending.nonce, pending.target, browser})
		if _, err := s.DB.ExecContext(r.Context(), `DELETE FROM oidc_pending WHERE expires_at<=?`, time.Now().Unix()); err != nil {
			httpapi.WriteError(w, err)
			return
		}
		inserted, err := s.DB.ExecContext(r.Context(), `INSERT INTO oidc_pending(digest,data,expires_at) SELECT ?,?,? WHERE (SELECT count(*) FROM oidc_pending)<2048`, digest(state), blob, pending.expires)
		if err != nil {
			httpapi.WriteError(w, err)
			return
		}
		if n, _ := inserted.RowsAffected(); n != 1 {
			httpapi.WriteError(w, httpapi.NewProblem(429, "oidc_rate_limit", "Too many pending sign-in attempts"))
			return
		}
		http.SetCookie(w, &http.Cookie{Name: "fetchlane_oidc", Value: browser, Path: "/auth/oidc/", MaxAge: 300, HttpOnly: true, Secure: true, SameSite: http.SameSiteLaxMode})
		w.Header().Set("Cache-Control", "no-store")
		http.Redirect(w, r, o.config.AuthCodeURL(state, oauth2.S256ChallengeOption(pending.verifier), oidc.Nonce(pending.nonce)), http.StatusFound)
	})
	mux.HandleFunc("GET /auth/oidc/callback", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Referrer-Policy", "no-referrer")
		q := r.URL.Query()
		browser, browserErr := r.Cookie("fetchlane_oidc")
		var data []byte
		err := s.DB.QueryRowContext(r.Context(), `DELETE FROM oidc_pending WHERE digest=? AND expires_at>? RETURNING data`, digest(q.Get("state")), time.Now().Unix()).Scan(&data)
		var pending []string
		if err != nil || browserErr != nil || json.Unmarshal(data, &pending) != nil || len(pending) != 4 || subtle.ConstantTimeCompare([]byte(pending[3]), []byte(browser.Value)) != 1 {
			httpapi.WriteError(w, httpapi.NewProblem(400, "oidc_state", "Invalid or expired sign-in attempt"))
			return
		}
		http.SetCookie(w, &http.Cookie{Name: "fetchlane_oidc", Path: "/auth/oidc/", MaxAge: -1, HttpOnly: true, Secure: true, SameSite: http.SameSiteLaxMode})
		if code := q.Get("error"); code != "" {
			httpapi.WriteError(w, &httpapi.Problem{Status: 403, Code: code, Source: "oidc", RawMessage: q.Get("error_description")})
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
		defer cancel()
		token, err := o.config.Exchange(ctx, q.Get("code"), oauth2.VerifierOption(pending[0]))
		if err != nil {
			httpapi.WriteError(w, oidcExchangeProblem(err))
			return
		}
		raw, _ := token.Extra("id_token").(string)
		id, err := o.verifier.Verify(ctx, raw)
		if err != nil || id.Nonce != pending[1] {
			httpapi.WriteError(w, httpapi.NewProblem(403, "oidc_token", "Identity token validation failed"))
			return
		}
		var claims struct {
			Name string `json:"name"`
		}
		_ = id.Claims(&claims)
		user, err := s.ProvisionOIDC(ctx, id.Issuer, id.Subject, claims.Name)
		if err != nil {
			httpapi.WriteError(w, err)
			return
		}
		if _, err := s.startSession(w, r, user); err != nil {
			httpapi.WriteError(w, err)
			return
		}
		http.Redirect(w, r, returnPath(pending[2]), http.StatusSeeOther)
	})
}

func oidcExchangeProblem(err error) *httpapi.Problem {
	var retrieve *oauth2.RetrieveError
	if !errors.As(err, &retrieve) {
		return httpapi.NewProblem(502, "oidc_exchange", "Identity provider token exchange failed")
	}
	problem := &httpapi.Problem{Status: 403, Source: "oidc", RawMessage: retrieve.ErrorDescription}
	if retrieve.Response != nil {
		problem.HTTPStatus = retrieve.Response.StatusCode
	}
	if retrieve.ErrorCode != "" {
		problem.Code = retrieve.ErrorCode
	} else if problem.HTTPStatus >= 400 {
		problem.Status, problem.Code = 502, problem.HTTPStatus
		problem.RawMessage = http.StatusText(problem.HTTPStatus)
	} else {
		return httpapi.NewProblem(502, "oidc_exchange", "Identity provider token exchange failed")
	}
	return problem
}
