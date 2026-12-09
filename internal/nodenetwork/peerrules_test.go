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
	rules := string(firewallRulesWithPeers(ports, hub))
	accept := strings.Index(rules, "-s 100.96.255.254/32 -p tcp --dport 6443:6443 -j ACCEPT")
	drop := strings.Index(rules, "-s 100.96.255.254/32 -j DROP")
	kubelet := strings.Index(rules, "--dport 10250:10250 -j ACCEPT")
	icmp := strings.Index(rules, "-p icmp -j ACCEPT")
	established := strings.Index(rules, "ESTABLISHED,RELATED")
	if established < 0 || accept < established || drop < accept || icmp < drop || kubelet < drop {
		t.Fatalf("the hub must be limited before any other accept:\n%s", rules)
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
