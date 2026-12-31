package nodeuninstall

import (
	"context"
	"errors"
	"io/fs"
	"slices"
	"strings"
	"testing"
)

type machine struct {
	commands []string
	removed  []string
	restored map[string]string
	failRm   string
	// failKill makes kill fail; survivors is what ps shows after it, by default only what isn't ours.
	failKill  bool
	survivors string
	killed    bool
	// states are the services that don't stop.
	states map[string]string
	// mounts replaces defaultMounts, and stuck are the mount points that umount can't unmount.
	mounts     []string
	stuck      []string
	failMounts error
	links      map[string]string
}

var defaultMounts = []string{
	"/dev/sda1 / ext4 rw 0 0",
	"tmpfs /run/k3s/containerd/io.containerd.runtime.v2.task/k8s.io/x/rootfs tmpfs rw 0 0",
	"tmpfs /var/lib/kubelet/pods/1/volumes/kubernetes.io~secret/token tmpfs rw 0 0",
	"shm /run/k3s/containerd/io.containerd.grpc.v1.cri/sandboxes/x/shm tmpfs rw 0 0",
	"none /run/cilium/cgroupv2 cgroup2 rw 0 0",
	"nsfs /run/netns/cni-1234 nsfs rw 0 0",
	"/dev/sdb1 /data ext4 rw 0 0",
	"/dev/sdc1 /var/lib/kubelet-backup ext4 rw 0 0",
}

const processes = `    1     0 /sbin/init
  100     1 /var/lib/rancher/k3s/data/abc/bin/containerd-shim-runc-v2 -namespace k8s.io -id x
  101   100 /pause
  102   100 nginx: master process
  103   102 nginx: worker process
  200     1 /usr/bin/containerd-shim-runc-v2 -namespace moby -id customer
  201   200 customer-app
  300     1 sshd: /usr/sbin/sshd
`

const otherProcesses = `    1     0 /sbin/init
  200     1 /usr/bin/containerd-shim-runc-v2 -namespace moby -id customer
  201   200 customer-app
  210     1 /usr/bin/containerd
  220     1 k3s kubectl get pods
`

const links = `1: lo: <LOOPBACK,UP> mtu 65536
2: eth0: <BROADCAST,UP> mtu 1500
3: wg0: <POINTOPOINT,UP> mtu 1420
4: cilium_host@cilium_net: <BROADCAST,UP> mtu 1370
5: cilium_vxlan: <BROADCAST,UP> mtu 1370
6: lxc12ab@if5: <BROADCAST,UP> mtu 1370
7: docker0: <BROADCAST,UP> mtu 1500
`

const rules = `*filter
:INPUT ACCEPT [0:0]
:KUBE-FIREWALL - [0:0]
:BRIMBLE-WG0 - [0:0]
-A INPUT -i wg0 -j BRIMBLE-WG0
-A INPUT -j KUBE-FIREWALL
-A BRIMBLE-WG0 -j DROP
-A INPUT -m comment --comment "cilium-feeder: CILIUM_INPUT" -j CILIUM_INPUT
-A INPUT -p tcp --dport 22 -j ACCEPT
COMMIT
`

func (m *machine) Run(_ context.Context, input []byte, name string, args ...string) ([]byte, error) {
	m.commands = append(m.commands, strings.TrimSpace(name+" "+strings.Join(args, " ")))
	switch name {
	case "ps":
		if !m.killed {
			return []byte(processes), nil
		}
		if m.survivors != "" {
			return []byte(m.survivors), nil
		}
		return []byte(otherProcesses), nil
	case "systemctl":
		if args[0] == "show" {
			if state, ok := m.states[args[len(args)-1]]; ok {
				return []byte(state + "\n"), nil
			}
			return []byte("inactive\n"), nil
		}
	case "umount":
		if slices.Contains(m.stuck, args[1]) {
			return nil, errors.New("umount failed: exit status 32")
		}
		// Only the last mount on a folder goes.
		for i := len(m.mounts) - 1; i >= 0; i-- {
			if unescape(strings.Split(m.mounts[i], " ")[1]) == args[1] {
				m.mounts = slices.Delete(slices.Clone(m.mounts), i, i+1)
				break
			}
		}
	case "kill":
		m.killed = true
		if m.failKill {
			return nil, errors.New("kill failed: exit status 1")
		}
	case "ip":
		if len(args) > 0 && args[0] == "-o" {
			return []byte(links), nil
		}
	case "iptables-save":
		return []byte(rules), nil
	case "ip6tables-save":
		return nil, errors.New("ip6tables-save: not found")
	case "iptables-restore":
		m.restored = map[string]string{name: string(input)}
	}
	return nil, nil
}

func (m *machine) ReadFile(path string) ([]byte, error) {
	if path != "/proc/self/mounts" {
		return nil, errors.New("unexpected read " + path)
	}
	if m.failMounts != nil {
		return nil, m.failMounts
	}
	if m.mounts == nil {
		m.mounts = defaultMounts
	}
	return []byte(strings.Join(m.mounts, "\n") + "\n"), nil
}

func (m *machine) EvalSymlinks(path string) (string, error) {
	if path == "/etc/rancher" {
		return "", fs.ErrNotExist
	}
	if path == "/var/run" {
		return "/run", nil
	}
	if real, ok := m.links[path]; ok {
		return real, nil
	}
	return path, nil
}

func (m *machine) RemoveAll(path string) error {
	m.removed = append(m.removed, path)
	if path == m.failRm {
		return errors.New("device busy")
	}
	return nil
}

func uninstall(t *testing.T, m *machine, remover Remover) error {
	t.Helper()
	remover.Commands, remover.Files, remover.Logf = m, m, func(string, ...any) {}
	remover.poll = 1
	return remover.Uninstall(context.Background())
}

func TestUninstallRemovesOnlyWhatTheInstallerAdded(t *testing.T) {
	m := &machine{}
	if err := uninstall(t, m, Remover{}); err != nil {
		t.Fatal(err)
	}
	ran := strings.Join(m.commands, "\n")
	for _, want := range []string{
		"systemctl stop brimble-node.service", "systemctl disable k3s.service", "systemctl stop brimble-wireguard.service",
		"kill -9 100 101 102 103",
		"umount -l /run/k3s/containerd/io.containerd.runtime.v2.task/k8s.io/x/rootfs", "umount -l /var/lib/kubelet/pods/1/volumes/kubernetes.io~secret/token",
		"umount -l /run/cilium/cgroupv2", "umount -l /run/netns/cni-1234",
		"ip link delete wg0", "ip link delete cilium_host", "ip link delete cilium_vxlan", "ip link delete lxc12ab",
		"systemctl daemon-reload",
	} {
		if !strings.Contains(ran, want) {
			t.Errorf("missing %q in:\n%s", want, ran)
		}
	}
	if strings.Contains(ran, "kill -9 100 101 102 103 200") || strings.Contains(ran, "delete docker0") || strings.Contains(ran, "delete eth0") ||
		strings.Contains(ran, "umount -l /data") || strings.Contains(ran, "umount -l /var/lib/kubelet-backup") {
		t.Fatalf("touched something the installer didn't add:\n%s", ran)
	}
	kept := m.restored["iptables-restore"]
	if strings.Contains(kept, "KUBE-") || strings.Contains(strings.ToLower(kept), "cilium") || strings.Contains(kept, "BRIMBLE-WG0") ||
		!strings.Contains(kept, "--dport 22 -j ACCEPT") {
		t.Fatalf("firewall rules kept:\n%s", kept)
	}
	if !slices.Contains(m.removed, "/var/lib/rancher") || !slices.Contains(m.removed, "/etc/brimble") ||
		m.removed[len(m.removed)-1] != "/usr/local/bin/brimble" {
		t.Fatalf("removed %v", m.removed)
	}
	for _, path := range m.removed {
		if !slices.Contains(paths, path) && path != identityPath && path != cliPath {
			t.Fatalf("removed %s, which isn't on the list", path)
		}
	}
}

func TestUninstallKeepsTheIdentityWhileClusterDataIsLeft(t *testing.T) {
	m := &machine{failRm: dataPath}
	if err := uninstall(t, m, Remover{}); err == nil || !strings.Contains(err.Error(), "run the uninstall again") {
		t.Fatalf("want a hint to run it again, got %v", err)
	}
	if slices.Contains(m.removed, identityPath) || slices.Contains(m.removed, cliPath) {
		t.Fatalf("the server looks new although the old data is left: %v", m.removed)
	}
	m.failRm, m.removed = "", nil
	if err := uninstall(t, m, Remover{}); err != nil {
		t.Fatal(err)
	}
	if n := len(m.removed); m.removed[n-2] != identityPath || m.removed[n-1] != cliPath {
		t.Fatalf("removed %v", m.removed)
	}
}

func TestKillContainersLeavesOtherContainersAlone(t *testing.T) {
	m := &machine{}
	if err := KillContainers(context.Background(), m); err != nil {
		t.Fatal(err)
	}
	if last := m.commands[len(m.commands)-1]; last != "kill -9 100 101 102 103" || len(m.removed) != 0 {
		t.Fatalf("ran %v, removed %v", m.commands, m.removed)
	}
}

func TestKillContainersReportsOnlyWhatStillRuns(t *testing.T) {
	if err := KillContainers(context.Background(), &machine{failKill: true, survivors: processes}); err == nil || !strings.Contains(err.Error(), "still running") {
		t.Fatalf("running containers were not reported: %v", err)
	}
	// A process that ended by itself makes kill fail too.
	if err := KillContainers(context.Background(), &machine{failKill: true, survivors: "    1     0 /sbin/init\n"}); err != nil {
		t.Fatalf("nothing was left, but got %v", err)
	}
}

// refused checks that the uninstall stopped before it changed any file, interface or firewall rule.
func refused(t *testing.T, m *machine, err error, wants ...string) {
	t.Helper()
	for _, want := range append(wants, "No files were deleted", "uninstall --yes` again") {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("missing %q in: %v", want, err)
		}
	}
	if len(m.removed) != 0 || m.restored != nil {
		t.Fatalf("removed %v, restored %v", m.removed, m.restored)
	}
	for _, command := range m.commands {
		if strings.HasPrefix(command, "ip ") || strings.HasPrefix(command, "userdel") {
			t.Fatalf("ran %q after the uninstall should have stopped", command)
		}
	}
}

func TestAVolumeThatStaysMountedIsNotDeleted(t *testing.T) {
	const share = "/var/lib/kubelet/pods/1/volumes/kubernetes.io~nfs/data"
	m := &machine{mounts: append([]string{"10.0.0.5:/share " + share + " nfs4 rw 0 0"}, defaultMounts...), stuck: []string{share}}
	refused(t, m, uninstall(t, m, Remover{}), share, "sudo umount")
	if !slices.Contains(m.commands, "umount -l /run/cilium/cgroupv2") {
		t.Fatal("one failed umount skipped the others")
	}
	m.stuck = nil
	if err := uninstall(t, m, Remover{}); err != nil {
		t.Fatalf("running it again did not continue: %v", err)
	}
	if !slices.Contains(m.removed, "/var/lib/kubelet") || !slices.Contains(m.removed, identityPath) || !slices.Contains(m.removed, cliPath) {
		t.Fatalf("removed %v", m.removed)
	}
}

func TestAMountUnderAnyDeletedPathStopsTheUninstall(t *testing.T) {
	for name, c := range map[string]struct {
		mount, folder string
		links         map[string]string
	}{
		"data disk":            {"/dev/sdd1 /var/lib/rancher ext4 rw 0 0", "/var/lib/rancher", nil},
		"next to k3s":          {"/dev/sdd1 /var/lib/rancher/brimble/backups ext4 rw 0 0", "/var/lib/rancher/brimble/backups", nil},
		"identity":             {"/dev/sdd1 /etc/brimble ext4 rw 0 0", "/etc/brimble", nil},
		"telemetry":            {"/dev/sdd1 /etc/brimble-telemetry/x ext4 rw 0 0", "/etc/brimble-telemetry/x", nil},
		"bind mount of a file": {"/dev/sda1 /usr/local/bin/k3s ext4 rw 0 0", "/usr/local/bin/k3s", nil},
		"escaped name":         {`/dev/sdd1 /var/lib/rancher/my\040disk\011\134040 ext4 rw 0 0`, "/var/lib/rancher/my disk\t\\040", nil},
		"name with a blank":    {"/dev/sdd1 /var/lib/rancher/a\u00a0b ext4 rw 0 0", "/var/lib/rancher/a\u00a0b", nil},
		"no device name":       {" /var/lib/rancher/x fuse rw 0 0", "/var/lib/rancher/x", nil},
		"behind a symlink":     {"/dev/sdd1 /big/lib/rancher/x ext4 rw 0 0", "/big/lib/rancher/x", map[string]string{"/var/lib": "/big/lib"}},
	} {
		t.Run(name, func(t *testing.T) {
			m := &machine{mounts: append(slices.Clone(defaultMounts), c.mount), links: c.links}
			refused(t, m, uninstall(t, m, Remover{}), c.folder)
		})
	}
}

func TestEveryMountOnAFolderIsUnmounted(t *testing.T) {
	const volume = `/var/lib/kubelet/pods/1/volumes/my\040share`
	m := &machine{mounts: []string{"/dev/sda1 / ext4 rw 0 0", "a:/x " + volume + " nfs4 rw 0 0", "a:/x " + volume + " nfs4 rw 0 0"}}
	if err := uninstall(t, m, Remover{}); err != nil {
		t.Fatal(err)
	}
	if len(m.mounts) != 1 {
		t.Fatalf("still mounted: %v", m.mounts)
	}
}

func TestUnknownMountsStopTheUninstall(t *testing.T) {
	for name, m := range map[string]*machine{
		"unreadable": {failMounts: errors.New("permission denied")},
		"empty":      {mounts: []string{""}},
		"malformed":  {mounts: append(slices.Clone(defaultMounts), "garbage")},
	} {
		t.Run(name, func(t *testing.T) {
			refused(t, m, uninstall(t, m, Remover{}), "could not check what is mounted")
		})
	}
}

func TestUninstallStopsWhileKubernetesRuns(t *testing.T) {
	for name, c := range map[string]struct {
		machine machine
		want    string
	}{
		"service doesn't stop":   {machine{states: map[string]string{"k3s.service": "deactivating"}}, "k3s.service"},
		"service starts again":   {machine{states: map[string]string{"k3s-agent.service": "activating"}}, "k3s-agent.service"},
		"node agent still runs":  {machine{states: map[string]string{"brimble-node.service": "active"}}, "brimble-node.service"},
		"unknown state":          {machine{states: map[string]string{"k3s.service": ""}}, "k3s.service"},
		"k3s started by hand":    {machine{survivors: "  400     1 /usr/local/bin/k3s server\n"}, "400 /usr/local/bin/k3s server"},
		"k3s's containerd":       {machine{survivors: "  401     1 containerd -c /var/lib/rancher/k3s/agent/etc/containerd/config.toml\n"}, "401 containerd"},
		"container shim":         {machine{survivors: processes, failKill: true}, "containerd-shim-runc-v2"},
		"empty process list":     {machine{survivors: "\n"}, "could not check what still runs"},
		"process that can't end": {machine{survivors: "  103     1 [nginx]\n"}, "103 [nginx]"},
	} {
		t.Run(name, func(t *testing.T) {
			m := c.machine
			refused(t, &m, uninstall(t, &m, Remover{}), c.want)
			for _, command := range m.commands {
				if strings.HasPrefix(command, "umount") {
					t.Fatal("unmounted a volume under a running container")
				}
			}
			m.states, m.survivors, m.failKill = nil, "", false
			if err := uninstall(t, &m, Remover{}); err != nil {
				t.Fatalf("running it again did not continue: %v", err)
			}
		})
	}
	// A process that ended but wasn't collected by its parent yet has no files open.
	m := &machine{survivors: "  103     1 [nginx] <defunct>\n"}
	if err := uninstall(t, m, Remover{}); err != nil {
		t.Fatal(err)
	}
}

func TestDeepestMountsComeFirst(t *testing.T) {
	m := &machine{}
	if err := uninstall(t, m, Remover{}); err != nil {
		t.Fatal(err)
	}
	var mounts []string
	for _, command := range m.commands {
		if strings.HasPrefix(command, "umount") {
			mounts = append(mounts, command)
		}
	}
	for i := 1; i < len(mounts); i++ {
		if len(mounts[i]) > len(mounts[i-1]) {
			t.Fatalf("a parent mount came before a deeper one: %v", mounts)
		}
	}
}

func TestDryRunChangesNothing(t *testing.T) {
	m := &machine{}
	var log []string
	remover := Remover{DryRun: true, Commands: m, Files: m, Logf: func(format string, args ...any) { log = append(log, format) }}
	if err := remover.Uninstall(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, command := range m.commands {
		if command != "ps -e -o pid=,ppid=,args=" && command != "ip -o link show" {
			t.Fatalf("a dry run ran %q", command)
		}
	}
	if len(m.removed) != 0 || len(log) == 0 {
		t.Fatalf("dry run removed %v, logged %d lines", m.removed, len(log))
	}
}

func TestKeepCLIAndFailuresAreReportedAfterEveryStep(t *testing.T) {
	m := &machine{failRm: "/var/lib/kubelet"}
	err := uninstall(t, m, Remover{KeepCLI: true})
	if err == nil || !strings.Contains(err.Error(), "/var/lib/kubelet") {
		t.Fatalf("a failed removal wasn't reported: %v", err)
	}
	if slices.Contains(m.removed, cliPath) {
		t.Fatal("--keep-cli removed the CLI")
	}
	if !slices.Contains(m.removed, "/etc/brimble") {
		t.Fatal("one failure stopped the rest of the uninstall")
	}
}
