package identity

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/MoMoJee/fetchlane/internal/httpapi"
	"golang.org/x/crypto/argon2"
)

const cookieName = "fetchlane_session"
const sessionTTL = 12 * time.Hour

var usernamePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{1,63}$`)

type User struct {
	ID          string `json:"id"`
	DisplayName string `json:"display_name"`
	Role        string `json:"role"`
}

type Principal struct {
	User
	CSRF    string
	Session bool
	Scopes  []string
}

type Service struct {
	DB             *sql.DB
	Origin         string
	TrustedProxies []netip.Prefix
}

func Secret() string {
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

func digest(token string) []byte {
	sum := sha256.Sum256([]byte(token))
	return sum[:]
}

func makePassword(password string) (string, error) {
	if len(password) < 12 || len(password) > 512 {
		return "", fmt.Errorf("password must contain 12 to 512 bytes")
	}
	salt := make([]byte, 16)
	_, _ = rand.Read(salt)
	hash := argon2.IDKey([]byte(password), salt, 2, 19*1024, 1, 32)
	return base64.RawStdEncoding.EncodeToString(salt) + "." + base64.RawStdEncoding.EncodeToString(hash), nil
}

func matches(password, encoded string) bool {
	if len(password) > 512 {
		return false
	}
	saltText, hashText, _ := strings.Cut(encoded, ".")
	salt, errA := base64.RawStdEncoding.DecodeString(saltText)
	hash, errB := base64.RawStdEncoding.DecodeString(hashText)
	if errA != nil || errB != nil || len(salt) != 16 || len(hash) != 32 {
		return false
	}
	actual := argon2.IDKey([]byte(password), salt, 2, 19*1024, 1, 32)
	return subtle.ConstantTimeCompare(hash, actual) == 1
}

func (s Service) CreateLocal(ctx context.Context, username, password, role string) (User, error) {
	username = strings.ToLower(strings.TrimSpace(username))
	if !usernamePattern.MatchString(username) || (role != "admin" && role != "user") {
		return User{}, fmt.Errorf("invalid username or role")
	}
	hash, err := makePassword(password)
	if err != nil {
		return User{}, err
	}
	return s.create(ctx, "local", username, username, role, hash, false)
}

func (s Service) ProvisionOIDC(ctx context.Context, issuer, subject, name string) (User, error) {
	if issuer == "" || subject == "" {
		return User{}, fmt.Errorf("OIDC identity is incomplete")
	}
	if name == "" {
		name = subject
	}
	return s.create(ctx, issuer, subject, name, "user", "", true)
}

func (s Service) create(ctx context.Context, provider, subject, name, role, password string, reuse bool) (User, error) {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return User{}, err
	}
	defer tx.Rollback()
	if reuse {
		var user User
		var disabled bool
		err := tx.QueryRowContext(ctx, `SELECT u.id,u.display_name,u.role,u.disabled FROM identities i JOIN users u ON u.id=i.user_id WHERE i.provider=? AND i.subject=?`, provider, subject).Scan(&user.ID, &user.DisplayName, &user.Role, &disabled)
		if err == nil {
			if disabled {
				return User{}, unauthenticated()
			}
			return user, tx.Commit()
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return User{}, err
		}
	}
	user := User{ID: httpapi.RequestID(), DisplayName: name, Role: role}
	now := time.Now().Unix()
	if _, err := tx.ExecContext(ctx, `INSERT INTO users(id,display_name,role,created_at) VALUES(?,?,?,?)`, user.ID, user.DisplayName, user.Role, now); err != nil {
		return User{}, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO identities(provider,subject,user_id,password_hash) VALUES(?,?,?,NULLIF(?,''))`, provider, subject, user.ID, password); err != nil {
		return User{}, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO audit_events(action,subject_id,created_at) VALUES('user_created',?,?)`, user.ID, now); err != nil {
		return User{}, err
	}
	return user, tx.Commit()
}

func (s Service) ChangeLocal(ctx context.Context, username, password string, disable bool) error {
	username = strings.ToLower(strings.TrimSpace(username))
	var hash string
	if !disable {
		var err error
		hash, err = makePassword(password)
		if err != nil {
			return err
		}
	}
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var id string
	if err := tx.QueryRowContext(ctx, `SELECT user_id FROM identities WHERE provider='local' AND subject=?`, username).Scan(&id); err != nil {
		return err
	}
	action := "password_reset"
	if disable {
		action = "user_disabled"
		_, err = tx.ExecContext(ctx, `UPDATE users SET disabled=1 WHERE id=?`, id)
	} else {
		_, err = tx.ExecContext(ctx, `UPDATE identities SET password_hash=? WHERE provider='local' AND user_id=?`, hash, id)
	}
	if err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `DELETE FROM sessions WHERE user_id=?`, id); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `UPDATE api_tokens SET revoked_at=? WHERE user_id=? AND revoked_at IS NULL`, time.Now().Unix(), id); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO audit_events(action,subject_id,created_at) VALUES(?,?,?)`, action, id, time.Now().Unix()); err != nil {
		return err
	}
	return tx.Commit()
}

func unauthenticated() *httpapi.Problem {
	return httpapi.NewProblem(http.StatusUnauthorized, "unauthenticated", "Authentication required")
}

func (s Service) Authenticate(r *http.Request) (Principal, error) {
	var principal Principal
	var err error
	if header := r.Header.Get("Authorization"); header != "" {
		scheme, value, ok := strings.Cut(header, " ")
		if !ok || !strings.EqualFold(scheme, "Bearer") || !strings.HasPrefix(value, "fl_") || len(value) != 46 {
			return principal, unauthenticated()
		}
		var tokenID string
		var used sql.NullInt64
		var scopes sql.NullString
		err = s.DB.QueryRowContext(r.Context(), `SELECT u.id,u.display_name,u.role,t.id,t.scopes,t.last_used_at FROM api_tokens t JOIN users u ON u.id=t.user_id WHERE t.digest=? AND t.expires_at>? AND t.revoked_at IS NULL AND u.disabled=0`, digest(value), time.Now().Unix()).Scan(&principal.ID, &principal.DisplayName, &principal.Role, &tokenID, &scopes, &used)
		if err == nil && scopes.Valid {
			err = json.Unmarshal([]byte(scopes.String), &principal.Scopes)
		}
		if err == nil && (!used.Valid || time.Now().Unix()-used.Int64 >= 60) {
			_, _ = s.DB.ExecContext(r.Context(), `UPDATE api_tokens SET last_used_at=? WHERE id=?`, time.Now().Unix(), tokenID)
		}
	} else {
		cookie, problem := r.Cookie(cookieName)
		if problem != nil || len(cookie.Value) != 43 {
			return principal, unauthenticated()
		}
		principal.Session = true
		err = s.DB.QueryRowContext(r.Context(), `SELECT u.id,u.display_name,u.role,s.csrf FROM sessions s JOIN users u ON u.id=s.user_id WHERE s.digest=? AND s.expires_at>? AND u.disabled=0`, digest(cookie.Value), time.Now().Unix()).Scan(&principal.ID, &principal.DisplayName, &principal.Role, &principal.CSRF)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return Principal{}, unauthenticated()
	}
	return principal, err
}

func (s Service) ClientIP(r *http.Request) string {
	peer, err := netip.ParseAddrPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	ip := peer.Addr().Unmap()
	for _, prefix := range s.TrustedProxies {
		if prefix.Contains(ip) {
			forwarded, err := netip.ParseAddr(r.Header.Get("X-Real-IP"))
			if err == nil && forwarded.Zone() == "" {
				return forwarded.Unmap().String()
			}
			break
		}
	}
	return ip.String()
}

func (s Service) CheckOrigin(r *http.Request) bool {
	origin := s.Origin
	if origin == "" {
		scheme := "http"
		if r.TLS != nil {
			scheme = "https"
		}
		origin = scheme + "://" + r.Host
	}
	return origin == r.Header.Get("Origin")
}

// Unscoped legacy tokens retain only the original five permissions.
func legacyScope(scope string) bool {
	switch scope {
	case "submit", "read", "archives", "cancel", "delete":
		return true
	}
	return false
}

func ValidTokenScope(scope string) bool {
	return legacyScope(scope) || scope == "source:read" || scope == "tokens:read"
}

func (p Principal) Allows(scope string) bool {
	return p.Session || slices.Contains(p.Scopes, scope) || (p.Scopes == nil && legacyScope(scope))
}

func (s Service) Require(r *http.Request, admin bool) (Principal, error) {
	principal, err := s.Authenticate(r)
	if err != nil {
		return principal, err
	}
	if admin && (principal.Role != "admin" || !principal.Session) {
		return Principal{}, httpapi.NewProblem(403, "forbidden", "Administrator session required")
	}
	if principal.Session && r.Method != http.MethodGet && r.Method != http.MethodHead && (!s.CheckOrigin(r) || subtle.ConstantTimeCompare([]byte(principal.CSRF), []byte(r.Header.Get("X-CSRF-Token"))) != 1) {
		return Principal{}, httpapi.NewProblem(403, "invalid_csrf", "Request origin or CSRF token does not match")
	}
	return principal, nil
}

func (s Service) startSession(w http.ResponseWriter, r *http.Request, user User) (string, error) {
	token, csrf := Secret(), Secret()
	expiry := time.Now().Add(sessionTTL)
	tx, err := s.DB.BeginTx(r.Context(), nil)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(r.Context(), `DELETE FROM sessions WHERE expires_at<=?`, time.Now().Unix()); err != nil {
		return "", err
	}
	if old, err := r.Cookie(cookieName); err == nil {
		if _, err := tx.ExecContext(r.Context(), `DELETE FROM sessions WHERE digest=?`, digest(old.Value)); err != nil {
			return "", err
		}
	}
	if _, err := tx.ExecContext(r.Context(), `INSERT INTO sessions(digest,user_id,csrf,expires_at) VALUES(?,?,?,?)`, digest(token), user.ID, csrf, expiry.Unix()); err != nil {
		return "", err
	}
	if err := tx.Commit(); err != nil {
		return "", err
	}
	http.SetCookie(w, &http.Cookie{Name: cookieName, Value: token, Path: "/", Secure: r.TLS != nil || strings.HasPrefix(s.Origin, "https://"), HttpOnly: true, SameSite: http.SameSiteLaxMode, Expires: expiry})
	return csrf, nil
}
