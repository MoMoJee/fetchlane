package identity

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/MoMoJee/fetchlane/internal/store"
)

func TestE03LocalLifecycle(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(ctx, filepath.Join(t.TempDir(), "identity.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := store.Migrate(ctx, db, true); err != nil {
		t.Fatal(err)
	}
	service := Service{DB: db, Origin: "http://test.example"}
	user, err := service.CreateLocal(ctx, "ALICE", "fixture-password", "user")
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	service.Register(mux, nil)
	request := httptest.NewRequest("POST", "http://test.example/api/v1/session/local", strings.NewReader(`{"username":"alice","password":"fixture-password"}`))
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	mux.ServeHTTP(response, request)
	if response.Code != 403 {
		t.Fatal(response.Code, response.Body.String())
	}
	request = httptest.NewRequest("POST", "http://test.example/api/v1/session/local", strings.NewReader(`{"username":"alice","password":"fixture-password"}`))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Origin", "http://test.example")
	response = httptest.NewRecorder()
	mux.ServeHTTP(response, request)
	if response.Code != 200 {
		t.Fatal(response.Code, response.Body.String())
	}
	cookie := response.Result().Cookies()[0]
	request = httptest.NewRequest("GET", "http://test.example/api/v1/session", nil)
	request.AddCookie(cookie)
	p, err := service.Authenticate(request)
	if err != nil || p.ID != user.ID || !cookie.HttpOnly {
		t.Fatal(p, err)
	}
	if err := service.ChangeLocal(ctx, "alice", "", true); err != nil {
		t.Fatal(err)
	}
	if _, err := service.Authenticate(request); err == nil {
		t.Fatal("disabled session accepted")
	}
}

func TestE03OIDCSubjectReuse(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(ctx, filepath.Join(t.TempDir(), "oidc.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := store.Migrate(ctx, db, true); err != nil {
		t.Fatal(err)
	}
	service := Service{DB: db}
	a, err := service.ProvisionOIDC(ctx, "https://issuer.example", "subject", "Test")
	if err != nil {
		t.Fatal(err)
	}
	b, err := service.ProvisionOIDC(ctx, "https://issuer.example", "subject", "Other name")
	if err != nil || a.ID != b.ID || a.Role != "user" {
		t.Fatal(a, b, err)
	}
	for _, candidate := range []string{"//other.example/a", "https://other.example", "/%2Fother.example", "/auth/oidc/start"} {
		if returnPath(candidate) != "/tasks" {
			t.Fatalf("accepted unsafe return %q", candidate)
		}
	}
}
