package nodenetwork

import (
	"context"
	"strings"
	"testing"
)

// withIPv6 pins whether the test host has IPv6, so command lists don't depend on the machine running the tests.
func withIPv6(t *testing.T, enabled bool) {
	t.Helper()
	before := ipv6Enabled
	ipv6Enabled = func() bool { return enabled }
	t.Cleanup(func() { ipv6Enabled = before })
}

func TestLoadBalancerPortOpensOnlyToTheLoadBalancerMachines(t *testing.T) {
	v4, v6 := splitFamilies([]string{"8.8.8.8", "2001:4860:4860::8888"})
	want4 := strings.Join([]string{
		"*filter",
		":BRIMBLE-LB - [0:0]",
		"-F BRIMBLE-LB",
		"-A BRIMBLE-LB -s 8.8.8.8/32 -j ACCEPT",
		"-A BRIMBLE-LB -j DROP",
		"COMMIT",
		"",
	}, "\n")
	if got := string(loadBalancerRules(v4)); got != want4 {
		t.Fatalf("IPv4 rules:\n%s", got)
	}
	if got := string(loadBalancerRules(v6)); !strings.Contains(got, "-A BRIMBLE-LB -s 2001:4860:4860::8888/128 -j ACCEPT") || strings.Contains(got, "8.8.8.8") {
		t.Fatalf("IPv6 rules:\n%s", got)
	}
	if got := string(loadBalancerRules(nil)); strings.Contains(got, "ACCEPT") || !strings.Contains(got, "-A BRIMBLE-LB -j DROP") {
		t.Fatalf("with no load balancer machines the port must stay shut:\n%s", got)
	}
}

func TestLoadBalancerSourcesMustBePlainAddresses(t *testing.T) {
	for _, bad := range []string{"0.0.0.0/0", "8.8.8.8 -j ACCEPT", "fe80::1%eth0", "::ffff:8.8.8.8", "08.8.8.8", "edge.example.com", ""} {
		if err := checkSources([]string{bad}); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
	if err := checkSources(make([]string, maxLoadBalancerSources+1)); err == nil {
		t.Error("accepted an unbounded list")
	}
	if err := checkSources([]string{"8.8.8.8", "2001:4860:4860::8888"}); err != nil {
		t.Fatal(err)
	}
}

// A host whose kernel has no IPv6 can't run ip6tables, and nothing there listens on IPv6 anyway.
func TestLoadBalancerFirewallSkipsIPv6WhenTheKernelHasNone(t *testing.T) {
	withIPv6(t, false)
	m := &machine{hasWG: true, hasIPTables: true}
	if err := (Manager{Commands: m}).applyLoadBalancerFirewall(context.Background(), []string{"8.8.8.8"}); err != nil {
		t.Fatal(err)
	}
	for _, command := range m.commands() {
		if strings.HasPrefix(command, "ip6tables") {
			t.Fatalf("ran %q without IPv6", command)
		}
	}
}

func TestLoadBalancerJumpsAreAddedOnce(t *testing.T) {
	withIPv6(t, true)
	m := &machine{hasWG: true, hasIPTables: true}
	manager := Manager{Commands: m}
	for range 2 {
		if err := manager.applyLoadBalancerFirewall(context.Background(), []string{"8.8.8.8"}); err != nil {
			t.Fatal(err)
		}
	}
	inserted := 0
	for _, command := range m.commands() {
		if strings.Contains(command, "-I INPUT") {
			inserted++
		}
	}
	if inserted != 2 {
		t.Fatalf("want one jump per address family, got %d inserts", inserted)
	}
}
