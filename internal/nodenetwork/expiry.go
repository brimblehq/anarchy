package nodenetwork

import (
	"context"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/brimblehq/anarchy/internal/nodepb"
	"google.golang.org/protobuf/proto"
)

// BrimbleMachineGrace bounds how long access hubs and load balancer edges stay on wg0 after the cluster service last
// confirmed the network. Revoking one only reaches a node through the cluster service, so while the node can't reach
// it, a revoked machine would otherwise stay forever, through reboots too. Six hours is the life of the edge's
// certificate: during an outage Brimble can't renew that either, so this cuts nothing that wasn't already ending.
const BrimbleMachineGrace = 6 * time.Hour

// confirmedFile holds when the cluster service last answered and the network matched its answer.
const confirmedFile = "network-confirmed"

// confirmEvery limits how often the confirmation is written; it only has to be accurate to well within the grace.
const confirmEvery = time.Minute

func (m Manager) now() time.Time {
	if m.Now != nil {
		return m.Now()
	}
	return time.Now()
}

// confirmedAt reads when the network was last confirmed. A missing or damaged file counts as never.
func (m Manager) confirmedAt() (time.Time, bool) {
	data, err := os.ReadFile(filepath.Join(m.dir(), confirmedFile))
	if err != nil {
		return time.Time{}, false
	}
	at, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(string(data)))
	return at, err == nil
}

// confirm records that the applied network matches the cluster service's answer now.
func (m Manager) confirm() {
	now := m.now()
	if at, ok := m.confirmedAt(); ok && !at.After(now) && now.Sub(at) < confirmEvery {
		return
	}
	if err := writePrivate(filepath.Join(m.dir(), confirmedFile), []byte(now.UTC().Format(time.RFC3339Nano)+"\n")); err != nil {
		// Without the record the next boot leaves hubs and edges out until the cluster service answers: safe.
		m.logf("record the WireGuard network confirmation: %v", err)
	}
}

// confirmationExpired reports whether the grace has run out. Never confirmed, or a confirmation in the future (a
// clock that jumped back), both count as expired.
func (m Manager) confirmationExpired() bool {
	at, ok := m.confirmedAt()
	now := m.now()
	return !ok || at.After(now) || now.Sub(at) >= BrimbleMachineGrace
}

// expireBrimbleMachines takes hubs and edges off wg0 when the cluster service hasn't confirmed the network within the
// grace. The node keeps its other peers, so the cluster itself carries on. applied is cleared so the next answer is
// applied in full even if it equals the network from before.
func (m Manager) expireBrimbleMachines(ctx context.Context, applied *string) error {
	if !m.confirmationExpired() {
		return nil
	}
	stripped, changed, err := m.networkWithoutBrimbleMachines()
	if err != nil || !changed {
		return err
	}
	m.logf("the cluster service has not confirmed the network for %s: removing access hubs and load balancer edges", BrimbleMachineGrace)
	if err := m.Apply(ctx, stripped); err != nil {
		return err
	}
	if applied != nil {
		*applied = ""
	}
	return nil
}

// networkWithoutBrimbleMachines looks at the last applied network and at one that was only partly applied: wg0 may hold
// the peers of either. The newer one is the base. It reports whether either still had hubs or edges.
func (m Manager) networkWithoutBrimbleMachines() (*nodepb.NetworkConfig, bool, error) {
	saved, err := m.saved()
	if err != nil {
		return nil, false, err
	}
	pending, err := m.pending()
	if err != nil {
		return nil, false, err
	}
	var stripped *nodepb.NetworkConfig
	changed := false
	for _, config := range []*nodepb.NetworkConfig{saved, pending} {
		if config == nil {
			continue
		}
		without, had := withoutBrimbleMachines(config)
		stripped, changed = without, changed || had
	}
	return stripped, changed, nil
}

// withoutBrimbleMachines removes the access hubs and load balancer edges: peers whose every allowed address is in the
// Brimble machine block, peer rules from it and load balancer sources in it. Nodes and public load balancer sources
// stay. It reports whether anything was removed.
func withoutBrimbleMachines(config *nodepb.NetworkConfig) (*nodepb.NetworkConfig, bool) {
	address, err := netip.ParsePrefix(config.GetAddress())
	if err != nil {
		return config, false
	}
	block, ok := brimbleMachines(address)
	if !ok {
		return config, false
	}
	inBlock := func(value string) bool {
		if prefix, err := netip.ParsePrefix(value); err == nil {
			return prefix.Bits() >= block.Bits() && block.Contains(prefix.Addr())
		}
		addr, err := netip.ParseAddr(value)
		return err == nil && block.Contains(addr)
	}
	stripped := proto.Clone(config).(*nodepb.NetworkConfig)
	before := len(stripped.Peers) + len(stripped.PeerRules) + len(stripped.LoadBalancerSources)
	stripped.Peers = slices.DeleteFunc(stripped.Peers, func(peer *nodepb.WireGuardPeer) bool {
		allowed := peer.GetAllowedIps()
		return len(allowed) > 0 && !slices.ContainsFunc(allowed, func(ip string) bool { return !inBlock(ip) })
	})
	stripped.PeerRules = slices.DeleteFunc(stripped.PeerRules, func(rule *nodepb.PeerRule) bool { return inBlock(rule.GetSource()) })
	stripped.LoadBalancerSources = slices.DeleteFunc(stripped.LoadBalancerSources, inBlock)
	return stripped, len(stripped.Peers)+len(stripped.PeerRules)+len(stripped.LoadBalancerSources) != before
}
