package egressnet

import (
	"context"
	"strings"
	"testing"
	"time"
)

func TestDurablePolicyHasNoTrafficDeadline(t *testing.T) {
	now := time.Now()
	p := fixture(now)
	p.Version = 2
	p.ExpiresAt = time.Time{}
	if err := p.Validate(now.Add(24 * time.Hour)); err != nil {
		t.Fatal(err)
	}
	rules, err := p.Renew(now.Add(24 * time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(rules, "meta time") || strings.Contains(rules, " timeout ") {
		t.Fatal("durable forwarding still expires", rules)
	}
	p.ExpiresAt = now.Add(time.Minute)
	if p.Validate(now) == nil {
		t.Fatal("durable policy accepted an expiry")
	}
}

func TestDurableRestoreAndStaleWriterCannotRevoke(t *testing.T) {
	now := time.Now()
	p := fixture(now)
	p.Version = 2
	p.ExpiresAt = time.Time{}
	store := &memoryStore{}
	commands := &fakeCommands{bound: true}
	m := &Manager{Store: store, Commands: commands, PrivateKey: testKey(9), Now: func() time.Time { return now }}
	if err := m.Apply(context.Background(), p); err != nil {
		t.Fatal(err)
	}
	before := len(commands.inputs)
	stale := p
	stale.Epoch = 0
	if m.Apply(context.Background(), stale) == nil {
		t.Fatal("stale intent accepted")
	}
	if len(commands.inputs) != before {
		t.Fatal("stale intent changed live forwarding")
	}
	now = now.Add(24 * time.Hour)
	restarted := &Manager{Store: store, Commands: commands, PrivateKey: testKey(9), Now: func() time.Time { return now }}
	if err := restarted.RestoreDurable(context.Background()); err != nil {
		t.Fatal("restart depended on expired control permission", err)
	}
	state, err := store.Load()
	if err != nil || state.Desired == nil || state.Desired.Version != 2 || !state.ExpiresAt.IsZero() {
		t.Fatal("missing durable intent", err)
	}
}

func TestDurableWithdrawalSurvivesReboot(t *testing.T) {
	now := time.Now()
	p := fixture(now)
	p.Version = 2
	p.ExpiresAt = time.Time{}
	store := &memoryStore{}
	commands := &fakeCommands{bound: true}
	m := &Manager{Store: store, Commands: commands, PrivateKey: testKey(9), Now: func() time.Time { return now }}
	if err := m.Apply(context.Background(), p); err != nil {
		t.Fatal(err)
	}
	p.Revision++
	p.Active = false
	p.Sources = nil
	if err := m.Apply(context.Background(), p); err != nil {
		t.Fatal(err)
	}
	commands.exists = false
	commands.chains = nil
	if err := m.RestoreDurable(context.Background()); err != nil {
		t.Fatal(err)
	}
	state, _ := store.Load()
	if state.Desired.Active || len(state.Sources) != 0 {
		t.Fatal("retired sources resurrected")
	}
	last := commands.inputs[len(commands.inputs)-1]
	if !strings.Contains(last, "drop") {
		t.Fatal("inactive profile did not close forwarding")
	}
}

func TestDurableWithdrawalReclaimsOnlyRetiredQuotaChains(t *testing.T) {
	now := time.Now()
	p := fixture(now)
	p.Version = 2
	p.ExpiresAt = time.Time{}
	store := &memoryStore{}
	commands := &fakeCommands{bound: true}
	m := &Manager{Store: store, Commands: commands, PrivateKey: testKey(9), Now: func() time.Time { return now }}
	if err := m.Apply(context.Background(), p); err != nil {
		t.Fatal(err)
	}
	retired := p.Quotas[2]
	p.Quotas = p.Quotas[:2]
	p.Sources = p.Sources[1:]
	p.Revision++
	before := len(commands.inputs)
	if err := m.Apply(context.Background(), p); err != nil {
		t.Fatal(err)
	}
	saved, _ := store.Load()
	if _, present := saved.Quotas[retired.ID]; present {
		t.Fatal("retired quota accumulates permanently")
	}
	if len(saved.Quotas) != 2 {
		t.Fatal("live quotas were lost")
	}
	rules := strings.Join(commands.inputs[before:], "\n")
	if !strings.Contains(rules, "delete chain "+tableRef+" "+retired.chain("p")) {
		t.Fatal("retired kernel quota was not removed")
	}
	if strings.Contains(rules, "flush chain "+tableRef+" "+p.Quotas[0].chain("n")) {
		t.Fatal("live connection accounting was reset")
	}
}
