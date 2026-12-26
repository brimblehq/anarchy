package nodeinstall

import (
	"context"
	"github.com/brimblehq/anarchy/internal/nodepb"
	"os"
	"strings"
	"testing"
	"time"
)

func TestReservationTiers(t *testing.T) {
	for _, tc := range []struct {
		cores, gib int64
		cpu, mem   int32
	}{{1, 1, 60, 256}, {2, 4, 70, 1024}, {4, 8, 80, 1844}, {5, 16, 83, 2663}, {8, 128, 90, 9544}, {16, 129, 110, 9565}} {
		r := floor(tc.cores, tc.gib*1024)
		if r.FloorCpuMillis != tc.cpu || r.FloorMemoryMib != tc.mem {
			t.Errorf("%d cores %d GiB: %v", tc.cores, tc.gib, r)
		}
	}
}
func TestReservationConfig(t *testing.T) {
	for _, role := range []string{"server-init", "server-join", "agent"} {
		for _, byo := range []bool{true, false} {
			p := &nodepb.InstallPlan{Role: role, BringYourOwn: byo, ReservedCpuMillis: 1, ReservedMemoryMib: 1}
			data, err := BuildConfig(healthyProbe(), p)
			if err != nil {
				t.Fatal(err)
			}
			for _, arg := range []string{"kube-reserved=cpu=47m,memory=683Mi", "system-reserved=cpu=23m,memory=341Mi", "eviction-hard=memory.available", "enforce-node-allocatable=pods"} {
				if !strings.Contains(string(data), arg) {
					t.Errorf("%s byo=%t missing %s", role, byo, arg)
				}
			}
		}
	}
}
func TestReservationRestart(t *testing.T) {
	i, p, runner, _ := installerFixture(t)
	ctx := context.Background()
	if _, err := i.Install(ctx, p); err != nil {
		t.Fatal(err)
	}
	p.Phase = PhaseReservations
	p.ReservedCpuMillis = 300
	p.ReservedMemoryMib = 1500
	runner.calls = nil
	for range 2 {
		if err := i.ApplyReservations(ctx, p); err != nil {
			t.Fatal(err)
		}
	}
	if strings.Join(runner.calls, ",") != "systemctl restart k3s" {
		t.Fatal(runner.calls)
	}
	data, err := os.ReadFile(i.Files.Path(ConfigPath))
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{"provider-id=test://machine-1", "system-reserved=cpu=100m,memory=500Mi", "kube-reserved=cpu=200m,memory=1000Mi"} {
		if strings.Count(string(data), s) != 1 {
			t.Fatal(s)
		}
	}
	p.ReservedCpuMillis = 200
	if i.ApplyReservations(ctx, p) == nil {
		t.Fatal("accepted a decrease")
	}
}

type reservationUpgradeRunner struct{ *runnerSimulator }

func (r reservationUpgradeRunner) Run(ctx context.Context, input []byte, name string, args ...string) ([]byte, error) {
	if strings.Contains(strings.Join(args, " "), "kubeletVersion") || len(args) == 1 && args[0] == "--version" {
		return []byte("v1.36.2+k3s1"), nil
	}
	return r.runnerSimulator.Run(ctx, input, name, args...)
}
func TestUpgradePreservesReservations(t *testing.T) {
	i, p, r, _ := installerFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	p.ReservedCpuMillis = 300
	if _, err := i.Install(ctx, p); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(i.Files.Path(ConfigPath))
	if err != nil {
		t.Fatal(err)
	}
	i.Commands = reservationUpgradeRunner{r}
	p.Phase = PhaseUpgrade
	p.K3SVersion = "v1.36.2+k3s1"
	p.ReservedCpuMillis = 0
	if err := i.Upgrade(ctx, p); err != nil {
		t.Fatal(err)
	}
	after, err := os.ReadFile(i.Files.Path(ConfigPath))
	if err != nil || string(before) != string(after) {
		t.Fatal("upgrade changed reserved resources")
	}
}
