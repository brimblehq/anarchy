package nodenetwork

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"net/netip"
	"regexp"
	"strconv"

	"github.com/brimblehq/anarchy/internal/nodepb"
)

// peerDropLine is the DROP rule firewallRulesWithPeers writes after a peer's allowed ports, as `iptables-save -c`
// prints it: "[packets:bytes] -A BRIMBLE-WG0 -s 100.96.255.254/32 -j DROP".
var peerDropLine = regexp.MustCompile(`^\[(\d+):\d+\] -A ` + Chain + ` -s (\d+\.\d+\.\d+\.\d+)/32 -j DROP$`)

// PeerRuleDrops counts, for each peer rule's source, the packets it sent to a port it may not open. A healthy access
// hub or load balancer edge never does. The counts restart when the firewall is reapplied after a network change.
func (m Manager) PeerRuleDrops(ctx context.Context) ([]*nodepb.PeerRuleDrops, error) {
	saved, err := m.Commands.Run(ctx, nil, "iptables-save", "-c", "-t", "filter")
	if err != nil {
		return nil, fmt.Errorf("read the %s firewall counters: %w", Interface, err)
	}
	return parsePeerRuleDrops(saved)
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
