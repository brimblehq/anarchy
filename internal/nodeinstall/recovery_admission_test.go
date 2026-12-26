package nodeinstall

import (
	"context"
	"os"
	"testing"
)

// A replacement control plane never ran Install, but its k3s config names the admission config, and an API server
// pointed at a missing file does not start.
func TestRecoveryWritesTheAdmissionFiles(t *testing.T) {
	i, plan, _, _ := installerFixture(t)
	plan.Role, plan.JoinUrl = "server-join", "https://10.0.0.2:6443"
	if err := i.CacheRecovery(context.Background(), plan); err != nil {
		t.Fatal(err)
	}
	if err := i.StageRecovery(context.Background(), plan); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{AdmissionConfigPath, StaticPolicyPath} {
		if _, err := os.Stat(i.Files.Path(path)); err != nil {
			t.Errorf("%s is missing: %v", path, err)
		}
	}
}
