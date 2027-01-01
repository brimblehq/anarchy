package nodenetwork

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/netip"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/brimblehq/anarchy/internal/nodepb"
)

// PeerStatus is what wg0 sees of each peer: its last handshake, where its packets last came from, and the bytes
// exchanged with it. The cluster service uses it to tell which nodes can't reach each other, including tunnels that
// handshake but carry nothing one way, and to learn the outside address of a peer behind NAT. It runs `wg show`
// per field, never `wg show dump`, whose output includes the private key.
func (m Manager) PeerStatus(ctx context.Context) ([]*nodepb.WireGuardPeerStatus, error) {
	handshakes, err := m.Commands.Run(ctx, nil, "wg", "show", Interface, "latest-handshakes")
	if err != nil {
		return nil, fmt.Errorf("read WireGuard handshakes: %w", err)
	}
	endpoints, err := m.Commands.Run(ctx, nil, "wg", "show", Interface, "endpoints")
	if err != nil {
		return nil, fmt.Errorf("read WireGuard endpoints: %w", err)
	}
	transfer, err := m.Commands.Run(ctx, nil, "wg", "show", Interface, "transfer")
	if err != nil {
		return nil, fmt.Errorf("read WireGuard transfer: %w", err)
	}
	peers, err := parsePeerStatus(handshakes, endpoints, transfer)
	if err != nil {
		return nil, err
	}
	// The probe is extra evidence: without it the cluster service falls back to bytes, so failing to read the
	// addresses is not an error.
	if allowed, err := m.Commands.Run(ctx, nil, "wg", "show", Interface, "allowed-ips"); err == nil {
		if addresses, err := parseAllowedHosts(allowed); err == nil {
			m.probePeers(ctx, peers, addresses)
		}
	}
	return peers, nil
}

// probeParallel bounds the pings in flight; each waits at most probeWait for its reply. noReply is ping's exit code
// when it sent the request and no answer came; any other failure is a problem on this machine.
const (
	probeParallel = 16
	probeWait     = "1"
	noReply       = 1
)

// probePeers pings each peer's wg0 address once, over wg0. The request travels one way through the tunnel and the
// reply the other, so a reply proves the tunnel carries packets both ways. A fresh handshake doesn't (a tunnel can
// keep handshaking while packets get through one way only, as Fly.io saw on Linux 5.15), and neither do growing
// received bytes, which count handshake packets too. Peers allow ICMP on wg0 (firewall.go). Without a ping program,
// nothing is marked probed and the cluster service keeps judging on bytes. A check that was cancelled or failed on
// this machine says nothing about the peer, so that peer is not marked probed either.
func (m Manager) probePeers(ctx context.Context, peers []*nodepb.WireGuardPeerStatus, addresses map[string]string) {
	var missing atomic.Bool
	limit := make(chan struct{}, probeParallel)
	var wg sync.WaitGroup
	for _, peer := range peers {
		address, ok := addresses[peer.GetPublicKey()]
		if !ok {
			continue
		}
		wg.Add(1)
		limit <- struct{}{}
		go func() {
			defer func() { <-limit; wg.Done() }()
			_, err := m.Commands.Run(ctx, nil, "ping", "-n", "-q", "-c", "1", "-W", probeWait, "-I", Interface, address)
			if errors.Is(err, exec.ErrNotFound) {
				missing.Store(true)
				return
			}
			var exit *exec.ExitError
			switch {
			case ctx.Err() != nil:
				return
			case err == nil:
				peer.Probed, peer.Replied = true, true
			case errors.As(err, &exit) && exit.ExitCode() == noReply:
				peer.Probed, peer.Replied = true, false
			}
		}()
	}
	wg.Wait()
	if missing.Load() {
		for _, peer := range peers {
			peer.Probed, peer.Replied = false, false
		}
	}
}

// parseAllowedHosts reads `wg show <interface> allowed-ips` ("<key>\t<prefix> <prefix>...", or "(none)") and keeps
// each peer's first single-address prefix: its wg0 address.
func parseAllowedHosts(output []byte) (map[string]string, error) {
	hosts := map[string]string{}
	err := eachPeerLine(output, func(key, value string) error {
		for field := range strings.FieldsSeq(value) {
			prefix, err := netip.ParsePrefix(field)
			if err == nil && prefix.IsSingleIP() {
				hosts[key] = prefix.Addr().String()
				return nil
			}
		}
		return nil
	})
	return hosts, err
}

// parsePeerStatus reads `wg show <interface> latest-handshakes`, `... endpoints` and `... transfer`: one
// "<key>\t<value>" line per peer, where a peer with no handshake shows 0, one with no endpoint shows "(none)", and
// transfer's value is "<received>\t<sent>" bytes.
func parsePeerStatus(handshakes, endpoints, transfer []byte) ([]*nodepb.WireGuardPeerStatus, error) {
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
	if err != nil {
		return nil, err
	}
	err = eachPeerLine(transfer, func(key, value string) error {
		received, sent, err := parseTransfer(value)
		if err != nil {
			return err
		}
		if peer, ok := byKey[key]; ok {
			peer.ReceivedBytes, peer.SentBytes = received, sent
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return peers, nil
}

func parseTransfer(value string) (received, sent int64, err error) {
	fields := strings.Fields(value)
	if len(fields) != 2 {
		return 0, 0, fmt.Errorf("WireGuard reported transfer %q", value)
	}
	received, receivedErr := strconv.ParseInt(fields[0], 10, 64)
	sent, sentErr := strconv.ParseInt(fields[1], 10, 64)
	if receivedErr != nil || sentErr != nil || received < 0 || sent < 0 {
		return 0, 0, fmt.Errorf("WireGuard reported transfer %q", value)
	}
	return received, sent, nil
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
