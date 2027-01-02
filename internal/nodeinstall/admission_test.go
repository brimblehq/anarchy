package nodeinstall

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/brimblehq/anarchy/internal/nodepb"
)

func TestStaticAdmissionVersions(t *testing.T) {
	for _, tc := range []struct {
		version          string
		supported, gated bool
	}{
		{"1.35.4", false, false},
		{"1.36.1", true, true},
		{"1.37.0", true, false},
		{"1.40.2", true, false},
		{"2.0.0", false, false},
		{"", false, false},
		{"1.x", false, false},
	} {
		supported, gated := staticAdmission(tc.version)
		if supported != tc.supported || gated != tc.gated {
			t.Fatalf("%q: got supported=%v gate=%v", tc.version, supported, gated)
		}
	}
}

func apiserverArgs(t *testing.T, plan *nodepb.InstallPlan) []string {
	t.Helper()
	raw, err := BuildConfig(healthyProbe(), plan)
	if err != nil {
		t.Fatal(err)
	}
	var config struct {
		Args []string `json:"kube-apiserver-arg"`
	}
	if err := json.Unmarshal(raw, &config); err != nil {
		t.Fatal(err)
	}
	return config.Args
}

func TestServerConfigLoadsStaticAdmissionPolicies(t *testing.T) {
	plan := &nodepb.InstallPlan{Role: "server-init", NodeIp: "10.0.0.1", KubernetesVersion: "1.36.6"}
	args := apiserverArgs(t, plan)
	for _, want := range []string{"admission-control-config-file=" + AdmissionConfigPath, "feature-gates=ManifestBasedAdmissionControlConfig=true", "audit-policy-file=/var/lib/rancher/k3s/server/audit-policy.yaml"} {
		if !slices.Contains(args, want) {
			t.Fatalf("missing %s in %v", want, args)
		}
	}
	plan.Role, plan.JoinUrl = "server-join", "https://10.0.0.2:6443"
	if !slices.Contains(apiserverArgs(t, plan), "admission-control-config-file="+AdmissionConfigPath) {
		t.Fatal("joining control planes must load the same static policies")
	}
	plan.KubernetesVersion = "1.37.0"
	for _, arg := range apiserverArgs(t, plan) {
		if strings.HasPrefix(arg, "feature-gates=") {
			t.Fatalf("gate passed where it is on by default: %s", arg)
		}
	}
	plan.KubernetesVersion = "1.35.4"
	for _, arg := range apiserverArgs(t, plan) {
		if strings.Contains(arg, "ManifestBased") {
			t.Fatalf("older Kubernetes must use only the API fallback: %s", arg)
		}
	}
}

func TestInstallerWritesStaticPoliciesBeforeStartingServer(t *testing.T) {
	i, p, _, _ := installerFixture(t)
	if _, err := i.Install(context.Background(), p); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(i.Files.Path(StaticPolicyDir))
	if err != nil {
		t.Fatal(err)
	}
	var loaded []string
	for _, entry := range entries {
		switch filepath.Ext(entry.Name()) {
		case ".yaml", ".yml", ".json":
			loaded = append(loaded, entry.Name())
		}
	}
	if !slices.Equal(loaded, []string{filepath.Base(StaticPolicyPath)}) {
		t.Fatalf("the API server would load %v from the static directory", loaded)
	}
	data, err := os.ReadFile(i.Files.Path(StaticPolicyPath))
	if err != nil || !strings.Contains(string(data), "brimble-control-plane-workloads.static.k8s.io") {
		t.Fatalf("dedicated control-plane policies missing: %v", err)
	}
	var config struct {
		Plugins []struct {
			Name          string
			Configuration struct {
				Kind               string
				StaticManifestsDir string
			}
		}
	}
	raw, err := os.ReadFile(i.Files.Path(AdmissionConfigPath))
	if err != nil || json.Unmarshal(raw, &config) != nil {
		t.Fatalf("admission config: %v", err)
	}
	if len(config.Plugins) != 3 || config.Plugins[0].Name != "PodSecurity" || config.Plugins[1].Name != "ValidatingAdmissionPolicy" ||
		config.Plugins[1].Configuration.Kind != "ValidatingAdmissionPolicyConfiguration" ||
		config.Plugins[1].Configuration.StaticManifestsDir != StaticPolicyDir ||
		config.Plugins[2].Name != "MutatingAdmissionPolicy" || config.Plugins[2].Configuration.Kind != "MutatingAdmissionPolicyConfiguration" ||
		config.Plugins[2].Configuration.StaticManifestsDir != StaticMutationDir {
		t.Fatalf("unexpected admission config %+v", config)
	}
	if filepath.Dir(AdmissionConfigPath) == StaticPolicyDir {
		t.Fatal("the admission config must not sit in the directory the API server loads as policies")
	}
}

func TestInstallerWorkerHasNoStaticPolicies(t *testing.T) {
	i, p, _, _ := installerFixture(t)
	p.Role = "agent"
	p.Labels["brimble.app/role"] = "worker"
	p.JoinUrl = "https://10.0.0.2:6443"
	p.EtcdArchive = nil
	p.CiliumChart = nil
	i.Options.Role = Worker
	if _, err := i.Install(context.Background(), p); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{StaticPolicyPath, StaticMutationPath, AdmissionConfigPath} {
		if _, err := os.Stat(i.Files.Path(path)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("worker wrote %s", path)
		}
	}
}

// TestPodSecurityDefaultsCannotExemptCustomerControllers checks the configuration
// used by every control plane, including versions without file-loaded policies.
func TestPodSecurityDefaultsCannotExemptCustomerControllers(t *testing.T) {
	for _, version := range []string{"1.35.4", "1.36.6", "1.37.0"} {
		var config struct {
			Plugins []struct {
				Name          string
				Configuration struct {
					APIVersion string
					Kind       string
					Defaults   map[string]string
					Exemptions struct {
						Usernames      []string
						RuntimeClasses []string
						Namespaces     []string
					}
				}
			}
		}
		if err := json.Unmarshal(admissionConfig(version), &config); err != nil {
			t.Fatal(err)
		}
		security := config.Plugins[0]
		if security.Name != "PodSecurity" || security.Configuration.Kind != "PodSecurityConfiguration" ||
			security.Configuration.APIVersion != "pod-security.admission.config.k8s.io/v1" {
			t.Fatalf("invalid Pod Security configuration: %+v", security)
		}
		for _, mode := range []string{"enforce", "audit", "warn"} {
			if security.Configuration.Defaults[mode] != "baseline" || security.Configuration.Defaults[mode+"-version"] != "latest" {
				t.Fatalf("unsafe defaults for %s", mode)
			}
		}
		exemptions := security.Configuration.Exemptions
		if len(exemptions.Usernames) != 0 || len(exemptions.RuntimeClasses) != 0 ||
			!slices.Equal(
				exemptions.Namespaces,
				[]string{"brimble-access", "brimble-addons", "brimble-cert-manager", "brimble-system", "kube-node-lease", "kube-public", "kube-system"},
			) {
			t.Fatalf("unsafe exemptions: %+v", exemptions)
		}
		plan := &nodepb.InstallPlan{Role: "server-init", NodeIp: "10.0.0.1", KubernetesVersion: version}
		args := apiserverArgs(t, plan)
		if !slices.Contains(args, "admission-control-config-file="+AdmissionConfigPath) {
			t.Fatalf("Pod Security configuration not loaded for %s: %v", version, args)
		}
	}
}

// k3s turns on NodeRestriction through enable-admission-plugins, and a plain value passed through
// kube-apiserver-arg replaces k3s's value instead of adding to it. Any such flag would silently let a
// node's credential edit other nodes. PodSecurity and the policy plugins are on by default.
func TestServerConfigKeepsK3sAdmissionPlugins(t *testing.T) {
	for _, version := range []string{"1.35.4", "1.36.6", "1.37.0"} {
		for _, dedicated := range []bool{false, true} {
			plan := &nodepb.InstallPlan{Role: "server-init", NodeIp: "10.0.0.1", KubernetesVersion: version, DedicatedControlPlane: dedicated}
			for _, arg := range apiserverArgs(t, plan) {
				name, _, _ := strings.Cut(strings.TrimPrefix(arg, "--"), "=")
				if strings.TrimRight(name, "+-") == "enable-admission-plugins" || strings.TrimRight(name, "+-") == "disable-admission-plugins" {
					t.Fatalf("version %s overrides k3s's admission plugins: %s", version, arg)
				}
			}
		}
	}
}
