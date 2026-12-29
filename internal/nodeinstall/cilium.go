package nodeinstall

import (
	"encoding/base64"
	"encoding/json"
	"sort"

	"github.com/brimblehq/anarchy/internal/nodepb"
)

func sortStrings(values []string) { sort.Strings(values) }

// CiliumManifest embeds the already verified chart; Helm never downloads an unpinned chart.
func CiliumManifest(plan *nodepb.InstallPlan, chart []byte) ([]byte, error) {
	operators := 1
	if plan.GetControlPlanes() > 1 {
		operators = 2
	}
	var tolerations []map[string]any
	for _, key := range []string{"node-role.kubernetes.io/control-plane", "node-role.kubernetes.io/master", "node-role.kubernetes.io/etcd", "node.kubernetes.io/not-ready", "node.cloudprovider.kubernetes.io/uninitialized", "node.cilium.io/agent-not-ready", "CriticalAddonsOnly"} {
		tolerations = append(tolerations, map[string]any{"key": key, "operator": "Exists"})
	}
	tolerations = append(
		tolerations,
		map[string]any{"key": "node.kubernetes.io/unreachable", "operator": "Exists", "effect": "NoExecute", "tolerationSeconds": 300},
	)
	values := map[string]any{
		"kubeProxyReplacement": true,
		"k8sServiceHost":       "127.0.0.1",
		"k8sServicePort":       6444,
		"ipam":                 map[string]any{"mode": "kubernetes"},
		"image":                map[string]any{"useDigest": true},
		// Customers write CiliumNetworkPolicy, and one can name a Secret in any namespace. By default Cilium's operator
		// reads every Secret in the cluster and copies the named ones for the policy to use, platform keys included.
		"tls": map[string]any{"readSecretsOnlyFromSecretsNamespace": true, "secretSync": map[string]any{"enabled": false}},
		"operator": map[string]any{
			"replicas":    operators,
			"tolerations": tolerations,
			"image":       map[string]any{"useDigest": true},
			"prometheus":  map[string]any{"enabled": true},
		},
		"prometheus": map[string]any{"enabled": true},
		"hubble": map[string]any{
			"enabled": true,
			"metrics": map[string]any{"enabled": []string{"dns", "drop", "tcp", "flow", "icmp", "httpV2"}},
			"relay":   map[string]any{"enabled": false},
			"ui":      map[string]any{"enabled": false},
		},
	}
	if plan.GetCiliumMtu() != 0 {
		values["MTU"] = plan.GetCiliumMtu()
	}
	encoded, err := json.Marshal(values)
	if err != nil {
		return nil, err
	}
	return json.Marshal(
		map[string]any{
			"apiVersion": "helm.cattle.io/v1",
			"kind":       "HelmChart",
			"metadata":   map[string]any{"name": "brimble-cilium", "namespace": "kube-system"},
			"spec": map[string]any{
				"chart":           "cilium",
				"targetNamespace": "kube-system",
				"version":         plan.GetCiliumVersion(),
				"bootstrap":       true,
				"chartContent":    base64.StdEncoding.EncodeToString(chart),
				"valuesContent":   string(encoded),
			},
		},
	)
}
