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

func TestAdmissionObjectPolicyOnlyGuardsBrimbleNamesFromCustomers(t *testing.T) {
	policy := admissionObjectPolicy()[0]["spec"].(manifest)
	conditions := policy["matchConditions"].([]manifest)
	if len(conditions) != 1 || !strings.Contains(conditions[0]["expression"].(string), "system:serviceaccount:brimble-access:member-") {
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
		raw, _ := json.Marshal(guard["spec"])
		spec := string(raw)
		for _, want := range []string{`"cilium.io"`, `"ciliumclusterwidenetworkpolicies"`, `"customresourcedefinitions"`, `"DELETE"`, `"UPDATE"`, "endsWith('.cilium.io')", "startsWith('brimble-')", "oldObject.metadata.name", "system:serviceaccount:brimble-access:member-"} {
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
