// Package nodenetguard renders Brimble's cluster-wide network rules for customer pods: Cilium policies that a
// customer's own NetworkPolicies cannot override, because in Cilium a deny always wins over any allow.
package nodenetguard

import (
	"bytes"
	"encoding/json"
	"maps"
)

// ManifestPath is in the folder k3s applies by itself on every server, next to brimble-cilium.json.
const ManifestPath = "/var/lib/rancher/k3s/server/manifests/brimble-network-guardrails.yaml"

// MetadataCIDR is the cloud metadata service, which serves a machine's first-boot data (and its node token).
// Only this address is blocked: the rest of 169.254.0.0/16 holds NodeLocal DNSCache (169.254.20.10).
const MetadataCIDR = "169.254.169.254/32"

// ExemptNamespaces run Brimble's and Kubernetes' own components; every other namespace belongs to the customer.
// Selectors can't match a prefix, so the list is exact. Customers can't create or rename brimble-*/kube-*
// namespaces (nodeaccess), and a test fails if Anarchy starts using a namespace that is missing here.
var ExemptNamespaces = []string{"brimble-access", "brimble-cert-manager", "brimble-system", "kube-node-lease", "kube-public", "kube-system"}

// ProtectedNamespaces are the ones customer webhooks and policies must stay out of. Chart add-ons are protected like
// Brimble's own components, but they are third-party software, so the rules for customer pods still apply to them.
var ProtectedNamespaces = append([]string{"brimble-addons"}, ExemptNamespaces...)

// Names of the policies; customers may not create, change or delete CiliumClusterwideNetworkPolicies named brimble-*.
const (
	MetadataPolicy  = "brimble-guard-metadata"
	NodePortsPolicy = "brimble-guard-node-ports"
	DNSPolicy       = "brimble-allow-dns"
)

type object = map[string]any

// Policies returns the three rules. Every rule turns default deny off, so selecting a pod adds only this rule
// instead of switching the pod to "deny everything not allowed".
func Policies() []object {
	customerPods := object{"matchExpressions": []object{{"key": "io.kubernetes.pod.namespace", "operator": "NotIn", "values": ExemptNamespaces}}}
	policy := func(name, description string, rules object) object {
		spec := object{
			"description":       description,
			"endpointSelector":  customerPods,
			"enableDefaultDeny": object{"egress": false, "ingress": false},
		}
		maps.Copy(spec, rules)
		return object{
			"apiVersion": "cilium.io/v2",
			"kind":       "CiliumClusterwideNetworkPolicy",
			"metadata":   object{"name": name, "labels": object{"app.kubernetes.io/managed-by": "brimble"}},
			"spec":       spec,
		}
	}
	return []object{
		policy(MetadataPolicy, "Customer pods may not read the cloud metadata service (first-boot data and node credentials).",
			object{"egressDeny": []object{{"toCIDR": []string{MetadataCIDR}}}}),
		// The Kubernetes API (6443) and kubelet (10250) stay open: pods reach the API through the kubernetes Service,
		// which Cilium translates to node:6443 before applying policy, and customer monitoring reads the kubelet.
		policy(NodePortsPolicy, "Customer pods may not reach etcd or the load-balancer listener on any node.",
			object{"egressDeny": []object{{
				"toEntities": []string{"host", "remote-node"},
				"toPorts": []object{{"ports": []object{
					{"port": "2379", "endPort": 2380, "protocol": "TCP"},
					{"port": "10443", "protocol": "TCP"},
				}}},
			}}}),
		policy(DNSPolicy, "Cluster DNS stays reachable even when a customer policy denies all egress.",
			object{"egress": []object{{
				"toEndpoints": []object{{"matchLabels": object{"io.kubernetes.pod.namespace": "kube-system", "k8s-app": "kube-dns"}}},
				"toPorts": []object{{"ports": []object{
					{"port": "53", "protocol": "UDP"},
					{"port": "53", "protocol": "TCP"},
				}}},
			}}}),
	}
}

// Manifest renders the policies as YAML documents (JSON is valid YAML) for the k3s manifests folder.
func Manifest() ([]byte, error) {
	var out bytes.Buffer
	for i, p := range Policies() {
		if i > 0 {
			out.WriteString("---\n")
		}
		data, err := json.MarshalIndent(p, "", "  ")
		if err != nil {
			return nil, err
		}
		out.Write(data)
		out.WriteString("\n")
	}
	return out.Bytes(), nil
}
