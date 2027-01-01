//go:build linux

package egressnet

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Explicit opt-in: all network changes are inside a newly created namespace.
// No host firewall, route, sysctl, link or module is changed by these tests.
func nativeNamespace(t *testing.T) func(string, ...string) ([]byte, error) {
	run := nativeCommands(t)
	return func(input string, args ...string) ([]byte, error) { return run(input, "nft", args...) }
}

func nativeCommands(t *testing.T) func(string, string, ...string) ([]byte, error) {
	t.Helper()
	if os.Getenv("EGRESS_NATIVE_TEST") != "1" {
		t.Skip("isolated native networking proof requires EGRESS_NATIVE_TEST=1")
	}
	if os.Geteuid() != 0 {
		t.Fatal("native namespace proof requires root")
	}
	for _, name := range []string{"ip", "nft"} {
		if _, err := exec.LookPath(name); err != nil {
			t.Fatal(err)
		}
	}
	namespace := fmt.Sprintf("be%d%x", os.Getpid(), time.Now().UnixNano()&0xffffff)
	command := exec.Command("ip", "netns", "add", namespace)
	if out, err := command.CombinedOutput(); err != nil {
		t.Fatalf("create test namespace: %v: %s", err, out)
	}
	t.Cleanup(func() {
		if out, err := exec.Command("ip", "netns", "delete", namespace).CombinedOutput(); err != nil {
			t.Errorf("clean test namespace: %v: %s", err, out)
		}
	})
	return func(input, program string, args ...string) ([]byte, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		command := exec.CommandContext(ctx, "ip", append([]string{"netns", "exec", namespace, program}, args...)...)
		command.Stdin = strings.NewReader(input)
		return command.CombinedOutput()
	}
}

func TestNativeDelayedLeaseApplyCannotReopenTraffic(t *testing.T) {
	run := nativeCommands(t)
	mustRun := func(input, program string, args ...string) []byte {
		t.Helper()
		out, err := run(input, program, args...)
		if err != nil {
			t.Fatalf("isolated %s: %v: %s", program, err, out)
		}
		return out
	}
	mustRun(Bootstrap(), "nft", "-f", "-")
	mustRun("", "ip", "link", "add", Interface, "type", "veth", "peer", "name", "be_peer")
	mustRun("", "ip", "addr", "add", "198.18.0.1/24", "dev", Interface)
	mustRun("", "ip", "link", "set", Interface, "up")
	mustRun("", "ip", "link", "set", "be_peer", "up")
	// Jump through the unchanged production lease chain from a test-only hook
	// to observe its verdict without needing conntrack, routing or a remote VM.
	mustRun(
		"add counter "+tableRef+" after_lease\nadd chain "+tableRef+" test_output { type filter hook output priority -1; policy accept; }\nadd rule "+tableRef+" test_output ip daddr 198.18.0.2 meta l4proto udp jump lease\nadd rule "+tableRef+" test_output ip daddr 198.18.0.2 meta l4proto udp counter name after_lease\n",
		"nft",
		"-f",
		"-",
	)
	now := time.Now()
	p := fixture(now)
	rules, err := p.Renew(now)
	if err != nil {
		t.Fatal(err)
	}
	mustRun(rules, "nft", "-f", "-")
	send := func(expectDrop bool) {
		t.Helper()
		out, err := run(
			"",
			"python3",
			"-c",
			"import socket; s=socket.socket(socket.AF_INET,socket.SOCK_DGRAM); s.sendto(b'lease',('198.18.0.2',9000)); s.close()",
		)
		if err != nil && (!expectDrop || !strings.Contains(string(out), "PermissionError")) {
			t.Fatalf("isolated UDP sender failed unexpectedly: %v: %s", err, out)
		}
	}
	packets := func() uint64 {
		t.Helper()
		data := mustRun("", "nft", "-j", "list", "counter", "inet", Table, "after_lease")
		var count struct {
			NFTables []struct {
				Counter *struct {
					Packets uint64 `json:"packets"`
				} `json:"counter"`
			} `json:"nftables"`
		}
		if err := json.Unmarshal(data, &count); err != nil {
			t.Fatal(err)
		}
		for _, entry := range count.NFTables {
			if entry.Counter != nil {
				return entry.Counter.Packets
			}
		}
		t.Fatal("test counter missing")
		return 0
	}
	send(false)
	before := packets()
	if before != 1 {
		t.Fatalf("fresh production lease did not pass test packet: %d", before)
	}
	// Render against an earlier clock then apply now: the relative set timer
	// is still live for nine seconds, but the absolute permission is expired.
	renderTime := time.Now().Add(-40 * time.Second)
	p = fixture(renderTime)
	p.ExpiresAt = renderTime.Add(39 * time.Second)
	rules, err = p.Renew(renderTime)
	if err != nil {
		t.Fatal(err)
	}
	mustRun(rules, "nft", "-f", "-")
	mustRun("", "nft", "get", "element", "inet", Table, "authorised", "{ 10.250.0.10 }")
	send(true)
	if after := packets(); after != before {
		t.Fatalf("stale rendered lease reopened packet forwarding: before=%d after=%d", before, after)
	}
	t.Log("production absolute lease rejected a packet after delayed application while its relative allow-set was still live")
}

func TestNativeLeaseExpiry(t *testing.T) {
	run := nativeNamespace(t)
	if out, err := run(Bootstrap(), "-f", "-"); err != nil {
		t.Fatalf("production bootstrap: %v: %s", err, out)
	}
	now := time.Now()
	p := fixture(now)
	p.ExpiresAt = now.Add(31 * time.Second)
	rules, err := p.Renew(now)
	if err != nil {
		t.Fatal(err)
	}
	if out, err := run(rules, "-f", "-"); err != nil {
		t.Fatalf("production renewal: %v: %s", err, out)
	}
	query := []string{"get", "element", "inet", Table, "authorised", "{ 10.250.0.10 }"}
	if out, err := run("", query...); err != nil {
		t.Fatalf("live permission missing: %v: %s", err, out)
	}
	time.Sleep(1200 * time.Millisecond)
	if out, err := run("", query...); err == nil {
		t.Fatalf("kernel kept expired permission without a userspace watchdog: %s", out)
	}
	t.Log("production gateway allow-set expired in the kernel without refresh; quota/conntrack/WireGuard not exercised")
}

func TestNativeGatewayRules(t *testing.T) {
	run := nativeNamespace(t)
	if out, err := run(Bootstrap(), "-f", "-"); err != nil {
		t.Fatalf("production bootstrap: %v: %s", err, out)
	}
	now := time.Now()
	p := fixture(now)
	rules, err := p.Rules(map[string]bool{}, now)
	if err != nil {
		t.Fatal(err)
	}
	out, checkErr := run(rules, "--check", "-f", "-")
	if checkErr != nil {
		if strings.Contains(string(out), "syntax error") {
			t.Fatalf("production nft syntax invalid: %s", out)
		}
		probe := "add table inet be_probe\nadd chain inet be_probe input { type filter hook input priority 0; policy accept; }\nadd rule inet be_probe input ct state established accept\n"
		prerequisite, probeErr := run(probe, "--check", "-f", "-")
		if probeErr != nil && strings.Contains(string(prerequisite), "No such file or directory") {
			t.Skipf("kernel cannot evaluate nft ct state; full production gateway rules unverified: %s", strings.TrimSpace(string(prerequisite)))
		}
		t.Fatalf("production gateway rules rejected: %v: %s", checkErr, out)
	}
	if out, err := run(rules, "-f", "-"); err != nil {
		t.Fatalf("production gateway rule application: %v: %s", err, out)
	}
	// Reapplying with existing quota chains must not try to replace them.
	chains := map[string]bool{}
	for _, q := range p.Quotas {
		chains[q.chain("p")], chains[q.chain("n")] = true, true
	}
	rules, err = p.Rules(chains, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if out, err := run(rules, "-f", "-"); err != nil {
		t.Fatalf("production policy replacement: %v: %s", err, out)
	}
}

func TestNativePrivateFiles(t *testing.T) {
	if os.Getenv("EGRESS_NATIVE_TEST") != "1" {
		t.Skip("private Linux file proof requires EGRESS_NATIVE_TEST=1")
	}
	if os.Geteuid() != 0 {
		t.Fatal("private file proof requires root")
	}
	// /run is root-owned, unlike /tmp's writable ancestry. Only this exact
	// newly created directory is removed; no pre-existing file is touched.
	dir, err := os.MkdirTemp("/run", "brimble-egress-test-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(dir); err != nil {
			t.Error(err)
		}
	})
	store := FileStore{Dir: dir}
	unlock, err := store.Lock()
	if err != nil {
		t.Fatal(err)
	}
	if release, err := store.Lock(); err == nil {
		release()
		t.Fatal("two supervisors obtained the same lock")
	}
	unlock()
	private, public, err := store.Key()
	if err != nil {
		t.Fatal(err)
	}
	secondPrivate, secondPublic, err := store.Key()
	if err != nil || private != secondPrivate || public != secondPublic {
		t.Fatal("key did not survive reload")
	}
	path := filepath.Join(dir, "profile.json")
	now := time.Now()
	data, err := json.Marshal(fixture(now))
	if err != nil {
		t.Fatal(err)
	}
	if err := WritePrivateFile(path, data); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadProfile(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o640); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadProfile(path); err == nil {
		t.Fatal("group-readable private file accepted")
	}
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(dir, "alias.json")
	if err := os.Link(path, alias); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadProfile(path); err == nil {
		t.Fatal("hard-linked private file accepted")
	}
	if err := os.Remove(alias); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(path, alias); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadProfile(alias); err == nil {
		t.Fatal("symlinked private file accepted")
	}
	if err := WritePrivateFile(path, append(data, []byte(" {}")...)); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadProfile(path); err == nil {
		t.Fatal("trailing profile JSON accepted")
	}
	if err := WritePrivateFile(filepath.Join(dir, "state.json"), []byte(`{}`)); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(dir, "private.key")); err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.Key(); err == nil {
		t.Fatal("silently replaced a lost gateway identity beside existing state")
	}
}
