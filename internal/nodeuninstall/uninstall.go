// Package nodeuninstall removes everything `brimble node install` put on a machine: services, Kubernetes, its
// container processes, mounts, network interfaces and firewall rules, and Brimble's files.
package nodeuninstall

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/brimblehq/anarchy/internal/nodenetwork"
)

// Runner runs a command on the machine; Files reads and removes paths. Both are faked in tests.
type Runner interface {
	Run(ctx context.Context, input []byte, name string, args ...string) ([]byte, error)
}

type Files interface {
	ReadFile(path string) ([]byte, error)
	RemoveAll(path string) error
}

type Remover struct {
	Commands Runner
	Files    Files
	Logf     func(format string, args ...any)
	// DryRun prints every action without doing it.
	DryRun bool
	// KeepCLI leaves /usr/local/bin/brimble in place.
	KeepCLI bool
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
var mountRoots = []string{"/run/k3s", "/var/lib/kubelet", "/var/lib/rancher/k3s", "/run/netns/cni-"}

// Uninstall does every step even when one fails, then reports all failures together.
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
	step(r.killContainers(ctx))
	step(r.unmount(ctx))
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
	args := append([]string{"-9"}, victims...)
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

// containerProcesses lists the process IDs of each of k3s's container shims and everything under it.
func (r Remover) containerProcesses(ctx context.Context) ([]string, error) {
	out, err := r.Commands.Run(ctx, nil, "ps", "-e", "-o", "pid=,ppid=,args=")
	if err != nil {
		return nil, fmt.Errorf("list processes: %w", err)
	}
	children := map[int][]int{}
	var roots []int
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
		children[ppid] = append(children[ppid], pid)
		command := strings.Join(fields[2:], " ")
		if strings.Contains(command, "/var/lib/rancher/k3s/data/") && strings.Contains(command, "containerd-shim") {
			roots = append(roots, pid)
		}
	}
	var found []string
	var walk func(int)
	walk = func(pid int) {
		found = append(found, strconv.Itoa(pid))
		for _, child := range children[pid] {
			walk(child)
		}
	}
	for _, root := range roots {
		walk(root)
	}
	return found, nil
}

// unmount lazily unmounts every Kubernetes mount, deepest first, so a busy mount can't block the file removal.
func (r Remover) unmount(ctx context.Context) error {
	data, err := r.Files.ReadFile("/proc/self/mounts")
	if err != nil {
		return fmt.Errorf("read mounts: %w", err)
	}
	var targets []string
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		target := strings.ReplaceAll(fields[1], `\040`, " ")
		for _, root := range mountRoots {
			if strings.HasPrefix(target, root) {
				targets = append(targets, target)
				break
			}
		}
	}
	slices.SortFunc(targets, func(a, b string) int { return len(b) - len(a) })
	for _, target := range slices.Compact(targets) {
		r.run(ctx, "umount", "-l", target)
	}
	return nil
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
