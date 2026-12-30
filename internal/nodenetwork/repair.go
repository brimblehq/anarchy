package nodenetwork

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"slices"
	"strings"

	"github.com/brimblehq/anarchy/internal/nodepb"
)

// checkInterface says why wg0 no longer matches the network, or nil when it does: it must exist, be up, and hold the
// network's address and exactly its peers. It only reads. Whether the peers answer is left out on purpose: a missed
// ping must never rebuild a working interface.
func (m Manager) checkInterface(ctx context.Context, config *nodepb.NetworkConfig) error {
	address, err := netip.ParsePrefix(config.GetAddress())
	if err != nil {
		return errors.New("the network address must be an IPv4 prefix")
	}
	link, err := m.Commands.Run(ctx, nil, "ip", "-o", "link", "show", "dev", Interface)
	if err != nil {
		return fmt.Errorf("read %s: %w", Interface, err)
	}
	if !linkUp(string(link)) {
		return fmt.Errorf("%s is down", Interface)
	}
	addresses, err := m.Commands.Run(ctx, nil, "ip", "-o", "-4", "address", "show", "dev", Interface)
	if err != nil {
		return fmt.Errorf("read the address of %s: %w", Interface, err)
	}
	if !slices.Contains(strings.Fields(string(addresses)), address.String()) {
		return fmt.Errorf("%s lost its address %s", Interface, address)
	}
	// Endpoints are not compared: WireGuard moves a peer's endpoint to wherever its packets last came from.
	peers, err := m.Commands.Run(ctx, nil, "wg", "show", Interface, "peers")
	if err != nil {
		return fmt.Errorf("read the peers of %s: %w", Interface, err)
	}
	expected, found := map[string]bool{}, map[string]bool{}
	for _, peer := range config.GetPeers() {
		expected[peer.GetPublicKey()] = true
	}
	for _, key := range strings.Fields(string(peers)) {
		found[key] = true
	}
	if !maps.Equal(expected, found) {
		return fmt.Errorf("%s does not have the network's peers: %d of %d expected", Interface, len(found), len(expected))
	}
	return nil
}

// linkUp reads the flags `ip -o link show` prints, as in "5: wg0: <POINTOPOINT,NOARP,UP,LOWER_UP> mtu 1420". The state
// field is no use here: a working WireGuard interface shows "state UNKNOWN".
func linkUp(link string) bool {
	_, rest, _ := strings.Cut(link, "<")
	flags, _, found := strings.Cut(rest, ">")
	return found && slices.Contains(strings.Split(flags, ","), "UP")
}

// repairLast puts the last known network back when wg0 lost it while the cluster service can't be asked, so a node
// doesn't wait for that outage to end. A partly applied network is newer than the saved one, and may leave out a
// machine revoked since. Call it after expireBrimbleMachines, which takes out hubs and edges that are no longer
// confirmed. applied is cleared so the cluster service's next answer is applied in full.
func (m Manager) repairLast(ctx context.Context, applied *string) error {
	config, err := m.pending()
	if err == nil && config == nil {
		config, err = m.saved()
	}
	if err != nil || config == nil {
		return err
	}
	problem := m.checkInterface(ctx, config)
	if problem == nil || ctx.Err() != nil {
		return ctx.Err()
	}
	m.logf("restoring the last WireGuard network while the cluster service is unreachable: %v", problem)
	if err := m.Apply(ctx, config); err != nil {
		return err
	}
	if applied != nil {
		*applied = ""
	}
	return nil
}
