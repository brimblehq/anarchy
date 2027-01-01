package nodeinstall

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/brimblehq/anarchy/internal/nodepb"
)

func TestFetchTriesTheMirrorFirstAndFallsBack(t *testing.T) {
	payload := []byte("pinned file")
	pin := fmt.Sprintf("%x", sha256.Sum256(payload))
	for name, mirror := range map[string]http.HandlerFunc{
		"has the file":  func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(payload) },
		"lacks it":      func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusForbidden) },
		"is down":       func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusServiceUnavailable) },
		"sends garbage": func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("something else")) },
	} {
		t.Run(name, func(t *testing.T) {
			var asked []string
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				asked = append(asked, r.URL.Path)
				if strings.HasPrefix(r.URL.Path, "/lagos/") {
					mirror(w, r)
					return
				}
				_, _ = w.Write(payload)
			}))
			defer server.Close()
			var lines []string
			fetcher := Fetcher{Client: server.Client(), RetryDelay: time.Millisecond, Logf: func(format string, args ...any) {
				lines = append(lines, fmt.Sprintf(format, args...))
			}}.WithMirror(server.URL + "/lagos")
			dest := filepath.Join(t.TempDir(), "file")
			artifact := &nodepb.Artifact{Url: server.URL + "/original?signature=secret", Sha256: pin}
			// The second fetch finds the file already there, so it must not log a download.
			for range 2 {
				if err := fetcher.Fetch(context.Background(), artifact, dest, 1024); err != nil {
					t.Fatal(err)
				}
			}
			if data, err := os.ReadFile(dest); err != nil || string(data) != string(payload) {
				t.Fatalf("got %q, %v", data, err)
			}
			want := []string{"/lagos/files/" + pin}
			wantLines := []string{"downloaded original from the regional copy: "}
			if name != "has the file" {
				want = append(want, "/original")
				wantLines = []string{"original did not come from the regional copy after ", "downloaded original from its original address: "}
			}
			if len(lines) != len(wantLines) {
				t.Fatalf("logged %q", lines)
			}
			for i, line := range lines {
				if !strings.HasPrefix(line, wantLines[i]) || strings.Contains(line, "secret") {
					t.Errorf("logged %q, want it to start with %q", line, wantLines[i])
				}
			}
			if strings.Join(asked, " ") != strings.Join(want, " ") {
				t.Fatalf("asked %v, want %v", asked, want)
			}
		})
	}
}

func TestInstallPointsContainerdAtTheMirror(t *testing.T) {
	i, plan, _, _ := installerFixture(t)
	// Nothing listens here: every file must still come from its original address.
	plan.DownloadMirror = "https://127.0.0.1:1/lagos"
	if _, err := i.Install(context.Background(), plan); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(i.Files.Path(RegistriesPath))
	if err != nil {
		t.Fatal(err)
	}
	var config registriesConfig
	if err := json.Unmarshal(data, &config); err != nil {
		t.Fatal(err)
	}
	for _, registry := range []string{"registry.k8s.io", "quay.io", "ghcr.io"} {
		if endpoints := config.Mirrors[registry].Endpoint; len(endpoints) != 1 || endpoints[0] != "https://127.0.0.1:1/lagos/v2" {
			t.Errorf("%s endpoints: %v", registry, endpoints)
		}
	}
	if _, ok := config.Mirrors["docker.io"]; ok {
		t.Error("customers' Docker Hub images would ask our bucket first")
	}
}

func TestRegistriesFollowThePlan(t *testing.T) {
	i := Installer{Files: Files{Root: t.TempDir()}, Options: Options{Role: Worker}}
	before, err := i.startupFilesHash()
	if err != nil {
		t.Fatal(err)
	}
	mirrored := &nodepb.InstallPlan{DownloadMirror: "https://downloads.example.test"}
	for _, step := range []struct {
		name    string
		plan    *nodepb.InstallPlan
		changed bool
		present bool
	}{
		{"no mirror", &nodepb.InstallPlan{}, false, false},
		{"mirror added", mirrored, true, true},
		{"same mirror", mirrored, false, true},
		{"customer's own server", &nodepb.InstallPlan{BringYourOwn: true}, false, true},
		{"mirror removed", &nodepb.InstallPlan{}, true, false},
	} {
		changed, err := i.writeRegistries(step.plan)
		if err != nil || changed != step.changed {
			t.Fatalf("%s: changed=%t err=%v", step.name, changed, err)
		}
		if _, err := os.Stat(i.Files.Path(RegistriesPath)); (err == nil) != step.present {
			t.Fatalf("%s: present=%t, want %t", step.name, err == nil, step.present)
		}
		hash, err := i.startupFilesHash()
		if err != nil || (hash == before) == step.present {
			t.Fatalf("%s: the startup hash must change only while the file exists (%v)", step.name, err)
		}
	}
}
