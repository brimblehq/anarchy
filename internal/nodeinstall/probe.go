package nodeinstall

import (
	"context"
	"net"
	"os"
	"os/exec"
	"runtime"
	"time"
)

type LocalProbe struct{}

func (LocalProbe) Exists(path string) bool              { _, err := os.Lstat(path); return err == nil }
func (LocalProbe) ReadFile(path string) ([]byte, error) { return os.ReadFile(path) }
func (LocalProbe) Run(ctx context.Context, name string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	data, err := exec.CommandContext(ctx, name, args...).Output()
	return string(data), err
}

// Dial tries three times, so one lost connection doesn't fail the machine.
func (LocalProbe) Dial(ctx context.Context, address string) error {
	dialer := net.Dialer{Timeout: 5 * time.Second}
	for attempt := 1; ; attempt++ {
		connection, err := dialer.DialContext(ctx, "tcp", address)
		if err == nil {
			_ = connection.Close()
			return nil
		}
		if attempt == 3 || ctx.Err() != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(time.Second):
		}
	}
}

func (LocalProbe) Platform() (string, string, int, int) {
	return runtime.GOOS, runtime.GOARCH, os.Geteuid(), runtime.NumCPU()
}
