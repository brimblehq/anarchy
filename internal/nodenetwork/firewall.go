package nodenetwork

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"strconv"
	"strings"

	"github.com/brimblehq/anarchy/internal/nodepb"
)

// Chain filters everything arriving on the WireGuard interface. A peer may only open the ports the cluster service
// allows: WireGuard's AllowedIPs limit who can send on wg0, not which ports they reach.
const Chain = "BRIMBLE-WG0"

// LoadBalancerChain guards the node's load balancer listener on every interface: only Brimble's load balancer
// machines may open it. mTLS already refuses anyone else; this stops them before the handshake.
const LoadBalancerChain = "BRIMBLE-LB"

// LoadBalancerPort is the node Envoy listener the load balancer machines connect to.
const LoadBalancerPort = 10443

// maxLoadBalancerSources bounds what the cluster service may send; a cluster uses a handful of machines.
const maxLoadBalancerSources = 64

// ipv6Enabled reports whether the kernel has IPv6. Without it nothing listens on IPv6 and ip6tables can't run.
var ipv6Enabled = func() bool {
	_, err := os.Stat("/proc/net/if_inet6")
	return err == nil
}

// brimbleMachineBits sizes the block at the top of the WireGuard network that the cluster service keeps for Brimble
// machines joining a cluster (access hubs, load balancer edges). Nodes always sit below it.
const brimbleMachineBits = 28

// brimbleMachines returns that block for the node's network, or false when the network is too small to have one.
func brimbleMachines(network netip.Prefix) (netip.Prefix, bool) {
	network = network.Masked()
	if !network.Addr().Is4() || network.Bits() > brimbleMachineBits {
		return netip.Prefix{}, false
	}
	last := network.Addr().As4()
	for i := network.Bits(); i < 32; i++ {
		last[i/8] |= 1 << (7 - i%8)
	}
	return netip.PrefixFrom(netip.AddrFrom4(last), brimbleMachineBits).Masked(), true
}

// applyFirewall replaces the chain's rules in one iptables-restore, so there is never a moment with half of them, and
// sends wg0's traffic through it.
func (m Manager) applyFirewall(ctx context.Context, network netip.Prefix, ports []*nodepb.PortRange, peers []*nodepb.PeerRule) error {
	reserved, _ := brimbleMachines(network)
	if _, err := m.Commands.Run(ctx, firewallRulesWithPeers(ports, peers, reserved), "iptables-restore", "-w", "--noflush"); err != nil {
		return fmt.Errorf("apply the %s firewall: %w", Interface, err)
	}
	return m.ensureJump(ctx, "iptables", "-i", Interface, "-j", Chain)
}

// applyLoadBalancerFirewall lets only the given sources open the load balancer port, in both address families: the
// listener accepts IPv6 too, so an IPv4-only filter would leave it open.
func (m Manager) applyLoadBalancerFirewall(ctx context.Context, sources []string) error {
	v4, v6 := splitFamilies(sources)
	families := []struct {
		restore, tables string
		sources         []string
	}{{"iptables-restore", "iptables", v4}}
	if ipv6Enabled() {
		families = append(families, struct {
			restore, tables string
			sources         []string
		}{"ip6tables-restore", "ip6tables", v6})
	}
	for _, family := range families {
		if _, err := m.Commands.Run(ctx, loadBalancerRules(family.sources), family.restore, "-w", "--noflush"); err != nil {
			return fmt.Errorf("apply the load balancer firewall (%s): %w", family.tables, err)
		}
		if err := m.ensureJump(ctx, family.tables, "-p", "tcp", "--dport", strconv.Itoa(LoadBalancerPort), "-j", LoadBalancerChain); err != nil {
			return err
		}
	}
	return nil
}

// ensureJump keeps cluster rules after an existing managed host guard; otherwise it inserts first. Existing jumps are retained.
func (m Manager) ensureJump(ctx context.Context, tables string, rule ...string) error {
	if _, err := m.Commands.Run(ctx, nil, tables, append([]string{"-w", "-C", "INPUT"}, rule...)...); err == nil {
		return nil
	}
	position := "1"
	if _, hostErr := m.Commands.Run(ctx, nil, tables, "-w", "-C", "INPUT", "-j", "BRIMBLE-HOST"); hostErr == nil {
		rules, listErr := m.Commands.Run(ctx, nil, tables, "-w", "-S", "INPUT")
		if listErr != nil {
			return listErr
		}
		index := 0
		found := false
		for _, line := range strings.Split(string(rules), "\n") {
			line = strings.TrimSpace(line)
			if strings.HasPrefix(line, "-A INPUT ") {
				index++
			}
			if line == "-A INPUT -j BRIMBLE-HOST" {
				position = strconv.Itoa(index + 1)
				found = true
				break
			}
		}
		if !found {
			return errors.New("managed host firewall jump changed while placing cluster rules")
		}
	}
	if _, err := m.Commands.Run(ctx, nil, tables, append([]string{"-w", "-I", "INPUT", position}, rule...)...); err != nil {
		return fmt.Errorf("add the INPUT rule %s: %w", strings.Join(rule, " "), err)
	}
	return nil
}

// loadBalancerRules accepts each source as one host and drops the rest. Sources must have passed checkSources.
func loadBalancerRules(sources []string) []byte {
	lines := []string{"*filter", ":" + LoadBalancerChain + " - [0:0]", "-F " + LoadBalancerChain}
	for _, source := range sources {
		lines = append(
			lines,
			fmt.Sprintf("-A %s -s %s -j ACCEPT", LoadBalancerChain, netip.PrefixFrom(netip.MustParseAddr(source), netip.MustParseAddr(source).BitLen())),
		)
	}
	lines = append(lines, "-A "+LoadBalancerChain+" -j DROP", "COMMIT", "")
	return []byte(strings.Join(lines, "\n"))
}

func splitFamilies(sources []string) (v4, v6 []string) {
	for _, source := range sources {
		if netip.MustParseAddr(source).Is4() {
			v4 = append(v4, source)
		} else {
			v6 = append(v6, source)
		}
	}
	return v4, v6
}

// checkSources refuses anything but plain IP addresses, so nothing else reaches iptables-restore.
func checkSources(sources []string) error {
	if len(sources) > maxLoadBalancerSources {
		return fmt.Errorf("at most %d load balancer sources", maxLoadBalancerSources)
	}
	for _, source := range sources {
		address, err := netip.ParseAddr(source)
		if err != nil || address.Zone() != "" || address.Is4In6() || address.String() != source {
			return errors.New("a load balancer source must be a plain IP address")
		}
	}
	return nil
}

// firewallRules accepts replies to this node's own connections, ping (Cilium's health checks use it) and the allowed
// ports, and drops the rest. Ports must have passed checkPorts.
func firewallRules(ports []*nodepb.PortRange) []byte {
	return firewallRulesWithPeers(ports, nil, netip.Prefix{})
}

// firewallRulesWithPeers puts each peer rule before everything but replies: its source may open only its own ports,
// and the rest of what it sends is dropped, so the generic allowed ports never apply to it. Rules must have passed
// checkPeerRules.
//
// After the peer rules, the whole Brimble machine block (reserved, when valid) is dropped. A hub or edge whose rule was
// just taken away may still be a WireGuard peer, because the peer is removed after the firewall and that step can
// fail; it then reaches nothing instead of every generic port.
func firewallRulesWithPeers(ports []*nodepb.PortRange, peers []*nodepb.PeerRule, reserved netip.Prefix) []byte {
	lines := []string{
		"*filter",
		":" + Chain + " - [0:0]",
		"-F " + Chain,
		"-A " + Chain + " -m conntrack --ctstate ESTABLISHED,RELATED -j ACCEPT",
	}
	for _, peer := range peers {
		source := netip.PrefixFrom(netip.MustParseAddr(peer.GetSource()), 32)
		for _, allowed := range peer.GetPorts() {
			lines = append(
				lines,
				fmt.Sprintf("-A %s -s %s -p %s --dport %d:%d -j ACCEPT", Chain, source, allowed.GetProtocol(), allowed.GetFirst(), allowed.GetLast()),
			)
		}
		lines = append(lines, fmt.Sprintf("-A %s -s %s -j DROP", Chain, source))
	}
	if reserved.IsValid() {
		lines = append(lines, fmt.Sprintf("-A %s -s %s -j DROP", Chain, reserved))
	}
	lines = append(lines, "-A "+Chain+" -p icmp -j ACCEPT")
	for _, allowed := range ports {
		lines = append(lines, fmt.Sprintf("-A %s -p %s --dport %d:%d -j ACCEPT", Chain, allowed.GetProtocol(), allowed.GetFirst(), allowed.GetLast()))
	}
	lines = append(lines, "-A "+Chain+" -j DROP", "COMMIT", "")
	return []byte(strings.Join(lines, "\n"))
}

// maxPeerRules bounds what the cluster service may send; Brimble uses one rule per access hub.
const maxPeerRules = 16

// checkPeerRules refuses anything but a single IPv4 address inside this node's WireGuard network with plain port
// ranges, so nothing else reaches iptables-restore.
func checkPeerRules(rules []*nodepb.PeerRule, network netip.Prefix) error {
	if len(rules) > maxPeerRules {
		return fmt.Errorf("at most %d peer rules", maxPeerRules)
	}
	for _, rule := range rules {
		source, err := netip.ParseAddr(rule.GetSource())
		if err != nil || !source.Is4() || source.String() != rule.GetSource() || !network.Contains(source) {
			return errors.New("a peer rule's source must be one address on the WireGuard network")
		}
		if err := checkPorts(rule.GetPorts()); err != nil {
			return err
		}
	}
	return nil
}

// checkPorts refuses anything that isn't a plain TCP or UDP port range, so nothing else reaches iptables-restore.
func checkPorts(ports []*nodepb.PortRange) error {
	for _, allowed := range ports {
		if protocol := allowed.GetProtocol(); protocol != "tcp" && protocol != "udp" {
			return errors.New("an allowed port's protocol must be tcp or udp")
		}
		if first, last := allowed.GetFirst(), allowed.GetLast(); first < 1 || last > 65535 || first > last {
			return errors.New("an allowed port range must be within 1..65535, first to last")
		}
	}
	return nil
}
