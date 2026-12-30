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
	"google.golang.org/protobuf/encoding/protojson"
)

var (
	hubKey  = base64.StdEncoding.EncodeToString([]byte(strings.Repeat("h", 32)))
	edgeKey = base64.StdEncoding.EncodeToString([]byte(strings.Repeat("e", 32)))
)

// withBrimbleMachines is config() plus an access hub and a load balancer edge, each with its peer rule, and the edge's
// inside address as a load balancer source next to a public edge IP.
func withBrimbleMachines() *nodepb.NetworkConfig {
	c := config()
	c.Peers = append(c.Peers,
		&nodepb.WireGuardPeer{PublicKey: hubKey, Endpoint: "203.0.113.20:51820", AllowedIps: []string{"100.96.255.254/32"}},
		&nodepb.WireGuardPeer{PublicKey: edgeKey, Endpoint: "203.0.113.30:40001", AllowedIps: []string{"100.96.255.240/32"}},
	)
	c.PeerRules = []*nodepb.PeerRule{
		{Source: "100.96.255.254", Ports: []*nodepb.PortRange{{Protocol: "tcp", First: 6443, Last: 6443}}},
		{Source: "100.96.255.240", Ports: []*nodepb.PortRange{{Protocol: "tcp", First: 10443, Last: 10443}}},
	}
	c.LoadBalancerSources = []string{"198.51.100.1", "100.96.255.240"}
	return c
}

func TestWithoutBrimbleMachinesKeepsNodesAndPublicSources(t *testing.T) {
	original := withBrimbleMachines()
	stripped, changed := withoutBrimbleMachines(original)
	if !changed {
		t.Fatal("hubs and edges were not seen")
	}
	if len(stripped.GetPeers()) != 1 || stripped.GetPeers()[0].GetAllowedIps()[0] != "100.96.0.1/32" {
		t.Fatalf("peers = %v, want only the node", stripped.GetPeers())
	}
	if len(stripped.GetPeerRules()) != 0 {
		t.Fatalf("peer rules = %v, want none", stripped.GetPeerRules())
	}
	if !slices.Equal(stripped.GetLoadBalancerSources(), []string{"198.51.100.1"}) {
		t.Fatalf("sources = %v, want only the public edge IP", stripped.GetLoadBalancerSources())
	}
	if len(original.GetPeers()) != 3 || len(original.GetPeerRules()) != 2 {
		t.Fatal("the original configuration was changed")
	}
	if _, changed := withoutBrimbleMachines(config()); changed {
		t.Fatal("a network with no hubs or edges was reported as changed")
	}
}

func TestSyncConfirmsOnlyWhenTheNetworkMatches(t *testing.T) {
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	m := &machine{hasWG: true, hasIPTables: true, hasInterface: true}
	a := &agent{config: withBrimbleMachines()}
	manager := newManager(t, m, a)
	manager.Now = func() time.Time { return now }
	var applied string
	if err := manager.Sync(context.Background(), &applied); err != nil {
		t.Fatal(err)
	}
	if at, ok := manager.confirmedAt(); !ok || !at.Equal(now) {
		t.Fatalf("confirmed at %v, %v; want %v", at, ok, now)
	}
	// A network that can't be applied is not confirmed.
	now = now.Add(2 * time.Minute)
	a.config = &nodepb.NetworkConfig{}
	if err := manager.Sync(context.Background(), &applied); err == nil {
		t.Fatal("an invalid network was applied")
	}
	if at, _ := manager.confirmedAt(); !at.Equal(now.Add(-2 * time.Minute)) {
		t.Fatalf("an unapplied network moved the confirmation to %v", at)
	}
}

// The node can't hear of a revocation while the cluster service is unreachable. Within the grace nothing changes;
// after it, hubs and edges leave wg0 and the node's other peers stay; the next answer is applied in full again.
func TestUnreachableClusterServiceExpiresBrimbleMachines(t *testing.T) {
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	m := &machine{hasWG: true, hasIPTables: true, hasInterface: true}
	a := &agent{config: withBrimbleMachines()}
	manager := newManager(t, m, a)
	manager.Now = func() time.Time { return now }
	var applied string
	if err := manager.Sync(context.Background(), &applied); err != nil {
		t.Fatal(err)
	}
	full := applied

	a.err = errors.New("unavailable")
	now = now.Add(BrimbleMachineGrace - time.Minute)
	m.calls = nil
	if err := manager.Sync(context.Background(), &applied); err == nil || len(m.changes()) != 0 {
		t.Fatalf("within the grace: %v, %v", err, m.changes())
	}

	now = now.Add(time.Minute)
	if err := manager.Sync(context.Background(), &applied); err == nil {
		t.Fatal("the failed call was not reported")
	}
	conf := syncconfInput(m)
	if strings.Contains(conf, hubKey) || strings.Contains(conf, edgeKey) || !strings.Contains(conf, peerKey) {
		t.Fatalf("after the grace wg0 should hold only the node:\n%s", conf)
	}
	if saved := savedNetwork(t, manager); len(saved.GetPeers()) != 1 || len(saved.GetPeerRules()) != 0 {
		t.Fatalf("saved network still has hubs or edges: %v", saved)
	}
	if applied != "" {
		t.Fatal("applied was not cleared, so the same answer later would be skipped")
	}

	m.calls = nil
	if err := manager.Sync(context.Background(), &applied); err == nil || len(m.changes()) != 0 {
		t.Fatalf("an already stripped network was applied again: %v", m.changes())
	}

	a.err = nil
	if err := manager.Sync(context.Background(), &applied); err != nil {
		t.Fatal(err)
	}
	if applied != full || !strings.Contains(syncconfInput(m), edgeKey) {
		t.Fatal("the cluster service's unchanged answer was not applied again after the expiry")
	}
}

// wg0 can disappear while the cluster service is down too. The node then goes by the last network it knows: with its
// hubs and edges within the grace, without them after it.
func TestUnreachableClusterServiceStillRepairsWG0(t *testing.T) {
	for name, test := range map[string]struct {
		outage time.Duration
		peers  []string
	}{
		"within the grace": {time.Hour, []string{peerKey, hubKey, edgeKey}},
		"after the grace":  {BrimbleMachineGrace, []string{peerKey}},
	} {
		t.Run(name, func(t *testing.T) {
			now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
			m := &machine{hasWG: true, hasIPTables: true}
			a := &agent{config: withBrimbleMachines()}
			manager := newManager(t, m, a)
			manager.Now = func() time.Time { return now }
			var applied string
			if err := manager.Sync(context.Background(), &applied); err != nil {
				t.Fatal(err)
			}
			full := applied

			a.err = errors.New("unavailable")
			now = now.Add(test.outage)
			m.hasInterface = false
			if err := manager.Sync(context.Background(), &applied); err == nil {
				t.Fatal("the failed call was not reported")
			}
			if !m.hasInterface || !m.up || !slices.Equal(m.peers, test.peers) {
				t.Fatalf("wg0 was not repaired: exists %v, up %v, peers %v", m.hasInterface, m.up, m.peers)
			}
			if applied != "" {
				t.Fatal("applied was not cleared, so a different rule in the next answer could be missed")
			}

			a.err = nil
			if err := manager.Sync(context.Background(), &applied); err != nil || applied != full || len(m.peers) != 3 {
				t.Fatalf("the next answer was not applied in full: %v, peers %v", err, m.peers)
			}
		})
	}
}

// A revocation that was only partly applied is newer than the saved network: a repair must not bring the hub back.
func TestRepairPrefersAPartlyAppliedNetwork(t *testing.T) {
	m := &machine{hasWG: true, hasIPTables: true}
	a := &agent{config: withBrimbleMachines()}
	manager := newManager(t, m, a)
	var applied string
	if err := manager.Sync(context.Background(), &applied); err != nil {
		t.Fatal(err)
	}
	a.config = config()
	manager.Commands = failing{machine: m, command: "wg syncconf"}
	if err := manager.Sync(context.Background(), &applied); err == nil {
		t.Fatal("a half applied network was not reported")
	}
	manager.Commands = m
	a.err = errors.New("unavailable")
	m.hasInterface = false
	if err := manager.Sync(context.Background(), &applied); err == nil {
		t.Fatal("the failed call was not reported")
	}
	if !m.up || !slices.Equal(m.peers, []string{peerKey}) {
		t.Fatalf("the repair used the older network: up %v, peers %v", m.up, m.peers)
	}
}

func TestBootLeavesOutBrimbleMachinesUnlessRecentlyConfirmed(t *testing.T) {
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	m := &machine{hasWG: true, hasIPTables: true, hasInterface: true}
	manager := newManager(t, m, &agent{config: withBrimbleMachines()})
	manager.Now = func() time.Time { return now }
	var applied string
	if err := manager.Sync(context.Background(), &applied); err != nil {
		t.Fatal(err)
	}

	m.calls = nil
	now = now.Add(time.Hour)
	if err := manager.Up(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(syncconfInput(m), edgeKey) {
		t.Fatal("a recently confirmed network lost its edge at boot")
	}

	m.calls = nil
	now = now.Add(BrimbleMachineGrace)
	if err := manager.Up(context.Background()); err != nil {
		t.Fatal(err)
	}
	if conf := syncconfInput(m); strings.Contains(conf, edgeKey) || strings.Contains(conf, hubKey) || !strings.Contains(conf, peerKey) {
		t.Fatalf("a stale network kept hubs or edges at boot:\n%s", conf)
	}

	// No confirmation at all (an agent from before this change, or a lost file) also boots without them.
	if err := manager.Apply(context.Background(), withBrimbleMachines()); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(manager.Dir, confirmedFile)); err != nil {
		t.Fatal(err)
	}
	m.calls = nil
	if err := manager.Up(context.Background()); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(syncconfInput(m), edgeKey) {
		t.Fatal("a never-confirmed network kept its edge at boot")
	}
}

func TestClockJumpBackCountsAsExpired(t *testing.T) {
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	manager := newManager(t, &machine{hasWG: true, hasIPTables: true, hasInterface: true}, &agent{config: config()})
	manager.Now = func() time.Time { return now }
	var applied string
	if err := manager.Sync(context.Background(), &applied); err != nil {
		t.Fatal(err)
	}
	now = now.Add(-time.Hour)
	if !manager.confirmationExpired() {
		t.Fatal("a confirmation from the future was trusted")
	}
}

// syncconfInput is the configuration given to the last `wg syncconf`.
func syncconfInput(m *machine) string {
	var conf string
	for _, c := range m.calls {
		if c.name == "wg" && len(c.args) > 0 && c.args[0] == "syncconf" {
			conf = c.input
		}
	}
	return conf
}

func savedNetwork(t *testing.T, manager Manager) *nodepb.NetworkConfig {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(manager.Dir, stateFile))
	if err != nil {
		t.Fatal(err)
	}
	var config nodepb.NetworkConfig
	if err := protojson.Unmarshal(data, &config); err != nil {
		t.Fatal(err)
	}
	return &config
}
