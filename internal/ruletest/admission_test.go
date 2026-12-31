package ruletest

import (
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/brimblehq/anarchy/internal/nodeaccess"
	"github.com/google/cel-go/cel"
	"github.com/google/cel-go/common/types"
	"github.com/google/cel-go/ext"
	"google.golang.org/protobuf/types/known/structpb"
)

type object = map[string]any

type policy struct {
	Kind     string
	Metadata struct{ Name string }
	Spec     struct {
		MatchConstraints struct {
			ResourceRules []struct{ APIGroups, Operations, Resources []string }
		}
		MatchConditions, Variables []struct{ Name, Expression string }
		Validations                []struct{ Expression, Message string }
		Mutations                  []struct{ JSONPatch struct{ Expression string } }
	}
}

type request struct {
	user, operation, group, resource, namespace string
	object, old                                 object
}

func policies(t *testing.T, data []byte, err error, kind string) []policy {
	t.Helper()
	var list struct{ Items []policy }
	if err != nil || json.Unmarshal(data, &list) != nil {
		t.Fatalf("policies: %v", err)
	}
	return slices.DeleteFunc(list.Items, func(p policy) bool { return p.Kind != kind })
}

// standIn replaces JSONPatch, a type only the API server has, with a map holding the same fields, between open and end.
func standIn(expression, open, end string) string {
	const start = "JSONPatch{op: 'add', path: "
	for {
		before, rest, found := strings.Cut(expression, start)
		if !found {
			return expression
		}
		depth, length := 1, 0
		for ; depth > 0; length++ {
			switch rest[length] {
			case '{':
				depth++
			case '}':
				depth--
			}
		}
		path, value, _ := strings.Cut(rest[:length-1], ", value: ")
		expression = before + open + "{'path': dyn(" + path + "), 'value': dyn(" + value + ")}" + end + rest[length:]
	}
}

// evaluate runs one expression the way the API server does: objects are dynamic, literals may not mix types.
func evaluate(t *testing.T, expression string, input map[string]any) any {
	t.Helper()
	expression = standIn(expression, "", "")
	env, err := cel.NewEnv(
		cel.HomogeneousAggregateLiterals(), ext.Strings(ext.StringsVersion(2)), ext.TwoVarComprehensions(), ext.Lists(ext.ListsVersion(3)),
		cel.Variable("object", cel.DynType), cel.Variable("oldObject", cel.DynType), cel.Variable("request", cel.DynType), cel.Variable("variables", cel.DynType),
	)
	if err != nil {
		t.Fatal(err)
	}
	ast, issues := env.Compile(expression)
	if issues.Err() != nil {
		t.Fatalf("%v", issues.Err())
	}
	program, err := env.Program(ast, cel.CostLimit(1000000))
	if err != nil {
		t.Fatal(err)
	}
	out, _, err := program.Eval(input)
	if err != nil {
		t.Fatalf("%s: %v", expression, err)
	}
	if out.Type() == types.BoolType || out.Type() == types.StringType {
		return out.Value()
	}
	native, err := out.ConvertToNative(reflect.TypeFor[*structpb.Value]())
	if err != nil {
		t.Fatalf("%s: %v", expression, err)
	}
	return native.(*structpb.Value).AsInterface()
}

func (r request) input() map[string]any {
	var current, old any = types.NullValue, types.NullValue
	if r.object != nil {
		current = r.object
	}
	if r.old != nil {
		old = r.old
	}
	return map[string]any{
		"object": current, "oldObject": old, "variables": object{},
		"request": object{
			"operation": r.operation, "namespace": r.namespace, "userInfo": object{"username": r.user},
			"resource": object{"group": r.group, "resource": r.resource},
		},
	}
}

func (r request) matches(t *testing.T, p policy) (map[string]any, bool) {
	has := func(list []string, value string) bool {
		return slices.Contains(list, "*") || slices.Contains(list, value)
	}
	input := r.input()
	if !slices.ContainsFunc(p.Spec.MatchConstraints.ResourceRules, func(m struct{ APIGroups, Operations, Resources []string }) bool {
		return has(m.APIGroups, r.group) && has(m.Operations, r.operation) && has(m.Resources, r.resource)
	}) {
		return nil, false
	}
	for _, c := range p.Spec.MatchConditions {
		if evaluate(t, c.Expression, input) != true {
			return nil, false
		}
	}
	for _, v := range p.Spec.Variables {
		input["variables"].(object)[v.Name] = evaluate(t, v.Expression, input)
	}
	return input, true
}

// add applies one JSON Patch "add".
func add(t *testing.T, target any, path []string, value any) any {
	t.Helper()
	if len(path) == 0 {
		return value
	}
	switch node := target.(type) {
	case object:
		if len(path) > 1 && node[path[0]] == nil {
			t.Fatalf("patch path %v has no parent", path)
		}
		node[path[0]] = add(t, node[path[0]], path[1:], value)
		return node
	case []any:
		if path[0] == "-" {
			return append(node, value)
		}
		index, err := strconv.Atoi(path[0])
		if err != nil || index >= len(node) || len(path) == 1 {
			t.Fatalf("unexpected list path %v", path)
		}
		node[index] = add(t, node[index], path[1:], value)
		return node
	}
	t.Fatalf("patch path %v reaches a %T", path, target)
	return nil
}

func clone(o object) object {
	data, _ := json.Marshal(o)
	var result object
	_ = json.Unmarshal(data, &result)
	return result
}

// admit applies the automatic fixes and returns the stored object and the refusal, if any.
func admit(t *testing.T, r request) (object, string) {
	t.Helper()
	if r.object != nil {
		r.object = clone(r.object)
	}
	mutations, err := nodeaccess.StaticMutations()
	for _, p := range policies(t, mutations, err, "MutatingAdmissionPolicy") {
		for _, m := range p.Spec.Mutations {
			input, ok := r.matches(t, p)
			if !ok {
				break
			}
			for _, step := range evaluate(t, m.JSONPatch.Expression, input).([]any) {
				operation := step.(object)
				path := strings.Split(strings.TrimPrefix(operation["path"].(string), "/"), "/")
				r.object = add(t, r.object, path, operation["value"]).(object)
			}
		}
	}
	rules, err := nodeaccess.StaticPolicies(true)
	for _, p := range policies(t, rules, err, "ValidatingAdmissionPolicy") {
		input, ok := r.matches(t, p)
		if !ok {
			continue
		}
		for _, v := range p.Spec.Validations {
			if evaluate(t, v.Expression, input) != true {
				return r.object, p.Metadata.Name + ": " + v.Message
			}
		}
	}
	return r.object, ""
}

const operator = "system:serviceaccount:argocd:argocd-controller"

func named(name string, fields object) object {
	result := object{"metadata": object{"name": name}}
	for key, value := range fields {
		result[key] = value
	}
	return result
}

func labelled(o object, field, key, value string) object {
	o["metadata"].(object)[field] = object{key: value}
	return o
}

func TestAdmissionRules(t *testing.T) {
	const (
		rbac = "rbac.authorization.k8s.io"
		apis = "apiregistration.k8s.io"
	)
	reader := object{"roleRef": object{"kind": "Role", "name": "extension-apiserver-authentication-reader"}}
	cilium := labelled(named("cilium", nil), "annotations", "meta.helm.sh/release-namespace", "kube-system")
	theirs := labelled(named("argocd", nil), "annotations", "meta.helm.sh/release-namespace", "argocd")
	brimbleClass := labelled(named("fast", object{"provisioner": "csi.example.com"}), "labels", "app.kubernetes.io/managed-by", "brimble")
	for name, c := range map[string]struct {
		request
		rule string // part of the policy name that must refuse; empty when allowed
	}{
		"hostPath volume":             {request{operation: "CREATE", resource: "persistentvolumes", object: named("x", object{"spec": object{"hostPath": object{"path": "/"}}})}, "volume-sources"},
		"local volume":                {request{operation: "CREATE", resource: "persistentvolumes", object: named("x", object{"spec": object{"local": object{"path": "/"}}})}, "volume-sources"},
		"CSI volume":                  {request{operation: "CREATE", resource: "persistentvolumes", object: named("x", object{"spec": object{"csi": object{"driver": "x"}}})}, ""},
		"local-path with a pattern":   {request{operation: "CREATE", group: "storage.k8s.io", resource: "storageclasses", object: named("x", object{"provisioner": "rancher.io/local-path", "parameters": object{"pathPattern": "../../etc"}})}, "local-path-classes"},
		"their storage class":         {request{operation: "CREATE", group: "storage.k8s.io", resource: "storageclasses", object: named("x", object{"provisioner": "csi.example.com", "parameters": object{"a": "b"}})}, ""},
		"delete Brimble's class":      {request{operation: "DELETE", group: "storage.k8s.io", resource: "storageclasses", old: brimbleClass}, "managed-objects"},
		"strip Brimble's label":       {request{operation: "UPDATE", group: "storage.k8s.io", resource: "storageclasses", old: brimbleClass, object: named("fast", object{"provisioner": "csi.example.com"})}, "managed-objects"},
		"delete a system priority":    {request{operation: "DELETE", group: "scheduling.k8s.io", resource: "priorityclasses", old: named("system-node-critical", nil)}, "managed-objects"},
		"their priority":              {request{operation: "CREATE", group: "scheduling.k8s.io", resource: "priorityclasses", object: named("web", nil)}, ""},
		"delete Cilium's role":        {request{operation: "DELETE", group: rbac, resource: "clusterroles", old: cilium}, "managed-rbac"},
		"delete cluster-admin":        {request{operation: "DELETE", group: rbac, resource: "clusterroles", old: labelled(named("cluster-admin", nil), "labels", "kubernetes.io/bootstrapping", "rbac-defaults")}, "managed-rbac"},
		"their own cluster role":      {request{operation: "UPDATE", group: rbac, resource: "clusterroles", old: theirs, object: theirs}, ""},
		"KEDA's kube-system binding":  {request{operation: "CREATE", group: rbac, resource: "rolebindings", namespace: "kube-system", object: named("keda-auth-reader", reader)}, ""},
		"other kube-system binding":   {request{operation: "CREATE", group: rbac, resource: "rolebindings", namespace: "kube-system", object: named("x", object{"roleRef": object{"kind": "ClusterRole", "name": "cluster-admin"}})}, "system-bindings"},
		"reader in another namespace": {request{operation: "CREATE", group: rbac, resource: "rolebindings", namespace: "brimble-system", object: named("x", reader)}, "system-bindings"},
		"their namespace's binding":   {request{operation: "CREATE", group: rbac, resource: "rolebindings", namespace: "shop", object: named("x", object{"roleRef": object{"kind": "ClusterRole", "name": "cluster-admin"}})}, ""},
		"metrics API":                 {request{operation: "CREATE", group: apis, resource: "apiservices", object: named("v1beta1.external.metrics.k8s.io", object{"spec": object{"group": "external.metrics.k8s.io"}})}, ""},
		"their API group":             {request{operation: "CREATE", group: apis, resource: "apiservices", object: named("v1.kubevirt.io", object{"spec": object{"group": "subresources.kubevirt.io"}})}, ""},
		"take over core":              {request{operation: "UPDATE", group: apis, resource: "apiservices", old: named("v1.", object{"spec": object{}}), object: named("v1.", object{"spec": object{}})}, "api-groups"},
		"take over apps":              {request{operation: "UPDATE", group: apis, resource: "apiservices", old: named("v1.apps", object{"spec": object{"group": "apps"}}), object: named("v1.apps", object{"spec": object{"group": "apps"}})}, "api-groups"},
		"take over rbac":              {request{operation: "DELETE", group: apis, resource: "apiservices", old: named("v1."+rbac, object{"spec": object{"group": rbac}})}, "api-groups"},
		"take over Cilium":            {request{operation: "CREATE", group: apis, resource: "apiservices", object: named("v2.cilium.io", object{"spec": object{"group": "cilium.io"}})}, "api-groups"},
		"their service in default":    {request{operation: "CREATE", resource: "services", namespace: "default", object: named("web", object{"spec": object{"type": "ClusterIP"}})}, ""},
		"load balancer with Local":    {request{operation: "CREATE", resource: "services", namespace: "shop", object: named("web", object{"spec": object{"type": "LoadBalancer", "externalTrafficPolicy": "Local"}})}, "load-balancer-services"},
		"make a system namespace":     {request{operation: "CREATE", resource: "namespaces", object: named("kube-mine", nil)}, "customer-namespaces"},
		"delete Brimble's mutation":   {request{operation: "DELETE", group: "admissionregistration.k8s.io", resource: "mutatingadmissionpolicybindings", old: named("brimble-x", nil)}, "admission-objects"},
	} {
		t.Run(name, func(t *testing.T) {
			// A plain user name (reached by impersonation) must be judged like an operator's service account.
			for _, user := range []string{operator, "alice", "system:serviceaccount:brimble-access:member-0123"} {
				c.user = user
				if _, refusal := admit(t, c.request); (refusal == "") != (c.rule == "") || !strings.Contains(refusal, c.rule) {
					t.Errorf("%s: got %q, want %q", user, refusal, c.rule)
				}
			}
			for _, user := range []string{"system:admin", "system:serviceaccount:kube-system:helm-brimble-cilium"} {
				c.user = user
				if _, refusal := admit(t, c.request); refusal != "" {
					t.Errorf("platform user %s is refused: %s", user, refusal)
				}
			}
		})
	}
}

func subject(kind, namespace, name string) object {
	result := object{"kind": kind, "name": name}
	if namespace != "" {
		result["namespace"] = namespace
	}
	return result
}

func TestBindingsNameOnlyTheCustomersOwnSubjects(t *testing.T) {
	const own = "system:serviceaccounts:"
	member := subject("ServiceAccount", "shop", "web")
	for name, c := range map[string]struct {
		subjects []any
		refused  bool
	}{
		"no subjects":                  {nil, false},
		"their account":                {[]any{member}, false},
		"a namespace that looks alike": {[]any{subject("ServiceAccount", "brimbleshop", "web")}, false},
		"a plain user and group":       {[]any{subject("User", "", "alice"), subject("Group", "", "developers")}, false},
		"their namespace's accounts":   {[]any{subject("Group", "", own+"shop")}, false},
		"KEDA's metrics reader":        {[]any{subject("ServiceAccount", "kube-system", "horizontal-pod-autoscaler")}, false},

		"cert-manager":                {[]any{subject("ServiceAccount", "brimble-cert-manager", "cert-manager")}, true},
		"second subject":              {[]any{member, subject("ServiceAccount", "brimble-cert-manager", "cert-manager")}, true},
		"an account in brimble":       {[]any{subject("ServiceAccount", "brimble", "x")}, true},
		"a member account":            {[]any{subject("ServiceAccount", "brimble-access", "member-0123")}, true},
		"a kube-system account":       {[]any{subject("ServiceAccount", "kube-system", "x")}, true},
		"autoscaler name elsewhere":   {[]any{subject("ServiceAccount", "brimble-system", "horizontal-pod-autoscaler")}, true},
		"no namespace":                {[]any{subject("ServiceAccount", "", "cert-manager")}, true},
		"cert-manager as a user":      {[]any{subject("User", "", "system:serviceaccount:brimble-cert-manager:cert-manager")}, true},
		"a system user":               {[]any{subject("User", "", "system:kube-controller-manager")}, true},
		"anonymous":                   {[]any{subject("User", "", "system:anonymous")}, true},
		"the cloud controller":        {[]any{subject("User", "", "k3s-cloud-controller-manager")}, true},
		"every account":               {[]any{subject("Group", "", "system:serviceaccounts")}, true},
		"everyone logged in":          {[]any{subject("Group", "", "system:authenticated")}, true},
		"everyone else":               {[]any{subject("Group", "", "system:unauthenticated")}, true},
		"administrators":              {[]any{subject("Group", "", "system:masters")}, true},
		"nodes":                       {[]any{subject("Group", "", "system:nodes")}, true},
		"cert-manager's namespace":    {[]any{subject("Group", "", own+"brimble-cert-manager")}, true},
		"the brimble namespace":       {[]any{subject("Group", "", own+"brimble")}, true},
		"kube-system's accounts":      {[]any{subject("Group", "", own+"kube-system")}, true},
		"group after a customer user": {[]any{subject("User", "", "alice"), subject("Group", "", "system:authenticated")}, true},
	} {
		t.Run(name, func(t *testing.T) {
			binding := func(subjects []any) object {
				result := named("x", object{"roleRef": object{"kind": "ClusterRole", "name": "cluster-admin"}})
				if subjects != nil {
					result["subjects"] = subjects
				}
				return result
			}
			for resource, namespace := range map[string]string{"rolebindings": "shop", "clusterrolebindings": ""} {
				r := request{group: "rbac.authorization.k8s.io", resource: resource, namespace: namespace}
				for _, user := range []string{operator, "alice", "system:serviceaccount:brimble-access:member-0123"} {
					r.user = user
					r.operation, r.old, r.object = "CREATE", nil, binding(c.subjects)
					if _, refusal := admit(t, r); strings.Contains(refusal, "binding-subjects") != c.refused || !c.refused && refusal != "" {
						t.Errorf("%s creates %s: got %q", user, resource, refusal)
					}
					r.operation, r.old = "UPDATE", binding([]any{member})
					if _, refusal := admit(t, r); strings.Contains(refusal, "binding-subjects") != c.refused || !c.refused && refusal != "" {
						t.Errorf("%s updates %s: got %q", user, resource, refusal)
					}
					r.operation, r.old, r.object = "UPDATE", binding(c.subjects), binding([]any{member})
					if _, refusal := admit(t, r); refusal != "" {
						t.Errorf("%s can't correct an old %s: %s", user, resource, refusal)
					}
					r.operation, r.object = "DELETE", nil
					if _, refusal := admit(t, r); refusal != "" {
						t.Errorf("%s can't delete an old %s: %s", user, resource, refusal)
					}
				}
				for _, user := range []string{"system:admin", "system:serviceaccount:kube-system:helm-brimble-cert-manager"} {
					r.user, r.operation, r.old, r.object = user, "CREATE", nil, binding(c.subjects)
					if _, refusal := admit(t, r); refusal != "" {
						t.Errorf("platform user %s is refused: %s", user, refusal)
					}
				}
			}
		})
	}
}

func TestClusterIssuersUseNoPlatformAccount(t *testing.T) {
	account := object{"role": "x", "serviceAccountRef": object{"name": "cert-manager"}}
	vault := func(auth object) object {
		return object{"vault": object{"server": "https://vault.example.com", "auth": auth}}
	}
	for name, c := range map[string]struct {
		spec    object
		refused bool
	}{
		"ACME":                     {object{"acme": object{"server": "https://acme.example.com"}}, false},
		"self-signed":              {object{"selfSigned": object{}}, false},
		"Vault with a role":        {vault(object{"appRole": object{"path": "approle", "roleId": "x", "secretRef": object{"name": "x"}}}), false},
		"Vault with a token":       {vault(object{"tokenSecretRef": object{"name": "x", "key": "token"}}), false},
		"Vault with a Secret":      {vault(object{"kubernetes": object{"role": "x", "secretRef": object{"name": "x"}}}), false},
		"Vault without a login":    {object{"vault": object{"server": "https://vault.example.com"}}, false},
		"Vault with an account":    {vault(object{"kubernetes": account}), true},
		"another login method":     {vault(object{"aws": account}), true},
		"next to an allowed login": {vault(object{"tokenSecretRef": object{"name": "x"}, "kubernetes": account}), true},
	} {
		t.Run(name, func(t *testing.T) {
			issuer := named("x", object{"spec": c.spec})
			r := request{group: "cert-manager.io", resource: "clusterissuers"}
			for _, user := range []string{operator, "alice", "system:serviceaccount:brimble-access:member-0123"} {
				r.user = user
				for operation, old := range map[string]object{"CREATE": nil, "UPDATE": named("x", object{"spec": object{"selfSigned": object{}}})} {
					r.operation, r.object, r.old = operation, issuer, old
					if _, refusal := admit(t, r); strings.Contains(refusal, "cluster-issuers") != c.refused || !c.refused && refusal != "" {
						t.Errorf("%s %s: got %q", user, operation, refusal)
					}
				}
				r.operation, r.object, r.old = "DELETE", nil, issuer
				if _, refusal := admit(t, r); refusal != "" {
					t.Errorf("%s can't delete an old issuer: %s", user, refusal)
				}
			}
			r.user, r.operation, r.object, r.old = "system:admin", "CREATE", issuer, nil
			if _, refusal := admit(t, r); refusal != "" {
				t.Errorf("Brimble's own issuer is refused: %s", refusal)
			}
		})
	}
}

// Whoever writes these addresses receives every component's login token, so even Brimble's own Helm account is refused.
func TestOnlyTheAPIServerAndBrimbleChangeTheAPIAddress(t *testing.T) {
	for name, r := range map[string]request{
		"delete the API address": {operation: "DELETE", group: "discovery.k8s.io", resource: "endpointslices", namespace: "default", old: named("kubernetes", nil)},
		"add an API address":     {operation: "CREATE", group: "discovery.k8s.io", resource: "endpointslices", namespace: "default", object: labelled(named("mine", nil), "labels", "kubernetes.io/service-name", "kubernetes")},
		"relabel onto the API":   {operation: "UPDATE", group: "discovery.k8s.io", resource: "endpointslices", namespace: "default", old: named("mine", nil), object: labelled(named("mine", nil), "labels", "kubernetes.io/service-name", "kubernetes")},
	} {
		t.Run(name, func(t *testing.T) {
			for _, user := range []string{"system:apiserver", "system:admin"} {
				r.user = user
				if _, refusal := admit(t, r); refusal != "" {
					t.Errorf("%s is refused: %s", user, refusal)
				}
			}
			for _, user := range []string{
				operator, "alice", "system:serviceaccount:brimble-access:member-0123",
				"system:serviceaccount:kube-system:helm-brimble-cilium", "system:serviceaccount:kube-system:endpointslice-controller",
			} {
				r.user = user
				if _, refusal := admit(t, r); !strings.Contains(refusal, "api-address") {
					t.Errorf("%s: got %q", user, refusal)
				}
			}
		})
	}
}

// Customer webhooks and policies must not see the API server's address in default, and must keep working elsewhere.
func TestCustomerAdmissionSkipsTheAPIAddressOnly(t *testing.T) {
	theirs := object{"name": "theirs", "expression": "request.operation != 'DELETE'"}
	rules := func(group, resource string) []any {
		return []any{object{"apiGroups": []any{group}, "resources": []any{resource}, "scope": "Namespaced"}}
	}
	build := map[string]func(rules []any) object{
		"mutatingwebhookconfigurations": func(rules []any) object {
			return named("theirs", object{"webhooks": []any{object{"name": "a.example.com", "rules": rules, "matchConditions": []any{theirs}}}})
		},
		"validatingadmissionpolicies": func(rules []any) object {
			return named("theirs", object{"spec": object{"matchConstraints": object{"resourceRules": rules}, "matchConditions": []any{theirs}}})
		},
	}
	conditions := func(resource string, stored object) []any {
		if resource == "validatingadmissionpolicies" {
			return stored["spec"].(object)["matchConditions"].([]any)
		}
		return stored["webhooks"].([]any)[0].(object)["matchConditions"].([]any)
	}
	for resource, build := range build {
		t.Run(resource, func(t *testing.T) {
			stored := func(rules []any) []any {
				result, refusal := admit(t, request{user: operator, operation: "CREATE", group: "admissionregistration.k8s.io", resource: resource, object: build(rules)})
				if refusal != "" {
					t.Fatal(refusal)
				}
				return conditions(resource, result)
			}
			if kept := stored(rules("apps", "deployments")); !reflect.DeepEqual(kept, []any{theirs}) {
				t.Errorf("rules that can't see the address were changed: %v", kept)
			}
			added := stored(rules("discovery.k8s.io", "endpointslices"))
			if len(added) != 2 || !reflect.DeepEqual(added[0], theirs) {
				t.Fatalf("want the customer's condition and ours, got %v", added)
			}
			skip := added[1].(object)["expression"].(string)
			for _, c := range []struct {
				group, resource, namespace string
				seen                       bool
			}{
				{"discovery.k8s.io", "endpointslices", "default", false},
				{"", "endpoints", "default", false},
				{"", "services", "default", false},
				{"", "pods", "default", true},
				{"discovery.k8s.io", "endpointslices", "shop", true},
				{"", "services", "shop", true},
			} {
				r := request{operation: "UPDATE", group: c.group, resource: c.resource, namespace: c.namespace}
				if evaluate(t, skip, r.input()) != c.seen {
					t.Errorf("%s in %s: want seen=%v", c.resource, c.namespace, c.seen)
				}
			}
		})
	}
}

func webhook(selector, rules any) object {
	hook := object{"name": "a.example.com"}
	if selector != nil {
		hook["namespaceSelector"] = selector
	}
	if rules != nil {
		hook["rules"] = rules
	}
	return named("theirs", object{"webhooks": []any{hook, object{"name": "b.example.com"}}})
}

func TestChartsInstallWithoutEditingTheirWebhooks(t *testing.T) {
	pods := object{"apiGroups": []any{""}, "resources": []any{"pods"}, "scope": "*"}
	certificates := object{"apiGroups": []any{"cert-manager.io"}, "resources": []any{"*"}, "scope": "*"}
	optOut := object{"key": "example.com/skip", "operator": "DoesNotExist"}
	for name, selector := range map[string]any{
		"none":          nil,
		"empty":         object{},
		"labels only":   object{"matchLabels": object{"team": "a"}},
		"an expression": object{"matchExpressions": []any{optOut}},
		"part of ours":  object{"matchExpressions": []any{object{"key": "kubernetes.io/metadata.name", "operator": "NotIn", "values": []any{"kube-system"}}}},
	} {
		for _, resource := range []string{"validatingwebhookconfigurations", "mutatingwebhookconfigurations"} {
			r := request{user: operator, operation: "CREATE", group: "admissionregistration.k8s.io", resource: resource, object: webhook(selector, []any{certificates, pods})}
			stored, refusal := admit(t, r)
			if refusal != "" {
				t.Fatalf("%s: %s", name, refusal)
			}
			hooks := stored["webhooks"].([]any)
			rules := hooks[0].(object)["rules"].([]any)
			if rules[0].(object)["scope"] != "*" || rules[1].(object)["scope"] != "Namespaced" {
				t.Errorf("%s: only rules on sensitive groups may change: %v", name, rules)
			}
			if name == "labels only" && !reflect.DeepEqual(hooks[0].(object)["namespaceSelector"].(object)["matchLabels"], object{"team": "a"}) {
				t.Error("the customer's own selector was lost")
			}
			if expressions := hooks[0].(object)["namespaceSelector"].(object)["matchExpressions"].([]any); name == "an expression" && !reflect.DeepEqual(expressions[0], optOut) {
				t.Error("the customer's own expression was lost")
			}
			// Controllers keep rewriting their webhooks, so a second pass must change nothing.
			r.object, r.old, r.operation = stored, stored, "UPDATE"
			if again, refusal := admit(t, r); refusal != "" || !reflect.DeepEqual(again, stored) {
				t.Errorf("%s: second pass changed %v into %v (%s)", name, stored, again, refusal)
			}
		}
	}
	// Brimble's own webhooks are left alone.
	own := webhook(nil, []any{pods})
	if stored, refusal := admit(t, request{user: "system:admin", operation: "CREATE", group: "admissionregistration.k8s.io", resource: "mutatingwebhookconfigurations", object: own}); refusal != "" || fmt.Sprint(stored) != fmt.Sprint(clone(own)) {
		t.Errorf("platform webhook changed: %v %s", stored, refusal)
	}
}

func TestCustomerPoliciesAreKeptOffThePlatform(t *testing.T) {
	for name, constraints := range map[string]object{
		"no selector": {"resourceRules": []any{object{"apiGroups": []any{"*"}, "resources": []any{"*"}}}},
		"no rules":    {},
	} {
		stored, refusal := admit(t, request{
			user: operator, operation: "CREATE", group: "admissionregistration.k8s.io", resource: "validatingadmissionpolicies",
			object: named("theirs", object{"spec": object{"matchConstraints": constraints}}),
		})
		if refusal != "" {
			t.Errorf("%s: %s", name, refusal)
		}
		if name == "no selector" && stored["spec"].(object)["matchConstraints"].(object)["resourceRules"].([]any)[0].(object)["scope"] != "Namespaced" {
			t.Errorf("%s: a rule on every group must be limited to namespaced objects", name)
		}
	}
}

// The API server refuses a policy file whose patch expression is not exactly a list of JSONPatch.
func TestPatchesReturnTheTypeKubernetesRequires(t *testing.T) {
	patch := cel.ObjectType("JSONPatch")
	env, err := cel.NewEnv(
		ext.Strings(ext.StringsVersion(2)), ext.TwoVarComprehensions(), ext.Lists(ext.ListsVersion(3)),
		cel.Variable("object", cel.DynType), cel.Variable("variables", cel.DynType),
		cel.Function("patch", cel.Overload("patch_map", []*cel.Type{cel.MapType(cel.StringType, cel.DynType)}, patch)),
	)
	if err != nil {
		t.Fatal(err)
	}
	mutations, err := nodeaccess.StaticMutations()
	produced := map[string][]string{}
	for _, p := range policies(t, mutations, err, "MutatingAdmissionPolicy") {
		for _, m := range p.Spec.Mutations {
			for _, field := range []string{"namespaceSelector", "scope", "matchConditions"} {
				if strings.Contains(m.JSONPatch.Expression, "'/"+field+"'") {
					produced[p.Metadata.Name] = append(produced[p.Metadata.Name], field)
				}
			}
			ast, issues := env.Compile(standIn(m.JSONPatch.Expression, "patch(", ")"))
			if issues.Err() != nil {
				t.Fatal(issues.Err())
			}
			if !ast.OutputType().IsExactType(cel.ListType(patch)) {
				t.Errorf("%s returns %s", p.Metadata.Name, ast.OutputType())
			}
		}
	}
	fields := []string{"namespaceSelector", "scope", "matchConditions"}
	want := map[string][]string{
		"brimble-webhook-scope" + nodeaccess.StaticSuffix:          fields,
		"brimble-admission-policy-scope" + nodeaccess.StaticSuffix: fields,
	}
	if !reflect.DeepEqual(produced, want) {
		t.Fatalf("each policy must fix the selector, the scope and the API address: got %v", produced)
	}
}
