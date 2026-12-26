package nodebaseline

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func config() Config {
	return Config{
		Version:        Version,
		Role:           "server",
		Image:          "ubuntu-24.04",
		AdminUser:      Admin,
		AdminPublicKey: "ssh-ed25519 AAAA",
		Management:     []string{"192.0.2.10/32", "2001:db8::10/128"},
		API:            []string{"198.51.100.1/32"},
		Edges:          []string{"198.51.100.2/32"},
	}
}
func TestFirewallKeepsClusterChainsAndSeparatesRoleAccess(t *testing.T) {
	c := config()
	server := string(Firewall(c, false))
	c.Role = "worker"
	worker := string(Firewall(c, false))
	v6 := string(Firewall(c, true))
	if !strings.Contains(server, "--dport 6443") || strings.Contains(worker, "--dport 6443") {
		t.Fatal("API role isolation lost")
	}
	for _, want := range []string{"-s 192.0.2.10/32 -p tcp --dport 22", "-i wg0 -j RETURN", "-i cilium_+ -j RETURN", "--dport 51820", "--dport 10443", "-A BRIMBLE-HOST -j DROP"} {
		if !strings.Contains(server, want) {
			t.Fatal(want)
		}
	}
	if strings.Contains(v6, "192.0.2.10") || !strings.Contains(v6, "2001:db8::10/128") || !strings.Contains(v6, "ipv6-icmp") {
		t.Fatal("IPv6 policy lost")
	}
	if strings.Index(server, "--dport 22 -j DROP") > strings.Index(server, "-i wg0 -j RETURN") {
		t.Fatal("cluster traffic bypasses SSH restriction")
	}
	if strings.Contains(server, "-F INPUT") || strings.Contains(server, "FORWARD") {
		t.Fatal("global chains changed")
	}
}
func TestBaselineRejectsUnrestrictedManagementAndWrongVersion(t *testing.T) {
	for _, source := range []string{"0.0.0.0/0", "::/0", "1.2.3.4;reboot"} {
		c := config()
		c.Management = []string{source}
		if Validate(c) == nil {
			t.Fatal("unsafe management source accepted")
		}
	}
	c := config()
	c.Version = "unknown"
	if Validate(c) == nil {
		t.Fatal("unrecognized version accepted")
	}
}
func TestObserveNeverWritesBYOAndPreservesKnownNoReboot(t *testing.T) {
	root := t.TempDir()
	e := Engine{Root: root}
	o := e.Observe(true)
	if o.Status != "BYOUnmanaged" || o.RebootRequired == nil || *o.RebootRequired {
		t.Fatal("unknown baseline and known absent reboot marker confused")
	}
	entries, err := os.ReadDir(root)
	if err != nil || len(entries) != 0 {
		t.Fatal("BYO observation changed host")
	}
}
func TestOwnedConflictAndTruncatedRecordDoNotClaimCompletion(t *testing.T) {
	root := t.TempDir()
	e := Engine{Root: root}
	path := "/etc/example"
	if err := os.MkdirAll(filepath.Dir(e.path(path)), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(e.path(path), []byte("customer policy"), 0600); err != nil {
		t.Fatal(err)
	}
	if e.owned(path, marker+"new", 0600) == nil {
		t.Fatal("unmanaged configuration replaced")
	}
	if err := os.MkdirAll(filepath.Dir(e.path(RecordPath)), 0700); err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(Record{Version: Version})
	if err := os.WriteFile(e.path(RecordPath), b, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := e.readRecord(); err == nil {
		t.Fatal("partial record was treated as applied")
	}
	if err := e.Startup(context.Background(), true, "worker"); err != nil {
		t.Fatal(err)
	}
}

func TestSuppliedProfileWithoutCompletionIsIncomplete(t *testing.T) {
	e := Engine{Root: t.TempDir()}
	if err := os.MkdirAll(filepath.Dir(e.path(ConfigPath)), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(e.path(ConfigPath), []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	if o := e.Observe(false); o.Status != "Incomplete" {
		t.Fatal("supplied profile was confused with an unmanaged legacy node")
	}
}
