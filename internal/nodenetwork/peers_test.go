package nodenetwork

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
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
	// pings maps a pinged address to the ping program's result (nil = a reply came back).
	pings map[string]error
	// failing names `wg show` fields that fail.
	failing map[string]bool
	mu      sync.Mutex
	asked   []string
}

func (r *reporting) Run(_ context.Context, _ []byte, name string, args ...string) ([]byte, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.asked = append(r.asked, name+" "+strings.Join(args, " "))
	last := args[len(args)-1]
	if name == "ping" {
		return nil, r.pings[last]
	}
	if r.failing[last] {
		return nil, errors.New("wg failed")
	}
	return []byte(r.outputs[last]), nil
}

// exitError is what a program that ended with code gives. The test binary itself is that program.
func exitError(t *testing.T, code int) error {
	t.Helper()
	command := exec.Command(os.Args[0], "-test.run=^TestExitHelper$")
	command.Env = append(os.Environ(), "BRIMBLE_TEST_EXIT="+strconv.Itoa(code))
	err := command.Run()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != code {
		t.Fatalf("helper ended with %v, want exit code %d", err, code)
	}
	return err
}

func TestExitHelper(*testing.T) {
	if code, err := strconv.Atoi(os.Getenv("BRIMBLE_TEST_EXIT")); err == nil {
		os.Exit(code)
	}
}

func TestPeerStatusPingsEachPeerOverWG0(t *testing.T) {
	quiet := base64.StdEncoding.EncodeToString([]byte(strings.Repeat("q", 32)))
	hub := base64.StdEncoding.EncodeToString([]byte(strings.Repeat("h", 32)))
	m := &reporting{
		outputs: map[string]string{
			"latest-handshakes": peerKey + "\t1764676800\n" + quiet + "\t1764676800\n" + hub + "\t0\n",
			"endpoints":         peerKey + "\t198.51.100.7:40001\n" + quiet + "\t198.51.100.8:40001\n" + hub + "\t(none)\n",
			"transfer":          peerKey + "\t4096\t8192\n" + quiet + "\t4096\t8192\n" + hub + "\t0\t0\n",
			// A peer with a range first still uses its single address; one with no address isn't pinged.
			"allowed-ips": peerKey + "\t10.42.0.0/16 100.64.0.2/32\n" + quiet + "\t100.64.0.3/32\n" + hub + "\t(none)\n",
		},
		// quiet handshakes and counts bytes, but its reply never comes back: the one-way tunnel.
		pings: map[string]error{"100.64.0.3": fmt.Errorf("ping failed: %w", exitError(t, 1))},
	}
	peers, err := Manager{Commands: m}.PeerStatus(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !peers[0].GetProbed() || !peers[0].GetReplied() {
		t.Fatalf("answering peer: %+v", peers[0])
	}
	if !peers[1].GetProbed() || peers[1].GetReplied() {
		t.Fatalf("peer whose reply never came back: %+v", peers[1])
	}
	if peers[2].GetProbed() {
		t.Fatalf("peer with no address was probed: %+v", peers[2])
	}
	found := false
	for _, asked := range m.asked {
		if asked == "ping -n -q -c 1 -W 1 -I wg0 100.64.0.2" {
			found = true
		}
	}
	if !found {
		t.Fatalf("no ping over wg0 to the peer's address: %v", m.asked)
	}
}

func TestPeerStatusWithoutPingFallsBackToBytes(t *testing.T) {
	outputs := map[string]string{
		"latest-handshakes": peerKey + "\t1764676800\n",
		"endpoints":         peerKey + "\t198.51.100.7:40001\n",
		"transfer":          peerKey + "\t4096\t8192\n",
		"allowed-ips":       peerKey + "\t100.64.0.2/32\n",
	}
	for name, m := range map[string]*reporting{
		"no ping program":        {outputs: outputs, pings: map[string]error{"100.64.0.2": fmt.Errorf("ping failed: %w", exec.ErrNotFound)}},
		"allowed-ips unreadable": {outputs: outputs, failing: map[string]bool{"allowed-ips": true}},
	} {
		t.Run(name, func(t *testing.T) {
			peers, err := Manager{Commands: m}.PeerStatus(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if peers[0].GetProbed() || peers[0].GetReplied() || peers[0].GetReceivedBytes() != 4096 {
				t.Fatalf("got %+v, want bytes and no probe", peers[0])
			}
		})
	}
}
