package nodeaddons

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/brimblehq/anarchy/internal/nodeaccess"
	"github.com/brimblehq/anarchy/internal/nodegate"
	"github.com/brimblehq/anarchy/internal/nodeinstall"
	"github.com/brimblehq/anarchy/internal/nodepb"
)

const headlampImage = "ghcr.io/headlamp-k8s/headlamp:v0.47.0@sha256:"

func headlampChartArchive(t *testing.T) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	archive := tar.NewWriter(gz)
	metadata := "name: headlamp\nversion: 0.47.0\n"
	if err := archive.WriteHeader(&tar.Header{Name: "headlamp/Chart.yaml", Typeflag: tar.TypeReg, Size: int64(len(metadata)), Mode: 0o600}); err != nil {
		t.Fatal(err)
	}
	if _, err := archive.Write([]byte(metadata)); err != nil {
		t.Fatal(err)
	}
	if err := archive.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func headlampPlan(chart []byte) *nodepb.InstallPlan {
	sum := sha256.Sum256(chart)
	return &nodepb.InstallPlan{
		Phase: "components", ClusterId: "test",
		Components: []*nodepb.Component{
			{Name: "headlamp-chart", Version: "0.47.0", Chart: &nodepb.Artifact{Url: "https://charts.example.com/headlamp.tgz", Sha256: hex.EncodeToString(sum[:])}},
			{Name: "headlamp", Version: "v0.47.0", Image: headlampImage + strings.Repeat("a", 64)},
		},
		ChartAddons: []*nodepb.ChartAddon{{
			Name: "headlamp", Component: "headlamp-chart", ChartName: "headlamp", Values: `{"clusterRoleBinding":{"create":false}}`,
			Deployments: []*nodepb.AddonDeployment{{Name: "headlamp", Component: "headlamp"}},
		}},
	}
}

type chartCluster struct {
	applied []string
	calls   []string
	image   string
	init    string
	// leftover is a kind that is still there after the chart was deleted.
	leftover string
}

func (k *chartCluster) Run(_ context.Context, input []byte, args ...string) ([]byte, error) {
	command := strings.Join(args, " ")
	k.calls = append(k.calls, command)
	switch {
	case args[0] == "apply":
		k.applied = append(k.applied, string(input))
		return nil, nil
	case args[0] == "delete":
		k.applied = nil
		return nil, nil
	case k.leftover != "" && args[0] == "get" && slices.Contains(strings.Split(args[1], ","), k.leftover):
		if !strings.Contains(command, "-l app.kubernetes.io/instance=addon-headlamp") {
			return nil, fmt.Errorf("looks at other add-ons: %s", command)
		}
		return []byte(`{"items":[{}]}`), nil
	case len(k.applied) == 0:
		return []byte(`{"items":[]}`), nil
	case command == "get nodes -o json":
		return []byte(`{"items":[{"metadata":{"name":"w-1"},"status":{"conditions":[{"type":"Ready","status":"True"}]}}]}`), nil
	case command == "get deployments -n brimble-addons -o json":
		return fmt.Appendf(nil, `{"items":[{"metadata":{"name":"headlamp","generation":1,"labels":{"helm.sh/chart":"headlamp-0.47.0"}},
			"spec":{"replicas":1,"selector":{"matchLabels":{"app.kubernetes.io/instance":"addon-headlamp","app.kubernetes.io/name":"headlamp"}},"template":{"spec":{"containers":[{"image":%q}]}}},
			"status":{"observedGeneration":1,"replicas":1,"updatedReplicas":1,"availableReplicas":1}}]}`, k.image), nil
	case command == "get pods -n brimble-addons -o json":
		return fmt.Appendf(nil, `{"items":[{"metadata":{"labels":{"app.kubernetes.io/instance":"addon-headlamp","app.kubernetes.io/name":"headlamp"}},
			"spec":{"nodeName":"w-1","initContainers":[%s],"containers":[{"image":%q}]},"status":{"phase":"Running","conditions":[{"type":"Ready","status":"True"}]}}]}`, k.init, k.image), nil
	}
	return nil, fmt.Errorf("unexpected command %s", command)
}

func TestChartAddonLifecycle(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	chart := headlampChartArchive(t)
	plan := headlampPlan(chart)
	files := nodeinstall.Files{Root: t.TempDir()}
	cached := files.Path("/var/lib/rancher/brimble/cache/" + plan.Components[0].GetChart().GetSha256())
	if err := os.MkdirAll(filepath.Dir(cached), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cached, chart, 0o600); err != nil {
		t.Fatal(err)
	}
	k := &chartCluster{image: plan.Components[1].GetImage()}
	gated := false
	m := Manager{Kubectl: k, Files: files, Poll: time.Millisecond, Protected: func() bool { return gated }}

	if _, err := m.Apply(ctx, plan); err == nil || len(k.applied) != 0 {
		t.Fatalf("installed without the access gate: %v %v", err, k.applied)
	}
	gated = true
	results, err := m.Apply(ctx, plan)
	if err != nil || len(results) != 2 || !results[0].GetReady() || !results[1].GetReady() || results[1].GetImage() != k.image {
		t.Fatalf("apply: %v %v", results, err)
	}
	if len(k.applied) != 2 || !strings.Contains(k.applied[0], `"kind":"Namespace"`) || !strings.Contains(k.applied[1], `"kind":"HelmChart"`) {
		t.Fatalf("the namespace must come before the chart: %v", k.applied)
	}

	k.init = `{"image":"docker.io/library/busybox:latest"}`
	if results, err = m.Observe(ctx, plan); err == nil {
		t.Fatalf("an unpinned init image was accepted: %v", results)
	}
	k.init, k.image = "", "ghcr.io/headlamp-k8s/headlamp:latest"
	if results, err = m.Observe(ctx, plan); err == nil {
		t.Fatalf("another image was accepted: %v", results)
	}

	plan.Components = nil
	for _, kind := range []string{
		"configmaps", "deployments", "horizontalpodautoscalers", "networkpolicies", "poddisruptionbudgets", "pods", "secrets", "serviceaccounts", "services",
	} {
		k.leftover = kind
		if results, err = m.Remove(ctx, plan, []string{"headlamp-chart", "headlamp"}); err == nil {
			t.Fatalf("removed while %s are left: %v", kind, results)
		}
	}
	k.leftover = ""
	if results, err = m.Remove(ctx, plan, []string{"headlamp-chart", "headlamp"}); err != nil || len(results) != 2 || !results[0].GetRemoved() {
		t.Fatalf("remove: %v %v", results, err)
	}
	for _, call := range k.calls {
		if strings.HasPrefix(call, "delete namespaces") {
			t.Errorf("removal takes other add-ons with it: %s", call)
		}
		if strings.HasPrefix(call, "delete") && !strings.Contains(call, ownerSelector("test", "headlamp")) {
			t.Errorf("removal reaches objects Brimble doesn't own: %s", call)
		}
	}
}

// Headlamp holds whatever login a person pastes into it, so members may open it but not change it. Other add-ons get no
// member access at all.
func TestMembersMayOnlyOpenHeadlamp(t *testing.T) {
	if !nodeaccess.Protected(nodegate.AddonsNamespace) {
		t.Fatalf("members can change %s", nodegate.AddonsNamespace)
	}
	for addon, kinds := range map[string][]string{"headlamp": {"Namespace", "Role", "RoleBinding"}, "argo-cd": {"Namespace"}} {
		data, err := chartBase("test", addon)
		if err != nil {
			t.Fatal(err)
		}
		var base struct {
			Items []struct {
				Kind  string
				Rules []struct{ Resources, Verbs []string }
			}
		}
		if err := json.Unmarshal(data, &base); err != nil {
			t.Fatal(err)
		}
		var found []string
		for _, item := range base.Items {
			found = append(found, item.Kind)
			for _, rule := range item.Rules {
				for _, verb := range rule.Verbs {
					if !slices.Contains([]string{"get", "list", "watch"}, verb) && !slices.Equal(rule.Resources, []string{"pods/portforward"}) {
						t.Errorf("members may %s %v", verb, rule.Resources)
					}
				}
			}
		}
		if !slices.Equal(found, kinds) {
			t.Errorf("%s gets %v, want %v", addon, found, kinds)
		}
	}
}

// A chart add-on may be called traefik. Its release must not replace the one the built-in ingress runs.
func TestChartReleasesNeverReplaceBuiltInOnes(t *testing.T) {
	for _, release := range []string{ingressRelease, ingressCRDRelease, certManagerRelease} {
		for _, name := range []string{release, strings.TrimPrefix(release, "brimble-")} {
			if chartRelease(name) == release {
				t.Errorf("chart add-on %s replaces release %s", name, release)
			}
		}
	}
}

func TestInvalidChartAddonsAreRefused(t *testing.T) {
	for name, change := range map[string]func(*nodepb.InstallPlan){
		"on customer-owned machines":     func(p *nodepb.InstallPlan) { p.BringYourOwn = true },
		"openable like Headlamp":         func(p *nodepb.InstallPlan) { p.ChartAddons[0].Name = "headlamp-extra" },
		"replaces a built-in add-on":     func(p *nodepb.InstallPlan) { p.ChartAddons[0].Name = CertManager },
		"takes a built-in component":     func(p *nodepb.InstallPlan) { p.ChartAddons[0].Deployments[0].Component = CertManagerController },
		"unsafe name":                    func(p *nodepb.InstallPlan) { p.ChartAddons[0].Name = "x,brimble.app/cluster" },
		"chart outside the cache folder": func(p *nodepb.InstallPlan) { p.ChartAddons[0].ChartName = "../headlamp" },
		"values are not an object":       func(p *nodepb.InstallPlan) { p.ChartAddons[0].Values = "[]" },
		"nothing to check":               func(p *nodepb.InstallPlan) { p.ChartAddons[0].Deployments = nil },
		"described twice":                func(p *nodepb.InstallPlan) { p.ChartAddons = append(p.ChartAddons, p.ChartAddons[0]) },
		"not described":                  func(p *nodepb.InstallPlan) { p.ChartAddons = nil },
		"image without a digest":         func(p *nodepb.InstallPlan) { p.Components[1].Image = "ghcr.io/headlamp-k8s/headlamp:v0.47.0" },
		"chart without a checksum":       func(p *nodepb.InstallPlan) { p.Components[0].Chart.Sha256 = "" },
		"image missing from the plan":    func(p *nodepb.InstallPlan) { p.Components = p.Components[:1] },
	} {
		t.Run(name, func(t *testing.T) {
			plan := headlampPlan([]byte("chart"))
			change(plan)
			if _, err := validate(plan); err == nil {
				t.Fatal("accepted")
			}
		})
	}
}
