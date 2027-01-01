// Package nodebaseline applies the versioned managed-node OS contract. BYO observation never mutates the host.
package nodebaseline

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

const Version = "1"
const ConfigPath = "/etc/brimble/os-baseline.json"
const RecordPath = "/var/lib/brimble/os-baseline/applied.json"
const marker = "# Managed by Brimble node baseline v1\n"
const Admin = "brimble-admin"

type Config struct {
	AdminPublicKey string   `json:"adminPublicKey"`
	Version        string   `json:"version"`
	Role           string   `json:"role"`
	Image          string   `json:"image"`
	AdminUser      string   `json:"adminUser"`
	Management     []string `json:"managementCidrs"`
	API            []string `json:"apiCidrs"`
	Edges          []string `json:"loadBalancerCidrs"`
}
type Record struct {
	Owner      string            `json:"owner"`
	Packages   string            `json:"packages"`
	Version    string            `json:"version"`
	ConfigHash string            `json:"configHash"`
	Kernel     string            `json:"kernel"`
	InstanceID string            `json:"instanceId"`
	Files      map[string]string `json:"files"`
	AppliedAt  time.Time         `json:"appliedAt"`
}
type Observation struct {
	Version        string `json:"baselineVersion"`
	Status         string `json:"status"`
	OS             string `json:"os"`
	Kernel         string `json:"kernel"`
	Arch           string `json:"arch"`
	InstanceID     string `json:"instanceId"`
	RebootRequired *bool  `json:"rebootRequired"`
	PatchPolicy    string `json:"patchPolicy"`
}
type Runner interface {
	Run(context.Context, string, ...string) (string, error)
}
type Local struct{}

func (Local) Run(ctx context.Context, name string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	c := exec.CommandContext(ctx, name, args...)
	c.Env = append(os.Environ(), "DEBIAN_FRONTEND=noninteractive", "NEEDRESTART_SUSPEND=1")
	b, e := c.Output()
	if e != nil {
		return string(b), fmt.Errorf("baseline command %s failed: %w", name, e)
	}
	return string(b), nil
}

type Engine struct {
	Root     string
	Commands Runner
}

func (e Engine) path(p string) string {
	root := e.Root
	if root == "" {
		root = string(filepath.Separator)
	}
	return filepath.Join(root, filepath.FromSlash(strings.TrimPrefix(p, "/")))
}
func (e Engine) run(ctx context.Context, n string, a ...string) (string, error) {
	r := e.Commands
	if r == nil {
		r = Local{}
	}
	return r.Run(ctx, n, a...)
}
func hash(b []byte) string { s := sha256.Sum256(b); return hex.EncodeToString(s[:]) }
func Validate(c Config) error {
	key := strings.Fields(c.AdminPublicKey)
	if len(key) < 2 || len(c.AdminPublicKey) > 4096 || strings.ContainsAny(c.AdminPublicKey, "\r\n") {
		return errors.New("trusted Brimble administrative public key required")
	}
	if c.Version != Version || c.Image != "ubuntu-24.04" || c.AdminUser != Admin || (c.Role != "server" && c.Role != "worker") {
		return errors.New("unsupported managed OS baseline or role")
	}
	if len(c.Management) == 0 || len(c.Management) > 32 || len(c.API) > 128 || len(c.Edges) > 64 {
		return errors.New("baseline network sources missing or exceed bounds")
	}
	for _, group := range []struct {
		values     []string
		restricted bool
	}{{c.Management, true}, {c.API, false}, {c.Edges, false}} {
		for _, v := range group.values {
			p, err := netip.ParsePrefix(v)
			if err != nil || strings.ContainsAny(v, " \r\n\t") || group.restricted && p.Bits() == 0 {
				return errors.New("invalid/restricted baseline source CIDR")
			}
		}
	}
	return nil
}
func (e Engine) Load() (Config, error) {
	var c Config
	info, err := os.Lstat(e.path(ConfigPath))
	if err != nil {
		return c, err
	}
	if !info.Mode().IsRegular() || !fileOwner(info) || info.Mode().Perm()&0077 != 0 {
		return c, errors.New("managed baseline configuration must be a private regular file")
	}
	b, err := os.ReadFile(e.path(ConfigPath))
	if err != nil {
		return c, err
	}
	if len(b) > 32768 {
		return c, errors.New("baseline configuration too large")
	}
	d := json.NewDecoder(strings.NewReader(string(b)))
	d.DisallowUnknownFields()
	if err = d.Decode(&c); err != nil {
		return c, err
	}
	var extra any
	if err = d.Decode(&extra); err != io.EOF {
		return c, errors.New("baseline configuration has trailing data")
	}
	return c, Validate(c)
}
func (e Engine) checkOwned(p, content string) error {
	path := e.path(p)
	if s, err := os.Lstat(path); err == nil {
		if !s.Mode().IsRegular() || !fileOwner(s) {
			return fmt.Errorf("baseline refuses special file %s", p)
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		var record Record
		recordOwned := p == RecordPath && json.Unmarshal(b, &record) == nil && record.Owner == "brimble-node-os-baseline"
		if string(b) != content && !strings.HasPrefix(string(b), marker) && !strings.HasPrefix(string(b), "#!/bin/sh\n"+marker) && !recordOwned {
			return fmt.Errorf("unmanaged configuration conflicts at %s", p)
		}
	} else if !os.IsNotExist(err) {
		return err
	}

	return nil
}
func (e Engine) owned(p, content string, mode os.FileMode) error {
	if err := e.checkOwned(p, content); err != nil {
		return err
	}
	path := e.path(p)
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".baseline-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(f.Name()) }()
	if err = f.Chmod(mode); err == nil {
		_, err = f.WriteString(content)
	}
	if err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	if err = os.Rename(f.Name(), path); err != nil {
		return err
	}
	d, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer func() { _ = d.Close() }()
	return d.Sync()
}
func files() map[string]string {
	return map[string]string{
		"/etc/systemd/system/k3s.service.d/10-brimble-baseline.conf":       marker + "[Unit]\nRequires=brimble-node-baseline.service\nAfter=brimble-node-baseline.service\n",
		"/etc/systemd/system/k3s-agent.service.d/10-brimble-baseline.conf": marker + "[Unit]\nRequires=brimble-node-baseline.service\nAfter=brimble-node-baseline.service\n",

		"/etc/apt/apt.conf.d/99-brimble-node-maintenance":   marker + "APT::Periodic::Update-Package-Lists \"1\";\nAPT::Periodic::Unattended-Upgrade \"0\";\nUnattended-Upgrade::Automatic-Reboot \"false\";\n",
		"/etc/needrestart/conf.d/99-brimble-node.conf":      marker + "$nrconf{restart} = 'l';\n",
		"/usr/sbin/policy-rc.d":                             "#!/bin/sh\n" + marker + "exit 101\n",
		"/etc/modules-load.d/brimble-node.conf":             marker + "overlay\nbr_netfilter\nwireguard\n",
		"/etc/sysctl.d/90-brimble-node.conf":                marker + "net.ipv4.ip_forward = 1\n",
		"/etc/systemd/system/brimble-node-baseline.service": marker + "[Unit]\nDescription=Verify and restore Brimble node baseline network policy\nWants=network-online.target\nAfter=network-online.target\nBefore=brimble-node.service k3s.service k3s-agent.service\n[Service]\nType=oneshot\nExecStart=/usr/local/bin/brimble node baseline --boot\nRemainAfterExit=yes\n[Install]\nWantedBy=multi-user.target\n",
	}
}
func (e Engine) readRecord() (Record, error) {
	var r Record
	b, err := os.ReadFile(e.path(RecordPath))
	if err == nil {
		err = json.Unmarshal(b, &r)
		if err == nil && (r.Owner != "brimble-node-os-baseline" || r.Version != Version || len(r.Files) != len(files())+2 || len(r.ConfigHash) != 64) {
			err = errors.New("invalid baseline completion record")
		}
	}
	return r, err
}

func (e Engine) identity() (string, string, error) {
	id, version, err := e.osRelease()
	if err != nil {
		return "", "", err
	}
	if id != "ubuntu" || version != "24.04" {
		return "", "", errors.New("managed nodes require Ubuntu 24.04")
	}
	kernel, err := os.ReadFile(e.path("/proc/sys/kernel/osrelease"))
	if err != nil {
		return "", "", err
	}
	k := strings.TrimSpace(string(kernel))
	parts := strings.Split(k, ".")
	if len(parts) < 2 {
		return "", "", errors.New("unknown kernel")
	}
	minor, err := strconv.Atoi(parts[1])
	if err != nil || parts[0] != "6" || minor < 8 {
		return "", "", errors.New("managed kernel policy requires Ubuntu vendor kernel 6.8 or newer in the 6.x family")
	}
	if runtime.GOARCH != "amd64" && runtime.GOARCH != "arm64" {
		return "", "", errors.New("unsupported architecture")
	}
	instance, err := e.instanceID()
	if err != nil {
		return "", "", err
	}
	return k, instance, nil
}

func (e Engine) osRelease() (string, string, error) {
	data, err := os.ReadFile(e.path("/etc/os-release"))
	if err != nil {
		return "", "", err
	}
	var id, version string
	for line := range strings.SplitSeq(string(data), "\n") {
		key, value, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		switch key {
		case "ID":
			id = strings.Trim(value, "\"")
		case "VERSION_ID":
			version = strings.Trim(value, "\"")
		}
	}
	return id, version, nil
}

func (e Engine) instanceID() (string, error) {
	b, err := os.ReadFile(e.path("/run/cloud-init/instance-data.json"))
	var data struct {
		V1 struct {
			InstanceID string `json:"instance_id"`
		} `json:"v1"`
	}
	if err != nil || json.Unmarshal(b, &data) != nil || data.V1.InstanceID == "" || len(data.V1.InstanceID) > 512 {
		return "", errors.New("real cloud-init instance id required; do not fabricate metadata")
	}
	return data.V1.InstanceID, nil
}

func Firewall(c Config, ipv6 bool) []byte {
	lines := []string{
		"*filter",
		":BRIMBLE-HOST - [0:0]",
		"-F BRIMBLE-HOST",
		"-A BRIMBLE-HOST -i lo -j ACCEPT",
		"-A BRIMBLE-HOST -m conntrack --ctstate ESTABLISHED,RELATED -j ACCEPT",
	}
	if ipv6 {
		lines = append(lines, "-A BRIMBLE-HOST -p ipv6-icmp -j ACCEPT")
	} else {
		lines = append(lines, "-A BRIMBLE-HOST -p icmp -j ACCEPT")
	}
	// Preserve DHCP replies on provider-managed uplinks and IPv6 neighbor/router discovery above.
	if ipv6 {
		lines = append(lines, "-A BRIMBLE-HOST -p udp --sport 547 --dport 546 -j ACCEPT")
	} else {
		lines = append(lines, "-A BRIMBLE-HOST -p udp --sport 67 --dport 68 -j ACCEPT")
	}
	add := func(values []string, port string) {
		for _, source := range values {
			p, _ := netip.ParsePrefix(source)
			if p.Addr().Is6() == ipv6 {
				lines = append(lines, "-A BRIMBLE-HOST -s "+p.Masked().String()+" -p tcp --dport "+port+" -j ACCEPT")
			}
		}
	}

	add(c.Management, "22")
	lines = append(lines, "-A BRIMBLE-HOST -p tcp --dport 22 -j DROP")
	lines = append(lines, "-A BRIMBLE-HOST -p tcp --dport 10443 -j BRIMBLE-LB", "-A BRIMBLE-HOST -p tcp --dport 10443 -j DROP")
	// Existing WireGuard/Cilium chains and policy keep authority for cluster-internal traffic. FORWARD is untouched.
	for _, iface := range []string{"wg0", "cilium_+", "lxc+"} {
		lines = append(lines, "-A BRIMBLE-HOST -i "+iface+" -j RETURN")
	}
	// Public WireGuard speaks authenticated ciphertext only; provider rules retain their peer-source restrictions.
	lines = append(lines, "-A BRIMBLE-HOST -p udp --dport 51820 -j ACCEPT")
	if c.Role == "server" {
		add(c.API, "6443")
	}
	return []byte(strings.Join(append(lines, "-A BRIMBLE-HOST -j DROP", "COMMIT", ""), "\n"))
}
func (e Engine) firewall(ctx context.Context, c Config) error {
	families := []string{"iptables"}
	if _, err := os.Stat(e.path("/proc/net/if_inet6")); err == nil {
		families = append(families, "ip6tables")
	}
	for _, family := range families {

		// Reuse the existing node-Envoy source chain; never overwrite a live reconciler's rules.
		if _, err := e.run(ctx, family, "-w", "-n", "-L", "BRIMBLE-LB"); err != nil {
			if _, err = e.run(ctx, family, "-w", "-N", "BRIMBLE-LB"); err != nil {
				return err
			}
			for _, source := range c.Edges {
				prefix, _ := netip.ParsePrefix(source)
				if prefix.Addr().Is6() == (family == "ip6tables") {
					if _, err = e.run(ctx, family, "-w", "-A", "BRIMBLE-LB", "-s", prefix.Masked().String(), "-j", "ACCEPT"); err != nil {
						return err
					}
				}
			}
			if _, err = e.run(ctx, family, "-w", "-A", "BRIMBLE-LB", "-j", "DROP"); err != nil {
				return err
			}
		}
		path := e.path("/var/lib/brimble/os-baseline/" + family + ".rules")
		if err := os.WriteFile(path, Firewall(c, family == "ip6tables"), 0600); err != nil {
			return err
		}
		// Restore only our chain, then insert a single first-position INPUT jump. Existing policies and FORWARD survive.
		if _, err := e.run(ctx, family+"-restore", "--test", "--noflush", path); err != nil {
			return err
		}
		if _, err := e.run(ctx, family+"-restore", "-w", "--noflush", path); err != nil {
			return err
		}
		if _, err := e.run(ctx, family, "-w", "-C", "INPUT", "-j", "BRIMBLE-HOST"); err != nil {
			if _, err = e.run(ctx, family, "-w", "-I", "INPUT", "1", "-j", "BRIMBLE-HOST"); err != nil {
				return err
			}
		}
	}
	return nil
}
func (e Engine) boot(ctx context.Context, c Config) error {
	for _, m := range []string{"overlay", "br_netfilter", "wireguard"} {
		if _, err := e.run(ctx, "modprobe", m); err != nil {
			return err
		}
	}
	if _, err := e.run(ctx, "sysctl", "-p", e.path("/etc/sysctl.d/90-brimble-node.conf")); err != nil {
		return err
	}
	if _, err := e.run(ctx, "swapoff", "-a"); err != nil {
		return err
	}
	return e.firewall(ctx, c)
}
func (e Engine) Verify(ctx context.Context, c Config, boot bool) error {
	if err := Validate(c); err != nil {
		return err
	}
	_, instance, err := e.identity()
	if err != nil {
		return err
	}
	r, err := e.readRecord()
	if err != nil {
		return fmt.Errorf("baseline not applied: %w", err)
	}
	if r.InstanceID != instance {
		return errors.New("baseline completion record belongs to another instance")
	}
	b, _ := json.Marshal(c)
	if r.Version != Version || r.ConfigHash != hash(b) {
		return errors.New("baseline version/config changed; explicit migration required")
	}
	for p, want := range r.Files {
		b, err := os.ReadFile(e.path(p))
		if err != nil || hash(b) != want {
			return fmt.Errorf("baseline configuration drift at %s", p)
		}
	}
	// /run is temporary. Socket-activated SSH may not have created this directory yet on reboot.
	if boot {
		if err = os.MkdirAll(e.path("/run/sshd"), 0755); err != nil {
			return err
		}
	}
	if err = e.verifySSH(ctx, c); err != nil {
		return err
	}
	if boot {
		return e.boot(ctx, c)
	}
	return nil
}
func (e Engine) Apply(ctx context.Context, c Config) error {
	if err := os.MkdirAll(e.path("/var/lib/brimble/os-baseline"), 0700); err != nil {
		return err
	}
	stateInfo, err := os.Lstat(e.path("/var/lib/brimble/os-baseline"))
	if err != nil {
		return err
	}
	if !stateInfo.IsDir() || !fileOwner(stateInfo) || stateInfo.Mode().Perm()&0077 != 0 {
		return errors.New("baseline state directory must be private and owned by the service user")
	}
	release, err := claim(e.path("/var/lib/brimble/os-baseline/apply.lock"))
	if err != nil {
		return err
	}
	defer release()

	if err := Validate(c); err != nil {
		return err
	}
	kernel, instance, err := e.identity()
	if err != nil {
		return err
	}
	if _, err = e.readRecord(); err == nil {
		return e.Verify(ctx, c, false)
	} else if !os.IsNotExist(err) {
		return err
	}
	for _, unit := range []string{"k3s", "k3s-agent", "brimble-node"} {
		state, err := e.run(ctx, "systemctl", "show", unit+".service", "--property=ActiveState", "--value")
		if err != nil {
			return fmt.Errorf("cannot confirm %s is stopped: %w", unit, err)
		}
		switch strings.TrimSpace(state) {
		case "inactive", "failed":
		default:
			return errors.New("baseline migration requires a drained/stopped node; refusing live host changes")
		}
	}
	// Verify the cloud-init-created management account/key before restricting SSH.
	user, err := e.run(ctx, "getent", "passwd", Admin)
	if err != nil || !strings.HasPrefix(user, Admin+":") {
		return errors.New("management account " + Admin + " missing")
	}
	key := e.path("/home/" + Admin + "/.ssh/authorized_keys")
	keyInfo, keyErr := os.Lstat(key)
	if keyErr != nil {
		return keyErr
	}
	if !keyInfo.Mode().IsRegular() || keyInfo.Mode().Perm()&0022 != 0 {
		return errors.New("unsafe Brimble administrative key file")
	}
	keyData, readErr := os.ReadFile(key)
	if readErr != nil {
		return readErr
	}
	expectedKey := strings.Fields(c.AdminPublicKey)
	found := false
	for _, line := range strings.Split(string(keyData), "\n") {
		if strings.TrimSpace(line) == "" || strings.HasPrefix(strings.TrimSpace(line), "#") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 || fields[0] != expectedKey[0] || fields[1] != expectedKey[1] {
			return errors.New("management account contains an unexpected SSH key")
		}
		found = true
	}
	if !found {
		return errors.New("administrative key was not installed")
	}

	if err = os.MkdirAll(e.path("/var/lib/brimble/os-baseline"), 0700); err != nil {
		return err
	}
	owned := files()
	for p, data := range owned {
		if err = e.checkOwned(p, data); err != nil {
			return err
		}
	}
	sshPreview := marker + "Port 22\nPubkeyAuthentication yes\nAuthenticationMethods publickey\nAuthorizedKeysCommand none\nAuthorizedKeysFile .ssh/authorized_keys\nTrustedUserCAKeys none\nPasswordAuthentication no\nKbdInteractiveAuthentication no\nPermitRootLogin no\nAllowUsers " + Admin + "\n"
	if err = e.checkOwned("/etc/ssh/sshd_config.d/00-brimble-node.conf", sshPreview); err != nil {
		return err
	}

	for _, unit := range []string{"apt-daily-upgrade.timer", "apt-daily-upgrade.service"} {
		if _, err = e.run(ctx, "systemctl", "mask", unit); err != nil {
			return err
		}
	}
	if _, err = e.run(ctx, "systemctl", "stop", "apt-daily-upgrade.timer"); err != nil {
		return err
	}
	// Do not kill dpkg in the middle of a provider image's already-running upgrade.
	for attempt := 0; ; attempt++ {
		state, _ := e.run(ctx, "systemctl", "is-active", "apt-daily-upgrade.service")
		v := strings.TrimSpace(state)
		if v != "active" && v != "activating" && v != "deactivating" {
			break
		}
		if attempt >= 60 {
			return errors.New("wait for current automatic upgrade to finish before applying baseline")
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
	for p, s := range owned {
		mode := os.FileMode(0644)
		if p == "/usr/sbin/policy-rc.d" {
			mode = 0755
		}
		if err = e.owned(p, s, mode); err != nil {
			return err
		}
	}

	if _, err = e.run(ctx, "apt-get", "update"); err != nil {
		return err
	}
	if _, err = e.run(ctx, "apt-get", "-o", "DPkg::Lock::Timeout=120", "install", "-y", "--no-install-recommends", "ca-certificates", "curl", "tar", "iptables", "wireguard-tools", "chrony", "kmod", "e2fsprogs", "xfsprogs", "util-linux", "openssh-server", "sudo"); err != nil {
		return err
	}
	if _, err = e.run(ctx, "runuser", "-u", Admin, "--", "sudo", "-n", "true"); err != nil {
		return errors.New("management account " + Admin + " cannot obtain administrative access")
	}
	if _, err = e.run(ctx, "ssh-keygen", "-l", "-f", key); err != nil {
		return errors.New("management key missing or invalid")
	}
	// Handle only known desktop services; never guess that storage/network services are unnecessary.
	for _, unit := range []string{"avahi-daemon.service", "avahi-daemon.socket", "cups.service", "cups.socket"} {
		listed, _ := e.run(ctx, "systemctl", "list-unit-files", unit, "--no-legend")
		if strings.HasPrefix(strings.TrimSpace(listed), unit+" ") {
			if _, err = e.run(ctx, "systemctl", "disable", "--now", unit); err != nil {
				return err
			}
		}
	}
	_, _ = e.run(ctx, "systemctl", "disable", "--now", "systemd-timesyncd.service")
	if _, err = e.run(ctx, "systemctl", "enable", "--now", "chrony.service"); err != nil {
		return err
	}
	if _, err = e.run(ctx, "chronyc", "waitsync", "30", "0.1", "0", "2"); err != nil {
		return errors.New("clock has not synchronized")
	}
	sshPath := "/etc/ssh/sshd_config.d/00-brimble-node.conf"
	old, oldErr := os.ReadFile(e.path(sshPath))
	if oldErr != nil && !os.IsNotExist(oldErr) {
		return oldErr
	}
	ssh := marker + "Port 22\nPubkeyAuthentication yes\nAuthenticationMethods publickey\nAuthorizedKeysCommand none\nAuthorizedKeysFile .ssh/authorized_keys\nTrustedUserCAKeys none\nPasswordAuthentication no\nKbdInteractiveAuthentication no\nPermitRootLogin no\nAllowUsers " + Admin + "\n"
	if err = e.owned(sshPath, ssh, 0644); err != nil {
		return err
	}
	restoreSSH := func() {
		if oldErr == nil {
			_ = os.WriteFile(e.path(sshPath), old, 0644)
		} else {
			_ = os.Remove(e.path(sshPath))
		}
	}
	if err = os.MkdirAll(e.path("/run/sshd"), 0755); err != nil {
		restoreSSH()
		return err
	}
	if err = e.verifySSH(ctx, c); err != nil {
		restoreSSH()
		return err
	}
	owned[sshPath] = ssh
	if err = e.boot(ctx, c); err != nil {
		restoreSSH()
		return err
	}
	if _, err = e.run(ctx, "systemctl", "start", "ssh.service"); err != nil {
		restoreSSH()
		return err
	}
	if _, err = e.run(ctx, "systemctl", "reload", "ssh.service"); err != nil {
		restoreSSH()
		return err
	}
	if _, err = e.run(ctx, "systemctl", "daemon-reload"); err != nil {
		return err
	}
	if _, err = e.run(ctx, "systemctl", "enable", "brimble-node-baseline.service"); err != nil {
		return err
	}
	packageVersions, err := e.run(
		ctx,
		"dpkg-query",
		"-W",
		"-f=${Package}=${Version}\n",
		"cloud-init",
		"chrony",
		"iptables",
		"wireguard-tools",
		"openssh-server",
		"e2fsprogs",
		"xfsprogs",
		"sudo",
	)
	if err != nil {
		return err
	}
	r := Record{
		Owner:      "brimble-node-os-baseline",
		Packages:   packageVersions,
		Version:    Version,
		ConfigHash: "",
		Kernel:     kernel,
		InstanceID: instance,
		Files:      map[string]string{},
		AppliedAt:  time.Now().UTC(),
	}
	b, _ := json.Marshal(c)
	r.ConfigHash = hash(b)
	for p, s := range owned {
		r.Files[p] = hash([]byte(s))
	}
	r.Files["/home/"+Admin+"/.ssh/authorized_keys"] = hash(keyData)
	b, _ = json.Marshal(r)
	return e.owned(RecordPath, string(b), 0600)
}

func (e Engine) verifySSH(ctx context.Context, c Config) error {
	if _, err := e.run(ctx, "/usr/sbin/sshd", "-t"); err != nil {
		return err
	}
	addresses := []string{"127.0.0.1"}
	for _, source := range c.Management {
		prefix, _ := netip.ParsePrefix(source)
		addresses = append(addresses, prefix.Addr().String())
	}
	for _, address := range addresses {
		effective, err := e.run(ctx, "/usr/sbin/sshd", "-T", "-C", "user="+Admin+",host=localhost,addr="+address)
		if err != nil {
			return err
		}
		for _, setting := range []string{"passwordauthentication no", "kbdinteractiveauthentication no", "permitrootlogin no", "pubkeyauthentication yes", "authenticationmethods publickey", "authorizedkeyscommand none", "authorizedkeysfile .ssh/authorized_keys", "trustedusercakeys none", "allowusers " + Admin, "port 22"} {
			if !strings.Contains("\n"+effective+"\n", "\n"+setting+"\n") {
				return fmt.Errorf("effective sshd policy conflicts with %s", setting)
			}
		}
	}
	return nil
}
