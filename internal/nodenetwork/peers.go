package nodenetwork

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/brimblehq/anarchy/internal/nodepb"
)

// PeerStatus is what wg0 sees of each peer: its last handshake, and where its packets last came from. The cluster
// service uses it to tell which nodes can't reach each other and to learn the outside address of a peer behind NAT.
// It runs `wg show` per field, never `wg show dump`, whose output includes the private key.
func (m Manager) PeerStatus(ctx context.Context) ([]*nodepb.WireGuardPeerStatus, error) {
	handshakes, err := m.Commands.Run(ctx, nil, "wg", "show", Interface, "latest-handshakes")
	if err != nil {
		return nil, fmt.Errorf("read WireGuard handshakes: %w", err)
	}
	endpoints, err := m.Commands.Run(ctx, nil, "wg", "show", Interface, "endpoints")
	if err != nil {
		return nil, fmt.Errorf("read WireGuard endpoints: %w", err)
	}
	return parsePeerStatus(handshakes, endpoints)
}

// parsePeerStatus reads `wg show <interface> latest-handshakes` and `... endpoints`: one "<key>\t<value>" line per
// peer, where a peer with no handshake shows 0 and one with no endpoint shows "(none)".
func parsePeerStatus(handshakes, endpoints []byte) ([]*nodepb.WireGuardPeerStatus, error) {
	var peers []*nodepb.WireGuardPeerStatus
	byKey := map[string]*nodepb.WireGuardPeerStatus{}
	err := eachPeerLine(handshakes, func(key, value string) error {
		seconds, err := strconv.ParseInt(value, 10, 64)
		if err != nil || seconds < 0 {
			return fmt.Errorf("WireGuard reported handshake time %q", value)
		}
		peer := &nodepb.WireGuardPeerStatus{PublicKey: key, LatestHandshake: seconds}
		peers, byKey[key] = append(peers, peer), peer
		return nil
	})
	if err != nil {
		return nil, err
	}
	err = eachPeerLine(endpoints, func(key, value string) error {
		if peer, ok := byKey[key]; ok && value != "(none)" {
			peer.Endpoint = value
		}
		return nil
	})
	return peers, err
}

func eachPeerLine(output []byte, read func(key, value string) error) error {
	scanner := bufio.NewScanner(bytes.NewReader(output))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		key, value, found := strings.Cut(line, "\t")
		if !found || !base64Key.MatchString(key) {
			return fmt.Errorf("unexpected `wg show` line %q", line)
		}
		if err := read(key, strings.TrimSpace(value)); err != nil {
			return err
		}
	}
	return scanner.Err()
}
