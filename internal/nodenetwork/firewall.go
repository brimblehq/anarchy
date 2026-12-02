package nodenetwork

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/brimblehq/anarchy/internal/nodepb"
)

// Chain filters everything arriving on the WireGuard interface. A peer may only open the ports the cluster service
// allows: WireGuard's AllowedIPs limit who can send on wg0, not which ports they reach.
const Chain = "BRIMBLE-WG0"

// applyFirewall replaces the chain's rules in one iptables-restore, so there is never a moment with half of them, and
// sends wg0's traffic through it.
func (m Manager) applyFirewall(ctx context.Context, ports []*nodepb.PortRange) error {
	if _, err := m.Commands.Run(ctx, firewallRules(ports), "iptables-restore", "-w", "--noflush"); err != nil {
		return fmt.Errorf("apply the %s firewall: %w", Interface, err)
	}
	if _, err := m.Commands.Run(ctx, nil, "iptables", "-w", "-C", "INPUT", "-i", Interface, "-j", Chain); err == nil {
		return nil
	}
	if _, err := m.Commands.Run(ctx, nil, "iptables", "-w", "-I", "INPUT", "1", "-i", Interface, "-j", Chain); err != nil {
		return fmt.Errorf("send %s traffic through %s: %w", Interface, Chain, err)
	}
	return nil
}

// firewallRules accepts replies to this node's own connections, ping (Cilium's health checks use it) and the allowed
// ports, and drops the rest. Ports must have passed checkPorts.
func firewallRules(ports []*nodepb.PortRange) []byte {
	lines := []string{
		"*filter",
		":" + Chain + " - [0:0]",
		"-F " + Chain,
		"-A " + Chain + " -m conntrack --ctstate ESTABLISHED,RELATED -j ACCEPT",
		"-A " + Chain + " -p icmp -j ACCEPT",
	}
	for _, allowed := range ports {
		lines = append(lines, fmt.Sprintf("-A %s -p %s --dport %d:%d -j ACCEPT", Chain, allowed.GetProtocol(), allowed.GetFirst(), allowed.GetLast()))
	}
	lines = append(lines, "-A "+Chain+" -j DROP", "COMMIT", "")
	return []byte(strings.Join(lines, "\n"))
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
