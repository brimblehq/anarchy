package nodeinstall

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

type probeSimulator struct {
	files        map[string]string
	commands     map[string]string
	dials        []string
	blocked      string
	osName, arch string
	uid, cpus    int
	commandsSeen []string
}

func healthyProbe() *probeSimulator {
	return &probeSimulator{osName: "linux", arch: "amd64", uid: 0, cpus: 2,
		files: map[string]string{
			"/etc/os-release":                    "ID=ubuntu\nVERSION_ID=\"24.04\"",
			"/proc/meminfo":                      "MemTotal: 4194304 kB",
			"/run/cloud-init/instance-data.json": `{"v1":{"instance_id":"machine-1"}}`,
			"/proc/cpuinfo":                      "flags: vmx svm ",
		},
		commands: map[string]string{
			"uname -r":                       "6.8.0-generic",
			"systemctl --version":            "systemd 255",
			"hostname":                       "node-1",
			"df --output=avail -B1 /var/lib": "Avail\n21474836480",
			"timedatectl show --property=NTPSynchronized --value": "yes",
			"ss -Hltn":         "",
			"test -c /dev/kvm": "",
		}}
}
func (p *probeSimulator) ReadFile(path string) ([]byte, error) {
	value, ok := p.files[path]
	if !ok {
		return nil, errors.New("not found")
	}
	return []byte(value), nil
}
func (p *probeSimulator) Exists(path string) bool { _, ok := p.files[path]; return ok }
func (p *probeSimulator) Run(_ context.Context, name string, args ...string) (string, error) {
	key := strings.TrimSpace(name + " " + strings.Join(args, " "))
	p.commandsSeen = append(p.commandsSeen, key)
	value, ok := p.commands[key]
	if !ok {
		return "", errors.New("unavailable")
	}
	return value, nil
}
func (p *probeSimulator) Dial(_ context.Context, address string) error {
	p.dials = append(p.dials, address)
	if address == p.blocked {
		return errors.New("blocked")
	}
	return nil
}
func (p *probeSimulator) Platform() (string, string, int, int) {
	return p.osName, p.arch, p.uid, p.cpus
}
func checkOptions() Options {
	return Options{Role: Server, ServiceAddress: "nodes.example.com:443", RequireInstanceData: true, RequireVirtualization: true}
}

func TestPreflightHealthyAndEveryFailure(t *testing.T) {
	cases := []struct {
		name      string
		breakHost func(*probeSimulator)
	}{
		{"root", func(p *probeSimulator) { p.uid = 1000 }},
		{"platform", func(p *probeSimulator) { p.arch = "riscv64" }},
		{"operating-system", func(p *probeSimulator) { p.files["/etc/os-release"] = "ID=debian\nVERSION_ID=12" }},
		{"kernel", func(p *probeSimulator) { p.commands["uname -r"] = "5.4.0" }},
		{"systemd", func(p *probeSimulator) { delete(p.commands, "systemctl --version") }},
		{"hostname", func(p *probeSimulator) { p.commands["hostname"] = "localhost" }},
		{"cpu", func(p *probeSimulator) { p.cpus = 1 }},
		{"memory", func(p *probeSimulator) { p.files["/proc/meminfo"] = "MemTotal: 500000 kB" }},
		{"disk", func(p *probeSimulator) { p.commands["df --output=avail -B1 /var/lib"] = "Avail\n1024" }},
		{"clock", func(p *probeSimulator) { p.commands["timedatectl show --property=NTPSynchronized --value"] = "no" }},
		{"conflicts", func(p *probeSimulator) { p.commands["systemctl is-active --quiet docker"] = "" }},
		{"ports", func(p *probeSimulator) { p.commands["ss -Hltn"] = "LISTEN 0 128 [::]:6443 [::]:*" }},
		{"instance-data", func(p *probeSimulator) { p.files["/run/cloud-init/instance-data.json"] = `{"v1":{}}` }},
		{"virtualization", func(p *probeSimulator) { p.files["/proc/cpuinfo"] = "flags: sse2 " }},
		{"reachability:nodes.example.com:443", func(p *probeSimulator) { p.blocked = "nodes.example.com:443" }},
	}
	result, err := Preflight(context.Background(), healthyProbe(), checkOptions())
	if err != nil || !result.Passed() {
		t.Fatalf("healthy preflight: %+v %v", result, err)
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			host := healthyProbe()
			test.breakHost(host)
			result, err := Preflight(context.Background(), host, checkOptions())
			if err != nil {
				t.Fatal(err)
			}
			found := false
			for _, check := range result.Checks {
				if check.Name == test.name && !check.Passed {
					found = true
				}
			}
			if !found || result.Passed() {
				t.Fatalf("failure hidden: %+v", result)
			}
			for _, command := range host.commandsSeen {
				for _, mutation := range []string{" start ", " restart ", " install ", " enable ", " daemon-reload"} {
					if strings.Contains(" "+command+" ", mutation) {
						t.Fatalf("preflight changed host: %s", command)
					}
				}
			}
		})
	}
}

func TestRoleThresholdsAndFirstServerDoesNotProbeAbsentAPI(t *testing.T) {
	host := healthyProbe()
	host.cpus = 1
	host.files["/proc/meminfo"] = "MemTotal: 1048576 kB"
	options := checkOptions()
	options.Role = Worker
	result, err := Preflight(context.Background(), host, options)
	if err != nil || !result.Passed() {
		t.Fatalf("worker threshold: %+v %v", result, err)
	}
	for _, address := range host.dials {
		if strings.HasSuffix(address, ":6443") {
			t.Fatal("first server must not require an existing API")
		}
	}
	options.JoinURL = "https://10.0.0.2:6443"
	host.blocked = "10.0.0.2:6443"
	result, err = Preflight(context.Background(), host, options)
	if err != nil || result.Passed() {
		t.Fatalf("joining node ignored unreachable API: %+v %v", result, err)
	}
}

func TestOwnedRerunDoesNotHideDockerOrWrongRole(t *testing.T) {
	host := healthyProbe()
	host.files["/usr/local/bin/k3s"] = "binary"
	host.files["/etc/systemd/system/k3s.service"] = "Description=installed by Brimble\nExecStart=/usr/local/bin/k3s server\n"
	host.commands["systemctl is-active --quiet k3s"] = ""
	host.commands["ss -Hltn"] = "LISTEN 0 128 *:6443 *:*"
	result, err := Preflight(context.Background(), host, checkOptions())
	if err != nil || !result.Passed() {
		t.Fatalf("owned rerun: %+v %v", result, err)
	}
	host.commands["systemctl is-active --quiet docker"] = ""
	result, _ = Preflight(context.Background(), host, checkOptions())
	if result.Passed() {
		t.Fatal("our k3s hid conflicting Docker")
	}
	delete(host.commands, "systemctl is-active --quiet docker")
	options := checkOptions()
	options.Role = Worker
	result, _ = Preflight(context.Background(), host, options)
	if result.Passed() {
		t.Fatal("server changed into worker")
	}
}

func TestInvalidOptionsDoNotProbeAndBYOWarns(t *testing.T) {
	for _, options := range []Options{{Role: "wrong", ServiceAddress: "node:443"}, {Role: Server, ServiceAddress: "http://node"}, {Role: Server, ServiceAddress: "node:443", JoinURL: "http://node:6443"}} {
		host := healthyProbe()
		if _, err := Preflight(context.Background(), host, options); err == nil || len(host.commandsSeen) > 0 || len(host.dials) > 0 {
			t.Fatal("invalid options reached host")
		}
	}
	host := healthyProbe()
	delete(host.files, "/run/cloud-init/instance-data.json")
	options := checkOptions()
	options.RequireInstanceData = false
	result, err := Preflight(context.Background(), host, options)
	if err != nil || !result.Passed() {
		t.Fatalf("BYO should warn about instance id: %+v %v", result, err)
	}
}

// syncingProbe reports the clock as not synchronised for the first few checks, like a machine seconds after boot.
type syncingProbe struct {
	*probeSimulator
	notYet int
}

func (p *syncingProbe) Run(ctx context.Context, name string, args ...string) (string, error) {
	if name == "timedatectl" && p.notYet > 0 {
		p.notYet--
		return "no", nil
	}
	return p.probeSimulator.Run(ctx, name, args...)
}

func TestPreflightWaitsForClockSync(t *testing.T) {
	probe := &syncingProbe{probeSimulator: healthyProbe(), notYet: 1}
	result, err := Preflight(context.Background(), probe, Options{Role: Server, ServiceAddress: "10.0.0.1:7443", ClockWait: 10 * time.Second})
	if err != nil || !result.Passed() {
		t.Fatalf("expected the clock to pass once synced, got %v %v", result.Failures(), err)
	}
	probe = &syncingProbe{probeSimulator: healthyProbe(), notYet: 100}
	result, _ = Preflight(context.Background(), probe, Options{Role: Server, ServiceAddress: "10.0.0.1:7443", ClockWait: 3 * time.Second})
	if result.Passed() {
		t.Fatal("a clock that never syncs must still fail after the wait")
	}
}
