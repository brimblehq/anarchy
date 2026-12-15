package nodeaccess

import "encoding/json"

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
	// One file holds every policy and its binding so a reload swaps them together.
	return json.MarshalIndent(manifest{"apiVersion": "v1", "kind": "List", "items": items}, "", "  ")
}

// admissionObjectPolicy stops customers creating, changing or deleting admission objects named brimble-*,
// so the API-created fallback copies stay intact. It only exists as a static policy: an API-created
// copy could simply be deleted first.
func admissionObjectPolicy() []manifest {
	name := "brimble-admission-objects" + StaticSuffix
	customer := "request.userInfo.username.startsWith('system:serviceaccount:brimble-access:member-') || (request.userInfo.username.startsWith('system:serviceaccount:') && !request.userInfo.username.startsWith('system:serviceaccount:brimble-') && !request.userInfo.username.startsWith('system:serviceaccount:kube-'))"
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
				"resources":   []string{"validatingadmissionpolicies", "validatingadmissionpolicybindings", "validatingwebhookconfigurations", "mutatingwebhookconfigurations"},
			}}},
			"matchConditions": []manifest{{"name": "customer-identity", "expression": customer}},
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
