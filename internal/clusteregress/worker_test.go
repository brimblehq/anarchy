package clusteregress

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"os"
	"runtime"
	"strings"
	"testing"
	"time"
)

type commandStub struct {
	calls     []string
	ruleJSON  string
	handshake string
	foreign   bool
}

func (s *commandStub) Run(_ context.Context, input []byte, command string, args ...string) ([]byte, error) {
	call := command + " " + strings.Join(args, " ")
	s.calls = append(s.calls, call)
	switch call {
	case "nft -j list tables":
		return []byte(`{"nftables":[]}`), nil
	case "ip -d -j link show":
		if s.foreign {
			return []byte(`[{"ifname":"bregr1","ifalias":"somebody-else","linkinfo":{"info_kind":"wireguard"}}]`), nil
		}
		return []byte(`[]`), nil
	case "ip -4 -j rule show":
		if s.ruleJSON != "" {
			return []byte(s.ruleJSON), nil
		}
		return []byte(`[]`), nil
	case "wg show bregr1 latest-handshakes":
		return []byte(s.handshake), nil
	}
	return nil, nil
}

func workerConfig() Config {
	return Config{
		Version:         2,
		ClusterID:       "cluster-a",
		NodeID:          "node-a",
		Node:            "worker-a",
		Epoch:           1,
		Revision:        1,
		Sequence:        1,
		GatewayKey:      base64.StdEncoding.EncodeToString([]byte(strings.Repeat("a", 32))),
		GatewayEndpoint: "203.0.113.2:51821",
		MTU:             1380,
		NodeAlias:       "10.250.0.1",
		Default:         &Default{AssignmentID: "assignment-a", PublicIP: "203.0.113.20"},
		PodCIDR:         "10.42.0.0/16",
		InternalCIDRs:   []string{"10.42.0.0/16", "10.43.0.0/16", "100.96.0.0/16"},
		Aliases:         []Alias{{AssignmentID: "payments", IP: "10.250.0.2"}},
	}
}

func privateStateDir(t *testing.T) string {
	t.Helper()
	if runtime.GOOS != "linux" || os.Geteuid() != 0 {
		t.Skip("requires root on Linux for private-state filesystem checks")
	}
	dir, err := os.MkdirTemp("/run", "brimble-egress-unit-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(dir); err != nil {
			t.Error(err)
		}
	})
	return dir
}

func TestWithdrawalRemovesOnlyOwnedSourceRulesAndFencesReplay(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux private-state filesystem semantics")
	}
	s := &commandStub{
		ruleJSON: `[{"priority":18181,"src":"10.250.0.1","table":18180},{"priority":18182,"src":"10.250.0.2/32","table":18180},{"priority":18310,"src":"10.42.0.0/16","table":18180},{"priority":20000,"src":"all","table":99}]`,
	}
	c := workerConfig()
	m := Manager{Commands: s, Dir: privateStateDir(t)}
	if err := m.save(state{Config: c, Digest: c.Digest()}); err != nil {
		t.Fatal(err)
	}
	if err := m.Clear(context.Background()); err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(s.calls, "\n")
	for _, source := range []string{"from 10.250.0.1 lookup 18180", "from 10.250.0.2/32 lookup 18180", "from 10.42.0.0/16 lookup 18180"} {
		if !strings.Contains(joined, source) {
			t.Fatal("retired source route survived", joined)
		}
	}
	if strings.Contains(joined, "del priority 20000") {
		t.Fatal("unrelated routing rule changed")
	}
	s.calls = nil
	if err := m.Apply(context.Background(), c, true); err == nil {
		t.Fatal("disabled revision replayed")
	}
	if len(s.calls) != 0 {
		t.Fatal("stale replay touched host networking")
	}
}

func TestSourceRuleOwnershipRejectsForeignRules(t *testing.T) {
	c := workerConfig()
	s := &commandStub{ruleJSON: `[{"priority":18182,"src":"192.0.2.5","table":99}]`}
	m := Manager{Commands: s}
	if err := m.sourceRules(context.Background(), c, nil, true); err == nil {
		t.Fatal("foreign route adopted")
	}
	if len(s.calls) != 1 {
		t.Fatal("foreign routing was mutated", s.calls)
	}
}

func TestPodRepliesAreNotCapturedByAnUnconditionalSourceRoute(t *testing.T) {
	s := &commandStub{}
	if err := (Manager{Commands: s}).sourceRules(context.Background(), workerConfig(), nil, true); err != nil {
		t.Fatal(err)
	}
	for _, call := range s.calls {
		if strings.Contains(call, "rule add") && strings.Contains(call, "from 10.42.0.0/16") {
			t.Fatal("pod replies bypass the conntrack reply exemption", call)
		}
	}
}

func TestDefaultFallbackPreservesApplicationRoutingAndLocalDNS(t *testing.T) {
	c := workerConfig()
	rules := c.Rules(false, false)
	if strings.Contains(rules, "output meta nfproto ipv4 meta mark set") || strings.Contains(rules, "pre ip saddr 10.42.0.0/16 meta mark set") {
		t.Fatal("unavailable gateway still captured default traffic")
	}
	if !strings.Contains(rules, "ip saddr 10.250.0.2 meta mark set") || !strings.Contains(rules, "nat oifname \"bregr1\" ip saddr 10.250.0.2 return") {
		t.Fatal("app source fell through to cluster SNAT")
	}
	if strings.Index(rules, "fib daddr type local return") > strings.Index(rules, "ip saddr 10.250.0.2 meta mark set") {
		t.Fatal("local DNS captured by tunnel")
	}
	c.BlockDefault = true
	if !strings.Contains(c.Rules(false, false), "pre ip saddr 10.42.0.0/16 drop") {
		t.Fatal("draining traffic fell back")
	}
}

func TestDigestSeparatesRoutingIntentFromProbeRefresh(t *testing.T) {
	c := workerConfig()
	digest := c.Digest()
	c.Sequence++
	c.PublishAdmission = true
	c.Probes = []Probe{{Token: "fresh"}}
	if c.Digest() != digest {
		t.Fatal("probe/receipt refresh changed configuration digest")
	}
	c.Default.PublicIP = "203.0.113.21"
	if c.Digest() == digest {
		t.Fatal("source mapping change was invisible")
	}
}

func TestWorkerWireContractMatchesController(t *testing.T) {
	data, err := os.ReadFile("testdata/worker-v2.json")
	if err != nil {
		t.Fatal(err)
	}
	var c Config
	if err = json.Unmarshal(data, &c); err != nil {
		t.Fatal(err)
	}
	if digest := c.Digest(); digest != "a3cd9e05dced244335237ac2047008b21d6edbb5c1a08ac9a83f95dd76413a8d" {
		t.Fatal("controller/worker JSON contract diverged", digest)
	}
}

func TestHandshakeRejectsFutureAndExpiredSamples(t *testing.T) {
	now := time.Unix(1000, 0)
	for _, tc := range []struct {
		sample string
		want   bool
	}{{"key 0", false}, {"key 1001", false}, {"key 954", false}, {"key 955", true}} {
		m := Manager{Commands: &commandStub{handshake: tc.sample}}
		got, err := m.HandshakeFresh(context.Background(), now)
		if err != nil || got != tc.want {
			t.Fatalf("%s: %v %v", tc.sample, got, err)
		}
	}
}

func TestPendingIntentRepairsAfterRestartAndRejectsConflictingRevision(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux private-state filesystem semantics")
	}
	c := workerConfig()
	s := &commandStub{}
	m := Manager{Commands: s, Dir: privateStateDir(t), PrivateKey: base64.StdEncoding.EncodeToString([]byte(strings.Repeat("p", 32)))}
	if err := m.save(state{Config: c, Digest: c.Digest(), Pending: true}); err != nil {
		t.Fatal(err)
	}
	if err := m.Apply(context.Background(), c, true); err != nil {
		t.Fatal(err)
	}
	restored, err := m.load()
	if err != nil || restored.Pending {
		t.Fatal("pending intent did not converge", err)
	}
	altered := c
	altered.MTU = 1300
	s.calls = nil
	if err := m.Apply(context.Background(), altered, true); err == nil || len(s.calls) != 0 {
		t.Fatal("conflicting revision touched host", err)
	}
	data, _ := json.Marshal(restored)
	if strings.Contains(string(data), m.PrivateKey) {
		t.Fatal("private tunnel key copied into desired state")
	}
}
