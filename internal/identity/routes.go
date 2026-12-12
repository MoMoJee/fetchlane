package identity

import (
	"database/sql"
	"errors"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/MoMoJee/fetchlane/internal/httpapi"
)

type attemptWindow struct {
	expires time.Time
	tries   int
}

type limiter struct {
	mu      sync.Mutex
	entries map[string]attemptWindow
}

func (l *limiter) allow(ip string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	for key, value := range l.entries {
		if !value.expires.After(now) {
			delete(l.entries, key)
		}
	}
	entry, exists := l.entries[ip]
	if !exists {
		if len(l.entries) >= 4096 {
			return false
		}
		entry.expires = now.Add(time.Minute)
	}
	if entry.tries >= 12 {
		return false
	}
	entry.tries++
	l.entries[ip] = entry
	return true
}

type sessionResponse struct {
	User User   `json:"user"`
	CSRF string `json:"csrf"`
	OIDC bool   `json:"oidc"`
}

func (s Service) Register(mux *http.ServeMux, oidc *OIDCProvider) {
	limits := limiter{entries: make(map[string]attemptWindow)}
	dummy, _ := makePassword(Secret())
	mux.HandleFunc("GET /api/v1/session", func(w http.ResponseWriter, r *http.Request) {
		p, err := s.Authenticate(r)
		if err != nil {
			httpapi.WriteError(w, err)
			return
		}
		httpapi.WriteJSON(w, 200, sessionResponse{p.User, p.CSRF, oidc != nil})
	})
	mux.HandleFunc("GET /api/v1/auth/options", func(w http.ResponseWriter, r *http.Request) {
		httpapi.WriteJSON(w, 200, map[string]bool{"oidc": oidc != nil, "local": true})
	})
	mux.HandleFunc("POST /api/v1/session/local", func(w http.ResponseWriter, r *http.Request) {
		if !s.CheckOrigin(r) {
			httpapi.WriteError(w, httpapi.NewProblem(403, "invalid_origin", "Request origin does not match"))
			return
		}
		ip, _, err := net.SplitHostPort(r.RemoteAddr)
		if err != nil {
			ip = r.RemoteAddr
		}
		if !limits.allow(ip) {
			httpapi.WriteError(w, httpapi.NewProblem(429, "login_rate_limit", "Try again in a minute"))
			return
		}
		var input struct {
			Username string `json:"username"`
			Password string `json:"password"`
		}
		if err := httpapi.ReadJSON(w, r, &input); err != nil {
			httpapi.WriteError(w, err)
			return
		}
		var user User
		var hash string
		var disabled bool
		err = s.DB.QueryRowContext(r.Context(), `SELECT u.id,u.display_name,u.role,u.disabled,i.password_hash FROM identities i JOIN users u ON u.id=i.user_id WHERE i.provider='local' AND i.subject=?`, strings.ToLower(strings.TrimSpace(input.Username))).Scan(&user.ID, &user.DisplayName, &user.Role, &disabled, &hash)
		if errors.Is(err, sql.ErrNoRows) {
			hash = dummy
		} else if err != nil {
			httpapi.WriteError(w, err)
			return
		}
		if !matches(input.Password, hash) || err != nil || disabled {
			httpapi.WriteError(w, unauthenticated())
			return
		}
		csrf, err := s.startSession(w, r, user)
		if err != nil {
			httpapi.WriteError(w, err)
			return
		}
		httpapi.WriteJSON(w, 200, sessionResponse{user, csrf, oidc != nil})
	})
	mux.HandleFunc("DELETE /api/v1/session", func(w http.ResponseWriter, r *http.Request) {
		p, err := s.Require(r, false)
		if err != nil {
			httpapi.WriteError(w, err)
			return
		}
		if !p.Session {
			httpapi.WriteError(w, unauthenticated())
			return
		}
		cookie, _ := r.Cookie(cookieName)
		if _, err := s.DB.ExecContext(r.Context(), `DELETE FROM sessions WHERE digest=?`, digest(cookie.Value)); err != nil {
			httpapi.WriteError(w, err)
			return
		}
		http.SetCookie(w, &http.Cookie{Name: cookieName, Path: "/", MaxAge: -1, HttpOnly: true, Secure: r.TLS != nil || strings.HasPrefix(s.Origin, "https://"), SameSite: http.SameSiteLaxMode})
		w.WriteHeader(204)
	})
	if oidc != nil {
		oidc.register(mux, s)
	}
}
