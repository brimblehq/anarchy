package egressnet

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

func fixture(now time.Time) Profile {
	return Profile{
		Version:     1,
		GatewayID:   "gateway-a",
		PoolID:      "region-pool",
		Epoch:       1,
		Revision:    1,
		ExpiresAt:   now.Add(80 * time.Second),
		Active:      true,
		WAN:         "eth0",
		Router:      "203.0.113.1",
		AliasPrefix: "10.250.0.0/16",
		ListenPort:  51821,
		MTU:         1380,
		Quotas: []Quota{
			{ID: "alice", Connections: 100, NewConnectionsPerSecond: 10, PacketsPerSecond: 1000, BytesPerSecond: 100000},
			{ID: "bob", Connections: 100, NewConnectionsPerSecond: 10, PacketsPerSecond: 1000, BytesPerSecond: 100000},
			{ID: "payments", Tenant: "alice", Connections: 20, NewConnectionsPerSecond: 5, PacketsPerSecond: 100, BytesPerSecond: 10000},
		},
		Sources: []Source{
			{
				Alias:       "10.250.0.10",
				WorkerKey:   testKey(1),
				Tenant:      "alice",
				Application: "payments",
				PublicIP:    "203.0.113.30",
				GuestIP:     "203.0.113.30",
				FirstPort:   10000,
				LastPort:    10999,
			},
			{
				Alias:     "10.250.0.11",
				WorkerKey: testKey(2),
				Tenant:    "alice",
				PublicIP:  "203.0.113.20",
				GuestIP:   "203.0.113.20",
				FirstPort: 10000,
				LastPort:  10999,
			},
			{Alias: "10.250.0.12", WorkerKey: testKey(3), Tenant: "bob", PublicIP: "203.0.113.20", GuestIP: "203.0.113.20", FirstPort: 11000, LastPort: 11999},
		},
	}
}
func testKey(value byte) string {
	key := make([]byte, 32)
	for i := range key {
		key[i] = value
	}
	return base64.StdEncoding.EncodeToString(key)
}

type memoryStore struct {
	data      []byte
	failFinal bool
}

func (s *memoryStore) Load() (*State, error) {
	if s.data == nil {
		return nil, nil
	}
	var state State
	err := json.Unmarshal(s.data, &state)
	return &state, err
}
func (s *memoryStore) Save(state *State) error {
	if s.failFinal && !state.Pending {
		return errors.New("disk failure")
	}
	data, err := json.Marshal(state)
	s.data = data
	return err
}

type fakeCommands struct {
	exists         bool
	chains         map[string]bool
	inputs         []string
	flushed        []string
	wgInputs       []string
	failWG         bool
	failNftCheck   bool
	bound          bool
	rules          string
	resourcesReady bool
}

func (f *fakeCommands) Run(_ context.Context, input []byte, name string, args ...string) ([]byte, error) {
	command := name + " " + strings.Join(args, " ")
	switch command {
	case "nft -j list tables":
		if !f.exists {
			return []byte(`{"nftables":[]}`), nil
		}
		return []byte(`{"nftables":[{"table":{"family":"inet","name":"` + Table + `"}}]}`), nil
	case "nft -j list table inet " + Table:
		items := []any{map[string]any{"table": map[string]string{"family": "inet", "name": Table, "comment": Owner}}}
		for chain := range f.chains {
			items = append(items, map[string]any{"chain": map[string]string{"name": chain}})
		}
		return json.Marshal(map[string]any{"nftables": items})
	case "ip -4 -j rule show":
		if f.rules != "" {
			return []byte(f.rules), nil
		}
		if f.resourcesReady {
			return []byte(`[{"priority":18080,"src":"all","dst":"10.250.0.0/16","table":18081},{"priority":18081,"src":"10.250.0.0/16","table":18080}]`), nil
		}
		return []byte(`[]`), nil
	case "ip -4 -j route show table all":
		if f.resourcesReady {
			return []byte(`[{"table":18080,"dst":"default","gateway":"203.0.113.1","dev":"eth0"},{"table":18081,"dst":"10.250.0.0/16","dev":"bregr0"}]`), nil
		}
		return []byte(`[]`), nil
	case "ip -d -j link show":
		if f.resourcesReady {
			return []byte(`[{"ifname":"eth0"},{"ifname":"bregr0","ifalias":"` + Owner + `","linkinfo":{"info_kind":"wireguard"}}]`), nil
		}
		return []byte(`[{"ifname":"eth0"}]`), nil
	case "sysctl -n net.ipv4.ip_forward":
		return []byte("1\n"), nil
	case "ip -4 -j addr show dev eth0":
		if !f.bound {
			return []byte(`[]`), nil
		}
		return []byte(`[{"addr_info":[{"local":"203.0.113.20"},{"local":"203.0.113.30"}]}]`), nil
	case "nft --check -f -":
		if f.failNftCheck && strings.Contains(string(input), "snat ip to") {
			return nil, errors.New("kernel lacks requested nft expression")
		}
		return nil, nil
	case "nft -f -":
		f.inputs = append(f.inputs, string(input))
		if strings.Contains(string(input), "add table ") {
			f.exists = true
		}
		if f.chains == nil {
			f.chains = map[string]bool{}
		}
		for _, line := range strings.Split(string(input), "\n") {
			if strings.HasPrefix(line, "add chain "+tableRef+" ") {
				fields := strings.Fields(line)
				f.chains[fields[4]] = true
			}
		}
		return nil, nil
	case "wg syncconf " + Interface + " /dev/stdin":
		if f.failWG {
			return nil, errors.New("wg failed")
		}
		f.wgInputs = append(f.wgInputs, string(input))
		return nil, nil
	}
	if strings.HasPrefix(command, "conntrack -D --orig-src ") {
		f.flushed = append(f.flushed, args[len(args)-1])
		return nil, &CommandError{Program: "conntrack", Code: 1, Detail: "conntrack v1.4.8 (conntrack-tools): 0 flow entries have been deleted."}
	}
	if name == "ip" && !strings.Contains(command, " -j ") {
		if strings.HasPrefix(command, "ip -4 rule add priority 18081 ") {
			f.resourcesReady = true
		}
		return nil, nil
	}
	return nil, fmt.Errorf("unexpected command %s", command)
}

func setup(t *testing.T) (*Manager, *fakeCommands, *memoryStore, Profile, *time.Time) {
	t.Helper()
	now := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)
	commands, store := &fakeCommands{bound: true}, &memoryStore{}
	m := &Manager{Commands: commands, Store: store, PrivateKey: testKey(9), Now: func() time.Time { return now }}
	return m, commands, store, fixture(now), &now
}

func TestSharedIPIsolationValidation(t *testing.T) {
	now := time.Now()
	if err := fixture(now).Validate(now); err != nil {
		t.Fatal(err)
	}
	cases := map[string]func(*Profile){
		"overlapping ports":        func(p *Profile) { p.Sources[2].FirstPort = 10999 },
		"foreign app":              func(p *Profile) { p.Sources[2].Application = "payments" },
		"duplicate alias":          func(p *Profile) { p.Sources[2].Alias = p.Sources[0].Alias },
		"missing parent":           func(p *Profile) { p.Quotas[2].Tenant = "nobody" },
		"unbounded lease":          func(p *Profile) { p.ExpiresAt = now.Add(91 * time.Second) },
		"shell input":              func(p *Profile) { p.WAN = "eth0;reboot" },
		"zero peer":                func(p *Profile) { p.Sources[0].WorkerKey = testKey(0) },
		"port capacity":            func(p *Profile) { p.Sources[0].LastPort = 10001 },
		"multiple public mappings": func(p *Profile) { p.Sources[2].GuestIP = "203.0.113.99" },
	}
	for name, change := range cases {
		t.Run(name, func(t *testing.T) {
			p := fixture(now)
			change(&p)
			if p.Validate(now) == nil {
				t.Fatal("unsafe inventory accepted")
			}
		})
	}
}

func TestRenewalPreservesQuotaAndWireGuardState(t *testing.T) {
	m, commands, store, p, now := setup(t)
	if err := m.Apply(context.Background(), p); err != nil {
		t.Fatal(err)
	}
	state, _ := store.Load()
	if state.Pending {
		t.Fatal("success remained pending")
	}
	initialInputs, initialWG, initialFlushes := len(commands.inputs), len(commands.wgInputs), len(commands.flushed)
	*now = now.Add(5 * time.Second)
	p.ExpiresAt = now.Add(80 * time.Second)
	if err := m.Apply(context.Background(), p); err != nil {
		t.Fatal(err)
	}
	if len(commands.inputs) != initialInputs+1 || len(commands.wgInputs) != initialWG || len(commands.flushed) != initialFlushes {
		t.Fatal("lease refresh reconfigured datapath")
	}
	renewal := commands.inputs[len(commands.inputs)-1]
	if !strings.HasPrefix(renewal, Close()) || strings.Contains(renewal, "ct count") || strings.Contains(renewal, "limit rate") ||
		!strings.Contains(renewal, "timeout 50000ms") ||
		!strings.Contains(renewal, fmt.Sprintf("meta time >= %d drop", p.ExpiresAt.Unix())) {
		t.Fatalf("unsafe renewal: %s", renewal)
	}
}

func TestChangedMappingFlushesOnlyAffectedAlias(t *testing.T) {
	m, commands, _, p, now := setup(t)
	if err := m.Apply(context.Background(), p); err != nil {
		t.Fatal(err)
	}
	commands.flushed = nil
	commands.inputs = nil
	*now = now.Add(5 * time.Second)
	p.Revision++
	p.ExpiresAt = now.Add(80 * time.Second)
	p.Sources[0].WorkerKey = testKey(4)
	if err := m.Apply(context.Background(), p); err != nil {
		t.Fatal(err)
	}
	if strings.Join(commands.flushed, ",") != "10.250.0.10" {
		t.Fatalf("unexpected flush %v", commands.flushed)
	}
	if commands.inputs[0] != Close() {
		t.Fatal("mapping changed before closing traffic")
	}
	rules := commands.inputs[len(commands.inputs)-1]
	if strings.Contains(rules, "ct count") || strings.Contains(rules, "flush chain "+tableRef+" q") {
		t.Fatal("policy update reset live quota rules")
	}
	if !strings.Contains(rules, "jump "+p.Quotas[0].chain("p")) || !strings.Contains(rules, "jump "+p.Quotas[2].chain("p")) {
		t.Fatal("tenant and app policing not both applied")
	}
}

func TestMissingOwnedRoutesAreRepairedBeforeRenewal(t *testing.T) {
	m, c, _, p, now := setup(t)
	if err := m.Apply(context.Background(), p); err != nil {
		t.Fatal(err)
	}
	c.resourcesReady = false
	c.inputs = nil
	wgCount := len(c.wgInputs)
	*now = now.Add(5 * time.Second)
	p.ExpiresAt = now.Add(80 * time.Second)
	if err := m.Apply(context.Background(), p); err != nil {
		t.Fatal(err)
	}
	if len(c.wgInputs) != wgCount+1 || !c.resourcesReady || c.inputs[0] != Close() {
		t.Fatal("renewed permission before repairing missing owned network resources")
	}
	if strings.Contains(c.inputs[len(c.inputs)-1], "ct count") {
		t.Fatal("repair reset quota accounting")
	}
}

func TestFailureAndReplayRemainClosed(t *testing.T) {
	for _, kind := range []string{"wg", "kernel", "disk", "stale", "same revision", "missing quota", "unbound guest", "foreign rule", "changed budget"} {
		t.Run(kind, func(t *testing.T) {
			m, c, s, p, now := setup(t)
			if err := m.Apply(context.Background(), p); err != nil {
				t.Fatal(err)
			}
			*now = now.Add(5 * time.Second)
			p.ExpiresAt = now.Add(80 * time.Second)
			p.Revision++
			switch kind {
			case "wg":
				c.failWG = true
			case "kernel":
				c.failNftCheck = true
			case "disk":
				s.failFinal = true
			case "stale":
				p.Epoch = 0
			case "same revision":
				p.Revision--
				p.Sources[0].WorkerKey = testKey(4)
			case "missing quota":
				delete(c.chains, p.Quotas[0].chain("n"))
			case "unbound guest":
				c.bound = false
				p.Revision--
			case "foreign rule":
				c.rules = `[{"priority":18080,"src":"all","dst":"0.0.0.0/0","table":18081}]`
			case "changed budget":
				p.Quotas[0].PacketsPerSecond++
			}
			if err := m.Apply(context.Background(), p); err == nil {
				t.Fatal("unsafe apply succeeded")
			}
			if c.inputs[len(c.inputs)-1] != Close() {
				t.Fatal("error did not revoke permission")
			}
		})
	}
}

func TestInterruptedApplyFlushesAttemptedSourcesOnRetry(t *testing.T) {
	m, c, s, p, now := setup(t)
	if err := m.Apply(context.Background(), p); err != nil {
		t.Fatal(err)
	}
	*now = now.Add(5 * time.Second)
	p.Revision++
	p.ExpiresAt = now.Add(80 * time.Second)
	p.Sources[0].Alias = "10.250.0.90"
	s.failFinal = true
	if m.Apply(context.Background(), p) == nil {
		t.Fatal("expected failed durable completion")
	}
	state, _ := s.Load()
	if !state.Pending {
		t.Fatal("interrupted operation lost durable pending fence")
	}
	s.failFinal = false
	c.flushed = nil
	if err := m.Apply(context.Background(), p); err != nil {
		t.Fatal(err)
	}
	if len(c.flushed) != 4 {
		t.Fatalf("crash retry did not flush old/new union: %v", c.flushed)
	}
}

func TestEpochChangeAndStandbyRevokeExistingMappings(t *testing.T) {
	m, c, _, p, now := setup(t)
	if err := m.Apply(context.Background(), p); err != nil {
		t.Fatal(err)
	}
	*now = now.Add(5 * time.Second)
	p.Epoch++
	p.Revision = 1
	p.Active = false
	p.ExpiresAt = now.Add(80 * time.Second)
	c.flushed = nil
	if err := m.Apply(context.Background(), p); err != nil {
		t.Fatal(err)
	}
	if len(c.flushed) != 3 || strings.Contains(c.wgInputs[len(c.wgInputs)-1], "[Peer]") || strings.Contains(c.inputs[len(c.inputs)-1], "add element") {
		t.Fatal("standby kept an active peer, flow or permission")
	}
}

func TestPortFlushDoesNotHideOperationalFailure(t *testing.T) {
	err := &CommandError{Program: "conntrack", Code: 1, Detail: "permission denied"}
	var target *CommandError
	if !errors.As(err, &target) || target.Code != 1 {
		t.Fatal("command failure lost exit status")
	}
	// The production helper is exercised with an empty table in every Apply
	// above; other failures must be returned, even with the same exit status.
	m := &Manager{Commands: commandFunc(func(context.Context, []byte, string, ...string) ([]byte, error) { return nil, err })}
	if m.flushSource(context.Background(), "10.250.0.1") == nil {
		t.Fatal("conntrack permission failure treated as an empty table")
	}
}

type commandFunc func(context.Context, []byte, string, ...string) ([]byte, error)

func (f commandFunc) Run(ctx context.Context, input []byte, name string, args ...string) ([]byte, error) {
	return f(ctx, input, name, args...)
}
