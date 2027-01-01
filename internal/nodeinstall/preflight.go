// Package nodeinstall checks and configures a machine from its assigned node role.
package nodeinstall

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	// DefaultClockWait covers a machine that registers seconds after boot, before NTP first syncs.
	DefaultClockWait  = 2 * time.Minute
	clockPollInterval = 2 * time.Second
)

type Role string

const (
	Server Role = "server"
	Worker Role = "worker"
)

type Check struct {
	Name    string `json:"name"`
	Passed  bool   `json:"passed"`
	Warning bool   `json:"warning,omitempty"`
	Detail  string `json:"detail"`
}
type Result struct {
	Checks []Check `json:"checks"`
}

func (r Result) Passed() bool {
	for _, check := range r.Checks {
		if !check.Passed && !check.Warning {
			return false
		}
	}
	return true
}
func (r Result) Failures() []string {
	var failures []string
	for _, check := range r.Checks {
		if !check.Passed && !check.Warning {
			failures = append(failures, check.Name+": "+check.Detail)
		}
	}
	return failures
}

// Warnings are the failed checks that don't stop the agent. A machine without cloud-init data is normal for customers'
// own machines, so that one stays out.
func (r Result) Warnings() []string {
	var warnings []string
	for _, check := range r.Checks {
		if check.Warning && check.Name != "instance-data" {
			warnings = append(warnings, check.Name+": "+check.Detail)
		}
	}
	return warnings
}

type Options struct {
	Role                  Role
	ServiceAddress        string
	JoinURL               string
	RequireInstanceData   bool
	MirrorEnabled         bool
	RequireVirtualization bool
	// WireGuardPublicKey and WireGuardEndpoint join the cluster's WireGuard network (bring-your-own machines).
	WireGuardPublicKey string
	WireGuardEndpoint  string
	ClockWait          time.Duration
}

// Probe intentionally has no mutation methods. Check-only and failed preflight never install or repair anything.
type Probe interface {
	ReadFile(string) ([]byte, error)
	Exists(string) bool
	Run(context.Context, string, ...string) (string, error)
	Dial(context.Context, string) error
	Platform() (osName, arch string, uid, cpus int)
}

var validHostname = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?(\.[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?)*$`)

// waitForClock reports whether the clock is synchronised, checking at least once and then until wait is over. The last
// check ends with the wait too, so a slow one can't outlast it.
func waitForClock(ctx context.Context, host Probe, wait time.Duration) bool {
	synced := func(ctx context.Context) bool {
		value, err := host.Run(ctx, "timedatectl", "show", "--property=NTPSynchronized", "--value")
		return err == nil && strings.TrimSpace(value) == "yes"
	}
	if synced(ctx) {
		return true
	}
	waitCtx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	ticker := time.NewTicker(clockPollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-waitCtx.Done():
			return false
		case <-ticker.C:
			if synced(waitCtx) {
				return true
			}
		}
	}
}

func Preflight(ctx context.Context, host Probe, options Options) (Result, error) {
	if options.Role != Server && options.Role != Worker {
		return Result{}, fmt.Errorf("role must be server or worker")
	}
	serviceHost, servicePort, splitErr := net.SplitHostPort(options.ServiceAddress)
	portNumber, portErr := strconv.Atoi(servicePort)
	if splitErr != nil || portErr != nil || serviceHost == "" || strings.ContainsAny(serviceHost, "/?#") || portNumber < 1 || portNumber > 65535 {
		return Result{}, fmt.Errorf("node service address must be host:port")
	}
	var joinAddress string
	if options.JoinURL != "" {
		u, err := url.Parse(options.JoinURL)
		if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
			return Result{}, fmt.Errorf("join URL must be an HTTPS cluster endpoint")
		}
		port := u.Port()
		if port == "" {
			port = "443"
		}
		joinAddress = net.JoinHostPort(u.Hostname(), port)
	}
	result := Result{}
	add := func(name string, pass bool, detail string) {
		result.Checks = append(result.Checks, Check{Name: name, Passed: pass, Detail: detail})
	}
	osName, arch, uid, cpus := host.Platform()
	add("root", uid == 0, "run as root (sudo)")
	add("platform", osName == "linux" && (arch == "amd64" || arch == "arm64"), "Linux amd64 or arm64 is required")
	data, err := host.ReadFile("/etc/os-release")
	release := parseProperties(string(data))
	add(
		"operating-system",
		err == nil && release["ID"] == "ubuntu" && (release["VERSION_ID"] == "22.04" || release["VERSION_ID"] == "24.04"),
		"use Ubuntu 22.04 or 24.04",
	)
	kernel, err := host.Run(ctx, "uname", "-r")
	parts := strings.Split(strings.TrimSpace(kernel), ".")
	major, minor := 0, 0
	if len(parts) >= 2 {
		major, _ = strconv.Atoi(parts[0])
		minor, _ = strconv.Atoi(parts[1])
	}
	add("kernel", err == nil && (major > 5 || major == 5 && minor >= 10), "Cilium requires kernel 5.10 or newer")
	_, err = host.Run(ctx, "systemctl", "--version")
	add("systemd", err == nil, "systemd must be installed")
	name, err := host.Run(ctx, "hostname")
	name = strings.ToLower(strings.TrimSpace(name))
	add(
		"hostname",
		err == nil && len(name) <= 253 && validHostname.MatchString(name) && name != "localhost" && !strings.HasPrefix(name, "localhost.") &&
			!strings.Contains(name, ".."),
		"set a unique DNS-compatible hostname before joining",
	)
	minimumCPU, minimumMemory := 1, uint64(900*1024*1024)
	if options.Role == Server {
		minimumCPU, minimumMemory = 2, 1900*1024*1024
	}
	unit := "k3s"
	if options.Role == Worker {
		unit = "k3s-agent"
	}
	unitData, unitErr := host.ReadFile("/etc/systemd/system/" + unit + ".service")
	ours := unitErr == nil && strings.Contains(string(unitData), "installed by Brimble") &&
		strings.Contains(string(unitData), "ExecStart=/usr/local/bin/k3s "+map[Role]string{Server: "server", Worker: "agent"}[options.Role])
	var intent InstallRecord
	intentData, intentErr := host.ReadFile(IntentPath)
	intentOK := intentErr == nil && json.Unmarshal(intentData, &intent) == nil && intent.Owner == "brimble-node-installer-v1" && intent.Role == options.Role
	// The unit is written after every download is in place, so from then on the disk, clock and download checks only
	// warn. The agent runs them at every start, and must also start on a node that works but is short of disk.
	installed := ours && intentOK
	addInstallOnly := func(name string, pass bool, detail string) {
		add(name, pass, detail)
		result.Checks[len(result.Checks)-1].Warning = installed && !pass
	}
	clockWait := options.ClockWait
	if installed {
		clockWait = 0
	}
	add("cpu", cpus >= minimumCPU, fmt.Sprintf("role %s requires at least %d CPUs", options.Role, minimumCPU))
	data, err = host.ReadFile("/proc/meminfo")
	memory := uint64(0)
	for line := range strings.SplitSeq(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 2 && fields[0] == "MemTotal:" {
			value, parseErr := strconv.ParseUint(fields[1], 10, 64)
			if parseErr == nil {
				memory = value * 1024
			}
			break
		}
	}
	add("memory", err == nil && memory >= minimumMemory, fmt.Sprintf("role %s requires at least %d MiB RAM", options.Role, minimumMemory/(1024*1024)))
	disk, err := host.Run(ctx, "df", "--output=avail", "-B1", "/var/lib")
	fields := strings.Fields(disk)
	free := uint64(0)
	if len(fields) > 0 {
		free, _ = strconv.ParseUint(fields[len(fields)-1], 10, 64)
	}
	addInstallOnly("disk", err == nil && free >= 10*1024*1024*1024, "at least 10 GiB must be free in /var/lib")
	synced := waitForClock(ctx, host, clockWait)
	if !synced && ctx.Err() != nil {
		return Result{}, ctx.Err()
	}
	addInstallOnly("clock", synced, "enable NTP/chrony and wait for clock synchronisation")
	if host.Exists(IntentPath) {
		add("install-record", intentOK, "the existing install record must belong to this Brimble node role")
	}
	var conflicts []string
	for _, service := range []string{"docker", "containerd", "kubelet", "rke2-server", "rke2-agent", "microk8s", "k3s", "k3s-agent"} {
		if ours && service == unit {
			continue
		}
		if _, err := host.Run(ctx, "systemctl", "is-active", "--quiet", service); err == nil {
			conflicts = append(conflicts, service)
		}
	}
	if host.Exists("/usr/local/bin/k3s") && !ours && !intentOK {
		conflicts = append(conflicts, "unmanaged k3s binary")
	}
	add("conflicts", len(conflicts) == 0, "remove conflicting runtimes/installations: "+strings.Join(conflicts, ", "))
	ports := []int{10250, 4240}
	if options.Role == Server {
		ports = []int{6443, 2379, 2380, 2381, 10250, 10257, 10259, 4240}
	}
	if !ours {
		listening, err := host.Run(ctx, "ss", "-Hltn")
		var busy []string
		for line := range strings.SplitSeq(listening, "\n") {
			f := strings.Fields(line)
			if len(f) < 4 {
				continue
			}
			local := f[3]
			for _, port := range ports {
				if strings.HasSuffix(local, ":"+strconv.Itoa(port)) {
					busy = append(busy, strconv.Itoa(port))
				}
			}
		}
		add("ports", err == nil && len(busy) == 0, "required ports must be free; busy: "+strings.Join(busy, ", "))
	} else {
		add("ports", true, "existing Brimble installation owns this role's ports")
	}
	data, err = host.ReadFile("/run/cloud-init/instance-data.json")
	var instance struct {
		V1 struct {
			InstanceID string `json:"instance_id"`
		} `json:"v1"`
	}
	instanceOK := err == nil && json.Unmarshal(data, &instance) == nil && strings.TrimSpace(instance.V1.InstanceID) != ""
	add("instance-data", instanceOK, "provisioned nodes need a cloud-init instance id for their storage driver")
	if !options.RequireInstanceData {
		result.Checks[len(result.Checks)-1].Warning = !instanceOK
	}
	if options.RequireVirtualization {
		data, err := host.ReadFile("/proc/cpuinfo")
		flags := " " + strings.ReplaceAll(string(data), "\n", " ") + " "
		capable := err == nil && (strings.Contains(flags, " vmx ") || strings.Contains(flags, " svm "))
		if arch == "arm64" {
			_, err = host.Run(ctx, "test", "-c", "/dev/kvm")
			capable = err == nil
		}
		add("virtualization", capable, "enable hardware virtualization; on ARM dedicated hosts expose /dev/kvm")
	}
	checkAddress := func(address string, advisory bool) {
		detail := "allow outbound TCP to " + address + " (check DNS, routes and firewall)"
		err := host.Dial(ctx, address)
		if err != nil {
			detail += ": " + err.Error()
		}
		add("reachability:"+address, err == nil, detail)
		result.Checks[len(result.Checks)-1].Warning = advisory && err != nil
	}
	checkAddress(options.ServiceAddress, installed)
	if joinAddress != "" {
		checkAddress(joinAddress, installed)
	}
	for _, address := range []string{
		"github.com:443",
		"objects.githubusercontent.com:443",
		"helm.cilium.io:443",
		"quay.io:443",
		"registry.k8s.io:443",
	} {
		checkAddress(address, installed || options.MirrorEnabled)
	}
	return result, nil
}

func parseProperties(text string) map[string]string {
	values := map[string]string{}
	for line := range strings.SplitSeq(text, "\n") {
		key, value, ok := strings.Cut(strings.TrimSpace(line), "=")
		if ok {
			values[key] = strings.Trim(value, "\"'")
		}
	}
	return values
}
