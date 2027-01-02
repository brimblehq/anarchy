// Package nodegate is the deny gate in front of the Kubernetes API server's permission checks. Customers may hold a
// very wide role (operators such as Argo CD need one), and Kubernetes roles can only add rights, never take any away.
// So the API server asks the gate first: rules in the API server's own authorization config pick out the requests a
// customer must never make, and a small local service answers those with "denied". Every other request, and every
// request from Brimble's or Kubernetes' own components, skips the gate and is decided by roles as usual.
//
// If the local service is down, the requests the rules pick out are still refused (failurePolicy Deny).
package nodegate

import "strings"

// Reason is what a customer sees after "forbidden".
const Reason = "Brimble managed-cluster access policy denied this request: this part of the cluster is managed by Brimble"

// AddonsNamespace runs every add-on that is installed from its chart. It is one namespace because the rules that keep
// customer webhooks out of Brimble's namespaces need exact names, so a namespace per add-on would need a new agent each time.
const AddonsNamespace = "brimble-addons"

// Headlamp is the add-on members open with kubectl port-forward, and its Deployment. kubectl asks for a port-forward with
// "create", and with "get" over WebSockets.
const Headlamp = "headlamp"

const reads = "['get', 'list', 'watch']"

// cloudController is the one k3s component whose user name has no "system:" prefix.
const cloudController = "k3s-cloud-controller-manager"

func anyOf(parts ...string) string { return "(" + strings.Join(parts, " || ") + ")" }
func allOf(parts ...string) string { return "(" + strings.Join(parts, " && ") + ")" }

func quoted(values ...string) string { return "['" + strings.Join(values, "', '") + "']" }

// ProtectedNamespace is a CEL test for the namespaces customers may not change. It matches nodeaccess.Protected.
func ProtectedNamespace(namespace string) string {
	return anyOf(namespace+".startsWith('kube-')", namespace+".startsWith('brimble-')", namespace+" == 'brimble'")
}

// Customer is a CEL test for a user name that is not Kubernetes or Brimble itself. It names the platform and treats
// everyone else as a customer, so an impersonated or newly invented user name is never trusted by accident.
func Customer(user string) string {
	accounts := user + ".startsWith('system:serviceaccount:"
	return "!" + anyOf(
		allOf(user+".startsWith('system:')", "!"+accounts+"')", user+" != 'system:anonymous'"),
		user+" == '"+cloudController+"'",
		accounts+"kube-')",
		accounts+"brimble:')",
		allOf(accounts+"brimble-')", "!"+accounts+"brimble-access:')"),
	)
}

// Conditions are the API server's match conditions: a request reaches the gate, and is denied, only if all are true.
func Conditions() []string {
	return []string{Customer("request.user"), anyOf(
		allOf("has(request.resourceAttributes)", anyOf(resourceRules()...)),
		allOf("has(request.nonResourceAttributes)", anyOf(
			"request.nonResourceAttributes.path.startsWith('/debug')",
			"request.nonResourceAttributes.path == '/logs'",
			"request.nonResourceAttributes.path.startsWith('/logs/')",
		)),
	)}
}

func resourceRules() []string {
	const (
		r           = "request.resourceAttributes."
		group       = r + "group"
		resource    = r + "resource"
		subresource = r + "subresource"
		verb        = r + "verb"
		name        = r + "name"
		namespace   = r + "namespace"
		read        = "(" + verb + " in " + reads + ")"
		write       = "!" + read
		core        = group + " == ''"
	)
	// The brackets matter: in CEL "!a in b" means "(!a) in b".
	in := func(field string, values ...string) string { return "(" + field + " in " + quoted(values...) + ")" }
	impersonate := anyOf(verb+" == 'impersonate'", verb+".startsWith('impersonate:')")
	return []string{
		// Brimble's and Kubernetes' namespaces: look, don't touch. Subresources such as exec, log, proxy and token are
		// refused even as reads. Role bindings in kube-system pass here because the admission rule
		// brimble-system-bindings allows exactly one kind of them (aggregated API servers such as KEDA need it).
		allOf(
			ProtectedNamespace(namespace),
			"!"+allOf(read, in(subresource, "", "status", "scale"), "!"+allOf(core, resource+" == 'secrets'")),
			"!"+allOf(
				namespace+" == 'kube-system'", group+" == 'rbac.authorization.k8s.io'", resource+" == 'rolebindings'",
				subresource+" == ''", in(verb, "create", "update", "patch", "delete"),
			),
			"!"+allOf(
				namespace+" == '"+AddonsNamespace+"'", core, resource+" == 'pods'", name+".startsWith('"+Headlamp+"-')",
				subresource+" == 'portforward'", in(verb, "get", "create"),
			),
		),
		// Machines: customers read them. nodes/proxy is a shell on every pod of the machine, even with GET.
		allOf(core, resource+" == 'nodes'",
			"!"+allOf(read, in(subresource, "", "status", "metrics", "stats", "pods", "healthz", "configz"))),
		// Acting as somebody else must not reach a user this gate trusts.
		allOf(impersonate, anyOf(
			resource+" == 'nodes'",
			allOf(resource+" == 'users'", anyOf(name+".startsWith('system:')", name+" == '"+cloudController+"'")),
			allOf(resource+" == 'groups'", name+".startsWith('system:')",
				"!"+in(name, "system:authenticated", "system:unauthenticated", "system:serviceaccounts"),
				anyOf(
					"!"+name+".startsWith('system:serviceaccounts:')",
					name+".startsWith('system:serviceaccounts:kube-')",
					name+".startsWith('system:serviceaccounts:brimble-')",
					name+" == 'system:serviceaccounts:brimble'",
				)),
		)),
		// Certificates the API server trusts for login. The node subresources make the controller sign without asking.
		allOf(group+" == 'certificates.k8s.io'", anyOf(
			allOf(in(verb, "approve", "sign", "attest"), name+".startsWith('kubernetes.io/')"),
			allOf(resource+" == 'certificatesigningrequests'", in(subresource, "nodeclient", "selfnodeclient", "selfnodeserver")),
		)),
		allOf(write, anyOf(
			// A k3s HelmChart runs a job as cluster administrator; flow control can starve the API server.
			in(group, "helm.cattle.io", "k3s.cattle.io", "flowcontrol.apiserver.k8s.io", "internal.apiserver.k8s.io", "storagemigration.k8s.io"),
			// Cilium: only namespaced policies. The rest covers every namespace or redirects traffic.
			allOf(anyOf(group+" == 'cilium.io'", group+".endsWith('.cilium.io')"), resource+" != 'ciliumnetworkpolicies'"),
			allOf(group+" == 'storage.k8s.io'", in(resource, "volumeattachments", "csinodes")),
			allOf(group+" == 'networking.k8s.io'", in(resource, "servicecidrs", "ipaddresses")),
			// A Service status can claim any address, including a control plane's.
			allOf(core, resource+" == 'services'", subresource+" == 'status'"),
			// Binding a pod by hand skips the scheduler and with it the control-plane taint.
			allOf(core, anyOf(resource+" == 'bindings'", allOf(resource+" == 'pods'", subresource+" == 'binding'"))),
		)),
	}
}
