package nodeinstall

import (
	"context"
	"crypto/sha256"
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

func TestArtifactVerificationCacheRetryAndBounds(t *testing.T) {
	for _, mode := range []string{"success", "retry", "checksum", "oversize", "redirect", "not-found"} {
		t.Run(mode, func(t *testing.T) {
			calls := 0
			payload := []byte("verified artifact")
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				switch mode {
				case "retry":
					if calls < 3 {
						w.WriteHeader(503)
						return
					}
				case "redirect":
					http.Redirect(w, r, "http://example.com/unsafe", http.StatusFound)
					return
				case "not-found":
					w.WriteHeader(404)
					return
				}
				_, _ = w.Write(payload)
			}))
			defer server.Close()
			pin := fmt.Sprintf("%x", sha256.Sum256(payload))
			if mode == "checksum" {
				pin = strings.Repeat("0", 64)
			}
			a := &nodepb.Artifact{Url: server.URL + "?signature=secret", Sha256: pin}
			dest := filepath.Join(t.TempDir(), "cache")
			limit := int64(1024)
			if mode == "oversize" {
				limit = 2
			}
			f := Fetcher{Client: server.Client(), RetryDelay: time.Millisecond}
			err := f.Fetch(context.Background(), a, dest, limit)
			if mode == "success" || mode == "retry" {
				if err != nil {
					t.Fatal(err)
				}
				before := calls
				if err = f.Fetch(context.Background(), a, dest, limit); err != nil || calls != before {
					t.Fatal("cache was not reused")
				}
				data, err := os.ReadFile(dest)
				if err != nil || string(data) != string(payload) {
					t.Fatal("wrong cached contents")
				}
				if mode == "retry" && calls != 3 {
					t.Fatalf("retry attempts %d", calls)
				}
			} else {
				if err == nil {
					t.Fatal("invalid artifact accepted")
				}
				if strings.Contains(err.Error(), "signature") || strings.Contains(err.Error(), "secret") {
					t.Fatal("signed URL leaked")
				}
				if _, err = os.Stat(dest); !os.IsNotExist(err) {
					t.Fatal("unverified destination exists")
				}
				entries, _ := os.ReadDir(filepath.Dir(dest))
				if len(entries) != 0 {
					t.Fatal("temporary downloads leaked")
				}
				if mode != "redirect" && calls != 1 {
					t.Fatal("nontransient failure retried")
				}
			}
		})
	}
}
