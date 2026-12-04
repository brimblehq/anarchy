package nodeagent

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func isolated(t *testing.T) {
	t.Helper()
	if runtime.GOOS != "linux" {
		t.Skip("node supervisor is Linux-only")
	}
	old := stateDir
	stateDir = t.TempDir()
	t.Cleanup(func() { stateDir = old })
}
func TestStageRejectsUnpinnedOrInsecureRelease(t *testing.T) {
	isolated(t)
	for _, address := range []string{"http://example.com/a", "https://user:pass@example.com/a", "https://example.com/a"} {
		if Stage(context.Background(), address, "bad-hash", "1.2.3", false) == nil {
			t.Fatal("unsafe release accepted")
		}
		if _, e := os.Stat(filepath.Join(stateDir, "request.json")); !os.IsNotExist(e) {
			t.Fatal("failed validation queued update")
		}
	}
}
func TestTrialNeedsHeartbeatAndCannotConsumeAnotherTrialMarker(t *testing.T) {
	isolated(t)
	t.Setenv(Trial, "trial-sha")
	if e := Idle(false); e != nil {
		t.Fatal(e)
	}
	if _, e := os.Stat(filepath.Join(stateDir, "healthy")); !os.IsNotExist(e) {
		t.Fatal("health manufactured without heartbeat")
	}
	if e := Idle(true); e != nil {
		t.Fatal(e)
	}
	data, e := os.ReadFile(filepath.Join(stateDir, "healthy"))
	if e != nil || string(data) != "trial-sha" {
		t.Fatal("trial binding lost")
	}
}
func TestPrivateStateRejectsSymlink(t *testing.T) {
	isolated(t)
	target := filepath.Join(stateDir, "target")
	if e := os.WriteFile(target, []byte("secret"), 0600); e != nil {
		t.Fatal(e)
	}
	link := filepath.Join(stateDir, "link")
	if e := os.Symlink(target, link); e != nil {
		t.Fatal(e)
	}
	if _, e := read(link); e == nil {
		t.Fatal("symlink state accepted")
	}
}
func TestUpdateRequestSurvivesAtomicWrite(t *testing.T) {
	isolated(t)
	expected := Request{Version: "1.2.3", SHA256: "pinned"}
	b, _ := json.Marshal(expected)
	if e := atomicFile(filepath.Join(stateDir, "request.json"), b, 0600); e != nil {
		t.Fatal(e)
	}
	got, e := request()
	if e != nil || got != expected {
		t.Fatalf("lost desired pin: %+v %v", got, e)
	}
}
