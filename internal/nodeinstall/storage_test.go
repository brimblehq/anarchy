package nodeinstall

import (
	"encoding/json"
	"github.com/brimblehq/anarchy/internal/nodepb"
	"os"
	"strings"
	"testing"
)

func TestBundledLocalPathOnlyOnBYO(t *testing.T) {
	for _, scenario := range []struct{ managed, byo, disabled bool }{{false, false, true}, {true, false, true}, {false, true, false}} {
		plan := &nodepb.InstallPlan{Role: "server-init", ManagedStorage: scenario.managed, BringYourOwn: scenario.byo}
		data, err := BuildConfig(healthyProbe(), plan)
		if err != nil {
			t.Fatal(err)
		}
		var config struct{ Disable []string }
		if err := json.Unmarshal(data, &config); err != nil {
			t.Fatal(err)
		}
		disabled := false
		for _, name := range config.Disable {
			disabled = disabled || name == "local-storage"
		}
		if disabled != scenario.disabled {
			t.Fatalf("wrong local storage setting: %+v", scenario)
		}
	}
	if _, err := BuildConfig(healthyProbe(), &nodepb.InstallPlan{Role: "server-init", ManagedStorage: true, BringYourOwn: true}); err == nil {
		t.Fatal("BYO storage accepted")
	}
}

func TestStorageWarning(t *testing.T) {
	for _, p := range []*nodepb.InstallPlan{{}, {BringYourOwn: true}, {ManagedStorage: true}} {
		i := Installer{Files: Files{Root: t.TempDir()}}
		if err := i.installStorageWarning(p); err != nil {
			t.Fatal(err)
		}
		b, err := os.ReadFile(i.Files.Path("/var/lib/rancher/k3s/server/manifests/brimble-storage-warning.yaml"))
		if p.BringYourOwn || p.ManagedStorage {
			if !os.IsNotExist(err) {
				t.Fatal("unexpected warning policy")
			}
			continue
		}
		if err != nil || !strings.Contains(string(b), "[Warn]") || !strings.Contains(string(b), "Pending") {
			t.Fatal("missing PVC warning", err)
		}
	}
}
