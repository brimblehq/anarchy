// Package egressnet operates Brimble's dedicated outgoing gateways. It does not
// purchase, move or fence a provider IP, or declare an application operational.
package egressnet

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"regexp"
	"sort"
	"time"
)

const (
	Interface   = "bregr0"
	Table       = "brimble_egress_v1"
	Owner       = "brimble-egress-gateway-v1"
	RouteTable  = "18080"
	ReturnTable = "18081"
	MaxSources  = 8192
	MaxQuotas   = 4224
	MaxLease    = 90 * time.Second
)

var identifier = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,63}$`)
var device = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,14}$`)

// Profile is delivered privately by a trusted controller AFTER fencing and
// provider route verification. Active is controller intent, not proof of either.
// PublicIP is the externally observed address; GuestIP is actually bound locally.
type Profile struct {
	Version     int       `json:"version"`
	GatewayID   string    `json:"gatewayId"`
	PoolID      string    `json:"poolId"`
	Epoch       uint64    `json:"epoch"`
	Revision    uint64    `json:"revision"`
	ExpiresAt   time.Time `json:"expiresAt"`
	Active      bool      `json:"active"`
	WAN         string    `json:"wan"`
	Router      string    `json:"router"`
	AliasPrefix string    `json:"aliasPrefix"`
	ListenPort  uint16    `json:"listenPort"`
	MTU         uint16    `json:"mtu"`
	Quotas      []Quota   `json:"quotas"`
	Sources     []Source  `json:"sources"`
}

type Quota struct {
	ID string `json:"id"`
	// Empty Tenant means this is a tenant's aggregate budget. Application
	// quotas name their parent; source traffic is charged to BOTH budgets.
	Tenant                  string `json:"tenant,omitempty"`
	Connections             uint32 `json:"connections"`
	NewConnectionsPerSecond uint32 `json:"newConnectionsPerSecond"`
	PacketsPerSecond        uint32 `json:"packetsPerSecond"`
	BytesPerSecond          uint64 `json:"bytesPerSecond"`
}

type Source struct {
	Alias       string `json:"alias"`
	WorkerKey   string `json:"workerKey"`
	Tenant      string `json:"tenant"`
	Application string `json:"application,omitempty"`
	PublicIP    string `json:"publicIp"`
	GuestIP     string `json:"guestIp"`
	FirstPort   uint16 `json:"firstPort"`
	LastPort    uint16 `json:"lastPort"`
}

func ipv4(value string) (netip.Addr, bool) {
	ip, err := netip.ParseAddr(value)
	return ip, err == nil && ip.Is4() && ip.String() == value && !ip.IsUnspecified() && !ip.IsMulticast() && !ip.IsLoopback()
}

func (p Profile) Validate(now time.Time) error {
	if (p.Version != 1 && p.Version != 2) || !identifier.MatchString(p.GatewayID) || !identifier.MatchString(p.PoolID) || p.Epoch == 0 || p.Revision == 0 {
		return errors.New("invalid gateway identity, version or generation")
	}
	if p.Version == 2 && !p.ExpiresAt.IsZero() {
		return errors.New("durable gateway policy must not contain a traffic expiry")
	}
	if remaining := p.ExpiresAt.Sub(now); p.Version == 1 && (remaining < time.Second || remaining > MaxLease) {
		return errors.New("gateway permission must expire within 1 to 90 seconds")
	}
	if !device.MatchString(p.WAN) || p.WAN == Interface || p.WAN == "wg0" || p.WAN == "lo" || p.ListenPort == 0 || p.ListenPort == 51820 || p.MTU < 1280 ||
		p.MTU > 1420 {
		return errors.New("invalid gateway interface, port or MTU")
	}
	router, valid := ipv4(p.Router)
	prefix, err := netip.ParsePrefix(p.AliasPrefix)
	if !valid || err != nil || !prefix.Addr().Is4() || !prefix.Addr().IsPrivate() || prefix != prefix.Masked() || prefix.Bits() < 16 || prefix.Bits() > 24 ||
		prefix.Contains(router) {
		return errors.New("invalid private source prefix or WAN router")
	}
	if len(p.Quotas) > MaxQuotas || len(p.Sources) > MaxSources || (p.Active && (len(p.Quotas) == 0 || len(p.Sources) == 0)) {
		return errors.New("gateway quota or source capacity exceeded, or active inventory is empty")
	}
	quotas := make(map[string]Quota, len(p.Quotas))
	tenants := 0
	for _, quota := range p.Quotas {
		if !identifier.MatchString(quota.ID) || quota.Connections == 0 || quota.Connections > 1_000_000 || quota.NewConnectionsPerSecond == 0 ||
			quota.NewConnectionsPerSecond > 1_000_000 ||
			quota.PacketsPerSecond == 0 ||
			quota.PacketsPerSecond > 10_000_000 ||
			quota.BytesPerSecond < 1024 ||
			quota.BytesPerSecond > 100_000_000_000 {
			return errors.New("invalid bounded gateway quota")
		}
		if _, exists := quotas[quota.ID]; exists {
			return errors.New("duplicate quota identity")
		}
		quotas[quota.ID] = quota
		if quota.Tenant == "" {
			tenants++
		}
	}
	if tenants > 128 {
		return errors.New("gateway tenant capacity exceeded")
	}
	for _, quota := range p.Quotas {
		if quota.Tenant == "" {
			continue
		}
		parent, exists := quotas[quota.Tenant]
		if !exists || parent.Tenant != "" || quota.ID == quota.Tenant || quota.Connections > parent.Connections ||
			quota.NewConnectionsPerSecond > parent.NewConnectionsPerSecond ||
			quota.PacketsPerSecond > parent.PacketsPerSecond ||
			quota.BytesPerSecond > parent.BytesPerSecond {
			return errors.New("application quota exceeds or lacks its tenant budget")
		}
	}
	aliases := make(map[string]bool, len(p.Sources))
	publicGuests, guestPublics := map[string]string{}, map[string]string{}
	peerTenants := map[string]string{}
	type reservation struct {
		tenant      string
		first, last uint16
	}
	ports := map[string]map[string]reservation{}
	for _, source := range p.Sources {
		alias, valid := ipv4(source.Alias)
		guest, guestValid := ipv4(source.GuestIP)
		public, publicValid := ipv4(source.PublicIP)
		key, keyErr := base64.StdEncoding.DecodeString(source.WorkerKey)
		parent, exists := quotas[source.Tenant]
		if !valid || !prefix.Contains(alias) || alias == prefix.Addr() || aliases[source.Alias] || !guestValid || prefix.Contains(guest) || !publicValid ||
			public.IsPrivate() ||
			public.IsLinkLocalUnicast() ||
			keyErr != nil ||
			len(key) != 32 ||
			source.WorkerKey != base64.StdEncoding.EncodeToString(key) ||
			allZero(key) ||
			!exists ||
			parent.Tenant != "" {
			return errors.New("invalid or duplicate source, peer, public/guest address or tenant")
		}
		if source.Application != "" {
			app, exists := quotas[source.Application]
			if !exists || app.Tenant != source.Tenant {
				return errors.New("source uses another tenant's application quota")
			}
		}
		aliases[source.Alias] = true
		if tenant := peerTenants[source.WorkerKey]; tenant != "" && tenant != source.Tenant {
			return errors.New("one authenticated worker cannot belong to multiple tenants")
		}
		peerTenants[source.WorkerKey] = source.Tenant
		if source.FirstPort < 1024 || source.LastPort < source.FirstPort || uint32(source.LastPort)-uint32(source.FirstPort)+1 < parent.Connections {
			return errors.New("SNAT port reservation is too small for the tenant connection budget")
		}
		if previous := publicGuests[source.PublicIP]; previous != "" && previous != source.GuestIP {
			return errors.New("public IP maps to multiple guest addresses")
		}
		if previous := guestPublics[source.GuestIP]; previous != "" && previous != source.PublicIP {
			return errors.New("guest IP maps to multiple public addresses")
		}
		publicGuests[source.PublicIP], guestPublics[source.GuestIP] = source.GuestIP, source.PublicIP
		if ports[source.PublicIP] == nil {
			ports[source.PublicIP] = map[string]reservation{}
		}
		previous, exists := ports[source.PublicIP][source.Tenant]
		if exists && (previous.first != source.FirstPort || previous.last != source.LastPort) {
			return errors.New("tenant SNAT reservation differs between sources")
		}
		ports[source.PublicIP][source.Tenant] = reservation{source.Tenant, source.FirstPort, source.LastPort}
	}
	for _, tenants := range ports {
		ordered := make([]reservation, 0, len(tenants))
		for _, entry := range tenants {
			ordered = append(ordered, entry)
		}
		sort.Slice(ordered, func(i, j int) bool { return ordered[i].first < ordered[j].first })
		for i := 1; i < len(ordered); i++ {
			if ordered[i].first <= ordered[i-1].last {
				return errors.New("shared-IP tenants have overlapping SNAT ports")
			}
		}
	}
	return nil
}

func allZero(key []byte) bool {
	for _, b := range key {
		if b != 0 {
			return false
		}
	}
	return true
}

// Digest excludes lease time and input order. Renewal cannot change the policy
// or create a new quota bucket; a changed policy needs a higher revision.
func (p Profile) Digest() string {
	p.ExpiresAt = time.Time{}
	p.Quotas = append([]Quota(nil), p.Quotas...)
	p.Sources = append([]Source(nil), p.Sources...)
	sort.Slice(p.Quotas, func(i, j int) bool { return p.Quotas[i].ID < p.Quotas[j].ID })
	sort.Slice(p.Sources, func(i, j int) bool { return p.Sources[i].Alias < p.Sources[j].Alias })
	return hash(p)
}

func hash(value any) string {
	data, _ := json.Marshal(value)
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}
func (q Quota) chain(suffix string) string { return "q" + hash(q)[:24] + suffix }
func (p Profile) topology() string {
	return hash([]any{p.Version, p.GatewayID, p.PoolID, p.WAN, p.Router, p.AliasPrefix, p.ListenPort, p.MTU})
}

func (p Profile) String() string {
	return fmt.Sprintf("gateway=%s epoch=%d revision=%d sources=%d", p.GatewayID, p.Epoch, p.Revision, len(p.Sources))
}
