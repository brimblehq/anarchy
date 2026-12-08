package nodeinstall

import (
	"encoding/json"
	"fmt"

	"github.com/brimblehq/anarchy/internal/nodepb"
)

// Once enabled, retain the supported Cilium feature on reinstall. Withdrawing
// an app removes its policies; disabling the cluster datapath needs a migration.
const AppEgressMarker = "/var/lib/brimble/cluster-egress/application-egress-enabled"
const EgressHostRoutingMarker = "/var/lib/brimble/cluster-egress/host-routing-enabled"

// CiliumEgressManifest changes only explicitly selected application-egress
// clusters. The false path returns the baseline manifest byte for byte.
func CiliumEgressManifest(plan *nodepb.InstallPlan, chart []byte, enabled bool) ([]byte, error) {
	baseline, err := CiliumManifest(plan, chart)
	if err != nil || !enabled {
		return baseline, err
	}
	if plan.GetCiliumVersion() != "1.20.5" {
		return nil, fmt.Errorf("application egress requires qualified Cilium 1.20.5")
	}
	var manifest map[string]any
	if err := json.Unmarshal(baseline, &manifest); err != nil {
		return nil, err
	}
	spec := manifest["spec"].(map[string]any)
	var values map[string]any
	if err := json.Unmarshal([]byte(spec["valuesContent"].(string)), &values); err != nil {
		return nil, err
	}
	// Names verified against the pinned v1.20.5 Helm values. Do not disable L7,
	// change routingMode, or install a CNI chain for this feature.
	values["egressGateway"] = map[string]any{"enabled": true}
	values["bpf"] = map[string]any{"masquerade": true, "hostLegacyRouting": true}
	values["kubeProxyReplacement"] = true
	values["identityAllocationMode"] = "crd"
	values["ciliumEndpointSlice"] = map[string]any{"enabled": false}
	encoded, err := json.Marshal(values)
	if err != nil {
		return nil, err
	}
	spec["valuesContent"] = string(encoded)
	return json.Marshal(manifest)
}

func CiliumHostRoutingManifest(manifest []byte) ([]byte, error) {
	var object map[string]any
	if err := json.Unmarshal(manifest, &object); err != nil {
		return nil, err
	}
	spec := object["spec"].(map[string]any)
	var values map[string]any
	if err := json.Unmarshal([]byte(spec["valuesContent"].(string)), &values); err != nil {
		return nil, err
	}
	bpf, ok := values["bpf"].(map[string]any)
	if !ok {
		bpf = map[string]any{}
		values["bpf"] = bpf
	}
	bpf["hostLegacyRouting"] = true
	encoded, err := json.Marshal(values)
	if err != nil {
		return nil, err
	}
	spec["valuesContent"] = string(encoded)
	return json.Marshal(object)
}
