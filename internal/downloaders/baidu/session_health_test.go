package baidu

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/MoMoJee/fetchlane/internal/downloaders"
)

func TestOpenPlatformSessionHealthClassification(t *testing.T) {
	for _, test := range []struct {
		name, body, want string
		code             int
	}{
		{"valid", `{"errno":0,"uk":1234567890123}`, downloaders.SessionValid, 200},
		{"unauthorized", `{"errno":-6}`, downloaders.SessionReauth, 200},
		{"rate limited", `{"errno":-6}`, downloaders.SessionUnknown, 429},
		{"partial", `{"errno":0}`, downloaders.SessionUnknown, 200},
		{"upstream timeout", `{"errno":-6}`, downloaders.SessionUnknown, 504},
	} {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/nas" || r.URL.Query().Get("method") != "uinfo" || r.URL.Query().Get("access_token") != "fixture" {
					t.Error("unexpected health request")
				}
				w.WriteHeader(test.code)
				_, _ = w.Write([]byte(test.body))
			}))
			defer server.Close()
			client, err := NewClient("fixture", "/apps/example", "pan.baidu.com", nil)
			if err != nil {
				t.Fatal(err)
			}
			client.base = server.URL
			state, _ := client.SessionHealth(context.Background())
			if state != test.want {
				t.Fatal(state)
			}
		})
	}
}
