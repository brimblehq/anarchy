// Package nodeuninstall removes everything `brimble node install` put on a machine: services, Kubernetes, its
// container processes, mounts, network interfaces and firewall rules, and Brimble's files.
package nodeuninstall

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/brimblehq/anarchy/internal/nodenetwork"
)

// Runner runs a command on the machine; Files reads and removes paths. Both are faked in tests.
type Runner interface {
	Run(ctx context.Context, input []byte, name string, args ...string) ([]byte, error)
}

type Files interface {
	ReadFile(path string) ([]byte, error)
	RemoveAll(path string) error
	// EvalSymlinks returns path without symlinks, or fs.ErrNotExist when there is nothing.
	EvalSymlinks(path string) (string, error)
}

type Remover struct {
	Commands Runner
	Files    Files
	Logf     func(format string, args ...any)
	// DryRun prints every action without doing it.
	DryRun bool
	// KeepCLI leaves /usr/local/bin/brimble in place.
	KeepCLI bool
	// poll is the pause between two checks of what still runs; 0 means a second.
	poll time.Duration
}

// services are stopped and disabled, in this order: the agent first, so it doesn't restart anything.
var services = []string{"brimble-node", "k3s", "k3s-agent", "brimble-gate", "brimble-lb-envoy", "brimble-wireguard"}

// paths are the only files removed. Nothing outside this list is deleted.
var paths = []string{
	"/usr/local/bin/k3s",
	"/usr/local/bin/brimble-etcdctl",
	"/usr/local/bin/brimble-envoy",
	"/run/brimble-lb",
	"/etc/rancher/k3s",
	"/etc/rancher/node",
	"/var/lib/rancher", // k3s data, etcd, local-path volumes, Brimble state, backups and telemetry buffers
	"/var/lib/kubelet",
	"/run/k3s",
	"/var/run/cilium",
	"/etc/cni/net.d/05-cilium.conflist",
	"/etc/brimble-telemetry",
	"/etc/systemd/system/brimble-node.service",
	"/etc/systemd/system/k3s.service",
	"/etc/systemd/system/k3s.service.d/50-brimble-gate.conf",
	"/etc/systemd/system/brimble-gate.service",
	"/etc/systemd/system/k3s-agent.service",
	"/etc/systemd/system/brimble-wireguard.service",
	"/etc/systemd/system/brimble-lb-envoy.service",
}

// identityPath holds the machine and join tokens, the WireGuard keys and the note that the server was removed. It goes
// after dataPath: a server that still holds an old cluster's data must not look like a new one.
const (
	dataPath     = "/var/lib/rancher"
	identityPath = "/etc/brimble"
	cliPath      = "/usr/local/bin/brimble"
)

// mountRoots are where Kubernetes mounts pod volumes and container filesystems.
var mountRoots = []string{"/run/k3s", "/var/lib/kubelet", "/var/lib/rancher/k3s", "/var/run/cilium"}

// netnsMounts starts the name of every pod network namespace.
const netnsMounts = "/run/netns/cni-"

// starters can start Kubernetes, which would mount volumes again.
var starters = []string{"brimble-node", "k3s", "k3s-agent"}

// stopChecks is how often the uninstall looks whether Kubernetes has ended before it gives up. systemd gives a service
// 90 seconds to stop.
const stopChecks = 100

// Uninstall first makes sure that Kubernetes has ended and that nothing is mounted under the files it deletes: a volume
// that is still mounted would lose the files inside it. Otherwise it stops there. After that it does every step even
// when one fails, then reports all failures together.
func (r Remover) Uninstall(ctx context.Context) error {
	var failures []error
	step := func(err error) {
		if err != nil {
			failures = append(failures, err)
		}
	}
	for _, service := range services {
		r.run(ctx, "systemctl", "stop", service+".service")
		r.run(ctx, "systemctl", "disable", service+".service")
	}
	for _, check := range []func(context.Context) error{r.endKubernetes, r.unmount} {
		if err := check(ctx); err != nil {
			return fmt.Errorf("%w\nNo files were deleted. Fix this or restart the server, then run `sudo brimble node uninstall --yes` again", err)
		}
	}
	step(r.removeInterfaces(ctx))
	for _, tool := range []string{"iptables", "ip6tables"} {
		step(r.removeFirewallRules(ctx, tool))
	}
	dataLeft := false
	for _, path := range paths {
		err := r.remove(path)
		step(err)
		dataLeft = dataLeft || err != nil && path == dataPath
	}
	r.run(ctx, "systemctl", "daemon-reload")
	r.run(ctx, "userdel", "brimble-lb-envoy")
	if dataLeft {
		step(fmt.Errorf("%s and the CLI were kept, because old cluster data is left in %s: fix that and run the uninstall again", identityPath, dataPath))
		return errors.Join(failures...)
	}
	step(r.remove(identityPath))
	if !r.KeepCLI {
		step(r.remove(cliPath))
	}
	return errors.Join(failures...)
}

// run is for steps whose failure only means there was nothing to do (a service that isn't installed).
func (r Remover) run(ctx context.Context, name string, args ...string) []byte {
	r.Logf("%s %s", name, strings.Join(args, " "))
	if r.DryRun {
		return nil
	}
	out, _ := r.Commands.Run(ctx, nil, name, args...)
	return out
}

func (r Remover) remove(path string) error {
	r.Logf("remove %s", path)
	if r.DryRun {
		return nil
	}
	if err := r.Files.RemoveAll(path); err != nil {
		return fmt.Errorf("remove %s: %w", path, err)
	}
	return nil
}

// endKubernetes ends the containers and returns once nothing of Kubernetes runs anymore, so nothing mounts a volume
// again or writes to one while files are deleted.
func (r Remover) endKubernetes(ctx context.Context) error {
	if r.DryRun {
		r.Logf("stop here if Kubernetes still runs")
	} else if err := r.waitFor(ctx, r.servicesStopped); err != nil {
		return err
	}
	containers, err := r.containerProcesses(ctx)
	if err != nil {
		return err
	}
	killErr := r.killContainers(ctx)
	if r.DryRun {
		return killErr
	}
	// A process can take a moment to end, also after a kill that failed, so what still runs decides.
	if err := r.waitFor(ctx, func(ctx context.Context) error { return r.processesEnded(ctx, containers) }); err != nil {
		return errors.Join(err, killErr)
	}
	return nil
}

// waitFor repeats check until it passes and returns its last error when it never does.
func (r Remover) waitFor(ctx context.Context, check func(context.Context) error) error {
	poll := r.poll
	if poll <= 0 {
		poll = time.Second
	}
	for left := stopChecks; ; left-- {
		err := check(ctx)
		if err == nil || left <= 1 {
			return err
		}
		if left == stopChecks {
			r.Logf("waiting: %v", err)
		}
		timer := time.NewTimer(poll)
		select {
		case <-ctx.Done():
			timer.Stop()
			return errors.Join(err, ctx.Err())
		case <-timer.C:
		}
	}
}

// servicesStopped asks for the state instead of trusting the stop: that can fail or time out, and systemd starts k3s
// again after a crash.
func (r Remover) servicesStopped(ctx context.Context) error {
	for _, service := range starters {
		out, err := r.Commands.Run(ctx, nil, "systemctl", "show", "--property=ActiveState", "--value", service+".service")
		if err != nil {
			return fmt.Errorf("could not check whether %s.service has stopped: %w", service, err)
		}
		// A service that isn't installed is inactive too.
		if state := strings.TrimSpace(string(out)); state != "inactive" && state != "failed" {
			return fmt.Errorf("%s.service has not stopped (its state is %q)", service, state)
		}
	}
	return nil
}

// processesEnded fails while k3s, one of its containers or one of the given container processes runs. A process that
// kill can't end, for example one that waits for a network share, no longer has a shim above it, so it is looked up.
func (r Remover) processesEnded(ctx context.Context, containers []process) error {
	all, err := r.processes(ctx)
	if err != nil {
		return err
	}
	if len(all) == 0 {
		return errors.New("could not check what still runs: the list of processes is empty")
	}
	var left []string
	for _, p := range all {
		known := slices.ContainsFunc(containers, func(c process) bool { return c.pid == p.pid })
		if !strings.HasSuffix(p.command, "<defunct>") && (known || isKubernetes(p.command) || isShim(p.command)) {
			left = append(left, fmt.Sprintf("%d %.120s", p.pid, p.command))
		}
	}
	if len(left) > 0 {
		return fmt.Errorf("Kubernetes or its containers still run on this server:\n%s", list(left))
	}
	return nil
}

// isKubernetes matches k3s's server or agent and its containerd, but not a k3s command such as kubectl.
func isKubernetes(command string) bool {
	args := append(strings.Fields(command), "", "")
	switch path.Base(args[0]) {
	case "k3s":
		return args[1] == "server" || args[1] == "agent"
	case "k3s-server", "k3s-agent":
		return true
	case "containerd":
		return strings.Contains(command, "/var/lib/rancher/k3s/")
	}
	return false
}

func isShim(command string) bool {
	return strings.Contains(command, "/var/lib/rancher/k3s/data/") && strings.Contains(command, "containerd-shim")
}

// list puts each entry on its own line and shortens a long list.
func list(entries []string) string {
	const most = 20
	if more := len(entries) - most; more > 0 {
		entries = append(slices.Clone(entries[:most]), fmt.Sprintf("and %d more", more))
	}
	return "  " + strings.Join(entries, "\n  ")
}

// KillContainers ends every container of k3s on this machine. Stopping the k3s service alone leaves them running. Stop it
// first, or it starts them again. No file is deleted. An error means that some may still run.
func KillContainers(ctx context.Context, commands Runner) error {
	return Remover{Commands: commands, Logf: func(string, ...any) {}}.killContainers(ctx)
}

// killContainers stops every process started by k3s's containerd.
func (r Remover) killContainers(ctx context.Context) error {
	victims, err := r.containerProcesses(ctx)
	if err != nil || len(victims) == 0 {
		return err
	}
	args := []string{"-9"}
	for _, p := range victims {
		args = append(args, strconv.Itoa(p.pid))
	}
	r.Logf("kill %s", strings.Join(args, " "))
	if r.DryRun {
		return nil
	}
	_, killErr := r.Commands.Run(ctx, nil, "kill", args...)
	if killErr == nil {
		return nil
	}
	// kill also fails when a process ended by itself in the meantime, so only what is left counts.
	left, err := r.containerProcesses(ctx)
	if err != nil {
		return errors.Join(killErr, err)
	}
	if len(left) > 0 {
		return fmt.Errorf("%d container processes are still running: %w", len(left), killErr)
	}
	return nil
}

type process struct {
	pid, ppid int
	command   string
}

func (r Remover) processes(ctx context.Context) ([]process, error) {
	out, err := r.Commands.Run(ctx, nil, "ps", "-e", "-o", "pid=,ppid=,args=")
	if err != nil {
		return nil, fmt.Errorf("list processes: %w", err)
	}
	var all []process
	for _, line := range strings.Split(string(out), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 3 {
			continue
		}
		pid, pidErr := strconv.Atoi(fields[0])
		ppid, ppidErr := strconv.Atoi(fields[1])
		if pidErr != nil || ppidErr != nil {
			continue
		}
		all = append(all, process{pid, ppid, strings.Join(fields[2:], " ")})
	}
	return all, nil
}

// containerProcesses lists each of k3s's container shims and everything under it.
func (r Remover) containerProcesses(ctx context.Context) ([]process, error) {
	all, err := r.processes(ctx)
	if err != nil {
		return nil, err
	}
	children := map[int][]process{}
	for _, p := range all {
		children[p.ppid] = append(children[p.ppid], p)
	}
	var found []process
	var walk func(process)
	walk = func(p process) {
		found = append(found, p)
		for _, child := range children[p.pid] {
			walk(child)
		}
	}
	for _, p := range all {
		if isShim(p.command) {
			walk(p)
		}
	}
	return found, nil
}

// unmount lazily unmounts every Kubernetes mount, deepest first, so a busy mount can't block the file removal. Then it
// looks again and fails when anything is still mounted under a path that is deleted, because deleting would reach into
// that volume. A lazily unmounted volume may still be in use, but its folder is a local one from then on.
func (r Remover) unmount(ctx context.Context) error {
	mounted, err := r.mountPoints()
	if err != nil {
		return err
	}
	roots, err := r.resolve(mountRoots)
	if err != nil {
		return err
	}
	// A folder can be mounted more than once, and each mount needs its own umount.
	targets := slices.DeleteFunc(mounted, func(target string) bool {
		return !within(target, roots) && !strings.HasPrefix(target, netnsMounts)
	})
	slices.SortFunc(targets, func(a, b string) int { return len(b) - len(a) })
	for _, target := range targets {
		r.Logf("umount -l %s", target)
		if r.DryRun {
			continue
		}
		if _, err := r.Commands.Run(ctx, nil, "umount", "-l", target); err != nil {
			r.Logf("%v", err)
		}
	}
	if r.DryRun {
		r.Logf("stop here if anything is still mounted under the files to remove")
		return nil
	}
	if mounted, err = r.mountPoints(); err != nil {
		return err
	}
	deleted, err := r.resolve(append([]string{identityPath, cliPath}, paths...))
	if err != nil {
		return err
	}
	left := slices.DeleteFunc(mounted, func(target string) bool { return !within(target, deleted) })
	if len(left) > 0 {
		return fmt.Errorf("these folders are still mounted, and deleting them would also delete the files on that disk or network share:\n%s\n"+
			"Unmount each one with `sudo umount <folder>`, which keeps its files", list(left))
	}
	return nil
}

// mountPoints lists every mount point this process sees. Not knowing them is an error, never an empty list.
func (r Remover) mountPoints() ([]string, error) {
	const mounts = "/proc/self/mounts"
	data, err := r.Files.ReadFile(mounts)
	if err != nil {
		return nil, fmt.Errorf("could not check what is mounted: %w", err)
	}
	var targets []string
	for _, line := range strings.Split(strings.TrimSuffix(string(data), "\n"), "\n") {
		// Exactly one space is between two fields; the first one can be empty and a name can hold other blanks.
		fields := strings.Split(line, " ")
		if len(fields) < 2 {
			return nil, fmt.Errorf("could not check what is mounted: unexpected line %q in %s", line, mounts)
		}
		targets = append(targets, unescape(fields[1]))
	}
	return targets, nil
}

var escapedByte = regexp.MustCompile(`\\[0-3][0-7]{2}`)

// unescape restores the characters that the kernel writes as an octal number, such as \040 for a space.
func unescape(field string) string {
	return escapedByte.ReplaceAllStringFunc(field, func(code string) string {
		value, _ := strconv.ParseUint(code[1:], 8, 8)
		return string([]byte{byte(value)})
	})
}

// resolve follows symlinks in the folder of each path, because the list of mounts has only real paths (/var/run is
// /run). The last name stays as it is: when that is a symlink, only the link is deleted.
func (r Remover) resolve(items []string) ([]string, error) {
	resolved := make([]string, 0, len(items))
	for _, item := range items {
		folder, err := r.Files.EvalSymlinks(path.Dir(item))
		if errors.Is(err, fs.ErrNotExist) {
			continue // the path doesn't exist, so there is nothing to delete
		}
		if err != nil {
			return nil, fmt.Errorf("could not check what is mounted under %s: %w", item, err)
		}
		resolved = append(resolved, path.Join(folder, path.Base(item)))
	}
	return resolved, nil
}

// within reports whether target is one of the folders or inside one.
func within(target string, folders []string) bool {
	return slices.ContainsFunc(folders, func(folder string) bool {
		return target == folder || strings.HasPrefix(target, folder+"/")
	})
}

// ciliumPodInterface matches the names Cilium gives a pod's interface: lxc and part of a hash. LXC's own bridge is
// lxcbr0, and it isn't ours.
var ciliumPodInterface = regexp.MustCompile(`^lxc(_health|[0-9a-f]+)$`)

// removeInterfaces deletes the network interfaces Cilium and WireGuard created.
func (r Remover) removeInterfaces(ctx context.Context) error {
	out, err := r.Commands.Run(ctx, nil, "ip", "-o", "link", "show")
	if err != nil {
		return fmt.Errorf("list network interfaces: %w", err)
	}
	for _, line := range strings.Split(string(out), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		// Only one end of a pair has a peer after "@", so a bridge never does.
		name, _, paired := strings.Cut(strings.TrimSuffix(fields[1], ":"), "@")
		if name == nodenetwork.Interface || strings.HasPrefix(name, "cilium_") || paired && ciliumPodInterface.MatchString(name) {
			r.run(ctx, "ip", "link", "delete", name)
		}
	}
	return nil
}

// removeFirewallRules drops Kubernetes, Cilium and Brimble's WireGuard rules and keeps every other rule, like k3s's
// own killall script.
func (r Remover) removeFirewallRules(ctx context.Context, tool string) error {
	if r.DryRun {
		r.Logf("%s-save | drop KUBE-, CNI-, Cilium and %s rules | %s-restore", tool, nodenetwork.Chain, tool)
		return nil
	}
	rules, err := r.Commands.Run(ctx, nil, tool+"-save")
	if err != nil {
		return nil // the tool isn't installed, so there are no rules to remove
	}
	var kept []string
	for _, line := range strings.Split(string(rules), "\n") {
		lower := strings.ToLower(line)
		if strings.Contains(line, "KUBE-") || strings.Contains(line, "CNI-") || strings.Contains(lower, "cilium") || strings.Contains(line, nodenetwork.Chain) {
			continue
		}
		kept = append(kept, line)
	}
	r.Logf("%s-restore without Kubernetes, Cilium and %s rules", tool, nodenetwork.Chain)
	if _, err := r.Commands.Run(ctx, []byte(strings.Join(kept, "\n")), tool+"-restore"); err != nil {
		return fmt.Errorf("restore %s rules: %w", tool, err)
	}
	return nil
}
