package client

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/brimblehq/anarchy/internal/auth"
)

func TestSetPasswordProtectionBody(t *testing.T) {
	cases := []struct {
		name         string
		enabled      bool
		password     string
		sessionHours int
		want         map[string]any
	}{
		{name: "password and session length", enabled: true, password: "secret1", sessionHours: 168, want: map[string]any{"passwordEnabled": true, "password": "secret1", "sessionHours": float64(168)}},
		{name: "session length on its own", enabled: true, sessionHours: 720, want: map[string]any{"passwordEnabled": true, "sessionHours": float64(720)}},
		{name: "password on its own", enabled: true, password: "secret1", want: map[string]any{"passwordEnabled": true, "password": "secret1"}},
		{name: "off", enabled: false, want: map[string]any{"passwordEnabled": false}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var got map[string]any
			var method, path string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				method, path = r.Method, r.URL.Path
				_ = json.NewDecoder(r.Body).Decode(&got)
				_ = json.NewEncoder(w).Encode(map[string]any{"message": "ok", "data": map[string]any{}})
			}))
			defer srv.Close()

			core := NewCore(srv.URL, 5*time.Second, auth.Credentials{APIKey: "br_test"}, "test")
			if err := core.SetPasswordProtection(context.Background(), "p1", tc.enabled, tc.password, tc.sessionHours, ""); err != nil {
				t.Fatal(err)
			}
			if method != http.MethodPut || path != "/v1/projects/password-protect/p1" {
				t.Fatalf("request = %s %s", method, path)
			}
			if len(got) != len(tc.want) {
				t.Fatalf("body = %v, want %v", got, tc.want)
			}
			for key, value := range tc.want {
				if got[key] != value {
					t.Fatalf("body[%q] = %v, want %v", key, got[key], value)
				}
			}
		})
	}
}
