package httpapi

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"
)

func TestE02SameOriginAndReadiness(t *testing.T) {
	s := Server{Build: Build{Version: "test", Commit: "test"}, Assets: fstest.MapFS{
		"index.html":    &fstest.MapFile{Data: []byte("<main>FetchLane</main>")},
		"assets/app.js": &fstest.MapFile{Data: []byte("app")},
	}, Ready: func() error { return errors.New("private reason") }}
	cases := []struct {
		path string
		code int
		text string
	}{
		{"/login", 200, "FetchLane"}, {"/tasks/123", 200, "FetchLane"},
		{"/assets/app.js", 200, "app"}, {"/assets/missing.js", 404, "404"},
		{"/api/v1/unknown", 404, "route_not_found"}, {"/auth/missing", 404, "route_not_found"},
		{"/api/v1/version", 200, `"version":"test"`}, {"/healthz", 200, `"ok"`}, {"/readyz", 503, `"unavailable"`},
	}
	handler := s.Handler()
	for _, item := range cases {
		t.Run(item.path, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, item.path, nil))
			if recorder.Code != item.code || !strings.Contains(recorder.Body.String(), item.text) || strings.Contains(recorder.Body.String(), "private reason") {
				t.Fatalf("got %d %s, expected %d containing %s", recorder.Code, recorder.Body.String(), item.code, item.text)
			}
		})
	}
}
