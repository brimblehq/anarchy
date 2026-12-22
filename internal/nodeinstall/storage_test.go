package nodeinstall

import (
	"encoding/json"
	"github.com/brimblehq/anarchy/internal/nodepb"
	"testing"
)

func TestManagedStorageReplacesOnlyProvisionedLocalPathDefault(t *testing.T) {
	for _, scenario := range []struct{ managed, byo, disabled bool }{{false, false, false}, {true, false, true}, {false, true, false}} {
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
