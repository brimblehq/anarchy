// Package ruletest runs the access rules through CEL, the language the API server evaluates them in. It is a module
// of its own so the CLI does not depend on a CEL library.
package ruletest

import (
	"reflect"
	"testing"

	"github.com/brimblehq/anarchy/internal/nodegate"
	"github.com/google/cel-go/cel"
	"github.com/google/cel-go/ext"
)

// The review the API server hands to match conditions, with the same field names.
type attributes struct {
	Namespace   string `cel:"namespace"`
	Verb        string `cel:"verb"`
	Group       string `cel:"group"`
	Version     string `cel:"version"`
	Resource    string `cel:"resource"`
	Subresource string `cel:"subresource"`
	Name        string `cel:"name"`
}
type pathAttributes struct {
	Path string `cel:"path"`
	Verb string `cel:"verb"`
}
type review struct {
	User                  string          `cel:"user"`
	Groups                []string        `cel:"groups"`
	ResourceAttributes    *attributes     `cel:"resourceAttributes"`
	NonResourceAttributes *pathAttributes `cel:"nonResourceAttributes"`
}

func programs(t *testing.T) []cel.Program {
	t.Helper()
	env, err := cel.NewEnv(
		ext.NativeTypes(reflect.TypeFor[review](), ext.ParseStructTags(true)),
		cel.Variable("request", cel.ObjectType("ruletest.review")),
	)
	if err != nil {
		t.Fatal(err)
	}
	var result []cel.Program
	for _, expression := range nodegate.Conditions() {
		ast, issues := env.Compile(expression)
		if issues.Err() != nil {
			t.Fatalf("%v\n%s", issues.Err(), expression)
		}
		if ast.OutputType() != cel.BoolType {
			t.Fatalf("condition is %s, not bool", ast.OutputType())
		}
		program, err := env.Program(ast, cel.CostLimit(1000000)) // the API server's limit for one condition
		if err != nil {
			t.Fatal(err)
		}
		result = append(result, program)
	}
	return result
}

func denied(t *testing.T, conditions []cel.Program, request review) bool {
	t.Helper()
	for _, program := range conditions {
		out, _, err := program.Eval(map[string]any{"request": &request})
		if err != nil {
			t.Fatalf("%+v: %v", request, err)
		}
		if out.Value() != true {
			return false
		}
	}
	return true
}

const member = "system:serviceaccount:brimble-access:member-0123"

func TestCustomersCannotReachThePlatform(t *testing.T) {
	conditions := programs(t)
	for name, a := range map[string]attributes{
		"delete a system pod":              {Namespace: "kube-system", Verb: "delete", Resource: "pods", Name: "cilium-x"},
		"exec into a system pod (GET)":     {Namespace: "kube-system", Verb: "get", Resource: "pods", Subresource: "exec", Name: "cilium-x"},
		"read a system pod's logs":         {Namespace: "brimble-system", Verb: "get", Resource: "pods", Subresource: "log"},
		"proxy to a system service":        {Namespace: "kube-system", Verb: "get", Resource: "services", Subresource: "proxy"},
		"mint a system token":              {Namespace: "kube-system", Verb: "create", Resource: "serviceaccounts", Subresource: "token"},
		"mint another member's token":      {Namespace: "brimble-access", Verb: "create", Resource: "serviceaccounts", Subresource: "token"},
		"cert-manager account token":       {Namespace: "brimble-cert-manager", Verb: "create", Resource: "serviceaccounts", Subresource: "token", Name: "cert-manager"},
		"cert-manager account":             {Namespace: "brimble-cert-manager", Verb: "impersonate", Resource: "serviceaccounts", Name: "cert-manager"},
		"cert-manager account by user":     {Verb: "impersonate", Resource: "users", Name: "system:serviceaccount:brimble-cert-manager:cert-manager"},
		"swap Headlamp's image":            {Namespace: "brimble-addons", Verb: "patch", Group: "apps", Resource: "deployments", Name: "headlamp"},
		"exec into Headlamp":               {Namespace: "brimble-addons", Verb: "create", Resource: "pods", Subresource: "exec", Name: "headlamp-x"},
		"Headlamp account token":           {Namespace: "brimble-addons", Verb: "create", Resource: "serviceaccounts", Subresource: "token", Name: "headlamp"},
		"port-forward to other add-ons":    {Namespace: "brimble-addons", Verb: "create", Resource: "pods", Subresource: "portforward", Name: "argo-cd-x"},
		"port-forward to a system pod":     {Namespace: "brimble-system", Verb: "create", Resource: "pods", Subresource: "portforward", Name: "x"},
		"read a system Secret":             {Namespace: "brimble-system", Verb: "get", Resource: "secrets", Name: "x"},
		"list system Secrets":              {Namespace: "kube-system", Verb: "list", Resource: "secrets"},
		"delete a system namespace":        {Namespace: "kube-system", Verb: "delete", Resource: "namespaces", Name: "kube-system"},
		"write in the brimble namespace":   {Namespace: "brimble", Verb: "create", Resource: "pods"},
		"empty kube-system":                {Namespace: "kube-system", Verb: "deletecollection", Resource: "pods"},
		"empty system role bindings":       {Namespace: "kube-system", Verb: "deletecollection", Group: "rbac.authorization.k8s.io", Resource: "rolebindings"},
		"role in kube-system":              {Namespace: "kube-system", Verb: "create", Group: "rbac.authorization.k8s.io", Resource: "roles"},
		"role binding in brimble-system":   {Namespace: "brimble-system", Verb: "create", Group: "rbac.authorization.k8s.io", Resource: "rolebindings"},
		"change a node":                    {Verb: "patch", Resource: "nodes", Name: "cp-1"},
		"node shell (GET)":                 {Verb: "get", Resource: "nodes", Subresource: "proxy", Name: "cp-1"},
		"node logs":                        {Verb: "get", Resource: "nodes", Subresource: "log", Name: "cp-1"},
		"node checkpoint":                  {Verb: "create", Resource: "nodes", Subresource: "checkpoint", Name: "cp-1"},
		"become the administrator":         {Verb: "impersonate", Resource: "users", Name: "system:admin"},
		"become the cloud controller":      {Verb: "impersonate", Resource: "users", Name: "k3s-cloud-controller-manager"},
		"become system:masters":            {Verb: "impersonate", Resource: "groups", Name: "system:masters"},
		"become a system account group":    {Verb: "impersonate", Resource: "groups", Name: "system:serviceaccounts:kube-system"},
		"become a system service account":  {Namespace: "kube-system", Verb: "impersonate", Resource: "serviceaccounts", Name: "x"},
		"1.36 impersonation, user":         {Verb: "impersonate:user-info", Group: "authentication.k8s.io", Resource: "users", Name: "system:admin"},
		"1.36 impersonation, any node":     {Verb: "impersonate:arbitrary-node", Group: "authentication.k8s.io", Resource: "nodes", Name: "*"},
		"approve an API client cert":       {Verb: "approve", Group: "certificates.k8s.io", Resource: "signers", Name: "kubernetes.io/kube-apiserver-client"},
		"approve any built-in signer":      {Verb: "approve", Group: "certificates.k8s.io", Resource: "signers", Name: "kubernetes.io/*"},
		"sign a kubelet cert":              {Verb: "sign", Group: "certificates.k8s.io", Resource: "signers", Name: "kubernetes.io/kubelet-serving"},
		"auto-approved node cert":          {Verb: "create", Group: "certificates.k8s.io", Resource: "certificatesigningrequests", Subresource: "nodeclient"},
		"auto-approved own node cert":      {Verb: "create", Group: "certificates.k8s.io", Resource: "certificatesigningrequests", Subresource: "selfnodeclient"},
		"k3s chart in their own namespace": {Namespace: "shop", Verb: "create", Group: "helm.cattle.io", Resource: "helmcharts"},
		"k3s addon":                        {Namespace: "shop", Verb: "create", Group: "k3s.cattle.io", Resource: "addons"},
		"starve the API server":            {Verb: "create", Group: "flowcontrol.apiserver.k8s.io", Resource: "flowschemas"},
		"cluster-wide network policy":      {Verb: "create", Group: "cilium.io", Resource: "ciliumclusterwidenetworkpolicies"},
		"redirect traffic by address":      {Namespace: "shop", Verb: "create", Group: "cilium.io", Resource: "ciliumlocalredirectpolicies"},
		"detach a volume":                  {Verb: "delete", Group: "storage.k8s.io", Resource: "volumeattachments", Name: "x"},
		"service address range":            {Verb: "delete", Group: "networking.k8s.io", Resource: "servicecidrs", Name: "kubernetes"},
		"claim an address in a status":     {Namespace: "shop", Verb: "patch", Resource: "services", Subresource: "status", Name: "x"},
		"bind a pod to a control plane":    {Namespace: "shop", Verb: "create", Resource: "bindings"},
		"bind through the subresource":     {Namespace: "shop", Verb: "create", Resource: "pods", Subresource: "binding", Name: "x"},
	} {
		t.Run(name, func(t *testing.T) {
			// A member, an operator they installed, and a made-up user name are all customers.
			for _, user := range []string{member, "system:serviceaccount:argocd:argocd-controller", "alice", "system:anonymous", "", "system:serviceaccount:brimbleshop:x"} {
				if !denied(t, conditions, review{User: user, ResourceAttributes: &a}) {
					t.Errorf("%q may %s", user, name)
				}
			}
			for _, user := range []string{
				"system:admin", "system:apiserver", "system:node:cp-1", "system:kube-controller-manager", "system:k3s-controller", "k3s-cloud-controller-manager",
				"system:serviceaccount:kube-system:cilium-operator", "system:serviceaccount:brimble-system:brimble-cluster-autoscaler",
			} {
				if denied(t, conditions, review{User: user, ResourceAttributes: &a}) {
					t.Errorf("platform user %q is stopped: %s", user, name)
				}
			}
		})
	}
}

func TestOperatorsKeepWhatTheyNeed(t *testing.T) {
	conditions := programs(t)
	for name, a := range map[string]attributes{
		"everything check":               {Verb: "*", Group: "*", Resource: "*"},
		"list all Secrets":               {Verb: "list", Resource: "secrets"},
		"watch all pods":                 {Verb: "watch", Resource: "pods"},
		"write in their namespace":       {Namespace: "shop", Verb: "create", Group: "apps", Resource: "deployments"},
		"exec in their namespace":        {Namespace: "shop", Verb: "create", Resource: "pods", Subresource: "exec"},
		"look at system pods":            {Namespace: "kube-system", Verb: "list", Resource: "pods"},
		"look at a system namespace":     {Namespace: "kube-system", Verb: "get", Resource: "namespaces", Name: "kube-system"},
		"read login settings":            {Namespace: "kube-system", Verb: "get", Resource: "configmaps", Name: "extension-apiserver-authentication"},
		"aggregated API binding":         {Namespace: "kube-system", Verb: "create", Group: "rbac.authorization.k8s.io", Resource: "rolebindings"},
		"open Headlamp":                  {Namespace: "brimble-addons", Verb: "create", Resource: "pods", Subresource: "portforward", Name: "headlamp-x"},
		"open Headlamp over WebSockets":  {Namespace: "brimble-addons", Verb: "get", Resource: "pods", Subresource: "portforward", Name: "headlamp-x"},
		"list nodes":                     {Verb: "list", Resource: "nodes"},
		"node metrics":                   {Verb: "get", Resource: "nodes", Subresource: "metrics", Name: "w-1"},
		"cluster roles":                  {Verb: "create", Group: "rbac.authorization.k8s.io", Resource: "clusterroles"},
		"types":                          {Verb: "create", Group: "apiextensions.k8s.io", Resource: "customresourcedefinitions"},
		"webhooks":                       {Verb: "patch", Group: "admissionregistration.k8s.io", Resource: "validatingwebhookconfigurations", Name: "x"},
		"API services":                   {Verb: "create", Group: "apiregistration.k8s.io", Resource: "apiservices"},
		"check a caller's token":         {Verb: "create", Group: "authentication.k8s.io", Resource: "tokenreviews"},
		"impersonate a plain user":       {Verb: "impersonate", Resource: "users", Name: "alice"},
		"impersonate a plain group":      {Verb: "impersonate", Resource: "groups", Name: "developers"},
		"impersonate logged-in users":    {Verb: "impersonate", Resource: "groups", Name: "system:authenticated"},
		"impersonate their own account":  {Namespace: "shop", Verb: "impersonate", Resource: "serviceaccounts", Name: "x"},
		"their account group":            {Verb: "impersonate", Resource: "groups", Name: "system:serviceaccounts:shop"},
		"approve their own signer":       {Verb: "approve", Group: "certificates.k8s.io", Resource: "signers", Name: "issuers.cert-manager.io/x"},
		"request a certificate":          {Verb: "create", Group: "certificates.k8s.io", Resource: "certificatesigningrequests"},
		"namespaced Cilium policy":       {Namespace: "shop", Verb: "create", Group: "cilium.io", Resource: "ciliumnetworkpolicies"},
		"read Cilium state":              {Verb: "list", Group: "cilium.io", Resource: "ciliumnodes"},
		"storage classes":                {Verb: "create", Group: "storage.k8s.io", Resource: "storageclasses"},
		"load balancer Service":          {Namespace: "shop", Verb: "create", Resource: "services"},
		"a namespace that only looks it": {Namespace: "brimbleshop", Verb: "delete", Resource: "pods"},
	} {
		if denied(t, conditions, review{User: "system:serviceaccount:argocd:argocd-controller", ResourceAttributes: &a}) {
			t.Errorf("operators cannot: %s", name)
		}
	}
	for path, want := range map[string]bool{"/version": false, "/metrics": false, "/apis": false, "/logsearch": false, "/debug/pprof/profile": true, "/logs": true, "/logs/kube-apiserver.log": true} {
		if got := denied(t, conditions, review{User: member, NonResourceAttributes: &pathAttributes{Path: path, Verb: "get"}}); got != want {
			t.Errorf("path %s denied=%v, want %v", path, got, want)
		}
	}
	if denied(t, conditions, review{User: member}) {
		t.Error("an empty review must not match")
	}
}
