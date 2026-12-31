//go:build unix

package cmd

import (
	"errors"
	"os"
	"os/exec"
	"syscall"
	"testing"
	"time"
)

// A library this program links takes over the stop signals at start, so the check needs a program of its own.
func TestFirstStopSignalStopsTheProgram(t *testing.T) {
	if os.Getenv("BRIMBLE_SIGNAL_TEST") == "1" {
		restoreSignals()
		_ = syscall.Kill(os.Getpid(), syscall.SIGTERM)
		time.Sleep(5 * time.Second)
		os.Exit(0)
	}
	child := exec.Command(os.Args[0], "-test.run=^TestFirstStopSignalStopsTheProgram$")
	child.Env = append(os.Environ(), "BRIMBLE_SIGNAL_TEST=1")
	var exit *exec.ExitError
	if err := child.Run(); !errors.As(err, &exit) {
		t.Fatalf("the program ignored the first SIGTERM: %v", err)
	}
	if status, ok := exit.Sys().(syscall.WaitStatus); !ok || status.Signal() != syscall.SIGTERM {
		t.Fatalf("stopped by %v, want SIGTERM", exit)
	}
}
