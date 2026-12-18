package nodenetwork

import (
	"net/netip"
	"strings"
	"testing"

	"github.com/brimblehq/anarchy/internal/nodepb"
)

func TestPeerRulesComeBeforeTheGenericPorts(t *testing.T) {
	ports := []*nodepb.PortRange{{Protocol: "tcp", First: 6443, Last: 6443}, {Protocol: "tcp", First: 10250, Last: 10250}}
	hub := []*nodepb.PeerRule{{Source: "100.96.255.254", Ports: []*nodepb.PortRange{{Protocol: "tcp", First: 6443, Last: 6443}}}}
	rules := string(firewallRulesWithPeers(ports, hub, netip.MustParsePrefix("100.96.255.240/28")))
	accept := strings.Index(rules, "-s 100.96.255.254/32 -p tcp --dport 6443:6443 -j ACCEPT")
	drop := strings.Index(rules, "-s 100.96.255.254/32 -j DROP")
	reserved := strings.Index(rules, "-s 100.96.255.240/28 -j DROP")
	kubelet := strings.Index(rules, "--dport 10250:10250 -j ACCEPT")
	icmp := strings.Index(rules, "-p icmp -j ACCEPT")
	established := strings.Index(rules, "ESTABLISHED,RELATED")
	if established < 0 || accept < established || drop < accept || reserved < drop || icmp < reserved || kubelet < reserved {
		t.Fatalf("the hub must be limited, and the Brimble machine block dropped, before any other accept:\n%s", rules)
	}
}

// The agent applies the firewall before `wg syncconf`. When a hub or edge is removed and syncconf then fails, the peer
// stays on wg0 with no peer rule; it must reach nothing, not the generic ports.
func TestRemovedBrimbleMachineReachesNothing(t *testing.T) {
	ports := []*nodepb.PortRange{{Protocol: "tcp", First: 10250, Last: 10250}, {Protocol: "tcp", First: 2379, Last: 2381}}
	rules := string(firewallRulesWithPeers(ports, nil, netip.MustParsePrefix("100.96.255.240/28")))
	reserved := strings.Index(rules, "-A BRIMBLE-WG0 -s 100.96.255.240/28 -j DROP")
	icmp := strings.Index(rules, "-p icmp -j ACCEPT")
	kubelet := strings.Index(rules, "--dport 10250:10250 -j ACCEPT")
	etcd := strings.Index(rules, "--dport 2379:2381 -j ACCEPT")
	if reserved < 0 || icmp < reserved || kubelet < reserved || etcd < reserved {
		t.Fatalf("a Brimble machine without a peer rule must be dropped before any accept but replies:\n%s", rules)
	}
}

func TestBrimbleMachineBlock(t *testing.T) {
	for network, want := range map[string]string{
		"100.96.0.0/16": "100.96.255.240/28",
		"100.96.0.7/16": "100.96.255.240/28",
		"10.8.0.1/24":   "10.8.0.240/28",
		"10.8.0.16/28":  "10.8.0.16/28",
	} {
		got, ok := brimbleMachines(netip.MustParsePrefix(network))
		if !ok || got.String() != want {
			t.Fatalf("brimbleMachines(%s) = %v, %v; want %s", network, got, ok, want)
		}
	}
	if _, ok := brimbleMachines(netip.MustParsePrefix("10.8.0.1/30")); ok {
		t.Fatal("a network smaller than the block has no block")
	}
}

func TestCheckPeerRules(t *testing.T) {
	network := netip.MustParsePrefix("100.96.0.0/16")
	good := []*nodepb.PeerRule{{Source: "100.96.255.254", Ports: []*nodepb.PortRange{{Protocol: "tcp", First: 6443, Last: 6443}}}}
	if err := checkPeerRules(good, network); err != nil {
		t.Fatal(err)
	}
	for name, rule := range map[string]*nodepb.PeerRule{
		"outside the network": {Source: "10.0.0.1"},
		"a prefix":            {Source: "100.96.255.254/32"},
		"injection":           {Source: "100.96.255.254 -j ACCEPT"},
		"bad protocol":        {Source: "100.96.255.254", Ports: []*nodepb.PortRange{{Protocol: "all", First: 1, Last: 2}}},
	} {
		if err := checkPeerRules([]*nodepb.PeerRule{rule}, network); err == nil {
			t.Fatalf("%s must be refused", name)
		}
	}
	if err := checkPeerRules(make([]*nodepb.PeerRule, maxPeerRules+1), network); err == nil {
		t.Fatal("too many rules must be refused")
	}
}
