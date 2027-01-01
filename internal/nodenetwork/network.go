// Package nodenetwork puts a machine on its cluster's Brimble-managed WireGuard network.
//
// The machine generates its own key; only the public half leaves it. The cluster service assigns the private address
// and the peer list (NodeAgent/GetNetwork). The interface is managed with iproute2 and wireguard-tools, and the
// configuration, which holds the private key, reaches `wg` on stdin, never on a command line.
package nodenetwork

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/brimblehq/anarchy/internal/nodepb"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

const (
	Dir           = "/etc/brimble/wireguard"
	Interface     = "wg0"
	DefaultPort   = 51820
	UnitPath      = "/etc/systemd/system/brimble-wireguard.service"
	keyFile       = "private.key"
	stateFile     = "network.json"
	pendingFile   = "network-pending.json" // Exists only while a network is being applied, or after that failed.
	defaultPoll   = 15 * time.Second
	callTimeout   = 10 * time.Second
	commandLimit  = 5 * time.Minute
	keepaliveSecs = 25
)

// Capabilities tell the cluster service what this agent applies. "peer-rules": it enforces NetworkConfig.peer_rules,
// so it may be given Brimble's private-API access hubs as peers.
var Capabilities = []string{"peer-rules"}

var base64Key = regexp.MustCompile(`^[A-Za-z0-9+/]{43}=$`)

type Agent interface {
	GetNetwork(context.Context, *nodepb.GetNetworkRequest, ...grpc.CallOption) (*nodepb.NetworkConfig, error)
}

type Commands interface {
	Run(ctx context.Context, input []byte, name string, args ...string) ([]byte, error)
}

// LocalCommands runs programs on this machine, with a limit long enough for apt.
type LocalCommands struct{}

func (LocalCommands) Run(ctx context.Context, input []byte, name string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, commandLimit)
	defer cancel()
	var stderr bytes.Buffer
	command := exec.CommandContext(ctx, name, args...)
	command.Stdin = bytes.NewReader(input)
	command.Stderr = &stderr
	output, err := command.Output()
	if err != nil {
		return output, fmt.Errorf("%s %s failed: %w: %s", name, strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return output, nil
}

type Manager struct {
	Agent    Agent
	Commands Commands
	// Dir holds the private key and the last applied network; it defaults to Dir.
	Dir  string
	Poll time.Duration
	Logf func(format string, args ...any)
	// Now is the clock; nil uses time.Now.
	Now func() time.Time
}

// Key returns this machine's WireGuard public key, creating the key pair on first use.
func (m Manager) Key() (string, error) {
	private, err := m.privateKey()
	if err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(private.PublicKey().Bytes()), nil
}

func (m Manager) privateKey() (*ecdh.PrivateKey, error) {
	path := filepath.Join(m.dir(), keyFile)
	if data, err := os.ReadFile(path); err == nil {
		raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(data)))
		if err != nil {
			return nil, errors.New("the stored WireGuard key is not base64")
		}
		return ecdh.X25519().NewPrivateKey(raw)
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("read the WireGuard key: %w", err)
	}
	if err := os.MkdirAll(m.dir(), 0o700); err != nil {
		return nil, fmt.Errorf("create %s: %w", m.dir(), err)
	}
	private, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("generate a WireGuard key: %w", err)
	}
	if err := writePrivate(path, []byte(base64.StdEncoding.EncodeToString(private.Bytes())+"\n")); err != nil {
		return nil, err
	}
	return private, nil
}

// Sync fetches the network once and applies it when it changed or when wg0 no longer matches it. When that fails at any
// step, access hubs and load balancer edges are taken off wg0 once BrimbleMachineGrace has passed since the node last
// matched the network, so a revocation the node never heard of, or could not apply, still ends. While the cluster
// service can't be reached, a lost wg0 is restored from the last known network.
func (m Manager) Sync(ctx context.Context, applied *string) error {
	callCtx, cancel := context.WithTimeout(ctx, callTimeout)
	config, err := m.Agent.GetNetwork(callCtx, &nodepb.GetNetworkRequest{Capabilities: Capabilities})
	cancel()
	if err != nil {
		if expireErr := m.expireBrimbleMachines(ctx, applied); expireErr != nil {
			return errors.Join(err, expireErr)
		}
		return errors.Join(err, m.repairLast(ctx, applied))
	}
	fingerprint, err := fingerprintOf(config)
	if err != nil {
		return errors.Join(err, m.expireBrimbleMachines(ctx, applied))
	}
	if applied != nil && *applied == fingerprint {
		problem := m.checkInterface(ctx, config)
		if problem == nil {
			m.confirm()
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		m.logf("applying the unchanged WireGuard network again: %v", problem)
	}
	if err := m.Apply(ctx, config); err != nil {
		return errors.Join(err, m.expireBrimbleMachines(ctx, applied))
	}
	if applied != nil {
		*applied = fingerprint
	}
	m.confirm()
	return nil
}

// Run keeps the interface in step with the cluster until ctx ends: peers come and go as nodes join and leave, and an
// interface that disappears or loses its settings is put back.
func (m Manager) Run(ctx context.Context) error {
	poll := m.Poll
	if poll <= 0 {
		poll = defaultPoll
	}
	var applied string
	for {
		if err := m.Sync(ctx, &applied); err != nil && ctx.Err() == nil {
			m.logf("WireGuard network sync failed: %v", err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(poll):
		}
	}
}

// Up restores the last applied network at boot, before k3s starts, without needing the cluster service. Access hubs
// and load balancer edges are left out when the network was last confirmed longer than BrimbleMachineGrace ago (or
// never): the next successful sync brings back the ones still allowed.
func (m Manager) Up(ctx context.Context) error {
	config, err := m.saved()
	if err != nil || config == nil {
		return err
	}
	if m.confirmationExpired() {
		if stripped, changed := withoutBrimbleMachines(config); changed {
			m.logf("the saved WireGuard network is not confirmed within %s: restoring it without access hubs and load balancer edges", BrimbleMachineGrace)
			return m.Apply(ctx, stripped)
		}
	}
	return m.Apply(ctx, config)
}

// ReachableByEdges says whether the applied network lets a load balancer edge reach this node.
func (m Manager) ReachableByEdges() (bool, error) {
	config, err := m.saved()
	return len(config.GetLoadBalancerSources()) > 0, err
}

// saved reads the last applied network; nil when none was ever applied.
func (m Manager) saved() (*nodepb.NetworkConfig, error) { return m.read(stateFile) }

// pending reads the network whose peers may be on wg0 although applying it never finished; nil when there is none.
func (m Manager) pending() (*nodepb.NetworkConfig, error) { return m.read(pendingFile) }

func (m Manager) read(name string) (*nodepb.NetworkConfig, error) {
	data, err := os.ReadFile(filepath.Join(m.dir(), name))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read the saved WireGuard network: %w", err)
	}
	var config nodepb.NetworkConfig
	if err := protojson.Unmarshal(data, &config); err != nil {
		return nil, errors.New("the saved WireGuard network is damaged")
	}
	return &config, nil
}

// Apply brings the interface to exactly this configuration and saves it for the next boot.
func (m Manager) Apply(ctx context.Context, config *nodepb.NetworkConfig) error {
	address, err := checkConfig(config)
	if err != nil {
		return err
	}
	private, err := m.privateKey()
	if err != nil {
		return err
	}
	if err := m.ensureTools(ctx); err != nil {
		return err
	}
	if _, err := m.Commands.Run(ctx, nil, "ip", "link", "show", "dev", Interface); err != nil {
		if _, err := m.Commands.Run(ctx, nil, "ip", "link", "add", "dev", Interface, "type", "wireguard"); err != nil {
			return fmt.Errorf("create %s (does the kernel have WireGuard? try `modprobe wireguard`): %w", Interface, err)
		}
	}
	if _, err := m.Commands.Run(ctx, nil, "ip", "address", "replace", address.String(), "dev", Interface); err != nil {
		return fmt.Errorf("address %s: %w", Interface, err)
	}
	// Firewall first: a new peer that comes with a peer rule must never be on wg0 before its rule is.
	if err := m.applyFirewall(ctx, address, config.GetAllowedPorts(), config.GetPeerRules()); err != nil {
		return err
	}
	data, err := protojson.Marshal(config)
	if err != nil {
		return err
	}
	// Saved as pending first: from here its peers may be live, and expiry must know them even if a later step fails.
	if err := writePrivate(filepath.Join(m.dir(), pendingFile), data); err != nil {
		return err
	}
	if _, err := m.Commands.Run(ctx, render(private, config), "wg", "syncconf", Interface, "/dev/stdin"); err != nil {
		return fmt.Errorf("configure %s: %w", Interface, err)
	}
	if _, err := m.Commands.Run(ctx, nil, "ip", "link", "set", "dev", Interface, "mtu", strconv.Itoa(int(config.GetMtu())), "up"); err != nil {
		return fmt.Errorf("bring up %s: %w", Interface, err)
	}
	if err := m.applyLoadBalancerFirewall(ctx, config.GetLoadBalancerSources()); err != nil {
		return err
	}
	if err := writePrivate(filepath.Join(m.dir(), stateFile), data); err != nil {
		return err
	}
	if err := os.Remove(filepath.Join(m.dir(), pendingFile)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("finish the WireGuard network: %w", err)
	}
	return nil
}

// InstallUnit restores the network at every boot, before k3s, so the node keeps its address after a restart.
func (m Manager) InstallUnit(ctx context.Context, unitPath, brimble string) error {
	unit := strings.Join([]string{
		"[Unit]",
		"Description=Brimble WireGuard network",
		"Wants=network-online.target",
		"After=network-online.target",
		"Before=k3s.service k3s-agent.service",
		"[Service]",
		"Type=oneshot",
		"RemainAfterExit=yes",
		"ExecStart=" + brimble + " node wireguard-up",
		"[Install]",
		"WantedBy=multi-user.target",
		"",
	}, "\n")
	if err := os.WriteFile(unitPath, []byte(unit), 0o644); err != nil {
		return fmt.Errorf("write %s: %w", unitPath, err)
	}
	if _, err := m.Commands.Run(ctx, nil, "systemctl", "daemon-reload"); err != nil {
		return err
	}
	_, err := m.Commands.Run(ctx, nil, "systemctl", "enable", filepath.Base(unitPath))
	return err
}

// tools are the programs the network needs, with the Debian/Ubuntu package that provides each.
var tools = []struct{ command, pkg string }{{"wg", "wireguard-tools"}, {"iptables-restore", "iptables"}}

func (m Manager) ensureTools(ctx context.Context) error {
	missing := m.missingPackages(ctx)
	if len(missing) == 0 {
		return nil
	}
	if _, err := m.Commands.Run(ctx, nil, "apt-get", "--version"); err != nil {
		return fmt.Errorf("%s not installed and apt-get is unavailable: install it and retry", strings.Join(missing, " and "))
	}
	for _, args := range [][]string{
		{"DEBIAN_FRONTEND=noninteractive", "apt-get", "update"},
		append([]string{"DEBIAN_FRONTEND=noninteractive", "apt-get", "install", "-y", "--no-install-recommends"}, missing...),
	} {
		if _, err := m.Commands.Run(ctx, nil, "env", args...); err != nil {
			return fmt.Errorf("install %s: %w", strings.Join(missing, " and "), err)
		}
	}
	if still := m.missingPackages(ctx); len(still) > 0 {
		return fmt.Errorf("%s was installed but its tool still does not run", strings.Join(still, " and "))
	}
	return nil
}

func (m Manager) missingPackages(ctx context.Context) []string {
	var missing []string
	for _, tool := range tools {
		if _, err := m.Commands.Run(ctx, nil, tool.command, "--version"); err != nil {
			missing = append(missing, tool.pkg)
		}
	}
	return missing
}

func (m Manager) dir() string {
	if m.Dir == "" {
		return Dir
	}
	return m.Dir
}

func (m Manager) logf(format string, args ...any) {
	if m.Logf != nil {
		m.Logf(format, args...)
	}
}

// checkConfig refuses anything that could break the interface or inject lines into the WireGuard configuration.
func checkConfig(config *nodepb.NetworkConfig) (netip.Prefix, error) {
	address, err := netip.ParsePrefix(config.GetAddress())
	if err != nil || !address.Addr().Is4() {
		return netip.Prefix{}, errors.New("the network address must be an IPv4 prefix")
	}
	if port := config.GetListenPort(); port < 1 || port > 65535 {
		return netip.Prefix{}, errors.New("the listen port must be 1..65535")
	}
	if mtu := config.GetMtu(); mtu < 1280 || mtu > 9000 {
		return netip.Prefix{}, errors.New("the MTU must be 1280..9000")
	}
	if err := checkPorts(config.GetAllowedPorts()); err != nil {
		return netip.Prefix{}, err
	}
	if err := checkSources(config.GetLoadBalancerSources()); err != nil {
		return netip.Prefix{}, err
	}
	if err := checkPeerRules(config.GetPeerRules(), address.Masked()); err != nil {
		return netip.Prefix{}, err
	}
	for _, peer := range config.GetPeers() {
		if !base64Key.MatchString(peer.GetPublicKey()) {
			return netip.Prefix{}, errors.New("a peer key is not a WireGuard public key")
		}
		host, port, err := net.SplitHostPort(peer.GetEndpoint())
		if err != nil || host == "" || strings.ContainsAny(host, " \t\r\n=,#") {
			return netip.Prefix{}, errors.New("a peer endpoint is not host:port")
		}
		if number, err := strconv.Atoi(port); err != nil || number < 1 || number > 65535 {
			return netip.Prefix{}, errors.New("a peer endpoint port is out of range")
		}
		if len(peer.GetAllowedIps()) == 0 {
			return netip.Prefix{}, errors.New("a peer has no allowed addresses")
		}
		for _, allowed := range peer.GetAllowedIps() {
			if _, err := netip.ParsePrefix(allowed); err != nil {
				return netip.Prefix{}, errors.New("a peer's allowed address is not a prefix")
			}
		}
	}
	return address, nil
}

func render(private *ecdh.PrivateKey, config *nodepb.NetworkConfig) []byte {
	var out strings.Builder
	fmt.Fprintf(&out, "[Interface]\nPrivateKey = %s\nListenPort = %d\n", base64.StdEncoding.EncodeToString(private.Bytes()), config.GetListenPort())
	for _, peer := range config.GetPeers() {
		fmt.Fprintf(
			&out,
			"\n[Peer]\nPublicKey = %s\nEndpoint = %s\nAllowedIPs = %s\nPersistentKeepalive = %d\n",
			peer.GetPublicKey(),
			peer.GetEndpoint(),
			strings.Join(peer.GetAllowedIps(), ", "),
			keepaliveSecs,
		)
	}
	return []byte(out.String())
}

func fingerprintOf(config *nodepb.NetworkConfig) (string, error) {
	data, err := proto.MarshalOptions{Deterministic: true}.Marshal(config)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	return base64.StdEncoding.EncodeToString(sum[:]), nil
}

// writePrivate writes a 0600 file atomically, so a crash never leaves half a key or configuration.
func writePrivate(path string, data []byte) error {
	temporary, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*")
	if err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	defer func() { _ = os.Remove(temporary.Name()) }()
	if err := temporary.Chmod(0o600); err != nil {
		_ = temporary.Close()
		return err
	}
	if _, err := temporary.Write(data); err != nil {
		_ = temporary.Close()
		return err
	}
	if err := temporary.Close(); err != nil {
		return err
	}
	return os.Rename(temporary.Name(), path)
}

// DefaultEndpoint is this machine's primary IPv4 address and the default port: right for machines on one network.
// Machines on different networks must pass their reachable public address instead.
func DefaultEndpoint() (string, error) {
	conn, err := net.Dial("udp4", "192.0.2.1:9") // no packet is sent: this only asks the kernel for the route
	if err != nil {
		return "", fmt.Errorf("find this machine's address: %w", err)
	}
	defer func() { _ = conn.Close() }()
	local, ok := conn.LocalAddr().(*net.UDPAddr)
	if !ok || local.IP == nil || local.IP.IsLoopback() {
		return "", errors.New("could not find this machine's network address; pass --wireguard-endpoint")
	}
	return net.JoinHostPort(local.IP.String(), strconv.Itoa(DefaultPort)), nil
}
