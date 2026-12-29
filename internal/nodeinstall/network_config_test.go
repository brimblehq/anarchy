package nodeinstall

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/brimblehq/anarchy/internal/nodepb"
)

func TestRenderAssignedNetworkConfig(t *testing.T) {
	plan := &nodepb.InstallPlan{
		Role:        "server-init",
		NodeIp:      "10.0.0.1",
		PodCidr:     "10.44.0.0/16",
		ServiceCidr: "10.45.0.0/16",
		CiliumMtu:   1450,
		TlsSans:     []string{"api.cluster.example", "10.0.0.1"},
	}
	if err := validateNetworkConfig(plan); err != nil {
		t.Fatal(err)
	}
	raw, err := BuildConfig(healthyProbe(), plan)
	if err != nil {
		t.Fatal(err)
	}
	var config map[string]json.RawMessage
	if err := json.Unmarshal(raw, &config); err != nil {
		t.Fatal(err)
	}
	for key, expected := range map[string]string{"cluster-cidr": `"10.44.0.0/16"`, "service-cidr": `"10.45.0.0/16"`, "cluster-dns": `"10.45.0.10"`} {
		if string(config[key]) != expected {
			t.Fatalf("%s = %s", key, config[key])
		}
	}
	if !strings.Contains(string(config["tls-san"]), "api.cluster.example") {
		t.Fatal("stable endpoint missing from certificate names")
	}
	manifest, err := CiliumManifest(plan, []byte("verified chart"))
	if err != nil {
		t.Fatal(err)
	}
	var chart struct {
		Spec struct {
			ValuesContent string `json:"valuesContent"`
		} `json:"spec"`
	}
	if err := json.Unmarshal(manifest, &chart); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(chart.Spec.ValuesContent, `"MTU":1450`) || !strings.Contains(chart.Spec.ValuesContent, `"mode":"kubernetes"`) ||
		!strings.Contains(chart.Spec.ValuesContent, `"k8sServiceHost":"127.0.0.1"`) {
		t.Fatalf("unexpected Cilium values: %s", chart.Spec.ValuesContent)
	}
	if !strings.Contains(chart.Spec.ValuesContent, `"tls":{"readSecretsOnlyFromSecretsNamespace":true,"secretSync":{"enabled":false}}`) {
		t.Fatal("a customer's network policy could read any Secret in the cluster")
	}
	plan.Role = "agent"
	raw, err = BuildConfig(healthyProbe(), plan)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "cluster-cidr") || strings.Contains(string(raw), "tls-san") {
		t.Fatal("worker received server-only configuration")
	}
}

func TestNetworkConfigDefaultsAndRejections(t *testing.T) {
	plan := &nodepb.InstallPlan{Role: "server-init", NodeIp: "10.0.0.1"}
	raw, err := BuildConfig(healthyProbe(), plan)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "cluster-cidr") || strings.Contains(string(raw), "service-cidr") {
		t.Fatal("omitted options changed the old configuration")
	}
	for _, invalid := range []*nodepb.InstallPlan{
		{PodCidr: "10.43.0.0/16"}, {ServiceCidr: "10.45.0.0/30"}, {PodCidr: "10.44.0.1/16"}, {CiliumMtu: 400}, {NodeIp: "10.42.1.1"},
	} {
		if err := validateNetworkConfig(invalid); err == nil {
			t.Fatalf("accepted invalid settings: %+v", invalid)
		}
	}
}

func TestInstallerRefusesChangedMTU(t *testing.T) {
	installer, plan, _, _ := installerFixture(t)
	if _, err := installer.Install(context.Background(), plan); err != nil {
		t.Fatal(err)
	}
	plan.CiliumMtu = 1450
	if _, err := installer.Install(context.Background(), plan); err == nil || !strings.Contains(err.Error(), "lifecycle operation") {
		t.Fatalf("MTU change was not refused: %v", err)
	}
}

func TestBringYourOwnKeepsTheBundledLoadBalancer(t *testing.T) {
	for _, tc := range []struct {
		byo     bool
		disable string
	}{{false, `["servicelb","traefik","metrics-server","local-storage"]`}, {true, `["traefik"]`}} {
		raw, err := BuildConfig(healthyProbe(), &nodepb.InstallPlan{Role: "server-init", NodeIp: "10.0.0.1", BringYourOwn: tc.byo})
		if err != nil {
			t.Fatal(err)
		}
		var config map[string]json.RawMessage
		if err := json.Unmarshal(raw, &config); err != nil {
			t.Fatal(err)
		}
		if got := strings.Join(strings.Fields(string(config["disable"])), ""); got != tc.disable {
			t.Fatalf("bring-your-own %v: disable = %s, want %s", tc.byo, got, tc.disable)
		}
		if tc.byo && strings.Contains(string(raw), "local-storage") {
			t.Fatal("local-path storage must stay on")
		}
	}
	// Agents run neither add-on's controller, so their config doesn't mention them.
	raw, err := BuildConfig(healthyProbe(), &nodepb.InstallPlan{Role: "agent", NodeIp: "10.0.0.2", JoinUrl: "https://10.0.0.1:6443", BringYourOwn: true})
	if err != nil || strings.Contains(string(raw), "disable") {
		t.Fatalf("agent config %s %v", raw, err)
	}
}
