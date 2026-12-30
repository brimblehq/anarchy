package nodenetwork

import (
	"context"
	"encoding/base64"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/brimblehq/anarchy/internal/nodepb"
	"google.golang.org/grpc"
)

type call struct {
	name  string
	args  []string
	input string
}

func (c call) String() string { return strings.TrimSpace(c.name + " " + strings.Join(c.args, " ")) }

// machine fakes the commands a real host would run. The has fields describe its starting state.
type machine struct {
	calls        []call
	hasInterface bool
	hasWG        bool
	hasIPTables  bool
	hasApt       bool
	// jumps are the INPUT rules already in place, by iptables binary and rule.
	jumps map[string]bool
	// What wg0 holds now, as the commands left it.
	up      bool
	address string
	peers   []string
}

// failing makes one command fail, as on a machine whose kernel can't create wg0.
type failing struct {
	*machine
	command string
}

func (f failing) Run(ctx context.Context, input []byte, name string, args ...string) ([]byte, error) {
	if strings.HasPrefix(call{name: name, args: args}.String(), f.command) {
		return nil, errors.New("Operation not supported")
	}
	return f.machine.Run(ctx, input, name, args...)
}

// jumpKey names an INPUT rule the same way for -C and -I.
func jumpKey(name string, args []string) string {
	var rule []string
	for _, arg := range args {
		if arg != "-w" && arg != "-C" && arg != "-I" && arg != "1" && arg != "2" {
			rule = append(rule, arg)
		}
	}
	return name + " " + strings.Join(rule, " ")
}

func (m *machine) Run(_ context.Context, input []byte, name string, args ...string) ([]byte, error) {
	m.calls = append(m.calls, call{name: name, args: args, input: string(input)})
	switch {
	case name == "wg" && len(args) == 1 && args[0] == "--version":
		if !m.hasWG {
			return nil, errors.New("wg: not found")
		}
	case name == "iptables-restore" && len(args) == 1 && args[0] == "--version":
		if !m.hasIPTables {
			return nil, errors.New("iptables-restore: not found")
		}
	case (name == "iptables" || name == "ip6tables") && slices.Contains(args, "-S"):
		if m.jumps[name+" INPUT -j BRIMBLE-HOST"] {
			return []byte("-P INPUT ACCEPT\n-A INPUT -j BRIMBLE-HOST\n"), nil
		}
		return []byte("-P INPUT ACCEPT\n"), nil
	case (name == "iptables" || name == "ip6tables") && slices.Contains(args, "-C"):
		if !m.jumps[jumpKey(name, args)] {
			return nil, errors.New("iptables: Bad rule")
		}
	case (name == "iptables" || name == "ip6tables") && slices.Contains(args, "-I"):
		if m.jumps == nil {
			m.jumps = map[string]bool{}
		}
		m.jumps[jumpKey(name, args)] = true
	case name == "apt-get":
		if !m.hasApt {
			return nil, errors.New("apt-get: not found")
		}
	case name == "env" && strings.Contains(strings.Join(args, " "), "install -y"):
		m.hasWG, m.hasIPTables = true, true
	case name == "ip" && slices.Contains(args, "show") || name == "wg" && len(args) > 0 && args[0] == "show":
		if !m.hasInterface {
			return nil, errors.New("Device \"wg0\" does not exist.")
		}
		return []byte(m.show(name, args)), nil
	case name == "ip" && len(args) >= 2 && args[0] == "link" && args[1] == "add":
		m.hasInterface, m.up, m.address, m.peers = true, false, "", nil
	case name == "ip" && len(args) >= 3 && args[0] == "address" && args[1] == "replace":
		m.address = args[2]
	case name == "ip" && len(args) >= 2 && args[0] == "link" && args[1] == "set":
		m.up = slices.Contains(args, "up")
	case name == "wg" && len(args) > 0 && args[0] == "syncconf":
		m.peers = nil
		for _, line := range strings.Split(string(input), "\n") {
			if key, ok := strings.CutPrefix(line, "PublicKey = "); ok {
				m.peers = append(m.peers, key)
			}
		}
	}
	return nil, nil
}

// show prints wg0 the way iproute2 and wg do.
func (m *machine) show(name string, args []string) string {
	switch {
	case name == "wg":
		return strings.Join(m.peers, "\n") + "\n"
	case slices.Contains(args, "address"):
		if m.address == "" {
			return ""
		}
		return "5: wg0    inet " + m.address + " scope global wg0\\       valid_lft forever preferred_lft forever\n"
	case m.up:
		return "5: wg0: <POINTOPOINT,NOARP,UP,LOWER_UP> mtu 1420 qdisc noqueue state UNKNOWN mode DEFAULT group default qlen 1000\\    link/none\n"
	default:
		return "5: wg0: <POINTOPOINT,NOARP> mtu 1420 qdisc noqueue state DOWN mode DEFAULT group default qlen 1000\\    link/none\n"
	}
}

// changes are the commands run since the last reset, without the ones that only read wg0.
func (m *machine) changes() []string {
	return slices.DeleteFunc(m.commands(), func(command string) bool {
		return slices.Contains([]string{"ip -o link show dev wg0", "ip -o -4 address show dev wg0", "wg show wg0 peers"}, command)
	})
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
	return &nodepb.NetworkConfig{
		Address: "100.96.0.2/16", ListenPort: 51820, Mtu: 1420,
		Peers:        []*nodepb.WireGuardPeer{{PublicKey: peerKey, Endpoint: "203.0.113.10:51820", AllowedIps: []string{"100.96.0.1/32"}}},
		AllowedPorts: []*nodepb.PortRange{{Protocol: "tcp", First: 6443, Last: 6443}, {Protocol: "udp", First: 8472, Last: 8472}},
	}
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
	withIPv6(t, true)
	m := &machine{hasWG: true, hasIPTables: true}
	manager := newManager(t, m, &agent{})
	if err := manager.Apply(context.Background(), config()); err != nil {
		t.Fatal(err)
	}
	want := []string{
		"wg --version",
		"iptables-restore --version",
		"ip link show dev wg0",
		"ip link add dev wg0 type wireguard",
		"ip address replace 100.96.0.2/16 dev wg0",
		// The firewall goes in before the peers: a peer that comes with a peer rule is never on wg0 without it.
		"iptables-restore -w --noflush",
		"iptables -w -C INPUT -i wg0 -j BRIMBLE-WG0",
		"iptables -w -C INPUT -j BRIMBLE-HOST",
		"iptables -w -I INPUT 1 -i wg0 -j BRIMBLE-WG0",
		"wg syncconf wg0 /dev/stdin",
		"ip link set dev wg0 mtu 1420 up",
		"iptables-restore -w --noflush",
		"iptables -w -C INPUT -p tcp --dport 10443 -j BRIMBLE-LB",
		"iptables -w -C INPUT -j BRIMBLE-HOST",
		"iptables -w -I INPUT 1 -p tcp --dport 10443 -j BRIMBLE-LB",
		"ip6tables-restore -w --noflush",
		"ip6tables -w -C INPUT -p tcp --dport 10443 -j BRIMBLE-LB",
		"ip6tables -w -C INPUT -j BRIMBLE-HOST",
		"ip6tables -w -I INPUT 1 -p tcp --dport 10443 -j BRIMBLE-LB",
	}
	if got := m.commands(); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("commands:\n%s", strings.Join(got, "\n"))
	}
	// The wg0 firewall (the first restore) drops the Brimble machine block of this node's network.
	for _, c := range m.calls {
		if c.name == "iptables-restore" && len(c.args) > 0 && c.args[0] == "-w" {
			if !strings.Contains(c.input, "-A BRIMBLE-WG0 -s 100.96.255.240/28 -j DROP") {
				t.Fatalf("the wg0 firewall lacks the Brimble machine block:\n%s", c.input)
			}
			break
		}
	}
	stored, _ := os.ReadFile(filepath.Join(manager.Dir, keyFile))
	private := strings.TrimSpace(string(stored))
	var conf string
	for _, c := range m.calls {
		if c.name == "wg" && len(c.args) > 0 && c.args[0] == "syncconf" {
			conf = c.input
		}
	}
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
	if !strings.Contains(joined, "env DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends wireguard-tools iptables") {
		t.Fatalf("wireguard-tools and iptables were not installed:\n%s", joined)
	}
	m = &machine{hasApt: true, hasInterface: true, hasWG: true}
	if err := newManager(t, m, &agent{}).Apply(context.Background(), config()); err != nil {
		t.Fatal(err)
	}
	if joined := strings.Join(m.commands(), "\n"); !strings.Contains(joined, "--no-install-recommends iptables\n") {
		t.Fatalf("only the missing package should be installed:\n%s", joined)
	}
	m = &machine{}
	if err := newManager(t, m, &agent{}).Apply(context.Background(), config()); err == nil ||
		!strings.Contains(err.Error(), "wireguard-tools and iptables not installed") {
		t.Fatalf("missing tools without apt: %v", err)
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
		"protocol injection":  func(c *nodepb.NetworkConfig) { c.AllowedPorts[0].Protocol = "tcp -j ACCEPT\n-A INPUT" },
		"icmp port range":     func(c *nodepb.NetworkConfig) { c.AllowedPorts[0].Protocol = "icmp" },
		"reversed ports":      func(c *nodepb.NetworkConfig) { c.AllowedPorts[0].First, c.AllowedPorts[0].Last = 9000, 8000 },
		"port zero":           func(c *nodepb.NetworkConfig) { c.AllowedPorts[0].First = 0 },
	} {
		t.Run(name, func(t *testing.T) {
			m := &machine{hasWG: true, hasIPTables: true}
			bad := config()
			spoil(bad)
			if err := newManager(t, m, &agent{}).Apply(context.Background(), bad); err == nil || len(m.calls) != 0 {
				t.Fatalf("err %v, commands %v", err, m.commands())
			}
		})
	}
}

func TestSyncAppliesOnlyChanges(t *testing.T) {
	m := &machine{hasWG: true, hasIPTables: true, hasInterface: true}
	a := &agent{config: config()}
	manager := newManager(t, m, a)
	var applied string
	if err := manager.Sync(context.Background(), &applied); err != nil || len(m.calls) == 0 {
		t.Fatalf("first sync: %v %d", err, len(m.calls))
	}
	m.calls = nil
	if err := manager.Sync(context.Background(), &applied); err != nil || len(m.changes()) != 0 {
		t.Fatalf("a healthy interface was not left alone: %v %v", err, m.changes())
	}
	if len(m.calls) == 0 {
		t.Fatal("the interface was not checked")
	}
	a.config.Peers = append(a.config.Peers, &nodepb.WireGuardPeer{PublicKey: peerKey, Endpoint: "203.0.113.11:51820", AllowedIps: []string{"100.96.0.3/32"}})
	if err := manager.Sync(context.Background(), &applied); err != nil || len(m.calls) == 0 {
		t.Fatalf("a new peer was not applied: %v", err)
	}
	a.config = &nodepb.NetworkConfig{}
	m.calls = nil
	if err := manager.Sync(context.Background(), &applied); err == nil || len(m.calls) != 0 {
		t.Fatalf("an empty network was applied: %v %v", err, m.commands())
	}
	a.err = errors.New("unavailable")
	if err := manager.Sync(context.Background(), &applied); err == nil {
		t.Fatal("a failed call was not reported")
	}
}

// The cluster service keeps sending the same network, so only looking at wg0 itself shows that it is gone or broken.
func TestSyncRepairsWG0WhenTheNetworkIsUnchanged(t *testing.T) {
	for name, spoil := range map[string]func(*machine){
		"missing":        func(m *machine) { m.hasInterface = false },
		"down":           func(m *machine) { m.up = false },
		"no address":     func(m *machine) { m.address = "" },
		"wrong address":  func(m *machine) { m.address = "100.96.0.9/16" },
		"no peers":       func(m *machine) { m.peers = nil },
		"different peer": func(m *machine) { m.peers = []string{hubKey} },
		"one too many":   func(m *machine) { m.peers = append(m.peers, hubKey) },
	} {
		t.Run(name, func(t *testing.T) {
			m := &machine{hasWG: true, hasIPTables: true}
			manager := newManager(t, m, &agent{config: config()})
			var applied string
			if err := manager.Sync(context.Background(), &applied); err != nil {
				t.Fatal(err)
			}
			spoil(m)
			m.calls = nil
			if err := manager.Sync(context.Background(), &applied); err != nil {
				t.Fatal(err)
			}
			if !m.hasInterface || !m.up || m.address != "100.96.0.2/16" || !slices.Equal(m.peers, []string{peerKey}) {
				t.Fatalf("wg0 was not repaired: exists %v, up %v, address %q, peers %v", m.hasInterface, m.up, m.address, m.peers)
			}
			if created := slices.Contains(m.commands(), "ip link add dev wg0 type wireguard"); created != (name == "missing") {
				t.Fatalf("wg0 created: %v\n%s", created, strings.Join(m.commands(), "\n"))
			}
			m.calls = nil
			if err := manager.Sync(context.Background(), &applied); err != nil || len(m.changes()) != 0 {
				t.Fatalf("a repaired interface was changed again: %v %v", err, m.changes())
			}
		})
	}
}

// A network is only confirmed while it is really on wg0: a repair that fails is reported, not confirmed, and retried.
func TestSyncDoesNotConfirmAFailedRepair(t *testing.T) {
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	m := &machine{hasWG: true, hasIPTables: true}
	manager := newManager(t, m, &agent{config: config()})
	manager.Now = func() time.Time { return now }
	var applied string
	if err := manager.Sync(context.Background(), &applied); err != nil {
		t.Fatal(err)
	}
	confirmed := now
	m.hasInterface = false
	now = now.Add(2 * confirmEvery)
	manager.Commands = failing{machine: m, command: "ip link add"}
	if err := manager.Sync(context.Background(), &applied); err == nil {
		t.Fatal("a failed repair was not reported")
	}
	if at, ok := manager.confirmedAt(); !ok || !at.Equal(confirmed) {
		t.Fatalf("a failed repair moved the confirmation to %v", at)
	}
	manager.Commands = m
	if err := manager.Sync(context.Background(), &applied); err != nil || !m.up {
		t.Fatalf("the repair was not tried again: %v", err)
	}
	if at, _ := manager.confirmedAt(); !at.Equal(now) {
		t.Fatalf("a finished repair was not confirmed: %v", at)
	}
}

func TestLinkUpReadsTheFlagsAndNotTheState(t *testing.T) {
	for link, want := range map[string]bool{
		"5: wg0: <POINTOPOINT,NOARP,UP,LOWER_UP> mtu 1420 state UNKNOWN": true,
		"5: wg0: <POINTOPOINT,NOARP> mtu 1420 state DOWN":                false,
		"5: wg0: <POINTOPOINT,NOARP,LOWER_UP> mtu 1420 state UP":         false,
		"": false,
	} {
		if linkUp(link) != want {
			t.Errorf("linkUp(%q) = %v", link, !want)
		}
	}
}

func TestUpRestoresTheSavedNetworkAndUnitRunsItBeforeK3s(t *testing.T) {
	m := &machine{hasWG: true, hasIPTables: true, hasInterface: true}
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

func TestManagedHostGuardRemainsBeforeWireGuardJump(t *testing.T) {
	host := &machine{jumps: map[string]bool{"iptables INPUT -j BRIMBLE-HOST": true}}
	manager := Manager{Commands: host}
	if err := manager.ensureJump(context.Background(), "iptables", "-i", "wg0", "-j", Chain); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, c := range host.calls {
		if c.String() == "iptables -w -I INPUT 2 -i wg0 -j "+Chain {
			found = true
		}
	}
	if !found {
		t.Fatal("node network jump bypassed the managed host SSH guard")
	}
}
