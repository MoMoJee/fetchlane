package tasks

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/MoMoJee/fetchlane/internal/downloaders"
)

type accountFixture struct {
	fixture
	info                     downloaders.AccountInfo
	statusError, actionError error
	actions                  []downloaders.AccountAction
	checks, runs             int
}

func (f *accountFixture) AccountStatus(context.Context) (downloaders.AccountInfo, error) {
	f.checks++
	return f.info, f.statusError
}
func (f *accountFixture) AccountActions() []downloaders.AccountAction { return f.actions }
func (f *accountFixture) RunAccountAction(_ context.Context, action downloaders.AccountAction) error {
	f.runs++
	if action != downloaders.AccountRefreshAuthorization {
		return errors.New("unexpected action")
	}
	return f.actionError
}

func TestAdminDownloaderAccountAuthorizationMaskingAndAudit(t *testing.T) {
	s, _, mux := setup(t)
	const base = "/api/v1/admin/downloaders/"
	const secret = "fixture-backend-account-secret"
	const pendingSecret = "https://example.test/?access_token=fixture-token"
	f := &accountFixture{info: downloaders.AccountInfo{State: downloaders.AccountAuthorized, Identity: secret, Membership: downloaders.MembershipSuper, MembershipExpires: time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)}, actions: []downloaders.AccountAction{downloaders.AccountRefreshAuthorization, downloaders.AccountAction(pendingSecret)}}
	s.Engines[0].Adapter = f
	admin, cookie, csrf := login(t, s, mux, "downloader-admin", "admin")
	_, ordinary, _ := login(t, s, mux, "downloader-user", "user")
	writeHeaders := map[string]string{"X-CSRF-Token": csrf}
	check := func(method, path, body string, session *http.Cookie, headers map[string]string, expected int) string {
		t.Helper()
		res := request(mux, method, path, body, session, headers)
		if res.Code != expected || strings.Contains(res.Body.String(), secret) || strings.Contains(res.Body.String(), pendingSecret) {
			t.Fatalf("%s %s: %d %s", method, path, res.Code, res.Body.String())
		}
		if expected == 200 && !strings.Contains(res.Header().Get("Cache-Control"), "no-store") {
			t.Fatal("response can be cached")
		}
		return res.Body.String()
	}
	check("GET", base+"baidu/account", "", nil, nil, 401)
	check("GET", base+"baidu/account", "", ordinary, nil, 403)
	issued := check("POST", "/api/v1/admin/users/"+admin.ID+"/tokens", `{"label":"account authorization test"}`, cookie, writeHeaders, 201)
	var credential struct{ Token string }
	if err := json.Unmarshal([]byte(issued), &credential); err != nil || credential.Token == "" {
		t.Fatalf("could not issue test token: %v", err)
	}
	check("GET", base+"baidu/account", "", nil, map[string]string{"Authorization": "Bearer " + credential.Token}, 403)
	if f.checks != 0 {
		t.Fatal("unauthorized request reached provider")
	}
	raw := check("GET", base+"baidu/account", "", cookie, nil, 200)
	var view downloaderAccount
	if err := json.Unmarshal([]byte(raw), &view); err != nil || view.State != "authorized" || view.Identity != "f•••" || view.Membership != "super" || view.CheckedAt == nil || len(view.Actions) != 1 {
		t.Fatal(view, err)
	}
	check("GET", base+"missing/account", "", cookie, nil, 404)
	if raw := check("GET", base+"aria2/account", "", cookie, nil, 200); !strings.Contains(raw, `"status":"not_applicable"`) {
		t.Fatal(raw)
	}
	f.statusError = errors.New(pendingSecret)
	if raw := check("GET", base+"baidu/account", "", cookie, nil, 200); !strings.Contains(raw, `"status":"unavailable"`) {
		t.Fatal(raw)
	}
	f.statusError = nil
	f.info.State = downloaders.AccountExpired
	if raw := check("GET", base+"baidu/account", "", cookie, nil, 200); !strings.Contains(raw, `"status":"expired"`) || strings.Contains(raw, `"masked_identity"`) {
		t.Fatal(raw)
	}
	path := base + "baidu/account/actions"
	body := `{"action":"refresh_authorization"}`
	check("POST", path, body, cookie, nil, 403)
	check("POST", path, body, cookie, map[string]string{"X-CSRF-Token": csrf, "Origin": "https://example.test"}, 403)
	check("POST", path, `{"action":"reconnect"}`, cookie, writeHeaders, 409)
	check("POST", path, `{"action":"refresh_authorization","token":"fixture"}`, cookie, writeHeaders, 400)
	if f.runs != 0 {
		t.Fatal("rejected request reached account operation")
	}
	check("POST", path, body, cookie, writeHeaders, 204)
	f.actionError = errors.New(pendingSecret)
	check("POST", path, body, cookie, writeHeaders, 502)
	if f.runs != 2 {
		t.Fatal(f.runs)
	}
	var entries int
	if err := s.DB.QueryRow(`SELECT count(*) FROM audit_events WHERE action='downloader_account_action' AND subject_id='baidu' AND actor_id=? AND instr(detail_json,?)=0 AND json_extract(detail_json,'$.outcome') IN ('requested','failed','succeeded')`, admin.ID, "fixture").Scan(&entries); err != nil || entries != 4 {
		t.Fatal(entries, err)
	}
}
