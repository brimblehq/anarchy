package nodeinstall

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/brimblehq/anarchy/internal/nodepb"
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

// restartRunner behaves like systemd around a queued restart: the old k3s still answers the first poll, and the new one
// needs a moment before it is Ready.
type restartRunner struct {
	*runnerSimulator
	unreadable, stuck             bool
	restarts, polls, healthChecks int
}

func (r *restartRunner) Run(ctx context.Context, input []byte, name string, args ...string) ([]byte, error) {
	key := name + " " + strings.Join(args, " ")
	switch {
	case strings.Contains(key, "InvocationID"):
		if r.unreadable {
			return nil, errors.New("systemd did not answer")
		}
		if r.restarts == 0 || r.stuck {
			return []byte("old\n"), nil
		}
		r.polls++
		if r.polls == 1 {
			return []byte("old\n"), nil
		}
		return []byte("new\n"), nil
	case key == "systemctl restart --no-block k3s":
		r.restarts++
	case strings.HasPrefix(key, "systemctl is-active"):
		r.healthChecks++
		r.notReady = r.healthChecks == 1
	}
	return r.runnerSimulator.Run(ctx, input, name, args...)
}

func reservationFixture(t *testing.T) (Installer, *nodepb.InstallPlan, *restartRunner) {
	t.Helper()
	i, p, simulator, _ := installerFixture(t)
	if _, err := i.Install(context.Background(), p); err != nil {
		t.Fatal(err)
	}
	p.Phase = PhaseReservations
	p.ReservedCpuMillis = 300
	p.ReservedMemoryMib = 1500
	runner := &restartRunner{runnerSimulator: simulator}
	i.Commands = runner
	i.Poll = time.Millisecond
	return i, p, runner
}

func TestReservationRestart(t *testing.T) {
	i, p, runner := reservationFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for range 2 {
		if err := i.ApplyReservations(ctx, p); err != nil {
			t.Fatal(err)
		}
	}
	if runner.restarts != 1 {
		t.Fatalf("the same settings applied twice queued %d restarts", runner.restarts)
	}
	// One poll sees the old process, one sees the new process before it is Ready, and one sees it Ready.
	if runner.polls != 3 || runner.healthChecks != 2 {
		t.Fatalf("got %d polls and %d health checks: the old process counted, or the new one wasn't waited for", runner.polls, runner.healthChecks)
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

func TestMalformedReservationLeavesConfigUntouched(t *testing.T) {
	i, p, runner := reservationFixture(t)
	path := i.Files.Path(ConfigPath)
	const data = `{"kubelet-arg":["kube-reserved=cpu=200m,memory=oops"],"custom":true}`
	if err := os.WriteFile(path, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	if err := i.ApplyReservations(t.Context(), p); err == nil {
		t.Fatal("accepted a partial reservation")
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != data || runner.restarts != 0 {
		t.Fatal("changed the config or restarted k3s")
	}
}

func TestReservationsDoNotRestartWithoutARestartID(t *testing.T) {
	i, p, runner := reservationFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	runner.unreadable = true
	if err := i.ApplyReservations(ctx, p); err == nil || runner.restarts != 0 {
		t.Fatalf("restarted %d times without knowing which process ran before: %v", runner.restarts, err)
	}
	runner.unreadable = false
	if err := i.ApplyReservations(ctx, p); err != nil || runner.restarts != 1 {
		t.Fatalf("the next try must restart k3s, because its new settings are already on disk: %d restarts, %v", runner.restarts, err)
	}
}

func TestReservationsFailWhenK3sNeverRestarts(t *testing.T) {
	i, p, runner := reservationFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	runner.stuck = true
	if err := i.ApplyReservations(ctx, p); !errors.Is(err, context.DeadlineExceeded) || runner.healthChecks != 0 {
		t.Fatalf("the old process's health was accepted: %d health checks, %v", runner.healthChecks, err)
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
