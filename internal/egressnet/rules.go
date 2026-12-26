package egressnet

import (
	"fmt"
	"sort"
	"strings"
	"time"
)

const tableRef = "inet " + Table

// Bootstrap starts with no authorised sources. Never delete/recreate this table
// during updates: its quota chains contain live connlimit and token-bucket state.
func Bootstrap() string {
	return fmt.Sprintf(`add table %s { comment "%s"; }
add set %s authorised { type ipv4_addr; flags timeout; size %d; }
add chain %s pre { type filter hook prerouting priority -310; policy accept; }
add chain %s input { type filter hook input priority -10; policy accept; }
add chain %s forward { type filter hook forward priority -10; policy accept; }
add chain %s lease
add chain %s lease_guard { type filter hook forward priority -20; policy accept; }
add rule %s lease_guard jump lease
add chain %s nat { type nat hook postrouting priority 99; policy accept; }
add chain %s outgoing
add chain %s incoming
add chain %s new_flow
add rule %s pre iifname "%s" drop
add rule %s input iifname "%s" drop
add rule %s forward iifname "%s" drop
add rule %s forward oifname "%s" drop
add rule %s lease iifname "%s" drop
add rule %s lease oifname "%s" drop
`, tableRef, Owner, tableRef, MaxSources, tableRef, tableRef, tableRef, tableRef, tableRef, tableRef, tableRef, tableRef, tableRef, tableRef, tableRef, Interface, tableRef, Interface, tableRef, Interface, tableRef, Interface, tableRef, Interface, tableRef, Interface)
}

// Close works on both directions, including existing connections, without
// depending on conntrack deletion or on a userspace watchdog remaining alive.
func Close() string { return "flush set " + tableRef + " authorised\n" }

func (p Profile) Renew(now time.Time) (string, error) {
	if err := p.Validate(now); err != nil {
		return "", err
	}
	var out strings.Builder
	out.WriteString(Close())
	fmt.Fprintf(&out, "flush chain %s lease\n", tableRef)
	if !p.Active {
		fmt.Fprintf(&out, "add rule %s lease iifname \"%s\" drop\nadd rule %s lease oifname \"%s\" drop\n", tableRef, Interface, tableRef, Interface)
		return out.String(), nil
	}
	if p.Version == 2 {
		// Membership remains until an explicitly newer revision withdraws it.
		// The set supports timeouts for legacy profiles but these entries have none.
		aliases := make([]string, 0, len(p.Sources))
		for _, source := range p.Sources {
			aliases = append(aliases, source.Alias)
		}
		sort.Strings(aliases)
		fmt.Fprintf(&out, "add element %s authorised { %s }\n", tableRef, strings.Join(aliases, ", "))
		return out.String(), nil
	}
	// Absolute kernel time also closes a batch rendered before a long process
	// suspension but committed after its deadline. A relative timeout alone
	// would incorrectly start a fresh window when that stale batch resumes.
	for _, direction := range []string{"iifname", "oifname"} {
		fmt.Fprintf(&out, "add rule %s lease %s \"%s\" meta time >= %d drop\n", tableRef, direction, Interface, p.ExpiresAt.Unix())
	}
	// Round down and allow no refresh from packet traffic. A dead controller or
	// daemon cannot extend these elements beyond the supplied absolute deadline.
	// LocalCommands bounds each nft check/apply to 15 seconds. Reserve both
	// command windows so commit latency cannot extend controller permission.
	remaining := (p.ExpiresAt.Sub(now) - 30*time.Second).Milliseconds()
	if remaining <= 0 {
		return "", fmt.Errorf("gateway permission has less than the 30-second command safety margin remaining")
	}
	aliases := make([]string, 0, len(p.Sources))
	for _, source := range p.Sources {
		aliases = append(aliases, fmt.Sprintf("%s timeout %dms", source.Alias, remaining))
	}
	sort.Strings(aliases)
	fmt.Fprintf(&out, "add element %s authorised { %s }\n", tableRef, strings.Join(aliases, ", "))
	return out.String(), nil
}

// Rules only creates missing immutable quota chains. Existing chains are never
// flushed, so pod movement and lease renewal preserve aggregate quota state.
func (p Profile) Rules(existing map[string]bool, now time.Time) (string, error) {
	if err := p.Validate(now); err != nil {
		return "", err
	}
	var out strings.Builder
	quotas := map[string]Quota{}
	for _, quota := range p.Quotas {
		quotas[quota.ID] = quota
		for _, suffix := range []string{"p", "n"} {
			chain := quota.chain(suffix)
			if existing[chain] {
				continue
			}
			fmt.Fprintf(&out, "add chain %s %s\n", tableRef, chain)
			if suffix == "p" {
				// One bucket for both directions; passing one alias does not get a
				// fresh budget. This runs before conntrack for outgoing traffic.
				fmt.Fprintf(
					&out,
					"add rule %s %s limit rate over %d/second burst %d packets drop\n",
					tableRef,
					chain,
					quota.PacketsPerSecond,
					quota.PacketsPerSecond,
				)
				fmt.Fprintf(
					&out,
					"add rule %s %s limit rate over %d bytes/second burst %d bytes drop\n",
					tableRef,
					chain,
					quota.BytesPerSecond,
					quota.BytesPerSecond,
				)
			} else {
				fmt.Fprintf(&out, "add rule %s %s ct count over %d drop\n", tableRef, chain, quota.Connections)
				fmt.Fprintf(&out, "add rule %s %s limit rate over %d/second burst %d packets drop\n", tableRef, chain, quota.NewConnectionsPerSecond, quota.NewConnectionsPerSecond)
			}
		}
	}
	for _, chain := range []string{"pre", "forward", "nat", "outgoing", "incoming", "new_flow"} {
		fmt.Fprintf(&out, "flush chain %s %s\n", tableRef, chain)
	}
	// Reject metadata/private/multicast destinations and gateway-local addresses
	// before conntrack. Gateway INPUT additionally rejects ALL decrypted traffic.
	fmt.Fprintf(
		&out,
		"add rule %s pre iifname \"%s\" ip daddr { 0.0.0.0/8, 10.0.0.0/8, 100.64.0.0/10, 127.0.0.0/8, 169.254.0.0/16, 172.16.0.0/12, 192.168.0.0/16, 224.0.0.0/3 } drop\n",
		tableRef,
		Interface,
	)
	fmt.Fprintf(&out, "add rule %s pre iifname \"%s\" ip saddr @authorised meta l4proto { tcp, udp } jump outgoing\n", tableRef, Interface)
	// outgoing accepts only into the next hooks; unknown/expired/IPv6 sources
	// reach this unconditional drop. No unrelated host forwarding is accepted.
	fmt.Fprintf(&out, "add rule %s pre iifname \"%s\" drop\n", tableRef, Interface)
	fmt.Fprintf(&out, "add rule %s pre ip saddr %s drop\n", tableRef, p.AliasPrefix)
	for _, source := range p.Sources {
		ids := []string{source.Tenant}
		if source.Application != "" {
			ids = append(ids, source.Application)
		}
		for _, id := range ids {
			q := quotas[id]
			fmt.Fprintf(&out, "add rule %s outgoing ip saddr %s jump %s\n", tableRef, source.Alias, q.chain("p"))
			fmt.Fprintf(&out, "add rule %s incoming ip daddr %s jump %s\n", tableRef, source.Alias, q.chain("p"))
			fmt.Fprintf(&out, "add rule %s new_flow ip saddr %s jump %s\n", tableRef, source.Alias, q.chain("n"))
		}
		for _, protocol := range []string{"tcp", "udp"} {
			fmt.Fprintf(
				&out,
				"add rule %s nat oifname \"%s\" ip saddr %s meta l4proto %s snat ip to %s:%d-%d\n",
				tableRef,
				p.WAN,
				source.Alias,
				protocol,
				source.GuestIP,
				source.FirstPort,
				source.LastPort,
			)
		}
	}
	fmt.Fprintf(&out, "add rule %s outgoing accept\nadd rule %s incoming accept\n", tableRef, tableRef)
	fmt.Fprintf(&out, "add rule %s forward ct state invalid drop\n", tableRef)
	fmt.Fprintf(
		&out,
		"add rule %s forward iifname \"%s\" oifname \"%s\" ip saddr @authorised ct direction original ct state new jump new_flow\n",
		tableRef,
		Interface,
		p.WAN,
	)
	fmt.Fprintf(
		&out,
		"add rule %s forward iifname \"%s\" oifname \"%s\" ip saddr @authorised ct direction original ct state { new, established } accept\n",
		tableRef,
		Interface,
		p.WAN,
	)
	fmt.Fprintf(
		&out,
		"add rule %s forward iifname \"%s\" oifname \"%s\" ip daddr @authorised ct direction reply ct state { established, related } jump incoming\n",
		tableRef,
		p.WAN,
		Interface,
	)
	fmt.Fprintf(&out, "add rule %s forward iifname \"%s\" drop\nadd rule %s forward oifname \"%s\" drop\n", tableRef, Interface, tableRef, Interface)
	renew, err := p.Renew(now)
	if err != nil {
		return "", err
	}
	out.WriteString(renew)
	return out.String(), nil
}
