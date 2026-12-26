package nodeinstall

import (
	"bytes"
	"encoding/json"
	"testing"

	"github.com/brimblehq/anarchy/internal/nodepb"
)

func TestCiliumOptOutPreservesBaselineAndOptInRoutesThroughHost(t *testing.T) {
	for _, byo := range []bool{false, true} {
		plan := &nodepb.InstallPlan{BringYourOwn: byo, CiliumVersion: "1.20.5", ControlPlanes: 3, CiliumMtu: 1380}
		baseline, err := CiliumManifest(plan, []byte("pinned chart"))
		if err != nil {
			t.Fatal(err)
		}
		actual, err := CiliumEgressManifest(plan, []byte("pinned chart"), false)
		if err != nil || !bytes.Equal(baseline, actual) {
			t.Fatal("opt-out changed baseline", err)
		}
		actual, err = CiliumEgressManifest(plan, []byte("pinned chart"), true)
		if err != nil {
			t.Fatal(err)
		}
		var manifest struct {
			Spec struct {
				ValuesContent string `json:"valuesContent"`
			} `json:"spec"`
		}
		if json.Unmarshal(actual, &manifest) != nil {
			t.Fatal("invalid manifest")
		}
		var values map[string]any
		if json.Unmarshal([]byte(manifest.Spec.ValuesContent), &values) != nil {
			t.Fatal("invalid chart values")
		}
		for _, key := range []string{"cni", "l7Proxy", "routingMode", "enableIPv4Masquerade", "enableIPv6Masquerade"} {
			if _, ok := values[key]; ok {
				t.Fatal("unexpected network change", key)
			}
		}
		bpf := values["bpf"].(map[string]any)
		if bpf["masquerade"] != true || bpf["hostLegacyRouting"] != true || len(bpf) != 2 {
			t.Fatal("unqualified BPF changes", bpf)
		}
		if values["egressGateway"].(map[string]any)["enabled"] != true || values["identityAllocationMode"] != "crd" ||
			values["ciliumEndpointSlice"].(map[string]any)["enabled"] != false {
			t.Fatal("missing Cilium prerequisites")
		}
	}
}

func TestSharedOnlyHostRoutingDoesNotEnableApplicationFeatures(t *testing.T) {
	plan := &nodepb.InstallPlan{CiliumVersion: "1.20.5", ControlPlanes: 1}
	baseline, err := CiliumManifest(plan, []byte("pinned chart"))
	if err != nil {
		t.Fatal(err)
	}
	manifest, err := CiliumHostRoutingManifest(baseline)
	if err != nil {
		t.Fatal(err)
	}
	var object struct {
		Spec struct {
			ValuesContent string `json:"valuesContent"`
		} `json:"spec"`
	}
	if json.Unmarshal(manifest, &object) != nil {
		t.Fatal("invalid manifest")
	}
	var values map[string]any
	if json.Unmarshal([]byte(object.Spec.ValuesContent), &values) != nil {
		t.Fatal("invalid values")
	}
	if _, present := values["egressGateway"]; present {
		t.Fatal("shared-only cluster enabled app egress")
	}
	bpf := values["bpf"].(map[string]any)
	if bpf["hostLegacyRouting"] != true || len(bpf) != 1 {
		t.Fatal("shared-only path changed masquerading", bpf)
	}
}
