package cmd

import (
	"errors"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"syscall"
	"testing"

	"github.com/brimblehq/anarchy/internal/client"
)

func TestSanitizeNetworkError(t *testing.T) {
	opErr := &net.OpError{
		Op:  "read",
		Net: "tcp",
		Err: &os.SyscallError{Syscall: "read", Err: syscall.ECONNRESET},
	}
	uerr := &url.Error{Op: "Get", URL: "https://api.brimble.io/core/v1/projects", Err: opErr}

	got := sanitizeNetworkError(uerr)
	if got == nil {
		t.Fatal("expected a sanitized error")
	}
	want := "could not reach api.brimble.io: connection reset by peer"
	if got.Error() != want {
		t.Fatalf("got %q, want %q", got.Error(), want)
	}
}

func TestSanitizeNetworkErrorBare(t *testing.T) {
	opErr := &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connection refused")}
	got := sanitizeNetworkError(opErr)
	if got == nil || got.Error() != "connection failed: connection refused" {
		t.Fatalf("got %v", got)
	}
}

func TestSanitizeNetworkErrorIgnoresOther(t *testing.T) {
	if got := sanitizeNetworkError(errors.New("some other error")); got != nil {
		t.Fatalf("expected nil, got %v", got)
	}
}

func TestFriendlyErrorForbidden(t *testing.T) {
	keyErr := &client.APIError{Status: http.StatusForbidden, Message: "API key lacks required permission(s): volume.snapshot.read"}
	if got := friendlyError(keyErr).Error(); !strings.Contains(got, "brimble login") {
		t.Fatalf("a key without the permission should be told how to replace it, got %q", got)
	}

	roleErr := &client.APIError{Status: http.StatusForbidden, Message: "You do not have permission to perform this action in this workspace."}
	if got := friendlyError(roleErr).Error(); strings.Contains(got, "brimble login") {
		t.Fatalf("a team role problem is not fixed by a new key, got %q", got)
	}
}
