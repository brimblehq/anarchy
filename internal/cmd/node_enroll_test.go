package cmd

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/brimblehq/anarchy/internal/nodeenroll"
	"github.com/brimblehq/anarchy/internal/nodeinstall"
)

func TestEnrollIfNeededDecidesFromTheTokenFile(t *testing.T) {
	logs := []string{}
	logf := func(format string, args ...any) { logs = append(logs, format) }
	dir := t.TempDir()
	enrolled := filepath.Join(dir, "node-token")
	if err := os.WriteFile(enrolled, []byte(strings.Repeat("m", 43)), 0o600); err != nil {
		t.Fatal(err)
	}
	missing := filepath.Join(dir, "missing")
	options := nodeinstall.Options{}

	// Already enrolled: the join token is ignored and nothing dials the service.
	t.Setenv(nodeenroll.EnvJoinToken, strings.Repeat("j", 43))
	if role, err := enrollIfNeeded(context.Background(), true, "worker", enrolled, "", "unreachable:1", "", options, logf); err != nil || role != "worker" ||
		len(logs) != 0 {
		t.Fatalf("enrolled machine: %q %v %v", role, err, logs)
	}
	// A restart after enrollment: the join token file was deleted, and that must not stop the service.
	if role, err := enrollIfNeeded(context.Background(), true, "server", enrolled, filepath.Join(dir, "deleted-join-token"), "unreachable:1", "", options, logf); err != nil ||
		role != "server" {
		t.Fatalf("an enrolled machine needed its deleted join token file: %q %v", role, err)
	}
	if _, err := enrollIfNeeded(context.Background(), true, "", enrolled, "", "unreachable:1", "", options, logf); err == nil ||
		!strings.Contains(err.Error(), "--role") {
		t.Fatalf("an enrolled machine without --role: %v", err)
	}
	// A provider machine never takes a join token.
	if _, err := enrollIfNeeded(context.Background(), false, "worker", missing, "", "unreachable:1", "", options, logf); err == nil ||
		!strings.Contains(err.Error(), "only for --bring-your-own") {
		t.Fatalf("a provider machine enrolled: %v", err)
	}

	t.Setenv(nodeenroll.EnvJoinToken, "")
	if _, err := enrollIfNeeded(context.Background(), true, "", missing, "", "unreachable:1", "", options, logf); err == nil ||
		!strings.Contains(err.Error(), nodeenroll.EnvJoinToken) {
		t.Fatalf("a bring-your-own machine with no token at all: %v", err)
	}
	if role, err := enrollIfNeeded(context.Background(), false, "server", missing, "", "unreachable:1", "", options, logf); err != nil || role != "server" {
		t.Fatalf("a provider machine must fall through to reading its token: %q %v", role, err)
	}
}
