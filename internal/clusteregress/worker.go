// Package clusteregress configures opt-in cluster routing. It does not install a
// CNI plugin, intercept pod creation, or require a live controller to forward.
package clusteregress

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/brimblehq/anarchy/internal/ciliumegress"
	"github.com/brimblehq/anarchy/internal/egressnet"
)

const Interface = "bregr1"
const Table = "brimble_cluster_egress_v2"
const Owner = "brimble-cluster-egress-v2"
const RouteTable = "18180"
const RulePriority = "18180"
const Mark = "0x42470000/0xffff0000"
const StateDir = "/var/lib/brimble/cluster-egress"

type Default struct {
	AssignmentID string `json:"assignmentId"`
	PublicIP     string `json:"publicIp"`
}
type Alias struct {
	AssignmentID string `json:"assignmentId"`
	IP           string `json:"ip"`
}
type Exemption struct {
	CIDR     string `json:"cidr"`
	HostOnly bool   `json:"hostOnly"`
}
type Config struct {
	HostRouting        bool                   `json:"hostRouting,omitempty"`
	MonitorAssignments []MonitorAssignment    `json:"monitorAssignments,omitempty"`
	Version            int                    `json:"version"`
	ClusterID          string                 `json:"clusterId"`
	NodeID             string                 `json:"nodeId"`
	Node               string                 `json:"node"`
	Epoch              uint64                 `json:"epoch"`
	Revision           uint64                 `json:"revision"`
	Sequence           uint64                 `json:"sequence"`
	GatewayKey         string                 `json:"gatewayKey"`
	GatewayEndpoint    string                 `json:"gatewayEndpoint"`
	MTU                uint16                 `json:"mtu"`
	NodeAlias          string                 `json:"nodeAlias"`
	Default            *Default               `json:"default,omitempty"`
	Aliases            []Alias                `json:"aliases"`
	PodCIDR            string                 `json:"podCidr"`
	InternalCIDRs      []string               `json:"internalCidrs"`
	Exemptions         []Exemption            `json:"exemptions"`
	BlockDefault       bool                   `json:"blockDefault"`
	Apps               *ciliumegress.Snapshot `json:"apps,omitempty"`
	WebhookCert        string                 `json:"webhookCert,omitempty"`
	WebhookKey         string                 `json:"webhookKey,omitempty"`
	WebhookCA          string                 `json:"webhookCa,omitempty"`
	PublishAdmission   bool                   `json:"publishAdmission"`
	Probes             []Probe                `json:"probes,omitempty"`
	ObserverURL        string                 `json:"observerUrl,omitempty"`
}

type MonitorAssignment struct {
	ID        string `json:"id"`
	Namespace string `json:"namespace"`
	PublicIP  string `json:"publicIp"`
}
type Probe struct {
	URL          string `json:"url"`
	Token        string `json:"token"`
	IP           string `json:"ip"`
	AssignmentID string `json:"assignmentId"`
}
type Report struct {
	Version          int    `json:"version"`
	Epoch            uint64 `json:"epoch"`
	Revision         uint64 `json:"revision"`
	Sequence         uint64 `json:"sequence"`
	Digest           string `json:"digest"`
	Applied          bool   `json:"applied"`
	WebhookListening bool   `json:"webhookListening"`
	Health           string `json:"health"`
	Detail           string `json:"detail,omitempty"`
	ObservedIP       string `json:"observedIp,omitempty"`
}

// state keeps Config as the last configuration that was fully applied while Next is being applied, so cleanup still
// knows the old addresses after a restart. Pending without Next means Config itself was never fully applied.
type state struct {
	Config     Config  `json:"config"`
	Pending    bool    `json:"pending"`
	Digest     string  `json:"digest"`
	Disabled   bool    `json:"disabled"`
	Next       *Config `json:"next,omitempty"`
	NextDigest string  `json:"nextDigest,omitempty"`
	// Leftover are addresses of earlier Next configurations that were replaced before they finished applying.
	Leftover []string `json:"leftover,omitempty"`
}

// latest is the newest configuration this worker accepted, applied or not.
func (s *state) latest() (Config, string) {
	if s.Next != nil {
		return *s.Next, s.NextDigest
	}
	return s.Config, s.Digest
}

// addresses are all the tunnel addresses this worker may have set up.
func (s *state) addresses() []string {
	all := append(s.Config.addresses(), s.Leftover...)
	if s.Next != nil {
		all = append(all, s.Next.addresses()...)
	}
	slices.Sort(all)
	return slices.Compact(all)
}

// applying is the state to save before the host changes to c.
func (s *state) applying(c Config, digest string) state {
	if s == nil || s.Next == nil && s.Digest == digest {
		return state{Config: c, Digest: digest, Pending: true}
	}
	next := state{Config: s.Config, Digest: s.Digest, Pending: true, Next: &c, NextDigest: digest, Leftover: s.Leftover}
	if s.Next != nil && s.NextDigest != digest {
		next.Leftover = append(slices.Clone(s.Leftover), s.Next.addresses()...)
		slices.Sort(next.Leftover)
		next.Leftover = slices.Compact(next.Leftover)
	}
	return next
}

type Manager struct {
	Commands   egressnet.Commands
	Dir        string
	PrivateKey string
}

func (c Config) Validate() error {
	if c.Version != 2 || c.ClusterID == "" || c.NodeID == "" || c.Node == "" || c.Epoch == 0 || c.Revision == 0 || c.Sequence == 0 || c.MTU < 1280 ||
		c.MTU > 1420 {
		return errors.New("invalid worker configuration identity/revision/MTU")
	}
	key, err := base64.StdEncoding.DecodeString(c.GatewayKey)
	if err != nil || len(key) != 32 || base64.StdEncoding.EncodeToString(key) != c.GatewayKey {
		return errors.New("invalid gateway public key")
	}
	if _, err = netip.ParseAddrPort(c.GatewayEndpoint); err != nil {
		return errors.New("invalid gateway endpoint")
	}
	used := map[string]bool{}
	for _, ip := range append([]string{c.NodeAlias}, aliasIPs(c.Aliases)...) {
		a, err := netip.ParseAddr(ip)
		if err != nil || !a.Is4() || !a.IsPrivate() || a.String() != ip || used[ip] {
			return errors.New("invalid or duplicate worker source address")
		}
		used[ip] = true
	}
	if len(c.Aliases) > 128 || len(c.InternalCIDRs) > 512 || len(c.Exemptions) > 512 {
		return errors.New("worker routing configuration exceeds bounds")
	}
	for _, cidr := range append([]string{c.PodCIDR}, c.InternalCIDRs...) {
		if err := prefix(cidr); err != nil {
			return err
		}
	}
	for _, e := range c.Exemptions {
		if err := prefix(e.CIDR); err != nil {
			return err
		}
	}
	if c.Default != nil {
		a, err := netip.ParseAddr(c.Default.PublicIP)
		if err != nil || !a.Is4() || !a.IsGlobalUnicast() || c.Default.AssignmentID == "" {
			return errors.New("invalid default assignment")
		}
	}
	if c.Apps != nil {
		if err := c.Apps.Validate(); err != nil {
			return err
		}
		if c.WebhookCA == "" || c.WebhookCert == "" || c.WebhookKey == "" {
			return errors.New("cluster application state requires webhook TLS material")
		}
	}
	return nil
}
func prefix(s string) error {
	p, e := netip.ParsePrefix(s)
	if e != nil || !p.Addr().Is4() || p != p.Masked() || p.Bits() == 0 {
		return errors.New("invalid canonical IPv4 route prefix")
	}
	return nil
}
func aliasIPs(a []Alias) []string {
	r := make([]string, 0, len(a))
	for _, v := range a {
		r = append(r, v.IP)
	}
	sort.Strings(r)
	return r
}

// addresses are the tunnel addresses c needs on this worker: its own, then the aliases.
func (c Config) addresses() []string {
	return append([]string{c.NodeAlias}, aliasIPs(c.Aliases)...)
}

func (c Config) Digest() string {
	c.Sequence = 0
	c.Probes = nil
	c.PublishAdmission = false
	data, _ := json.Marshal(c)
	var canonical any
	_ = json.Unmarshal(data, &canonical)
	data, _ = json.Marshal(canonical)
	return fingerprint(data)
}
func (m Manager) dir() string {
	if m.Dir != "" {
		return m.Dir
	}
	return StateDir
}

func (m Manager) load() (*state, error) {
	data, err := egressnet.ReadPrivateFile(m.dir() + "/state.json")
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var s state
	if json.Unmarshal(data, &s) != nil || s.Config.Validate() != nil || s.Digest != s.Config.Digest() {
		return nil, errors.New("invalid worker durable state")
	}
	if s.Next != nil && (!s.Pending || s.Next.Validate() != nil || s.NextDigest != s.Next.Digest()) {
		return nil, errors.New("invalid pending worker configuration")
	}
	for _, ip := range s.Leftover {
		if address, err := netip.ParseAddr(ip); err != nil || !address.Is4() {
			return nil, errors.New("invalid leftover worker address")
		}
	}
	return &s, nil
}
func (m Manager) save(s state) error {
	data, err := json.Marshal(s)
	if err != nil {
		return err
	}
	return egressnet.WritePrivateFile(m.dir()+"/state.json", data)
}
func (m Manager) run(ctx context.Context, input []byte, name string, args ...string) error {
	_, err := m.Commands.Run(ctx, input, name, args...)
	return err
}

func (m Manager) ownedTable(ctx context.Context) (bool, error) {
	data, err := m.Commands.Run(ctx, nil, "nft", "-j", "list", "tables")
	if err != nil {
		return false, err
	}
	var list struct {
		NFTables []struct {
			Table *struct{ Family, Name string } `json:"table"`
		} `json:"nftables"`
	}
	if json.Unmarshal(data, &list) != nil {
		return false, errors.New("invalid nftables inventory")
	}
	found := false
	for _, v := range list.NFTables {
		if v.Table != nil && v.Table.Family == "inet" && v.Table.Name == Table {
			found = true
		}
	}
	if !found {
		return false, nil
	}
	data, err = m.Commands.Run(ctx, nil, "nft", "-j", "list", "table", "inet", Table)
	if err != nil {
		return false, err
	}
	var details struct {
		NFTables []struct {
			Table *struct{ Family, Name, Comment string } `json:"table"`
		} `json:"nftables"`
	}
	if json.Unmarshal(data, &details) != nil {
		return false, errors.New("invalid owned table inventory")
	}
	for _, v := range details.NFTables {
		if v.Table != nil && v.Table.Family == "inet" && v.Table.Name == Table && v.Table.Comment == Owner {
			return true, nil
		}
	}
	return false, errors.New("worker table is not owned by Brimble")
}

func (c Config) Rules(existing, route bool) string {
	var out strings.Builder
	ref := "inet " + Table
	if existing {
		fmt.Fprintf(&out, "delete table %s\n", ref)
	}
	fmt.Fprintf(&out, "add table %s { comment \"%s\"; }\n", ref, Owner)
	fmt.Fprintf(
		&out,
		"add chain %s output { type route hook output priority -140; policy accept; }\nadd chain %s pre { type filter hook prerouting priority -140; policy accept; }\nadd chain %s nat { type nat hook postrouting priority 100; policy accept; }\n",
		ref,
		ref,
		ref,
	)
	endpoint, _ := netip.ParseAddrPort(c.GatewayEndpoint)
	for _, chain := range []string{"output", "pre"} {
		fmt.Fprintf(&out, "add rule %s %s ct direction reply return\n", ref, chain)
		// Loopback and host-local service destinations must use the local table.
		// This includes systemd-resolved's stub, not a general DNS bypass.
		fmt.Fprintf(&out, "add rule %s %s fib daddr type local return\n", ref, chain)
		fmt.Fprintf(&out, "add rule %s %s ip daddr %s return\n", ref, chain, endpoint.Addr())
		for _, cidr := range c.InternalCIDRs {
			fmt.Fprintf(&out, "add rule %s %s ip daddr %s return\n", ref, chain, cidr)
		}
		for _, e := range c.Exemptions {
			if !e.HostOnly || chain == "output" {
				fmt.Fprintf(&out, "add rule %s %s ip daddr %s return\n", ref, chain, e.CIDR)
			}
		}
		if c.Default != nil {
			fmt.Fprintf(&out, "add rule %s %s meta nfproto ipv6 ip6 daddr != { ::1/128, fc00::/7, fe80::/10 } drop\n", ref, chain)
		}
		if chain == "pre" {
			fmt.Fprintf(&out, "add rule %s pre iifname \"wg0\" return\nadd rule %s pre iifname \"%s\" return\n", ref, ref, Interface)
		}
		for _, a := range c.Aliases {
			fmt.Fprintf(&out, "add rule %s %s ip saddr %s meta mark set 0x42470000 return\n", ref, chain, a.IP)
		}
		fmt.Fprintf(&out, "add rule %s %s ip saddr %s meta mark set 0x42470000 return\n", ref, chain, c.NodeAlias)
		if c.BlockDefault {
			if chain == "output" {
				fmt.Fprintf(&out, "add rule %s %s meta nfproto ipv4 drop\n", ref, chain)
			} else {
				fmt.Fprintf(&out, "add rule %s %s ip saddr %s drop\n", ref, chain, c.PodCIDR)
			}
		}
		if c.Default != nil && route {
			if chain == "output" {
				fmt.Fprintf(&out, "add rule %s output meta nfproto ipv4 meta mark set 0x42470000\n", ref)
			} else {
				fmt.Fprintf(&out, "add rule %s pre ip saddr %s meta mark set 0x42470000\n", ref, c.PodCIDR)
			}
		}
	}
	// Application sources are already translated by Cilium. Never replace them
	// with the cluster alias; ordinary pod/host traffic shares the node alias.
	for _, a := range c.Aliases {
		fmt.Fprintf(&out, "add rule %s nat oifname \"%s\" ip saddr %s return\n", ref, Interface, a.IP)
	}
	if c.Default != nil {
		fmt.Fprintf(&out, "add rule %s nat oifname \"%s\" snat ip to %s\n", ref, Interface, c.NodeAlias)
	}
	return out.String()
}

func (m Manager) Apply(ctx context.Context, c Config, route bool) error {
	if m.Commands == nil {
		return errors.New("worker command adapter is required")
	}
	if err := c.Validate(); err != nil {
		return err
	}
	previous, err := m.load()
	if err != nil {
		return err
	}
	digest := c.Digest()
	if previous != nil {
		old, oldDigest := previous.latest()
		if previous.Disabled && (c.Epoch < old.Epoch || c.Epoch == old.Epoch && c.Revision <= old.Revision) {
			return errors.New("withdrawn worker configuration cannot be replayed")
		}
		if old.ClusterID != c.ClusterID || old.NodeID != c.NodeID || c.Epoch < old.Epoch || c.Epoch == old.Epoch && c.Revision < old.Revision ||
			c.Epoch == old.Epoch && c.Revision == old.Revision && oldDigest != digest {
			return errors.New("stale or conflicting worker routing revision")
		}
	}
	exists, err := m.ownedTable(ctx)
	if err != nil {
		return err
	}
	if previous == nil && exists {
		return errors.New("owned worker table has no durable state; reconcile before adoption")
	}
	if err = m.save(previous.applying(c, digest)); err != nil {
		return err
	}
	if c.Default != nil || len(c.Aliases) != 0 {
		links, err := m.Commands.Run(ctx, nil, "ip", "-d", "-j", "link", "show")
		if err != nil {
			return err
		}
		var devices []struct {
			IfName   string `json:"ifname"`
			IfAlias  string `json:"ifalias"`
			LinkInfo struct {
				Kind string `json:"info_kind"`
			} `json:"linkinfo"`
		}
		if json.Unmarshal(links, &devices) != nil {
			return errors.New("invalid worker link inventory")
		}
		found := false
		for _, d := range devices {
			if d.IfName == Interface {
				if d.IfAlias != Owner || d.LinkInfo.Kind != "wireguard" {
					return errors.New("worker tunnel belongs to another owner")
				}
				found = true
			}
		}
		if !found {
			if err = m.run(ctx, nil, "ip", "link", "add", Interface, "type", "wireguard"); err != nil {
				return err
			}
			if err = m.run(ctx, nil, "ip", "link", "set", "dev", Interface, "alias", Owner); err != nil {
				return err
			}
		}
		if len(m.PrivateKey) != 44 {
			return errors.New("worker WireGuard private key is required")
		}
		wg := fmt.Sprintf(
			"[Interface]\nPrivateKey = %s\n[Peer]\nPublicKey = %s\nEndpoint = %s\nAllowedIPs = 0.0.0.0/0\nPersistentKeepalive = 15\n",
			m.PrivateKey,
			c.GatewayKey,
			c.GatewayEndpoint,
		)
		if err = m.run(ctx, []byte(wg), "wg", "syncconf", Interface, "/dev/stdin"); err != nil {
			return err
		}
		for _, ip := range c.addresses() {
			if err = m.run(ctx, nil, "ip", "-4", "addr", "replace", ip+"/32", "dev", Interface); err != nil {
				return err
			}
		}
		if err = m.run(ctx, nil, "ip", "link", "set", "dev", Interface, "mtu", fmt.Sprint(c.MTU), "up"); err != nil {
			return err
		}
		if err = m.run(ctx, nil, "ip", "-4", "route", "replace", "table", RouteTable, "default", "dev", Interface); err != nil {
			return err
		}
		for _, cidr := range c.InternalCIDRs {
			if err = m.run(ctx, nil, "ip", "-4", "route", "replace", "table", RouteTable, "throw", cidr); err != nil {
				return err
			}
		}
		if err = m.ensureRule(ctx); err != nil {
			return err
		}
	}
	// Also reconcile an empty desired set: otherwise withdrawing the last
	// assignment leaves the pod-CIDR rule routing into a retired tunnel.
	if err = m.sourceRules(ctx, c, previous, route); err != nil {
		return err
	}
	rules := []byte(c.Rules(exists, route))
	if err = m.run(ctx, rules, "nft", "--check", "-f", "-"); err != nil {
		return err
	}
	if err = m.run(ctx, rules, "nft", "-f", "-"); err != nil {
		return err
	}
	if previous != nil {
		if err = m.removeAddresses(ctx, previous.addresses(), c.addresses()); err != nil {
			return err
		}
	}
	return m.save(state{Config: c, Digest: digest})
}

// removeAddresses takes the owned addresses that are not live off the tunnel. It looks at what is there first: an
// interrupted change may have added only some of them, or already removed some, and deleting a missing one fails.
func (m Manager) removeAddresses(ctx context.Context, owned, live []string) error {
	stale := slices.DeleteFunc(slices.Clone(owned), func(ip string) bool { return slices.Contains(live, ip) })
	if len(stale) == 0 {
		return nil
	}
	data, err := m.Commands.Run(ctx, nil, "ip", "-4", "-j", "addr", "show")
	if err != nil {
		return err
	}
	var links []struct {
		IfName   string `json:"ifname"`
		AddrInfo []struct {
			Local string `json:"local"`
		} `json:"addr_info"`
	}
	if json.Unmarshal(data, &links) != nil {
		return errors.New("invalid worker address inventory")
	}
	for _, link := range links {
		if link.IfName != Interface {
			continue
		}
		for _, address := range link.AddrInfo {
			if !slices.Contains(stale, address.Local) {
				continue
			}
			if err = m.run(ctx, nil, "ip", "-4", "addr", "del", address.Local+"/32", "dev", Interface); err != nil {
				return err
			}
		}
	}
	return nil
}

// Cilium performs a route lookup from the egress source before transmitting.
// Exact source rules are required in addition to netfilter marks; otherwise its
// BPF forwarding can choose the WAN before the host mark is ever set.
func (m Manager) sourceRules(ctx context.Context, c Config, previous *state, route bool) error {
	data, err := m.Commands.Run(ctx, nil, "ip", "-4", "-j", "rule", "show")
	if err != nil {
		return err
	}
	var rules []struct {
		Priority int    `json:"priority"`
		Src      string `json:"src"`
		Table    any    `json:"table"`
	}
	if json.Unmarshal(data, &rules) != nil {
		return errors.New("invalid source routing inventory")
	}
	allowed := map[string]bool{}
	sources := c.addresses()
	for _, ip := range sources {
		allowed[ip+"/32"] = true
		allowed[ip] = true
	}
	allowed[c.PodCIDR] = true
	if previous != nil {
		allowed[previous.Config.PodCIDR] = true
		for _, ip := range previous.addresses() {
			allowed[ip] = true
			allowed[ip+"/32"] = true
		}
	}
	desired := map[int]string{}
	if c.Default != nil || len(c.Aliases) > 0 {
		for i, ip := range sources {
			desired[18181+i] = ip + "/32"
		}
	}
	// Do not add a pod-CIDR source rule. It would also capture replies to
	// incoming requests before conntrack's reply exemption can choose main.
	// Ordinary pod traffic uses the host netfilter route mark. Qualifying that
	// path with Cilium BPF forwarding is a mandatory machine acceptance check.
	present := map[int]bool{}
	for _, rule := range rules {
		if rule.Priority < 18181 || rule.Priority > 18310 {
			continue
		}
		if !allowed[rule.Src] || fmt.Sprint(rule.Table) != RouteTable {
			return errors.New("application source routing range is occupied by another owner")
		}
		source := rule.Src
		if !strings.Contains(source, "/") {
			source += "/32"
		}
		if desired[rule.Priority] == source {
			present[rule.Priority] = true
			continue
		}
		if err = m.run(ctx, nil, "ip", "-4", "rule", "del", "priority", fmt.Sprint(rule.Priority), "from", rule.Src, "lookup", RouteTable); err != nil {
			return err
		}
	}
	priorities := make([]int, 0, len(desired))
	for priority := range desired {
		priorities = append(priorities, priority)
	}
	sort.Ints(priorities)
	for _, priority := range priorities {
		if present[priority] {
			continue
		}
		if err = m.run(ctx, nil, "ip", "-4", "rule", "add", "priority", fmt.Sprint(priority), "from", desired[priority], "lookup", RouteTable); err != nil {
			return err
		}
	}
	return nil
}

func (m Manager) ensureRule(ctx context.Context) error {
	data, err := m.Commands.Run(ctx, nil, "ip", "-4", "-j", "rule", "show")
	if err != nil {
		return err
	}
	var rules []struct {
		Priority int    `json:"priority"`
		FWMark   string `json:"fwmark"`
		FWMask   string `json:"fwmask"`
		Table    any    `json:"table"`
	}
	if json.Unmarshal(data, &rules) != nil {
		return errors.New("invalid worker rule inventory")
	}
	for _, r := range rules {
		if r.Priority == 18180 {
			if fmt.Sprint(r.Table) != RouteTable || r.FWMark != "0x42470000" || r.FWMask != "0xffff0000" {
				return errors.New("worker routing priority is occupied")
			}
			return nil
		}
	}
	return m.run(ctx, nil, "ip", "-4", "rule", "add", "priority", RulePriority, "fwmark", Mark, "lookup", RouteTable)
}

func (m Manager) HandshakeFresh(ctx context.Context, now time.Time) (bool, error) {
	data, err := m.Commands.Run(ctx, nil, "wg", "show", Interface, "latest-handshakes")
	if err != nil {
		return false, err
	}
	for _, line := range strings.Split(string(data), "\n") {
		var key string
		var seconds int64
		if _, e := fmt.Sscan(line, &key, &seconds); e == nil && seconds > 0 && seconds <= now.Unix() && now.Unix()-seconds <= 45 {
			return true, nil
		}
	}
	return false, nil
}
