package nodeinstall

import (
	"context"
	"errors"
	"fmt"
	"os"
	"runtime"
	"strings"
	"testing"

	"github.com/brimblehq/anarchy/internal/nodeagent"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestRemovedServerRefusesToStartButADetachedOneCanStillReport(t *testing.T) {
	files := Files{Root: t.TempDir()}
	if err := CheckRemoved(files); err != nil {
		t.Fatalf("a normal server was refused: %v", err)
	}
	if err := files.MarkDetached(); err != nil {
		t.Fatal(err)
	}
	if err := CheckRemoved(files); err != nil {
		t.Fatalf("a restart after a detach could not report its result: %v", err)
	}
	if err := files.MarkRemoved(); err != nil {
		t.Fatal(err)
	}
	var exit *nodeagent.ExitError
	if err := CheckRemoved(files); !errors.As(err, &exit) || exit.Code != 78 || !strings.Contains(err.Error(), "brimble node uninstall --yes") {
		t.Fatalf("a removed server started again: %v", err)
	}
	if runtime.GOOS != "windows" {
		if info, err := os.Stat(files.Path(RemovedPath)); err != nil || info.Mode().Perm() != 0o600 {
			t.Fatalf("marker mode: %v %v", info, err)
		}
	}
}

func TestOnlyAnExplicitRevocationMarksTheServer(t *testing.T) {
	logf := func(string, ...any) {}
	stop := func() { t.Fatal("stopped Kubernetes although the cluster doesn't go on without this server") }
	revoked := status.Error(codes.PermissionDenied, "node credential revoked or machine released")
	for name, err := range map[string]error{
		"registration": &nodeagent.ExitError{Code: 78, Message: "revoked", Err: revoked},
		"assignment":   fmt.Errorf("get component assignment: %w", revoked),
		"network":      fmt.Errorf("join the network: %w", errors.Join(revoked, errors.New("repair failed"))),
	} {
		files := Files{Root: t.TempDir()}
		var exit *nodeagent.ExitError
		if got := StopIfRevoked(files, err, stop, logf); !errors.As(got, &exit) || exit.Code != 78 || got.Error() != RemovedMessage {
			t.Fatalf("%s: %v", name, got)
		}
		if CheckRemoved(files) == nil {
			t.Fatalf("%s: the server was not marked", name)
		}
	}
	for name, err := range map[string]error{
		"no error":      nil,
		"unknown token": status.Error(codes.Unauthenticated, "unknown bootstrap token (the machine may not be recorded yet: retry)"),
		"outage":        status.Error(codes.Unavailable, "could not look up the machine: retry"),
		"proxy":         status.Error(codes.PermissionDenied, "unexpected HTTP status code received from server: 403 (Forbidden)"),
	} {
		files := Files{Root: t.TempDir()}
		if got := StopIfRevoked(files, err, stop, logf); got != err {
			t.Fatalf("%s: changed to %v", name, got)
		}
		if _, err := os.Stat(files.Path(RemovedPath)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s: the server was marked as removed", name)
		}
	}
}

func TestServerRemovedFromALivingClusterStopsKubernetes(t *testing.T) {
	logf := func(string, ...any) {}
	files := Files{Root: t.TempDir()}
	removed := status.Error(codes.PermissionDenied, "node credential revoked: this server was removed from its cluster")
	// Registration gives the refusal its own message, which must not hide the reason.
	if !RemovedFromCluster(&nodeagent.ExitError{Code: 78, Message: "node credential revoked; operator intervention required", Err: removed}) {
		t.Fatal("a removed server that restarts would keep Kubernetes running")
	}
	stops := 0
	var exit *nodeagent.ExitError
	err := StopIfRevoked(files, fmt.Errorf("enrollment was refused: %w", removed), func() {
		if !MustStayStopped(files) {
			t.Fatal("stopped before the marker was written: a crash would leave Kubernetes running")
		}
		stops++
	}, logf)
	if !errors.As(err, &exit) || exit.Code != 78 || stops != 1 || CheckRemoved(files) == nil {
		t.Fatalf("got %v after %d stops", err, stops)
	}
	r := &runnerSimulator{}
	StopKubernetes(context.Background(), files, r, logf)
	if len(r.calls) != 0 {
		t.Fatalf("touched a k3s that Brimble didn't install: %v", r.calls)
	}
	if _, err := files.Write(unitPath(Server), Unit(Server), 0o644); err != nil {
		t.Fatal(err)
	}
	StopKubernetes(context.Background(), files, r, logf)
	if len(r.calls) != 2 || r.calls[0] != "systemctl disable --now k3s" {
		t.Fatalf("ran %v", r.calls)
	}
}
