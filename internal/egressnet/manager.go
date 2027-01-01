package egressnet

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"
)

type Commands interface {
	Run(context.Context, []byte, string, ...string) ([]byte, error)
}

type Store interface {
	Load() (*State, error)
	Save(*State) error
}

// State is a durable high-water mark, not an operational-readiness receipt.
// Pending is written BEFORE mutation so a crash retry flushes possibly applied
// mappings, rather than assuming the last successful snapshot is still running.
type State struct {
	Desired    *Profile          `json:"desired,omitempty"`
	Topology   string            `json:"topology"`
	Epoch      uint64            `json:"epoch"`
	Revision   uint64            `json:"revision"`
	Digest     string            `json:"digest"`
	ExpiresAt  time.Time         `json:"expiresAt"`
	ObservedAt time.Time         `json:"observedAt"`
	Pending    bool              `json:"pending"`
	Quotas     map[string]string `json:"quotas"`
	Sources    []Source          `json:"sources"`
	Attempted  []Source          `json:"attempted,omitempty"`
}

type Manager struct {
	Commands   Commands
	Store      Store
	PrivateKey string
	Now        func() time.Time
	// One Manager is owned by one locked supervisor. These times retain Go's
	// monotonic clock, so wall-clock adjustment cannot extend an accepted lease.
	leaseValue    time.Time
	leaseDeadline time.Time
}

func (m *Manager) now() time.Time {
	if m.Now != nil {
		return m.Now()
	}
	return time.Now()
}

func (m *Manager) nft(ctx context.Context, rules string) error {
	if _, err := m.Commands.Run(ctx, []byte(rules), "nft", "--check", "-f", "-"); err != nil {
		return err
	}
	_, err := m.Commands.Run(ctx, []byte(rules), "nft", "-f", "-")
	return err
}

func (m *Manager) table(ctx context.Context) (bool, map[string]bool, error) {
	data, err := m.Commands.Run(ctx, nil, "nft", "-j", "list", "tables")
	if err != nil {
		return false, nil, err
	}
	var listing struct {
		NFTables []struct {
			Table *struct{ Family, Name string } `json:"table"`
		} `json:"nftables"`
	}
	if err := json.Unmarshal(data, &listing); err != nil {
		return false, nil, errors.New("invalid nft table inventory")
	}
	exists := false
	for _, item := range listing.NFTables {
		if item.Table != nil && item.Table.Family == "inet" && item.Table.Name == Table {
			exists = true
		}
	}
	if !exists {
		return false, map[string]bool{}, nil
	}
	data, err = m.Commands.Run(ctx, nil, "nft", "-j", "list", "table", "inet", Table)
	if err != nil {
		return false, nil, err
	}
	var details struct {
		NFTables []struct {
			Table *struct{ Family, Name, Comment string } `json:"table"`
			Chain *struct{ Name string }                  `json:"chain"`
		} `json:"nftables"`
	}
	if err := json.Unmarshal(data, &details); err != nil {
		return false, nil, errors.New("invalid nft owned-table inventory")
	}
	owned := false
	chains := map[string]bool{}
	for _, item := range details.NFTables {
		if item.Table != nil && item.Table.Family == "inet" && item.Table.Name == Table && item.Table.Comment == Owner {
			owned = true
		}
		if item.Chain != nil {
			chains[item.Chain.Name] = true
		}
	}
	if !owned {
		return false, nil, errors.New("refusing an nft table owned by another administrator")
	}
	return true, chains, nil
}

// Close never deletes shared firewall state. It can revoke our timed allow-set
// even when the profile or durable snapshot is corrupt or missing.
func (m *Manager) Close(ctx context.Context) error {
	exists, _, err := m.table(ctx)
	if err != nil || !exists {
		return err
	}
	return m.nft(ctx, Close())
}

// Apply installs Linux state only. It MUST NOT be reported as Ready without an
// external source observation and worker/controller convergence receipts.
func (m *Manager) Apply(ctx context.Context, p Profile) (resultErr error) {
	if m.Commands == nil || m.Store == nil {
		return errors.New("missing gateway command or durable-state adapter")
	}
	// An error on any path revokes a previously owned allow-set. If that fails,
	// its finite kernel timeout remains the final bound; report both errors.
	changing := false
	defer func() {
		if resultErr == nil {
			return
		}
		// Invalid/stale durable messages cannot revoke a valid installed policy.
		// A failed in-progress kernel mutation still closes uncertain forwarding.
		if p.Version == 2 && !changing {
			return
		}
		closeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		if err := m.Close(closeCtx); err != nil {
			resultErr = errors.Join(resultErr, fmt.Errorf("close gateway permission: %w", err))
		}
	}()
	now := m.now()
	if err := p.Validate(now); err != nil {
		return err
	}
	if p.Version == 1 && !m.leaseValue.Equal(p.ExpiresAt) {
		m.leaseValue, m.leaseDeadline = p.ExpiresAt, now.Add(p.ExpiresAt.Sub(now))
	}
	if p.Version == 1 && !m.leaseDeadline.After(now) {
		return errors.New("gateway permission expired on the monotonic clock")
	}
	// Use the remaining monotonic duration for every rendered kernel timeout.
	if p.Version == 1 {
		p.ExpiresAt = now.Add(m.leaseDeadline.Sub(now))
	}
	state, err := m.Store.Load()
	if err != nil {
		return err
	}
	exists, chains, err := m.table(ctx)
	if err != nil {
		return err
	}
	if state == nil && exists {
		return errors.New("owned table exists without durable high-water state; keep closed and recover explicitly")
	}
	digest := p.Digest()
	unchanged := false
	if state != nil {
		if state.Topology != p.topology() || p.Epoch < state.Epoch || (p.Epoch == state.Epoch && p.Revision < state.Revision) ||
			now.Before(state.ObservedAt.Add(-time.Second)) {
			return errors.New("stale gateway generation, topology change or clock rollback")
		}
		if p.Epoch == state.Epoch && p.Revision == state.Revision && digest != state.Digest {
			return errors.New("gateway policy changed without a new revision")
		}
		if p.Version == 1 && p.Epoch == state.Epoch && p.Revision == state.Revision && m.leaseValue.Before(state.ExpiresAt) {
			return errors.New("stale gateway lease renewal")
		}
		unchanged = exists && !state.Pending && state.Digest == digest
	} else {
		state = &State{Topology: p.topology(), Quotas: map[string]string{}}
		// A pre-existing private routing table/rule/interface cannot be adopted
		// merely by writing our ownership marker first.
		if err := m.checkResources(ctx, p, false, nil); err != nil {
			return err
		}
	}
	if state.Quotas == nil {
		return errors.New("invalid durable quota inventory")
	}
	if exists && !state.Pending {
		for _, name := range []string{"pre", "input", "forward", "lease", "lease_guard", "nat", "outgoing", "incoming", "new_flow"} {
			if !chains[name] {
				return errors.New("owned gateway firewall is incomplete; explicit recovery required")
			}
		}
		for _, quota := range p.Quotas {
			if state.Quotas[quota.ID] == hash(quota) && (!chains[quota.chain("p")] || !chains[quota.chain("n")]) {
				return errors.New("live quota chains disappeared; refuse to reset connection accounting")
			}
		}
	}
	if exists {
		complete := false
		if err := m.checkResources(ctx, p, true, &complete); err != nil {
			return err
		}
		unchanged = unchanged && complete
	}
	retiredQuotas := []string{}
	var quotaCleanup strings.Builder
	if p.Version == 2 {
		live := map[string]bool{}
		for _, q := range p.Quotas {
			live[q.ID] = true
		}
		for id, fingerprint := range state.Quotas {
			if live[id] {
				continue
			}
			raw, err := hex.DecodeString(fingerprint)
			if err != nil || len(raw) != 32 || strings.ToLower(fingerprint) != fingerprint {
				return errors.New("invalid retired quota fingerprint")
			}
			retiredQuotas = append(retiredQuotas, id)
		}
		sort.Strings(retiredQuotas)
		for _, id := range retiredQuotas {
			for _, suffix := range []string{"p", "n"} {
				chain := "q" + state.Quotas[id][:24] + suffix
				if chains[chain] {
					fmt.Fprintf(&quotaCleanup, "delete chain %s %s\n", tableRef, chain)
				}
			}
		}
	}
	for _, quota := range p.Quotas {
		fingerprint := hash(quota)
		if previous := state.Quotas[quota.ID]; previous != "" && previous != fingerprint {
			return errors.New("quota identity/budget changed; requires a fenced drain and explicit quota migration")
		}
		state.Quotas[quota.ID] = fingerprint
	}
	if len(state.Quotas)-len(retiredQuotas) > MaxQuotas {
		return errors.New("retained quota capacity exhausted; explicit drained maintenance required")
	}
	previousEpoch := state.Epoch
	wasPending := state.Pending
	previousAttempt := append([]Source(nil), state.Attempted...)
	state.Epoch, state.Revision, state.Digest = p.Epoch, p.Revision, digest
	state.ExpiresAt, state.ObservedAt = m.leaseValue, now
	if p.Version == 2 {
		state.ExpiresAt = time.Time{}
		desired := p
		state.Desired = &desired
	}
	state.Pending = true
	state.Attempted = append([]Source(nil), p.Sources...)
	if err := m.Store.Save(state); err != nil {
		return err
	}
	changing = true
	if !exists {
		if err := m.nft(ctx, Bootstrap()); err != nil {
			return err
		}
	}
	if unchanged {
		// Atomic lease refresh touches only set elements, never quota rules.
		renew, err := m.remaining(p).Renew(m.now())
		if err != nil {
			return err
		}
		if err := m.nft(ctx, renew+quotaCleanup.String()); err != nil {
			return err
		}
	} else {
		if p.Version == 1 {
			if err := m.nft(ctx, Close()); err != nil {
				return err
			}
		}
		if err := m.checkResources(ctx, p, true, nil); err != nil {
			return err
		}
		preview, err := m.remaining(p).Rules(chains, m.now())
		if err != nil {
			return err
		}
		if _, err := m.Commands.Run(ctx, []byte(preview), "nft", "--check", "-f", "-"); err != nil {
			return err
		}
		if err := m.configure(ctx, p); err != nil {
			return err
		}
		// Remove only changed/revoked mappings. An interrupted prior attempt or
		// ownership epoch change resets the union (v1 permits broken sessions).
		resetAll := wasPending || previousEpoch != p.Epoch || !p.Active || !exists
		for _, alias := range changedSources(state.Sources, previousAttempt, p.Sources, resetAll) {
			if err := m.flushSource(ctx, alias); err != nil {
				return err
			}
		}
		rules, err := m.remaining(p).Rules(chains, m.now())
		if err != nil {
			return err
		}
		if err := m.nft(ctx, rules+quotaCleanup.String()); err != nil {
			return err
		}
	}
	for _, id := range retiredQuotas {
		delete(state.Quotas, id)
	}
	state.Pending = false
	state.Sources = append([]Source(nil), p.Sources...)
	state.Attempted = nil
	return m.Store.Save(state)
}

func (m *Manager) remaining(p Profile) Profile {
	if p.Version == 2 {
		return p
	}
	now := m.now()
	p.ExpiresAt = now.Add(m.leaseDeadline.Sub(now))
	return p
}

func changedSources(previous, attempted, current []Source, all bool) []string {
	before, after := map[string]Source{}, map[string]Source{}
	for _, source := range previous {
		before[source.Alias] = source
	}
	for _, source := range attempted {
		before[source.Alias] = source
	}
	for _, source := range current {
		after[source.Alias] = source
	}
	changed := map[string]bool{}
	for alias, source := range before {
		if all || after[alias] != source {
			changed[alias] = true
		}
	}
	for alias, source := range after {
		if all || before[alias] != source {
			changed[alias] = true
		}
	}
	aliases := make([]string, 0, len(changed))
	for alias := range changed {
		aliases = append(aliases, alias)
	}
	sort.Strings(aliases)
	return aliases
}

// CommandError deliberately omits arguments/input (WireGuard private material
// reaches stdin). Diagnostics are bounded by LocalCommands.
type CommandError struct {
	Program string
	Code    int
	Detail  string
}

func (e *CommandError) Error() string {
	return fmt.Sprintf("%s failed (exit %d): %s", e.Program, e.Code, e.Detail)
}

func (m *Manager) flushSource(ctx context.Context, alias string) error {
	_, err := m.Commands.Run(ctx, nil, "conntrack", "-D", "--orig-src", alias)
	if err == nil {
		return nil
	}
	var commandErr *CommandError
	if errors.As(err, &commandErr) && commandErr.Code == 1 && strings.HasSuffix(strings.TrimSpace(commandErr.Detail), "0 flow entries have been deleted.") {
		return nil
	}
	return err
}

func (m *Manager) configure(ctx context.Context, p Profile) error {
	key, err := base64.StdEncoding.DecodeString(m.PrivateKey)
	if err != nil || len(key) != 32 || allZero(key) {
		return errors.New("missing valid gateway private key")
	}
	data, err := m.Commands.Run(ctx, nil, "ip", "-d", "-j", "link", "show")
	if err != nil {
		return err
	}
	var links []struct {
		Name  string `json:"ifname"`
		Alias string `json:"ifalias"`
		Info  struct {
			Kind string `json:"info_kind"`
		} `json:"linkinfo"`
	}
	if err := json.Unmarshal(data, &links); err != nil {
		return err
	}
	found := false
	for _, link := range links {
		if link.Name == Interface {
			if link.Alias != Owner || link.Info.Kind != "wireguard" {
				return errors.New("refusing an unowned gateway interface")
			}
			found = true
		}
	}
	run := func(name string, args ...string) error { _, err := m.Commands.Run(ctx, nil, name, args...); return err }
	if !found {
		if err := run("ip", "link", "add", "name", Interface, "alias", Owner, "type", "wireguard"); err != nil {
			return err
		}
	}
	var wg strings.Builder
	fmt.Fprintf(&wg, "[Interface]\nPrivateKey = %s\nListenPort = %d\n", m.PrivateKey, p.ListenPort)
	if p.Active {
		peers := map[string][]string{}
		for _, source := range p.Sources {
			peers[source.WorkerKey] = append(peers[source.WorkerKey], source.Alias+"/32")
		}
		keys := make([]string, 0, len(peers))
		for key := range peers {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		for _, key := range keys {
			sort.Strings(peers[key])
			fmt.Fprintf(&wg, "\n[Peer]\nPublicKey = %s\nAllowedIPs = %s\n", key, strings.Join(peers[key], ", "))
		}
	}
	if _, err := m.Commands.Run(ctx, []byte(wg.String()), "wg", "syncconf", Interface, "/dev/stdin"); err != nil {
		return err
	}
	for _, args := range [][]string{
		{"link", "set", "dev", Interface, "mtu", strconv.Itoa(int(p.MTU)), "up"},
		{"-4", "route", "replace", "table", RouteTable, "default", "via", p.Router, "dev", p.WAN, "onlink", "proto", "static"},
		{"-4", "route", "replace", "table", ReturnTable, p.AliasPrefix, "dev", Interface, "proto", "static"},
	} {
		if err := run("ip", args...); err != nil {
			return err
		}
	}
	// checkResources validated all reserved rules. Replacing them is not
	// supported by iproute2: add only those absent, without a delete/add gap.
	data, err = m.Commands.Run(ctx, nil, "ip", "-4", "-j", "rule", "show")
	if err != nil {
		return err
	}
	var rules []struct {
		Priority int `json:"priority"`
	}
	if err := json.Unmarshal(data, &rules); err != nil {
		return err
	}
	present := map[int]bool{}
	for _, rule := range rules {
		present[rule.Priority] = true
	}
	for _, spec := range []struct {
		priority         int
		direction, table string
	}{{18080, "to", ReturnTable}, {18081, "from", RouteTable}} {
		if !present[spec.priority] {
			if err := run("ip", "-4", "rule", "add", "priority", strconv.Itoa(spec.priority), spec.direction, p.AliasPrefix, "lookup", spec.table); err != nil {
				return err
			}
		}
	}
	return nil
}
