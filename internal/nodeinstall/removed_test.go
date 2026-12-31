package nodeinstall

import (
	"context"
	"errors"
	"fmt"
	"os"
	"runtime"
	"slices"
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
	stop := func() error {
		t.Fatal("stopped Kubernetes although the cluster doesn't go on without this server")
		return nil
	}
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
	err := StopIfRevoked(files, fmt.Errorf("enrollment was refused: %w", removed), func() error {
		if !MustStayStopped(files) {
			t.Fatal("stopped before the marker was written: a crash would leave Kubernetes running")
		}
		stops++
		return nil
	}, logf)
	if !errors.As(err, &exit) || exit.Code != 78 || stops != 1 || CheckRemoved(files) == nil {
		t.Fatalf("got %v after %d stops", err, stops)
	}
	r := &runnerSimulator{}
	if _, err := files.Write(unitPath(Server), []byte("[Unit]\nDescription=Lightweight Kubernetes\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := StopKubernetes(context.Background(), files, r); err != nil || len(r.calls) != 0 {
		t.Fatalf("touched a k3s that Brimble didn't install: %v %v", r.calls, err)
	}
	if _, err := files.Write(unitPath(Server), Unit(Server), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := StopKubernetes(context.Background(), files, r); err != nil || len(r.calls) != 2 || r.calls[0] != "systemctl disable --now k3s" {
		t.Fatalf("ran %v: %v", r.calls, err)
	}
}

// stopRunner is a server with one running container, on which the commands in fail don't work.
type stopRunner struct {
	fail  map[string]bool
	calls []string
}

func (r *stopRunner) Run(_ context.Context, _ []byte, name string, _ ...string) ([]byte, error) {
	r.calls = append(r.calls, name)
	if r.fail[name] {
		return nil, fmt.Errorf("%s failed", name)
	}
	if name == "ps" {
		return []byte("100 1 /var/lib/rancher/k3s/data/abc/bin/containerd-shim-runc-v2 -id x\n"), nil
	}
	return nil, nil
}

func TestAFailedStopIsTriedAgainAtTheNextStart(t *testing.T) {
	logf := func(string, ...any) {}
	removed := status.Error(codes.PermissionDenied, "node credential revoked: this server was removed from its cluster")
	for name, c := range map[string]struct {
		fail  string
		calls []string
	}{
		"service":         {"systemctl", []string{"systemctl", "ps", "kill"}},
		"container list":  {"ps", []string{"systemctl", "ps"}},
		"container clean": {"kill", []string{"systemctl", "ps", "kill", "ps"}},
	} {
		t.Run(name, func(t *testing.T) {
			files := Files{Root: t.TempDir()}
			if _, err := files.Write(unitPath(Worker), Unit(Worker), 0o644); err != nil {
				t.Fatal(err)
			}
			r := &stopRunner{fail: map[string]bool{c.fail: true}}
			stop := func() error { return StopKubernetes(context.Background(), files, r) }
			expect := func(when string, err error, code int, message string) {
				t.Helper()
				var exit *nodeagent.ExitError
				if !errors.As(err, &exit) || exit.Code != code || err.Error() != message {
					t.Fatalf("%s: got %v, want exit status %d", when, err, code)
				}
				if !MustStayStopped(files) {
					t.Fatalf("%s: the marker is gone", when)
				}
			}
			// The same order as node install: a refusal ends the start before anything can join.
			joins := 0
			start := func() error {
				if err := RefuseRemoved(files, stop, logf); err != nil {
					return err
				}
				joins++
				return StopIfRevoked(files, removed, stop, logf)
			}
			expect("removal", start(), exitStopFailed, StopFailedMessage)
			if !slices.Equal(r.calls, c.calls) {
				t.Fatalf("one failure must not skip the other steps: ran %v, want %v", r.calls, c.calls)
			}
			expect("start with the same problem", start(), exitStopFailed, StopFailedMessage)
			r.fail = nil
			expect("start after the problem is gone", start(), exitRemoved, RemovedMessage)
			if joins != 1 {
				t.Fatalf("a removed server tried to join again: %d attempts", joins)
			}
		})
	}
	// The units don't restart after 78, and the supervisor takes 75 for an update.
	if exitStopFailed == 0 || exitStopFailed == 75 || exitStopFailed == exitRemoved {
		t.Fatalf("exit status %d would not start the agent again", exitStopFailed)
	}
}
