package xunlei

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/MoMoJee/fetchlane/internal/downloaders"
)

func TestNativeAccountWatchAndReconnect(t *testing.T) {
	var mu sync.Mutex
	landing, watching := 0, 0
	user := `{"id":123456789,"name":"Example Name","group":[{"id":"level_1_7_3","expires_at":"2030-01-02T03:04:05Z"}],"vip":{"is_vip":true,"vastype":"5"},"access_token":"fixture-private"}`
	panel := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		username, password, ok := r.BasicAuth()
		if !ok || username != "fixture-admin" || password != "fixture-password" {
			t.Error("missing native panel credentials")
			w.WriteHeader(401)
			return
		}
		switch r.Method + " " + r.URL.Path {
		case "GET /panel/":
			landing++
			fmt.Fprintf(w, `function uiauth(value){ return "session-%d" }`, landing)
		case "POST /panel/device/info/watch":
			watching++
			if got := r.Header.Get("pan-auth"); got != fmt.Sprintf("session-%d", landing) {
				t.Error("incorrect native session")
			}
			if user == "" {
				fmt.Fprint(w, `{"target":"test"}`)
			} else {
				fmt.Fprintf(w, `{"target":"test","user":%s}`, user)
			}
		default:
			t.Error("unexpected native request", r.Method, r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	defer panel.Close()
	client, err := NewClient(panel.URL+"/panel", "fixture-admin", "fixture-password", nil)
	if err != nil {
		t.Fatal(err)
	}
	a := Adapter{Client: client}
	ctx := context.Background()
	read := func(state downloaders.AccountState, tier downloaders.MembershipTier) downloaders.AccountInfo {
		t.Helper()
		info, err := a.AccountStatus(ctx)
		if err != nil || info.State != state || info.Membership != tier {
			t.Fatal(info, err)
		}
		return info
	}
	info := read(downloaders.AccountAuthorized, downloaders.MembershipPlatinum)
	if info.Identity != "Example Name" || !info.MembershipExpires.Equal(time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)) {
		t.Fatal(info)
	}
	if err := a.RunAccountAction(ctx, downloaders.AccountReconnect); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	observedLanding, observedWatching := landing, watching
	mu.Unlock()
	if observedLanding != 2 || observedWatching != 3 {
		t.Fatal(observedLanding, observedWatching)
	}
	setUser := func(value string) {
		mu.Lock()
		defer mu.Unlock()
		user = value
	}
	setUser(`{"id":"42","vip":{"is_vip":true,"vastype":5}}`)
	if read(downloaders.AccountAuthorized, downloaders.MembershipSuper).Identity != "42" {
		t.Fatal("missing ID fallback")
	}
	setUser(`{"id":"42"}`)
	read(downloaders.AccountAuthorized, "")
	setUser(`{"id":"42","vip":{"is_vip":false}}`)
	read(downloaders.AccountAuthorized, downloaders.MembershipStandard)
	setUser(`{"id":"0"}`)
	read(downloaders.AccountAuthorizationRequired, "")
	setUser(`null`)
	read(downloaders.AccountAuthorizationRequired, "")
	setUser(`{"name":"Partial response"}`)
	read(downloaders.AccountUnverified, "")
	setUser("")
	read(downloaders.AccountUnverified, "")
}
