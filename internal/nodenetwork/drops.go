package nodenetwork

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"net/netip"
	"regexp"
	"slices"
	"strconv"

	"github.com/brimblehq/anarchy/internal/nodepb"
)

// peerDropLine is the DROP rule firewallRulesWithPeers writes after a peer's allowed ports, as `iptables-save -c`
// prints it: "[packets:bytes] -A BRIMBLE-WG0 -s 100.96.255.254/32 -j DROP".
var peerDropLine = regexp.MustCompile(`^\[(\d+):\d+\] -A ` + Chain + ` -s (\d+\.\d+\.\d+\.\d+)/32 -j DROP$`)

// PeerRuleDrops counts, for each peer rule's source, the packets it sent to a port it may not open. A healthy access
// hub or load balancer edge never does. The counts restart when the firewall is reapplied after a network change.
//
// It reports exactly the peer rules of the applied network. A rule whose counter isn't found (the firewall was
// changed by hand, or iptables prints it differently) is an error, never a silent zero; so is a failed read. A node
// with no peer rules has nothing to count and returns none.
func (m Manager) PeerRuleDrops(ctx context.Context) ([]*nodepb.PeerRuleDrops, error) {
	config, err := m.saved()
	if err != nil {
		return nil, err
	}
	var expected []string
	for _, rule := range config.GetPeerRules() {
		if source, err := netip.ParseAddr(rule.GetSource()); err == nil && !slices.Contains(expected, source.String()) {
			expected = append(expected, source.String())
		}
	}
	if len(expected) == 0 {
		return nil, nil
	}
	saved, err := m.Commands.Run(ctx, nil, "iptables-save", "-c", "-t", "filter")
	if err != nil {
		return nil, fmt.Errorf("read the %s firewall counters: %w", Interface, err)
	}
	found, err := parsePeerRuleDrops(saved)
	if err != nil {
		return nil, err
	}
	drops := make([]*nodepb.PeerRuleDrops, 0, len(expected))
	for _, source := range expected {
		index := slices.IndexFunc(found, func(drop *nodepb.PeerRuleDrops) bool { return drop.GetSource() == source })
		if index < 0 {
			return nil, fmt.Errorf("the %s firewall has no drop counter for peer %s", Interface, source)
		}
		drops = append(drops, found[index])
	}
	return drops, nil
}

func parsePeerRuleDrops(saved []byte) ([]*nodepb.PeerRuleDrops, error) {
	var drops []*nodepb.PeerRuleDrops
	scanner := bufio.NewScanner(bytes.NewReader(saved))
	for scanner.Scan() {
		match := peerDropLine.FindStringSubmatch(scanner.Text())
		if match == nil {
			continue
		}
		packets, err := strconv.ParseInt(match[1], 10, 64)
		if err != nil {
			return nil, fmt.Errorf("iptables reported %q packets", match[1])
		}
		source, err := netip.ParseAddr(match[2])
		if err != nil {
			return nil, fmt.Errorf("iptables reported source %q", match[2])
		}
		drops = append(drops, &nodepb.PeerRuleDrops{Source: source.String(), Packets: packets})
	}
	return drops, scanner.Err()
}
