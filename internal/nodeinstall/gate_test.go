package nodeinstall

import (
	"context"
	"encoding/json"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/brimblehq/anarchy/internal/nodegate"
	"github.com/brimblehq/anarchy/internal/nodepb"
)

// upgradeRunner reports the old kubelet version until k3s is restarted.
type upgradeRunner struct {
	*runnerSimulator
	version, next string
}

func (r *upgradeRunner) Run(ctx context.Context, input []byte, name string, args ...string) ([]byte, error) {
	command := strings.Join(args, " ")
	out, err := r.runnerSimulator.Run(ctx, input, name, args...)
	if strings.Contains(command, "kubeletVersion") {
		return []byte(r.version), nil
	}
	if strings.Contains(command, "--version") {
		return []byte("k3s version " + r.version), nil
	}
	if strings.HasPrefix(command, "restart --no-block k3s") {
		r.version = r.next
	}
	return out, err
}

func present(i Installer, path string) bool {
	_, err := os.Stat(i.Files.Path(path))
	return err == nil
}

func gateInstalled(t *testing.T, i Installer) bool {
	t.Helper()
	data, err := os.ReadFile(i.Files.Path(IntentPath))
	var record installation
	if err != nil || json.Unmarshal(data, &record) != nil {
		t.Fatalf("installation record: %v", err)
	}
	files := []string{
		nodegate.KeyPath, nodegate.CertificatePath, nodegate.WebhookPath, nodegate.AuthorizationPath, nodegate.UnitPath,
		nodegate.ServerUnitPath, nodegate.ServerConfigPath,
	}
	for _, path := range files {
		if present(i, path) != record.Gate {
			t.Fatalf("record says gate=%v but %s present=%v", record.Gate, path, present(i, path))
		}
	}
	return record.Gate
}

func TestNewControlPlaneStartsTheGateBeforeK3s(t *testing.T) {
	i, plan, runner, _ := installerFixture(t)
	if _, err := i.Install(context.Background(), plan); err != nil {
		t.Fatal(err)
	}
	if !gateInstalled(t, i) || !present(i, StaticPolicyPath) {
		t.Fatal("a new control plane needs the gate and the file-loaded rules")
	}
	gate, k3s := slices.Index(runner.calls, "systemctl restart brimble-gate"), slices.Index(runner.calls, "systemctl restart --no-block k3s")
	if gate < 0 || k3s < gate {
		t.Fatalf("the gate must run before k3s starts: %v", runner.calls)
	}
	key, _ := os.ReadFile(i.Files.Path(nodegate.KeyPath))
	runner.calls = nil
	if _, err := i.Install(context.Background(), plan); err != nil {
		t.Fatal(err)
	}
	again, _ := os.ReadFile(i.Files.Path(nodegate.KeyPath))
	if string(key) != string(again) || slices.Contains(runner.calls, "systemctl restart brimble-gate") ||
		slices.Contains(runner.calls, "systemctl restart --no-block k3s") {
		t.Fatalf("a rerun must change nothing: %v", runner.calls)
	}
}

func TestGateIsOnlyForManagedControlPlanes(t *testing.T) {
	for name, change := range map[string]func(*Installer, *nodepb.InstallPlan){
		"bring your own": func(_ *Installer, p *nodepb.InstallPlan) { p.BringYourOwn = true },
		"old Kubernetes": func(_ *Installer, p *nodepb.InstallPlan) {
			p.K3SVersion, p.KubernetesVersion = "v1.35.4+k3s1", "1.35.4"
		},
		"worker": func(i *Installer, _ *nodepb.InstallPlan) { i.Options.Role = Worker },
	} {
		i, plan, _, _ := installerFixture(t)
		if !i.wantsGate(plan) {
			t.Fatal("the fixture is a managed control plane")
		}
		change(&i, plan)
		if i.wantsGate(plan) {
			t.Errorf("%s must not get the gate", name)
		}
	}
}

// removeGate makes the fixture look like a node installed before the gate existed.
func removeGate(t *testing.T, i Installer) {
	t.Helper()
	data, _ := os.ReadFile(i.Files.Path(IntentPath))
	var record installation
	if err := json.Unmarshal(data, &record); err != nil {
		t.Fatal(err)
	}
	record.Gate = false
	data, _ = json.Marshal(record)
	if _, err := i.Files.Write(IntentPath, data, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{
		nodegate.KeyPath, nodegate.CertificatePath, nodegate.WebhookPath, nodegate.AuthorizationPath, nodegate.UnitPath,
		nodegate.ServerUnitPath, nodegate.ServerConfigPath,
	} {
		if err := os.Remove(i.Files.Path(path)); err != nil {
			t.Fatal(err)
		}
	}
}

func TestOlderNodesGetTheGateOnlyWithAnUpgrade(t *testing.T) {
	i, plan, runner, _ := installerFixture(t)
	if _, err := i.Install(context.Background(), plan); err != nil {
		t.Fatal(err)
	}
	removeGate(t, i)
	runner.calls = nil
	if _, err := i.Install(context.Background(), plan); err != nil {
		t.Fatalf("an older node's record must still match: %v", err)
	}
	if err := i.RefreshRules(); err != nil {
		t.Fatal(err)
	}
	if gateInstalled(t, i) || slices.Contains(runner.calls, "systemctl restart --no-block k3s") {
		t.Fatal("an installed node must not gain the gate, or restart, outside an upgrade")
	}
	upgrade := &upgradeRunner{runnerSimulator: runner, version: plan.GetK3SVersion(), next: "v1.36.6+k3s1"}
	i.Commands = upgrade
	plan.Phase = PhaseUpgrade
	// The same version means no restart is coming, so the gate must wait.
	if err := i.Upgrade(context.Background(), plan); err != nil {
		t.Fatal(err)
	}
	if gateInstalled(t, i) {
		t.Fatal("no restart, no gate")
	}
	plan.K3SVersion, plan.KubernetesVersion = upgrade.next, "1.36.6"
	runner.calls = nil
	if err := i.Upgrade(context.Background(), plan); err != nil {
		t.Fatal(err)
	}
	gate, k3s := slices.Index(runner.calls, "systemctl restart brimble-gate"), slices.Index(runner.calls, "systemctl restart --no-block k3s")
	if !gateInstalled(t, i) || gate < 0 || k3s < gate {
		t.Fatalf("the upgrade must add the gate before restarting k3s: %v", runner.calls)
	}
}

func TestUpgradeNeverAddsTheGateWithoutFileLoadedRules(t *testing.T) {
	i, plan, runner, _ := installerFixture(t)
	if _, err := i.Install(context.Background(), plan); err != nil {
		t.Fatal(err)
	}
	removeGate(t, i)
	// Installed on 1.35: the API server was never told to load rules from files.
	if _, err := i.Files.Write(AdmissionConfigPath, admissionConfig("1.35.4"), 0o600); err != nil {
		t.Fatal(err)
	}
	plan.Phase, plan.K3SVersion, plan.KubernetesVersion = PhaseUpgrade, "v1.36.6+k3s1", "1.36.6"
	i.Commands = &upgradeRunner{runnerSimulator: runner, version: "v1.36.1+k3s1", next: "v1.36.6+k3s1"}
	if err := i.Upgrade(context.Background(), plan); err != nil {
		t.Fatal(err)
	}
	if gateInstalled(t, i) {
		t.Fatal("the gate alone does not make the wide role safe")
	}
}

// Members may open Headlamp only where the gate stops them from reaching everything else, so a control plane offers chart
// add-ons only while its gate runs with this agent's rules.
func TestChartAddonsNeedTheGateInForce(t *testing.T) {
	i, plan, _, _ := installerFixture(t)
	offered := func() bool {
		health, err := i.Health(context.Background())
		if err != nil && health == nil {
			t.Fatal(err)
		}
		return slices.Contains(health.GetCapabilities(), CapabilityCharts)
	}
	if offered() {
		t.Fatal("offered before installation")
	}
	if _, err := i.Install(context.Background(), plan); err != nil {
		t.Fatal(err)
	}
	if !offered() {
		t.Fatal("a control plane with the gate must offer chart add-ons")
	}
	if _, err := i.Files.Write(nodegate.AuthorizationPath, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if offered() {
		t.Fatal("offered with other rules in force")
	}
	if err := i.RefreshRules(); err != nil || !offered() {
		t.Fatalf("refreshed rules must offer them again: %v", err)
	}
	removeGate(t, i)
	if offered() {
		t.Fatal("offered without the gate")
	}
}

func TestRefreshRulesReplacesOnlyRuleFiles(t *testing.T) {
	i, plan, _, _ := installerFixture(t)
	if err := i.RefreshRules(); err != nil || present(i, StaticPolicyPath) {
		t.Fatalf("a machine that is not installed must be left alone: %v", err)
	}
	if _, err := i.Install(context.Background(), plan); err != nil {
		t.Fatal(err)
	}
	want, _ := os.ReadFile(i.Files.Path(StaticPolicyPath))
	for path, old := range map[string]string{StaticPolicyPath: `{"items":["brimble-control-plane-workloads"]}`, nodegate.AuthorizationPath: "{}"} {
		if _, err := i.Files.Write(path, []byte(old), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := i.RefreshRules(); err != nil {
		t.Fatal(err)
	}
	policies, _ := os.ReadFile(i.Files.Path(StaticPolicyPath))
	authorization, _ := os.ReadFile(i.Files.Path(nodegate.AuthorizationPath))
	if string(policies) != string(want) || string(authorization) != string(nodegate.Authorization()) {
		t.Fatal("rules were not brought up to date")
	}
}

// A replacement control plane never ran Install. Its k3s config names the admission config and the gate's files, and
// the API server does not start when they are missing.
func TestRecoveryStagesEveryFileTheAPIServerNeeds(t *testing.T) {
	i, plan, _, _ := installerFixture(t)
	plan.Role, plan.JoinUrl = "server-join", "https://10.0.0.2:6443"
	if err := i.CacheRecovery(context.Background(), plan); err != nil {
		t.Fatal(err)
	}
	if err := i.StageRecovery(context.Background(), plan); err != nil {
		t.Fatal(err)
	}
	if !gateInstalled(t, i) {
		t.Fatal("a replacement control plane must have the gate")
	}
	for _, path := range []string{AdmissionConfigPath, StaticPolicyPath, StaticMutationPath} {
		if !present(i, path) {
			t.Errorf("%s is missing", path)
		}
	}
	if err := i.EnableRecoveryAgents(plan); err != nil {
		t.Fatal(err)
	}
	if _, err := i.Install(context.Background(), plan); err != nil {
		t.Fatalf("the normal agent must accept the recovered node: %v", err)
	}
}
