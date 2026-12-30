package nodeaccess

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/brimblehq/anarchy/internal/nodenetguard"
)

type staticObject struct {
	Kind     string
	Metadata struct{ Name string }
	Spec     map[string]interface{}
}

func renderStatic(t *testing.T, dedicated bool) []staticObject {
	t.Helper()
	data, err := StaticPolicies(dedicated)
	if err != nil {
		t.Fatal(err)
	}
	var list struct {
		APIVersion string `json:"apiVersion"`
		Kind       string
		Items      []staticObject
	}
	if err := json.Unmarshal(data, &list); err != nil {
		t.Fatal(err)
	}
	if list.APIVersion != "v1" || list.Kind != "List" {
		t.Fatalf("static policies must be one v1 List, got %s %s", list.APIVersion, list.Kind)
	}
	return list.Items
}

func TestStaticPoliciesFollowManifestAdmissionRules(t *testing.T) {
	for _, dedicated := range []bool{false, true} {
		items := renderStatic(t, dedicated)
		policies := map[string]bool{}
		seen := map[string]bool{}
		for _, item := range items {
			if !strings.HasSuffix(item.Metadata.Name, StaticSuffix) {
				t.Fatalf("%s %s lacks the %s suffix the API server requires", item.Kind, item.Metadata.Name, StaticSuffix)
			}
			if seen[item.Kind+"/"+item.Metadata.Name] {
				t.Fatalf("duplicate %s %s stops the API server starting", item.Kind, item.Metadata.Name)
			}
			seen[item.Kind+"/"+item.Metadata.Name] = true
			if _, ok := item.Spec["paramKind"]; ok {
				t.Fatalf("%s uses paramKind, which static policies refuse", item.Metadata.Name)
			}
			if _, ok := item.Spec["paramRef"]; ok {
				t.Fatalf("%s uses paramRef, which static bindings refuse", item.Metadata.Name)
			}
			if item.Kind == "ValidatingAdmissionPolicy" {
				policies[item.Metadata.Name] = true
			}
		}
		for _, item := range items {
			if item.Kind == "ValidatingAdmissionPolicyBinding" && !policies[item.Spec["policyName"].(string)] {
				t.Fatalf("binding %s points outside the static set", item.Metadata.Name)
			}
		}
		if !policies["brimble-admission-objects"+StaticSuffix] {
			t.Fatal("missing the policy that protects the API-created fallback copies")
		}
		if dedicated != policies["brimble-control-plane-workloads"+StaticSuffix] {
			t.Fatalf("dedicated=%v but control-plane workload policy present=%v", dedicated, !dedicated)
		}
	}
}

func TestStaticPoliciesKeepTheSameRulesAsTheFallback(t *testing.T) {
	fallback, err := Policies(true)
	if err != nil {
		t.Fatal(err)
	}
	static := map[string]staticObject{}
	for _, item := range renderStatic(t, true) {
		static[item.Kind+"/"+strings.TrimSuffix(item.Metadata.Name, StaticSuffix)] = item
	}
	for _, p := range fallback {
		name := p["metadata"].(map[string]interface{})["name"].(string)
		if strings.HasSuffix(name, StaticSuffix) {
			t.Fatal("rendering static copies renamed the fallback policies")
		}
		got, ok := static[p["kind"].(string)+"/"+name]
		if !ok {
			t.Fatalf("fallback %s has no static copy", name)
		}
		want := p["spec"].(map[string]interface{})
		if p["kind"] == "ValidatingAdmissionPolicyBinding" {
			want["policyName"] = want["policyName"].(string) + StaticSuffix
		}
		if !reflect.DeepEqual(got.Spec, want) {
			t.Fatalf("static %s differs from its fallback", name)
		}
	}
}

// A refusal is all a customer sees, so each one must say what was refused and what to do about it.
func TestRefusalsSayWhatToChange(t *testing.T) {
	seen := map[string]string{}
	for _, item := range renderStatic(t, true) {
		if item.Kind != "ValidatingAdmissionPolicy" {
			continue
		}
		for _, v := range item.Spec["validations"].([]interface{}) {
			message, _ := v.(map[string]interface{})["message"].(string)
			if len(message) < 40 || strings.Contains(message, "denied this request") {
				t.Errorf("%s: %q doesn't say what to change", item.Metadata.Name, message)
			}
			if other, taken := seen[message]; taken && message != ScopeMessage && message != AddressMessage {
				t.Errorf("%s and %s refuse with the same message", item.Metadata.Name, other)
			}
			seen[message] = item.Metadata.Name
		}
	}
}

// The load balancer can't honour these, so a Service must not look accepted and then ignore them.
func TestLoadBalancerSettingsBrimbleIgnoresAreRefused(t *testing.T) {
	refused := ""
	for _, item := range renderStatic(t, false) {
		if item.Kind != "ValidatingAdmissionPolicy" {
			continue
		}
		for _, v := range item.Spec["validations"].([]interface{}) {
			refused += v.(map[string]interface{})["expression"].(string) + "\n"
		}
	}
	for _, field := range []string{"object.spec.loadBalancerIP == ''", "object.spec.sessionAffinity != 'ClientIP'", "object.spec.externalTrafficPolicy != 'Local'"} {
		if !strings.Contains(refused, field) {
			t.Errorf("no policy checks %s", field)
		}
	}
}

func TestAdmissionObjectPolicyOnlyGuardsBrimbleNamesFromCustomers(t *testing.T) {
	policy := admissionObjectPolicy()[0]["spec"].(manifest)
	conditions := policy["matchConditions"].([]manifest)
	if len(conditions) != 1 || conditions[0]["expression"] != customerIdentity {
		t.Fatal("the guard must only match customer identities, so Brimble's own repairs still work")
	}
	expression := policy["validations"].([]manifest)[0]["expression"].(string)
	if !strings.Contains(expression, "oldObject.metadata.name") || !strings.Contains(expression, "startsWith('brimble-')") {
		t.Fatalf("unexpected guard expression %q", expression)
	}
}

func TestNetworkGuardrailsCannotBeRemovedByCustomers(t *testing.T) {
	for _, dedicated := range []bool{false, true} {
		policies, err := Policies(dedicated)
		if err != nil {
			t.Fatal(err)
		}
		var guard manifest
		bound := false
		for _, p := range policies {
			name := p["metadata"].(map[string]interface{})["name"]
			if name != "brimble-network-guardrails" {
				continue
			}
			if p["kind"] == "ValidatingAdmissionPolicyBinding" {
				bound = p["spec"].(map[string]interface{})["policyName"] == "brimble-network-guardrails"
			} else {
				guard = p
			}
		}
		if guard == nil || !bound {
			t.Fatalf("dedicated=%v: the network rules guard and its binding must be in the common set", dedicated)
		}
		if condition := guard["spec"].(map[string]interface{})["matchConditions"].([]interface{})[0].(map[string]interface{}); condition["expression"] != customerIdentity {
			t.Fatal("the guard must match every customer identity")
		}
		raw, _ := json.Marshal(guard["spec"])
		spec := string(raw)
		for _, want := range []string{`"cilium.io"`, `"ciliumclusterwidenetworkpolicies"`, `"customresourcedefinitions"`, `"DELETE"`, `"UPDATE"`, "endsWith('.cilium.io')", "startsWith('brimble-')", "oldObject.metadata.name"} {
			if !strings.Contains(spec, want) {
				t.Fatalf("guard is missing %s", want)
			}
		}
	}
	for _, p := range nodenetguard.Policies() {
		if name := p["metadata"].(map[string]any)["name"].(string); !strings.HasPrefix(name, "brimble-") {
			t.Fatalf("network rule %s is not covered by the brimble-* guard", name)
		}
	}
	found := false
	for _, item := range renderStatic(t, false) {
		found = found || item.Metadata.Name == "brimble-network-guardrails"+StaticSuffix
	}
	if !found {
		t.Fatal("the guard must also be file-loaded: an API-created copy could be deleted first")
	}
}

// Customer webhooks and admission policies must not reach Brimble's namespaces. The rules run on admission
// objects, which only static policies can, so they must exist only in the static set and match only customers.
func TestStaticPoliciesLimitWhatCustomerWebhooksCanReach(t *testing.T) {
	fallback, err := Policies(true)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range fallback {
		name := p["metadata"].(map[string]interface{})["name"].(string)
		if name == "brimble-webhook-scope" || name == "brimble-admission-policy-scope" {
			t.Fatalf("%s must be static only: an API-created policy is never run on admission objects", name)
		}
	}
	want := map[string][]string{
		"brimble-webhook-scope" + StaticSuffix:          {"validatingwebhookconfigurations", "mutatingwebhookconfigurations"},
		"brimble-admission-policy-scope" + StaticSuffix: {"validatingadmissionpolicies", "mutatingadmissionpolicies"},
	}
	for _, dedicated := range []bool{false, true} {
		found := map[string]bool{}
		for _, item := range renderStatic(t, dedicated) {
			resources, ok := want[item.Metadata.Name]
			if !ok || item.Kind != "ValidatingAdmissionPolicy" {
				continue
			}
			found[item.Metadata.Name] = true
			raw, _ := json.Marshal(item.Spec)
			var spec struct {
				FailurePolicy    string `json:"failurePolicy"`
				MatchConstraints struct {
					ResourceRules []struct{ Operations, Resources []string }
				} `json:"matchConstraints"`
				MatchConditions []struct{ Expression string } `json:"matchConditions"`
				Variables       []struct{ Name, Expression string }
				Validations     []struct{ Expression, Message string }
			}
			if err := json.Unmarshal(raw, &spec); err != nil {
				t.Fatal(err)
			}
			if spec.FailurePolicy != "Fail" || len(spec.MatchConstraints.ResourceRules) != 1 ||
				!reflect.DeepEqual(spec.MatchConstraints.ResourceRules[0].Resources, resources) {
				t.Fatalf("%s must fail closed on %v", item.Metadata.Name, resources)
			}
			if !reflect.DeepEqual(spec.MatchConstraints.ResourceRules[0].Operations, []string{"CREATE", "UPDATE"}) {
				t.Fatalf("%s must check creates and updates, and leave deletes to customers", item.Metadata.Name)
			}
			if len(spec.MatchConditions) != 1 || spec.MatchConditions[0].Expression != customerIdentity {
				t.Fatalf("%s must only judge customer identities, or Brimble could not install its own webhooks", item.Metadata.Name)
			}
			for _, ns := range nodenetguard.ExemptNamespaces {
				if !strings.Contains(spec.Variables[0].Expression, "'"+ns+"'") {
					t.Fatalf("%s does not protect namespace %s", item.Metadata.Name, ns)
				}
			}
			for _, group := range []string{"*", "", "rbac.authorization.k8s.io", "apiextensions.k8s.io", "admissionregistration.k8s.io", "cilium.io"} {
				if !strings.Contains(spec.Variables[1].Expression, "'"+group+"'") {
					t.Fatalf("%s lets cluster-scoped rules reach API group %q", item.Metadata.Name, group)
				}
			}
			if len(spec.Validations) != 2 {
				t.Fatalf("%s has %d checks, want the namespace selector and the API address", item.Metadata.Name, len(spec.Validations))
			}
			if selector := spec.Validations[0]; selector.Message != ScopeMessage || !strings.Contains(selector.Expression, "namespaceSelector") {
				t.Fatalf("%s must require a namespace selector and say how to fix it", item.Metadata.Name)
			}
			if address := spec.Validations[1]; address.Message != AddressMessage || !strings.Contains(address.Expression, skipAPIAddress) {
				t.Fatalf("%s must require the API address exclusion and say how to fix it", item.Metadata.Name)
			}
		}
		if len(found) != len(want) {
			t.Fatalf("dedicated=%v: want %d scope policies, got %v", dedicated, len(want), found)
		}
	}
}
