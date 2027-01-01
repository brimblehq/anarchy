package client

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/brimblehq/anarchy/internal/auth"
)

func TestProjectCronTimeout(t *testing.T) {
	seconds := 600
	for _, tc := range []struct {
		name   string
		update UpdateProjectCron
		want   string
	}{
		{"keep", UpdateProjectCron{}, ""},
		{"set", UpdateProjectCron{CronTimeoutSeconds: &seconds}, "600"},
		{"clear", UpdateProjectCron{ClearCronTimeout: true}, "null"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body map[string]json.RawMessage
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Error(err)
					return
				}
				if string(body["cronTimeoutSeconds"]) != tc.want || string(body["deploy"]) != "false" {
					t.Errorf("unexpected cron update %s", body)
				}
				_, _ = w.Write([]byte(`{"data":{}}`))
			}))
			defer srv.Close()
			core := NewCore(srv.URL, 5*time.Second, auth.Credentials{APIKey: "br_test"}, "test")
			if _, err := core.UpdateProjectCron(t.Context(), "project", tc.update, ""); err != nil {
				t.Fatal(err)
			}
		})
	}
}
