package nodenetwork

import (
	"context"
	"encoding/base64"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/brimblehq/anarchy/internal/nodepb"
	"google.golang.org/grpc"
)

type call struct {
	name  string
	args  []string
	input string
}

func (c call) String() string { return strings.TrimSpace(c.name + " " + strings.Join(c.args, " ")) }

// machine fakes the commands a real host would run. hasInterface, hasWG and hasApt describe its starting state.
type machine struct {
	calls        []call
	hasInterface bool
	hasWG        bool
	hasApt       bool
}

func (m *machine) Run(_ context.Context, input []byte, name string, args ...string) ([]byte, error) {
	m.calls = append(m.calls, call{name: name, args: args, input: string(input)})
	switch {
	case name == "wg" && len(args) == 1 && args[0] == "--version":
		if !m.hasWG {
			return nil, errors.New("wg: not found")
		}
	case name == "apt-get":
		if !m.hasApt {
			return nil, errors.New("apt-get: not found")
		}
	case name == "env" && strings.Contains(strings.Join(args, " "), "install -y"):
		m.hasWG = true
	case name == "ip" && len(args) >= 2 && args[0] == "link" && args[1] == "show":
		if !m.hasInterface {
			return nil, errors.New("Device \"wg0\" does not exist.")
		}
	case name == "ip" && len(args) >= 2 && args[0] == "link" && args[1] == "add":
		m.hasInterface = true
	}
	return nil, nil
}

func (m *machine) commands() []string {
	out := make([]string, 0, len(m.calls))
	for _, c := range m.calls {
		out = append(out, c.String())
	}
	return out
}

type agent struct {
	config *nodepb.NetworkConfig
	err    error
}

func (a *agent) GetNetwork(context.Context, *nodepb.GetNetworkRequest, ...grpc.CallOption) (*nodepb.NetworkConfig, error) {
	return a.config, a.err
}

var peerKey = base64.StdEncoding.EncodeToString([]byte(strings.Repeat("p", 32)))

func config() *nodepb.NetworkConfig {
	return &nodepb.NetworkConfig{Enabled: true, Address: "100.96.0.2/16", ListenPort: 51820, Mtu: 1420, Peers: []*nodepb.WireGuardPeer{
		{PublicKey: peerKey, Endpoint: "203.0.113.10:51820", AllowedIps: []string{"100.96.0.1/32"}},
	}}
}

func newManager(t *testing.T, m *machine, a *agent) Manager {
	t.Helper()
	return Manager{Agent: a, Commands: m, Dir: t.TempDir()}
}

func TestKeyIsCreatedOnceAndOnlyThePublicHalfIsReturned(t *testing.T) {
	manager := newManager(t, &machine{}, &agent{})
	first, err := manager.Key()
	if err != nil {
		t.Fatal(err)
	}
	second, _ := manager.Key()
	if first != second || !base64Key.MatchString(first) {
		t.Fatalf("keys %q %q", first, second)
	}
	stored, _ := os.ReadFile(filepath.Join(manager.Dir, keyFile))
	if strings.TrimSpace(string(stored)) == first {
		t.Fatal("the public key was stored as the private key")
	}
}

func TestApplyCreatesTheInterfaceAndKeepsTheKeyOffTheCommandLine(t *testing.T) {
	m := &machine{hasWG: true}
	manager := newManager(t, m, &agent{})
	if err := manager.Apply(context.Background(), config()); err != nil {
		t.Fatal(err)
	}
	want := []string{
		"wg --version",
		"ip link show dev wg0",
		"ip link add dev wg0 type wireguard",
		"ip address replace 100.96.0.2/16 dev wg0",
		"wg syncconf wg0 /dev/stdin",
		"ip link set dev wg0 mtu 1420 up",
	}
	if got := m.commands(); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("commands:\n%s", strings.Join(got, "\n"))
	}
	stored, _ := os.ReadFile(filepath.Join(manager.Dir, keyFile))
	private := strings.TrimSpace(string(stored))
	conf := m.calls[4].input
	for _, line := range []string{"PrivateKey = " + private, "ListenPort = 51820", "PublicKey = " + peerKey, "Endpoint = 203.0.113.10:51820", "AllowedIPs = 100.96.0.1/32", "PersistentKeepalive = 25"} {
		if !strings.Contains(conf, line) {
			t.Fatalf("configuration lacks %q:\n%s", line, conf)
		}
	}
	for _, c := range m.calls {
		if strings.Contains(strings.Join(c.args, " "), private) {
			t.Fatalf("the private key reached a command line: %s", c)
		}
	}
}

func TestApplyInstallsWireGuardToolsWhenMissing(t *testing.T) {
	m := &machine{hasApt: true, hasInterface: true}
	if err := newManager(t, m, &agent{}).Apply(context.Background(), config()); err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(m.commands(), "\n")
	if !strings.Contains(joined, "env DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends wireguard-tools") {
		t.Fatalf("wireguard-tools was not installed:\n%s", joined)
	}
	m = &machine{}
	if err := newManager(t, m, &agent{}).Apply(context.Background(), config()); err == nil || !strings.Contains(err.Error(), "install the `wg` tool") {
		t.Fatalf("missing wg without apt: %v", err)
	}
}

func TestApplyRefusesConfigurationThatCouldInjectLines(t *testing.T) {
	for name, spoil := range map[string]func(*nodepb.NetworkConfig){
		"newline in endpoint": func(c *nodepb.NetworkConfig) { c.Peers[0].Endpoint = "203.0.113.10\nPostUp = rm -rf /:51820" },
		"bad peer key":        func(c *nodepb.NetworkConfig) { c.Peers[0].PublicKey = "not-a-key\nPrivateKey = x" },
		"bad allowed ip":      func(c *nodepb.NetworkConfig) { c.Peers[0].AllowedIps = []string{"0.0.0.0/0, ::/0\nPostUp = id"} },
		"no allowed ips":      func(c *nodepb.NetworkConfig) { c.Peers[0].AllowedIps = nil },
		"bad address":         func(c *nodepb.NetworkConfig) { c.Address = "100.96.0.2" },
		"port out of range":   func(c *nodepb.NetworkConfig) { c.ListenPort = 70000 },
		"mtu out of range":    func(c *nodepb.NetworkConfig) { c.Mtu = 100 },
	} {
		t.Run(name, func(t *testing.T) {
			m := &machine{hasWG: true}
			bad := config()
			spoil(bad)
			if err := newManager(t, m, &agent{}).Apply(context.Background(), bad); err == nil || len(m.calls) != 0 {
				t.Fatalf("err %v, commands %v", err, m.commands())
			}
		})
	}
}

func TestSyncAppliesOnlyChanges(t *testing.T) {
	m := &machine{hasWG: true, hasInterface: true}
	a := &agent{config: config()}
	manager := newManager(t, m, a)
	var applied string
	enabled, err := manager.Sync(context.Background(), &applied)
	if err != nil || !enabled || len(m.calls) == 0 {
		t.Fatalf("first sync: %v %v %d", enabled, err, len(m.calls))
	}
	m.calls = nil
	if _, err := manager.Sync(context.Background(), &applied); err != nil || len(m.calls) != 0 {
		t.Fatalf("an unchanged network was reapplied: %v", m.commands())
	}
	a.config.Peers = append(a.config.Peers, &nodepb.WireGuardPeer{PublicKey: peerKey, Endpoint: "203.0.113.11:51820", AllowedIps: []string{"100.96.0.3/32"}})
	if _, err := manager.Sync(context.Background(), &applied); err != nil || len(m.calls) == 0 {
		t.Fatalf("a new peer was not applied: %v", err)
	}
	a.config = &nodepb.NetworkConfig{}
	m.calls = nil
	if enabled, err := manager.Sync(context.Background(), &applied); enabled || err != nil || len(m.calls) != 0 {
		t.Fatalf("provider network: %v %v %v", enabled, err, m.commands())
	}
	a.err = errors.New("unavailable")
	if _, err := manager.Sync(context.Background(), &applied); err == nil {
		t.Fatal("a failed call was not reported")
	}
}

func TestUpRestoresTheSavedNetworkAndUnitRunsItBeforeK3s(t *testing.T) {
	m := &machine{hasWG: true, hasInterface: true}
	manager := newManager(t, m, &agent{})
	if err := manager.Up(context.Background()); err != nil || len(m.calls) != 0 {
		t.Fatalf("nothing saved yet: %v %v", err, m.commands())
	}
	if err := manager.Apply(context.Background(), config()); err != nil {
		t.Fatal(err)
	}
	m.calls = nil
	if err := manager.Up(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(m.commands(), "\n"), "ip address replace 100.96.0.2/16 dev wg0") {
		t.Fatalf("boot did not restore the address: %v", m.commands())
	}
	unit := filepath.Join(t.TempDir(), "brimble-wireguard.service")
	if err := manager.InstallUnit(context.Background(), unit, "/usr/local/bin/brimble"); err != nil {
		t.Fatal(err)
	}
	text, _ := os.ReadFile(unit)
	for _, line := range []string{"ExecStart=/usr/local/bin/brimble node wireguard-up", "Before=k3s.service k3s-agent.service", "WantedBy=multi-user.target"} {
		if !strings.Contains(string(text), line) {
			t.Fatalf("unit lacks %q:\n%s", line, text)
		}
	}
	if joined := strings.Join(m.commands(), "\n"); !strings.Contains(joined, "systemctl enable brimble-wireguard.service") {
		t.Fatalf("unit not enabled: %s", joined)
	}
}

func TestDefaultEndpointUsesThePrimaryAddress(t *testing.T) {
	endpoint, err := DefaultEndpoint()
	if err != nil {
		t.Skipf("no network route on this machine: %v", err)
	}
	if !strings.HasSuffix(endpoint, ":51820") {
		t.Fatalf("endpoint %q", endpoint)
	}
}
