// Package nodereboot restarts the machine when the cluster service asks, after it has drained the node. The same
// assignment is handed out again once the machine is back, so the agent remembers which assignment rebooted it in
// which boot: a later boot means that reboot is done, and it never reboots twice for one assignment.
package nodereboot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/brimblehq/anarchy/internal/nodepb"
)

const (
	// Phase is the assignment phase this package runs, and the capability the agent advertises for it.
	Phase = "reboot"
	// RecordPath holds the assignment that last rebooted this machine.
	RecordPath = "/var/lib/rancher/brimble/reboot.json"
	// How long to wait for the reboot to stop this process before calling it failed.
	defaultShutdownWait = 10 * time.Minute
)

// Record is written before the reboot is requested.
type Record struct {
	AssignmentID string    `json:"assignmentId"`
	BootID       string    `json:"bootId"`
	RequestedAt  time.Time `json:"requestedAt"`
}

type Runner interface {
	Run(ctx context.Context, name string, args ...string) (string, error)
}

type Local struct{}

func (Local) Run(ctx context.Context, name string, args ...string) (string, error) {
	out, err := exec.CommandContext(ctx, name, args...).CombinedOutput()
	return string(out), err
}

type Rebooter struct {
	Root         string
	Commands     Runner
	Now          func() time.Time
	ShutdownWait time.Duration
}

func (r Rebooter) path(name string) string {
	root := r.Root
	if root == "" {
		root = string(filepath.Separator)
	}
	return filepath.Join(root, filepath.FromSlash(strings.TrimPrefix(name, "/")))
}

func (r Rebooter) now() time.Time {
	if r.Now != nil {
		return r.Now().UTC()
	}
	return time.Now().UTC()
}

// Supported reports whether this machine is run by systemd, which the reboot uses.
func (r Rebooter) Supported() bool {
	info, err := os.Stat(r.path("/run/systemd/system"))
	return err == nil && info.IsDir()
}

func (r Rebooter) bootID() (string, error) {
	b, err := os.ReadFile(r.path("/proc/sys/kernel/random/boot_id"))
	if err != nil {
		return "", fmt.Errorf("read the boot id: %w", err)
	}
	id := strings.TrimSpace(string(b))
	if id == "" {
		return "", errors.New("the boot id is empty")
	}
	return id, nil
}

// Apply reboots for this assignment once. It returns nil only when the machine is already running a later boot
// than the one this assignment rebooted; otherwise it requests the reboot and waits to be stopped by it.
func (r Rebooter) Apply(ctx context.Context, plan *nodepb.InstallPlan) error {
	if plan.GetPhase() != Phase || plan.GetAssignmentId() == "" {
		return errors.New("not a reboot assignment")
	}
	if !r.Supported() {
		return errors.New("this machine is not run by systemd: it cannot be rebooted by the agent")
	}
	boot, err := r.bootID()
	if err != nil {
		return err
	}
	previous, err := r.read()
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if previous.AssignmentID == plan.GetAssignmentId() && previous.BootID != "" && previous.BootID != boot {
		return nil // rebooted for this assignment and back up
	}
	if previous.AssignmentID != plan.GetAssignmentId() || previous.BootID != boot {
		if err := r.write(Record{AssignmentID: plan.GetAssignmentId(), BootID: boot, RequestedAt: r.now()}); err != nil {
			return err
		}
	}
	// --no-wall: no broadcast to logged-in users; systemd stops services in order, k3s included.
	if out, err := r.run(ctx, "systemctl", "reboot", "--no-wall"); err != nil {
		return fmt.Errorf("request the reboot: %w: %s", err, strings.TrimSpace(out))
	}
	wait := r.ShutdownWait
	if wait <= 0 {
		wait = defaultShutdownWait
	}
	// The reboot stops this process. Returning earlier would report the assignment done before it happened.
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return fmt.Errorf("the machine did not reboot within %s of the request", wait)
	}
}

func (r Rebooter) run(ctx context.Context, name string, args ...string) (string, error) {
	c := r.Commands
	if c == nil {
		c = Local{}
	}
	callCtx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	return c.Run(callCtx, name, args...)
}

func (r Rebooter) read() (Record, error) {
	b, err := os.ReadFile(r.path(RecordPath))
	if err != nil {
		return Record{}, err
	}
	var record Record
	if err := json.Unmarshal(b, &record); err != nil {
		return Record{}, fmt.Errorf("read %s: %w", RecordPath, err)
	}
	return record, nil
}

// write saves the record durably before the reboot: a record lost in the page cache would reboot again.
func (r Rebooter) write(record Record) error {
	b, err := json.Marshal(record)
	if err != nil {
		return err
	}
	path := r.path(RecordPath)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	if _, err := f.Write(b); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	if dir, err := os.Open(filepath.Dir(path)); err == nil {
		_ = dir.Sync()
		_ = dir.Close()
	}
	return nil
}
