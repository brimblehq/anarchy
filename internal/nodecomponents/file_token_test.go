package nodecomponents

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeTokenFile(t *testing.T, path, token string) {
	t.Helper()
	temp := path + ".tmp"
	if err := os.WriteFile(temp, []byte(token+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(temp, path); err != nil {
		t.Fatal(err)
	}
}

func TestFileTokenFollowsTheFileAndNothingElse(t *testing.T) {
	path := filepath.Join(t.TempDir(), "bootstrap-token")
	first, second := strings.Repeat("a", 64), strings.Repeat("b", 64)
	writeTokenFile(t, path, first)
	var warnings []string
	token, err := NewFileToken(path, func(format string, args ...any) { warnings = append(warnings, format) })
	if err != nil {
		t.Fatal(err)
	}
	header, _ := token.GetRequestMetadata(context.Background())
	if header["authorization"] != "Bearer "+first {
		t.Fatalf("header %v", header)
	}
	writeTokenFile(t, path, second)
	if got := token.Token(); got != second {
		t.Fatalf("a replaced file must be used on the next call, got %q", got)
	}
	// A file that changed into something unusable keeps the last good token and is left as it is.
	if err := os.WriteFile(path, []byte("short\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(path)
	if got := token.Token(); got != second || len(warnings) != 1 {
		t.Fatalf("bad file: token %q warnings %v", got, warnings)
	}
	if after, _ := os.ReadFile(path); string(after) != string(before) {
		t.Fatal("the token source must never write the file")
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if got := token.Token(); got != second {
		t.Fatalf("missing file: %q", got)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("the token source must never recreate the file")
	}
	writeTokenFile(t, path, first)
	if got := token.Token(); got != first {
		t.Fatalf("a file that comes back is used again: %q", got)
	}
}

func TestFileTokenNeedsAValidTokenToStart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "bootstrap-token")
	if _, err := NewFileToken(path, nil); err == nil {
		t.Fatal("started without a token file")
	}
	writeTokenFile(t, path, "short")
	if _, err := NewFileToken(path, nil); err == nil {
		t.Fatal("started with an invalid token")
	}
}

func TestFileTokenRequiresTLS(t *testing.T) {
	if !(&FileToken{}).RequireTransportSecurity() {
		t.Fatal("the token must never be sent without TLS")
	}
}
