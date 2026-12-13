package main

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func TestCandidateGatewayRestrictsHTTPAndConnect(t *testing.T) {
	g := &gateway{hosts: map[string]bool{"public.example": true}, pause: filepath.Join(t.TempDir(), "paused")}
	g.dial = func(_ context.Context, _, host string) (net.Conn, error) {
		t.Errorf("unexpected dial to %s", host)
		return nil, net.ErrClosed
	}
	for _, test := range []struct{ method, target string }{
		{http.MethodConnect, "169.254.169.254:443"},
		{http.MethodConnect, "public.example:444"},
		{http.MethodConnect, "public.example.attacker.example:443"},
		{http.MethodGet, "http://127.0.0.1/"},
		{http.MethodGet, "http://[::ffff:127.0.0.1]/"},
		{http.MethodGet, "http://public.example:8080/"},
		{http.MethodGet, "http://public.example/,http://localhost/"},
		{http.MethodPost, "http://public.example/"},
	} {
		w := httptest.NewRecorder()
		g.ServeHTTP(w, httptest.NewRequest(test.method, test.target, nil))
		if w.Code != http.StatusForbidden {
			t.Errorf("%s %s returned %d", test.method, test.target, w.Code)
		}
	}
	if err := os.WriteFile(g.pause, nil, 0600); err != nil {
		t.Fatal(err)
	}
	for _, target := range []string{"/readyz", "http://public.example/file"} {
		w := httptest.NewRecorder()
		g.ServeHTTP(w, httptest.NewRequest(http.MethodGet, target, nil))
		if w.Code != http.StatusServiceUnavailable {
			t.Fatalf("paused gateway answered %d", w.Code)
		}
	}
}
