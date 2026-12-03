package nodenetwork

import (
	"context"
	"encoding/base64"
	"strings"
	"testing"
)

func TestPeerStatusReadsHandshakesAndEndpointsWithoutTheDump(t *testing.T) {
	quiet := base64.StdEncoding.EncodeToString([]byte(strings.Repeat("q", 32)))
	m := &reporting{outputs: map[string]string{
		"latest-handshakes": peerKey + "\t1764676800\n" + quiet + "\t0\n",
		"endpoints":         peerKey + "\t198.51.100.7:40001\n" + quiet + "\t(none)\n",
		"transfer":          peerKey + "\t4096\t8192\n" + quiet + "\t0\t148\n",
	}}
	peers, err := Manager{Commands: m}.PeerStatus(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(peers) != 2 || peers[0].GetPublicKey() != peerKey || peers[0].GetLatestHandshake() != 1764676800 || peers[0].GetEndpoint() != "198.51.100.7:40001" {
		t.Fatalf("first peer %+v", peers)
	}
	if peers[0].GetReceivedBytes() != 4096 || peers[0].GetSentBytes() != 8192 {
		t.Fatalf("transfer not read: %+v", peers[0])
	}
	if peers[1].GetLatestHandshake() != 0 || peers[1].GetEndpoint() != "" || peers[1].GetReceivedBytes() != 0 || peers[1].GetSentBytes() != 148 {
		t.Fatalf("a peer never heard from: %+v", peers[1])
	}
	for _, args := range m.asked {
		if strings.Contains(args, "dump") {
			t.Fatal("`wg show dump` prints the private key")
		}
	}
}

func TestPeerStatusRefusesOutputItDoesNotUnderstand(t *testing.T) {
	for name, handshakes := range map[string]string{
		"no tab":       peerKey + " 1764676800\n",
		"bad key":      "not-a-key\t1764676800\n",
		"bad time":     peerKey + "\tyesterday\n",
		"negative":     peerKey + "\t-5\n",
		"private line": "PrivateKey = abc\n",
	} {
		if _, err := parsePeerStatus([]byte(handshakes), nil, nil); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	for name, transfer := range map[string]string{
		"one count": peerKey + "\t4096\n",
		"negative":  peerKey + "\t-1\t5\n",
		"words":     peerKey + "\tlots\t5\n",
	} {
		if _, err := parsePeerStatus([]byte(peerKey+"\t1764676800\n"), nil, []byte(transfer)); err == nil {
			t.Errorf("transfer %s: accepted", name)
		}
	}
	if peers, err := parsePeerStatus(nil, nil, nil); err != nil || len(peers) != 0 {
		t.Fatalf("no peers: %v %v", peers, err)
	}
}

func TestFirewallAllowsOnlyTheClusterPortsOnWireGuard(t *testing.T) {
	rules := string(firewallRules(config().GetAllowedPorts()))
	lines := strings.Split(strings.TrimSpace(rules), "\n")
	want := []string{
		"*filter",
		":BRIMBLE-WG0 - [0:0]",
		"-F BRIMBLE-WG0",
		"-A BRIMBLE-WG0 -m conntrack --ctstate ESTABLISHED,RELATED -j ACCEPT",
		"-A BRIMBLE-WG0 -p icmp -j ACCEPT",
		"-A BRIMBLE-WG0 -p tcp --dport 6443:6443 -j ACCEPT",
		"-A BRIMBLE-WG0 -p udp --dport 8472:8472 -j ACCEPT",
		"-A BRIMBLE-WG0 -j DROP",
		"COMMIT",
	}
	if strings.Join(lines, "\n") != strings.Join(want, "\n") {
		t.Fatalf("rules:\n%s", rules)
	}
}

func TestFirewallJumpIsAddedOnce(t *testing.T) {
	m := &machine{hasWG: true, hasIPTables: true, hasInterface: true}
	manager := newManager(t, m, &agent{})
	for range 2 {
		if err := manager.Apply(context.Background(), config()); err != nil {
			t.Fatal(err)
		}
	}
	inserted := 0
	for _, command := range m.commands() {
		if strings.HasPrefix(command, "iptables -w -I INPUT 1 -i wg0") {
			inserted++
		}
	}
	if inserted != 1 {
		t.Fatalf("the jump to %s was inserted %d times", Chain, inserted)
	}
}

// reporting answers `wg show wg0 <field>` with canned output.
type reporting struct {
	outputs map[string]string
	asked   []string
}

func (r *reporting) Run(_ context.Context, _ []byte, _ string, args ...string) ([]byte, error) {
	r.asked = append(r.asked, strings.Join(args, " "))
	return []byte(r.outputs[args[len(args)-1]]), nil
}
