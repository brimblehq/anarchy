// Package nodepatch installs a pinned OS patch: every package comes from one Ubuntu archive snapshot, so a patch
// tested on Brimble's clusters installs exactly the same packages on every other node. It never reboots and never
// restarts k3s; it reports whether either is needed and the cluster service decides (draining first).
package nodepatch

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/brimblehq/anarchy/internal/nodepb"
)

const (
	// Phase is the assignment phase this package runs, and the capability the agent advertises for it.
	Phase = "os-patch"
	// RecordPath holds the last patch this node installed.
	RecordPath = "/var/lib/rancher/brimble/os-patch.json"

	defaultLockWait = 5 * time.Minute
	maxLockWait     = 30 * time.Minute
	lockRetry       = 10 * time.Second
)

var (
	patchIDPattern  = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}(-[a-z0-9]+)?$`)
	snapshotPattern = regexp.MustCompile(`^\d{8}T\d{6}Z$`)
	aptVersion      = regexp.MustCompile(`^apt (\d+)\.(\d+)`)
	// Services whose restart is a k3s restart: the pods on the node are disturbed, so it is treated like a reboot.
	runtimeServices = map[string]bool{"k3s.service": true, "k3s-agent.service": true, "containerd.service": true}
	lockMessages    = []string{"Could not get lock", "Unable to acquire the dpkg frontend lock", "Unable to lock directory", "is another process using it"}
)

// Record is what the node keeps about its last successful patch.
type Record struct {
	PatchID        string    `json:"patchId"`
	UbuntuSnapshot string    `json:"ubuntuSnapshot"`
	AppliedAt      time.Time `json:"appliedAt"`
	// BootID is the boot the patch was installed in: after a reboot, k3s and containerd have restarted.
	BootID                 string `json:"bootId"`
	RuntimeRestartRequired *bool  `json:"runtimeRestartRequired,omitempty"`
}

// Runner runs a command with extra environment and returns its combined output. Patch commands are never killed
// once started: an interrupted dpkg leaves the host half upgraded.
type Runner interface {
	Run(ctx context.Context, env []string, name string, args ...string) (string, error)
}

type Local struct{}

func (Local) Run(ctx context.Context, env []string, name string, args ...string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	// exec.Command, not CommandContext: a cancelled assignment waits for the package run to finish.
	c := exec.Command(name, args...)
	c.Env = append(os.Environ(), env...)
	var out bytes.Buffer
	c.Stdout, c.Stderr = &out, &out
	err := c.Run()
	return out.String(), err
}

type Patcher struct {
	Root     string
	Commands Runner
	Now      func() time.Time
	Sleep    func(context.Context, time.Duration) error
}

func (p Patcher) path(name string) string {
	root := p.Root
	if root == "" {
		root = string(filepath.Separator)
	}
	return filepath.Join(root, filepath.FromSlash(strings.TrimPrefix(name, "/")))
}

func (p Patcher) run(ctx context.Context, env []string, name string, args ...string) (string, error) {
	r := p.Commands
	if r == nil {
		r = Local{}
	}
	return r.Run(ctx, env, name, args...)
}

func (p Patcher) now() time.Time {
	if p.Now != nil {
		return p.Now().UTC()
	}
	return time.Now().UTC()
}

func (p Patcher) sleep(ctx context.Context, d time.Duration) error {
	if p.Sleep != nil {
		return p.Sleep(ctx, d)
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// Supported reports whether this host can install from an Ubuntu snapshot: Ubuntu with apt 2.7 or later (24.04+).
func (p Patcher) Supported(ctx context.Context) bool {
	release, err := os.ReadFile(p.path("/etc/os-release"))
	if err != nil || !strings.Contains(string(release), "\nID=ubuntu") && !strings.HasPrefix(string(release), "ID=ubuntu") {
		return false
	}
	out, err := p.run(ctx, nil, "apt-get", "--version")
	if err != nil {
		return false
	}
	match := aptVersion.FindStringSubmatch(strings.TrimSpace(out))
	if match == nil {
		return false
	}
	major, _ := strconv.Atoi(match[1])
	minor, _ := strconv.Atoi(match[2])
	return major > 2 || major == 2 && minor >= 7
}

// Validate checks an os-patch plan before anything runs.
func Validate(plan *nodepb.InstallPlan) error {
	patch := plan.GetOsPatch()
	if plan.GetPhase() != Phase || patch == nil {
		return fmt.Errorf("not an OS patch assignment")
	}
	if !patchIDPattern.MatchString(patch.GetPatchId()) {
		return fmt.Errorf("OS patch id %q is invalid", patch.GetPatchId())
	}
	if !snapshotPattern.MatchString(patch.GetUbuntuSnapshot()) {
		return fmt.Errorf("Ubuntu snapshot %q is invalid", patch.GetUbuntuSnapshot())
	}
	if wait := patch.GetPackageLockWaitSeconds(); wait < 0 || time.Duration(wait)*time.Second > maxLockWait {
		return fmt.Errorf("package lock wait %ds is outside 0-%s", wait, maxLockWait)
	}
	return nil
}

// Apply installs the plan's patch. Running it again for a patch already installed only refreshes the record.
func (p Patcher) Apply(ctx context.Context, plan *nodepb.InstallPlan) error {
	if err := Validate(plan); err != nil {
		return err
	}
	if !p.Supported(ctx) {
		return fmt.Errorf("this host cannot install pinned Ubuntu snapshots: it needs Ubuntu with apt 2.7 or later")
	}
	patch := plan.GetOsPatch()
	previous, err := p.Read()
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if previous.PatchID != patch.GetPatchId() || previous.UbuntuSnapshot != patch.GetUbuntuSnapshot() {
		if err := p.install(ctx, patch); err != nil {
			return err
		}
	}
	record := Record{
		PatchID:                patch.GetPatchId(),
		UbuntuSnapshot:         patch.GetUbuntuSnapshot(),
		AppliedAt:              p.now(),
		BootID:                 p.bootID(),
		RuntimeRestartRequired: p.runtimeRestartRequired(ctx),
	}
	if previous.PatchID == record.PatchID && !previous.AppliedAt.IsZero() {
		record.AppliedAt = previous.AppliedAt
	}
	return p.write(record)
}

func (p Patcher) install(ctx context.Context, patch *nodepb.OSPatch) error {
	wait := time.Duration(patch.GetPackageLockWaitSeconds()) * time.Second
	if wait == 0 {
		wait = defaultLockWait
	}
	deadline := p.now().Add(wait)
	// needrestart only lists (the baseline's mode); it runs once after the upgrade instead of inside it.
	env := []string{"DEBIAN_FRONTEND=noninteractive", "NEEDRESTART_MODE=l", "NEEDRESTART_SUSPEND=1"}
	lock := "DPkg::Lock::Timeout=" + strconv.Itoa(int(wait/time.Second))
	snapshot := patch.GetUbuntuSnapshot()
	steps := [][]string{
		// Finish a package run that was interrupted earlier; a no-op on a clean host.
		{"dpkg", "--force-confdef", "--force-confold", "--configure", "-a"},
		{"apt-get", "-o", lock, "--snapshot", snapshot, "update"},
		// Phased updates differ per machine; always taking them makes every node install the same packages.
		{
			"apt-get",
			"-o",
			lock,
			"-o",
			"APT::Get::Always-Include-Phased-Updates=true",
			"-o",
			"Dpkg::Options::=--force-confdef",
			"-o",
			"Dpkg::Options::=--force-confold",
			"--snapshot",
			snapshot,
			"--with-new-pkgs",
			"-y",
			"upgrade",
		},
	}
	for _, step := range steps {
		for {
			out, err := p.run(ctx, env, step[0], step[1:]...)
			if err == nil {
				break
			}
			// Another package run (e.g. the daily list refresh) holds the lock: wait for it, never kill it.
			if locked(out) && p.now().Before(deadline) {
				if err := p.sleep(ctx, lockRetry); err != nil {
					return err
				}
				continue
			}
			if locked(out) {
				return fmt.Errorf("another package run held the package lock for more than %s", wait)
			}
			return fmt.Errorf("%s %s failed: %w: %s", step[0], step[len(step)-1], err, tail(out))
		}
	}
	return nil
}

func locked(out string) bool {
	for _, message := range lockMessages {
		if strings.Contains(out, message) {
			return true
		}
	}
	return false
}

// tail keeps the end of a command's output for the failure detail, bounded and on one line.
func tail(out string) string {
	out = strings.Join(strings.Fields(out), " ")
	if len(out) > 300 {
		out = "..." + out[len(out)-300:]
	}
	return out
}

// runtimeRestartRequired asks needrestart (list mode) whether k3s or containerd still run old libraries. Nil when
// needrestart is unavailable: unknown, not "no".
func (p Patcher) runtimeRestartRequired(ctx context.Context) *bool {
	out, err := p.run(ctx, []string{"NEEDRESTART_MODE=l"}, "needrestart", "-b", "-r", "l")
	if err != nil && out == "" {
		return nil
	}
	required := false
	for _, line := range strings.Split(out, "\n") {
		if service, ok := strings.CutPrefix(strings.TrimSpace(line), "NEEDRESTART-SVC:"); ok && runtimeServices[strings.TrimSpace(service)] {
			required = true
		}
	}
	return &required
}

func (p Patcher) bootID() string {
	b, err := os.ReadFile(p.path("/proc/sys/kernel/random/boot_id"))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

// Read returns the last patch record; os.ErrNotExist before the first patch.
func (p Patcher) Read() (Record, error) {
	b, err := os.ReadFile(p.path(RecordPath))
	if err != nil {
		return Record{}, err
	}
	var record Record
	if err := json.Unmarshal(b, &record); err != nil {
		return Record{}, fmt.Errorf("read %s: %w", RecordPath, err)
	}
	return record, nil
}

func (p Patcher) write(record Record) error {
	b, err := json.Marshal(record)
	if err != nil {
		return err
	}
	path := p.path(RecordPath)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// Observe reports the last installed patch and whether k3s/containerd still need a restart for it. The restart
// need clears after a reboot, since both restarted with it.
func (p Patcher) Observe() (string, *bool) {
	record, err := p.Read()
	if err != nil || !patchIDPattern.MatchString(record.PatchID) {
		return "", nil
	}
	restart := record.RuntimeRestartRequired
	if restart != nil && *restart && record.BootID != "" && record.BootID != p.bootID() {
		cleared := false
		restart = &cleared
	}
	return record.PatchID, restart
}
