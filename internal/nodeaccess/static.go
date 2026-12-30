package nodeaccess

import (
	"encoding/json"
	"strings"

	"github.com/brimblehq/anarchy/internal/nodenetguard"
)

// StaticSuffix is the name suffix Kubernetes requires for manifest-based admission objects (KEP-5793).
const StaticSuffix = ".static.k8s.io"

// StaticPolicies renders Brimble's policies for the API server's staticManifestsDir.
// The API server loads them from disk, so they cannot be deleted or edited through the API.
// The API-created copies that Worker restores stay in place as the fallback.
func StaticPolicies(dedicated bool) ([]byte, error) {
	policies, err := Policies(dedicated)
	if err != nil {
		return nil, err
	}
	items := make([]manifest, 0, len(policies)+2)
	for _, p := range policies {
		meta := p["metadata"].(map[string]interface{})
		meta["name"] = meta["name"].(string) + StaticSuffix
		if p["kind"] == "ValidatingAdmissionPolicyBinding" {
			spec := p["spec"].(map[string]interface{})
			spec["policyName"] = spec["policyName"].(string) + StaticSuffix
		}
		items = append(items, p)
	}
	items = append(items, admissionObjectPolicy()...)
	items = append(items, admissionScopePolicies()...)
	items = append(items, operatorPolicies()...)
	// One file holds every policy and its binding so a reload swaps them together.
	return json.MarshalIndent(manifest{"apiVersion": "v1", "kind": "List", "items": items}, "", "  ")
}

// admissionObjectPolicy stops customers creating, changing or deleting admission objects named brimble-*,
// so the API-created fallback copies stay intact. It only exists as a static policy: an API-created
// copy could simply be deleted first.
func admissionObjectPolicy() []manifest {
	name := "brimble-admission-objects" + StaticSuffix
	policy := manifest{
		"apiVersion": "admissionregistration.k8s.io/v1",
		"kind":       "ValidatingAdmissionPolicy",
		"metadata":   manifest{"name": name},
		"spec": manifest{
			"failurePolicy": "Fail",
			"matchConstraints": manifest{"resourceRules": []manifest{{
				"apiGroups":   []string{"admissionregistration.k8s.io"},
				"apiVersions": []string{"v1"},
				"operations":  []string{"CREATE", "UPDATE", "DELETE"},
				"resources": []string{
					"validatingadmissionpolicies",
					"validatingadmissionpolicybindings",
					"mutatingadmissionpolicies",
					"mutatingadmissionpolicybindings",
					"validatingwebhookconfigurations",
					"mutatingwebhookconfigurations",
				},
			}}},
			"matchConditions": []manifest{{"name": "customer-identity", "expression": customerIdentity}},
			"validations": []manifest{{
				"expression": "!(request.operation == 'DELETE' ? oldObject.metadata.name : object.metadata.name).startsWith('brimble-')",
				"message":    "Webhooks and admission policies named brimble-* are reserved for Brimble. Use another name",
			}},
		},
	}
	binding := manifest{
		"apiVersion": "admissionregistration.k8s.io/v1",
		"kind":       "ValidatingAdmissionPolicyBinding",
		"metadata":   manifest{"name": name},
		"spec":       manifest{"policyName": name, "validationActions": []string{"Deny"}},
	}
	return []manifest{policy, binding}
}

// SensitiveGroups are the API groups whose cluster-scoped objects Brimble creates or depends on (nodes, cluster
// roles and bindings, CRDs, storage, certificates, Cilium and k3s objects). "*" and "" (core) are included.
var SensitiveGroups = []string{
	"*",
	"",
	"rbac.authorization.k8s.io",
	"apiextensions.k8s.io",
	"admissionregistration.k8s.io",
	"certificates.k8s.io",
	"authentication.k8s.io",
	"authorization.k8s.io",
	"storage.k8s.io",
	"snapshot.storage.k8s.io",
	"cilium.io",
	"helm.cattle.io",
	"k3s.cattle.io",
	"apiregistration.k8s.io",
	"scheduling.k8s.io",
	"flowcontrol.apiserver.k8s.io",
}

// ScopeMessage tells a customer what their webhook or policy needs.
var ScopeMessage = "Admission webhooks and policies can't reach Brimble's namespaces. Add a namespaceSelector matchExpression {key: kubernetes.io/metadata.name, operator: NotIn, values: [" + strings.Join(
	nodenetguard.ExemptNamespaces,
	", ",
) + "]}, and set scope: Namespaced on rules for the core, RBAC, CRD, admission, certificate, authentication, authorization, storage, scheduling, flow control, API registration, Cilium or k3s API groups (or \"*\")."

// scopeVariables are the lists selectorSafe and ruleSafe compare against.
func scopeVariables() []manifest {
	return []manifest{
		{"name": "protected", "expression": "['" + strings.Join(nodenetguard.ExemptNamespaces, "', '") + "']"},
		{"name": "groups", "expression": "['" + strings.Join(SensitiveGroups, "', '") + "']"},
	}
}

// selectorSafe tests that a webhook or policy keeps out every protected namespace. One requirement that does is
// enough, because they are ANDed.
func selectorSafe(parent string) string {
	sel := parent + ".namespaceSelector"
	return "(has(" + sel + ") && ((has(" + sel + ".matchExpressions) && " + sel + ".matchExpressions.exists(e, e.key == 'kubernetes.io/metadata.name' && has(e.values) && " +
		"((e.operator == 'NotIn' && variables.protected.all(n, n in e.values)) || (e.operator == 'In' && !e.values.exists(v, v in variables.protected))))) || " +
		"(has(" + sel + ".matchLabels) && 'kubernetes.io/metadata.name' in " + sel + ".matchLabels && !(" + sel + ".matchLabels['kubernetes.io/metadata.name'] in variables.protected))))"
}

// ruleSafe tests one rule. It may reach cluster-scoped objects unless its scope is Namespaced; then it must avoid
// the sensitive groups.
func ruleSafe(r string) string {
	return "((has(" + r + ".scope) && " + r + ".scope == 'Namespaced') || !has(" + r + ".apiGroups) || !" + r + ".apiGroups.exists(g, g in variables.groups))"
}

// admissionScopePolicies stop customer webhooks and admission policies from seeing or changing anything in Brimble's
// namespaces, or Brimble's cluster-scoped objects. A customer mutating webhook on pods in kube-system could
// otherwise add a privileged container to Cilium's pods and run as root on every control plane. Customers keep
// webhooks for their own namespaces. Like admissionObjectPolicy these exist only as static policies: API-created
// policies are not run on admission objects.
func admissionScopePolicies() []manifest {
	policy := func(name string, resources []string, expression, addresses string) []manifest {
		name += StaticSuffix
		return []manifest{{
			"apiVersion": "admissionregistration.k8s.io/v1",
			"kind":       "ValidatingAdmissionPolicy",
			"metadata":   manifest{"name": name},
			"spec": manifest{
				"failurePolicy": "Fail",
				"matchConstraints": manifest{"resourceRules": []manifest{{
					"apiGroups":   []string{"admissionregistration.k8s.io"},
					"apiVersions": []string{"*"},
					"operations":  []string{"CREATE", "UPDATE"},
					"resources":   resources,
				}}},
				"matchConditions": []manifest{{"name": "customer-identity", "expression": customerIdentity}},
				"variables":       scopeVariables(),
				"validations": []manifest{
					{"expression": expression, "message": ScopeMessage},
					{"expression": addresses, "message": AddressMessage},
				},
			},
		}, {
			"apiVersion": "admissionregistration.k8s.io/v1",
			"kind":       "ValidatingAdmissionPolicyBinding",
			"metadata":   manifest{"name": name},
			"spec":       manifest{"policyName": name, "validationActions": []string{"Deny"}},
		}}
	}
	webhooks := "!has(object.webhooks) || object.webhooks.all(w, " + selectorSafe("w") + " && (!has(w.rules) || w.rules.all(r, " + ruleSafe("r") + ")))"
	const constraints = "object.spec.matchConstraints"
	policies := "has(" + constraints + ") && " + selectorSafe(constraints) + " && (!has(" + constraints + ".resourceRules) || " + constraints + ".resourceRules.all(r, " + ruleSafe("r") + "))"
	webhookAddresses := "!has(object.webhooks) || object.webhooks.all(w, !" + reachesAddresses("w.rules") + " || " + skipsAddresses("w") + ")"
	policyAddresses := "!has(" + constraints + ") || !" + reachesAddresses(constraints+".resourceRules") + " || " + skipsAddresses("object.spec")
	// Webhook configurations and policies have different shapes, so each gets its own policy: one expression is
	// type-checked against every kind its policy matches.
	return append(policy("brimble-webhook-scope", []string{"validatingwebhookconfigurations", "mutatingwebhookconfigurations"}, webhooks, webhookAddresses),
		policy("brimble-admission-policy-scope", []string{"validatingadmissionpolicies", "mutatingadmissionpolicies"}, policies, policyAddresses)...)
}
