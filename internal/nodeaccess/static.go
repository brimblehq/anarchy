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
					"validatingwebhookconfigurations",
					"mutatingwebhookconfigurations",
				},
			}}},
			"matchConditions": []manifest{{"name": "customer-identity", "expression": customerIdentity}},
			"validations": []manifest{{
				"expression": "!(request.operation == 'DELETE' ? oldObject.metadata.name : object.metadata.name).startsWith('brimble-')",
				"message":    "Brimble managed-cluster access policy denied this request",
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

// customerIdentity matches the identities customers act as; Brimble's own components never match.
const customerIdentity = "request.userInfo.username.startsWith('system:serviceaccount:brimble-access:member-') || (request.userInfo.username.startsWith('system:serviceaccount:') && !request.userInfo.username.startsWith('system:serviceaccount:brimble-') && !request.userInfo.username.startsWith('system:serviceaccount:kube-'))"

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
}

// ScopeMessage tells a customer what their webhook or policy needs.
var ScopeMessage = "Brimble managed-cluster access policy denied this request: admission webhooks and policies must not reach Brimble's namespaces. Add a namespaceSelector matchExpression {key: kubernetes.io/metadata.name, operator: NotIn, values: [" + strings.Join(
	nodenetguard.ExemptNamespaces,
	", ",
) + "]}, and set scope: Namespaced on rules for the core, RBAC, CRD, admission, certificate, authentication, authorization, storage, Cilium or k3s API groups (or \"*\")."

// admissionScopePolicies stop customer webhooks and admission policies from seeing or changing anything in Brimble's
// namespaces, or Brimble's cluster-scoped objects. A customer mutating webhook on pods in kube-system could
// otherwise add a privileged container to Cilium's pods and run as root on every control plane. Customers keep
// webhooks for their own namespaces. Like admissionObjectPolicy these exist only as static policies: API-created
// policies are not run on admission objects.
func admissionScopePolicies() []manifest {
	protected := "['" + strings.Join(nodenetguard.ExemptNamespaces, "', '") + "']"
	groups := "['" + strings.Join(SensitiveGroups, "', '") + "']"
	// A selector keeps out every protected namespace if one of its requirements does (they are ANDed).
	excludes := func(sel string) string {
		return "(has(" + sel + ".matchExpressions) && " + sel + ".matchExpressions.exists(e, e.key == 'kubernetes.io/metadata.name' && has(e.values) && " +
			"((e.operator == 'NotIn' && variables.protected.all(n, n in e.values)) || (e.operator == 'In' && !e.values.exists(v, v in variables.protected))))) || " +
			"(has(" + sel + ".matchLabels) && 'kubernetes.io/metadata.name' in " + sel + ".matchLabels && !(" + sel + ".matchLabels['kubernetes.io/metadata.name'] in variables.protected))"
	}
	// A rule may reach cluster-scoped objects unless its scope is Namespaced; then it must avoid the sensitive groups.
	rulesSafe := func(list string) string {
		return "(!has(" + list + ") || " + list + ".all(r, (has(r.scope) && r.scope == 'Namespaced') || !has(r.apiGroups) || !r.apiGroups.exists(g, g in variables.groups)))"
	}
	policy := func(name string, resources []string, expression string) []manifest {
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
				"variables":       []manifest{{"name": "protected", "expression": protected}, {"name": "groups", "expression": groups}},
				"validations":     []manifest{{"expression": expression, "message": ScopeMessage}},
			},
		}, {
			"apiVersion": "admissionregistration.k8s.io/v1",
			"kind":       "ValidatingAdmissionPolicyBinding",
			"metadata":   manifest{"name": name},
			"spec":       manifest{"policyName": name, "validationActions": []string{"Deny"}},
		}}
	}
	webhooks := "!has(object.webhooks) || object.webhooks.all(w, has(w.namespaceSelector) && (" + excludes(
		"w.namespaceSelector",
	) + ") && " + rulesSafe(
		"w.rules",
	) + ")"
	policies := "has(object.spec.matchConstraints) && has(object.spec.matchConstraints.namespaceSelector) && (" + excludes(
		"object.spec.matchConstraints.namespaceSelector",
	) + ") && " + rulesSafe(
		"object.spec.matchConstraints.resourceRules",
	)
	// Webhook configurations and policies have different shapes, so each gets its own policy: one expression is
	// type-checked against every kind its policy matches.
	return append(policy("brimble-webhook-scope", []string{"validatingwebhookconfigurations", "mutatingwebhookconfigurations"}, webhooks),
		policy("brimble-admission-policy-scope", []string{"validatingadmissionpolicies", "mutatingadmissionpolicies"}, policies)...)
}
