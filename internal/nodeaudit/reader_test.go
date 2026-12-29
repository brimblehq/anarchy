package nodeaudit

import (
	"encoding/json"
	"strings"
	"testing"
)

const member = "system:serviceaccount:brimble-access:member-0123456789abcdef0123456789abcdef"

func record(change func(event, object map[string]any)) []byte {
	object := map[string]any{"namespace": "shop", "resource": "deployments", "name": "api", "apiGroup": "apps"}
	e := map[string]any{"auditID": "id", "stage": "ResponseComplete", "requestReceivedTimestamp": "2026-12-23T08:00:00.000001Z",
		"verb": "patch", "user": map[string]any{"username": member}, "objectRef": object, "responseStatus": map[string]any{"code": 200}}
	change(e, object)
	raw, _ := json.Marshal(e)
	return raw
}

func TestMemberCannotHideAnAction(t *testing.T) {
	for name, change := range map[string]func(e, o map[string]any){
		"missing audit ID": func(e, _ map[string]any) { delete(e, "auditID") },
		"long audit ID":    func(e, _ map[string]any) { e["auditID"] = strings.Repeat("é", 400) },
		"long name":        func(_, o map[string]any) { o["name"] = strings.Repeat("n", 400) },
		"deleting events":  func(e, o map[string]any) { e["verb"], o["resource"], o["apiGroup"] = "deletecollection", "events", "" },
		"status change":    func(_, o map[string]any) { o["subresource"] = "status" },
		"panic":            func(e, _ map[string]any) { e["stage"] = "Panic" },
		"shell over GET": func(e, o map[string]any) {
			e["verb"], o["resource"], o["apiGroup"], o["subresource"] = "get", "pods", "", "exec"
		},
	} {
		if parse(record(change)) == nil {
			t.Errorf("%s: event was dropped", name)
		}
	}
}

func TestClusterWideChangesAreReported(t *testing.T) {
	for name, test := range map[string]struct {
		user, group, resource string
		kept                  bool
	}{
		"admin grants access":       {user: member, group: "rbac.authorization.k8s.io", resource: "clusterrolebindings", kept: true},
		"admin adds a webhook":      {user: member, group: "admissionregistration.k8s.io", resource: "validatingwebhookconfigurations", kept: true},
		"customer operator":         {user: "system:serviceaccount:shop:operator", group: "apiextensions.k8s.io", resource: "customresourcedefinitions", kept: true},
		"refused namespace":         {user: member, resource: "namespaces", kept: true},
		"kubectl auth can-i":        {user: member, group: "authorization.k8s.io", resource: "selfsubjectaccessreviews"},
		"kubectl auth whoami":       {user: member, group: "authentication.k8s.io", resource: "selfsubjectreviews"},
		"this agent grants access":  {user: "system:admin", group: "rbac.authorization.k8s.io", resource: "clusterrolebindings"},
		"managed add-on's own role": {user: "system:serviceaccount:kube-system:cilium-operator", group: "apiextensions.k8s.io", resource: "customresourcedefinitions"},
	} {
		got := parse(record(func(e, o map[string]any) {
			e["verb"], e["user"], e["userAgent"] = "create", map[string]any{"username": test.user}, "kubectl/v1.36.6"
			delete(o, "namespace")
			delete(o, "name")
			o["apiGroup"], o["resource"] = test.group, test.resource
		}))
		if (got != nil) != test.kept {
			t.Errorf("%s: kept = %v, want %v", name, got != nil, test.kept)
		}
		if got != nil && (got.GetNamespace() != "" || got.GetUserAgent() != "kubectl/v1.36.6") {
			t.Errorf("%s: namespace = %q, user agent = %q", name, got.GetNamespace(), got.GetUserAgent())
		}
	}
	if parse(record(func(_, o map[string]any) {
		delete(o, "namespace")
		o["apiGroup"], o["resource"], o["name"] = "", "namespaces", "kube-system"
	})) != nil {
		t.Error("a change to a protected namespace was reported")
	}
}

func TestRoutineActivityIsSkipped(t *testing.T) {
	for name, test := range map[string]struct {
		user, group, resource, subresource string
		kept                               bool
	}{
		"kubelet":                {user: "system:node:worker-1", resource: "pods", subresource: "status"},
		"this agent":             {user: "system:admin", group: "rbac.authorization.k8s.io", resource: "rolebindings"},
		"built-in controller":    {user: "system:serviceaccount:kube-system:replicaset-controller", resource: "pods"},
		"managed add-on":         {user: "system:serviceaccount:brimble-cert-manager:cert-manager", resource: "secrets"},
		"customer operator":      {user: "system:serviceaccount:shop:operator", group: "apps", resource: "deployments", kept: true},
		"customer operator beat": {user: "system:serviceaccount:shop:operator", group: "coordination.k8s.io", resource: "leases"},
		"customer event":         {user: "system:serviceaccount:shop:operator", group: "events.k8s.io", resource: "events"},
		"customer-defined lease": {user: "system:serviceaccount:shop:operator", group: "shop.example", resource: "leases", kept: true},
		"customer status":        {user: "system:serviceaccount:shop:operator", group: "apps", resource: "deployments", subresource: "status"},
		"anonymous":              {user: "system:anonymous", resource: "configmaps", kept: true},
	} {
		got := parse(record(func(e, o map[string]any) {
			e["user"] = map[string]any{"username": test.user}
			o["apiGroup"], o["resource"], o["subresource"] = test.group, test.resource, test.subresource
		}))
		if (got != nil) != test.kept {
			t.Errorf("%s: kept = %v, want %v", name, got != nil, test.kept)
		}
	}
}
