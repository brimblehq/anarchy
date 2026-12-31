package nodeaccess

import (
	"encoding/json"
	"strconv"
	"strings"

	"github.com/brimblehq/anarchy/internal/nodegate"
	"github.com/brimblehq/anarchy/internal/nodenetguard"
)

// customerIdentity matches everyone except Kubernetes' and Brimble's own components. The deny gate uses the same test.
var customerIdentity = nodegate.Customer("request.userInfo.username")

// owned is a CEL test for a cluster object that belongs to the platform: labelled or named by Brimble, or installed
// by Helm or k3s from a protected namespace (Cilium's cluster roles, for example).
func owned(object string) string {
	labels, annotations := object+".metadata.labels", object+".metadata.annotations"
	label := func(key, value string) string {
		return "(has(" + labels + ") && '" + key + "' in " + labels + " && " + labels + "['" + key + "'] == '" + value + "')"
	}
	from := func(key string) string {
		return "(has(" + annotations + ") && '" + key + "' in " + annotations + " && " + nodegate.ProtectedNamespace(annotations+"['"+key+"']") + ")"
	}
	return "(" + strings.Join([]string{
		object + ".metadata.name.startsWith('brimble-')",
		object + ".metadata.name.startsWith('system:')",
		label("app.kubernetes.io/managed-by", "brimble"),
		label("kubernetes.io/bootstrapping", "rbac-defaults"),
		from("meta.helm.sh/release-namespace"),
		from("objectset.rio.cattle.io/owner-namespace"),
	}, " || ") + ")"
}

// ownSubject is a CEL test for a binding subject that is the customer's own. Two system names are allowed: the group of
// one customer namespace, and Kubernetes' autoscaler, which the charts of KEDA and similar tools let read their metrics.
func ownSubject(subject string) string {
	const group = "system:serviceaccounts:"
	name, namespace := subject+".name", subject+".namespace"
	return "(" + subject + ".kind == 'ServiceAccount' ? has(" + namespace + ") && (!" + nodegate.ProtectedNamespace(namespace) +
		" || (" + namespace + " == 'kube-system' && " + name + " == 'horizontal-pod-autoscaler')) : " +
		subject + ".kind == 'Group' ? !" + name + ".startsWith('system:') || (" + name + ".startsWith('" + group + "') && !" +
		nodegate.ProtectedNamespace(name+".substring("+strconv.Itoa(len(group))+")") + ") : " +
		"!" + name + ".startsWith('system:') && " + nodegate.Customer(name) + ")"
}

type admissionRule struct {
	name       string
	callers    string // CEL test for who the rule judges; empty for customers
	groups     []string
	resources  []string
	operations []string
	namespaces string // CEL test on request.namespace; empty for every object
	variables  []manifest
	expression string
	message    string
}

func (r admissionRule) manifests() []manifest {
	conditions := []manifest{{"name": "customer-identity", "expression": customerIdentity}}
	if r.callers != "" {
		conditions = []manifest{{"name": "callers", "expression": r.callers}}
	}
	if r.namespaces != "" {
		conditions = append(conditions, manifest{"name": "namespace", "expression": r.namespaces})
	}
	spec := manifest{
		"failurePolicy": "Fail",
		"matchConstraints": manifest{"resourceRules": []manifest{{
			"apiGroups": r.groups, "apiVersions": []string{"*"}, "operations": r.operations, "resources": r.resources,
		}}},
		"matchConditions": conditions,
		"validations":     []manifest{{"expression": r.expression, "message": r.message}},
	}
	if r.variables != nil {
		spec["variables"] = r.variables
	}
	name := r.name + StaticSuffix
	return []manifest{
		{"apiVersion": "admissionregistration.k8s.io/v1", "kind": "ValidatingAdmissionPolicy", "metadata": manifest{"name": name}, "spec": spec},
		{
			"apiVersion": "admissionregistration.k8s.io/v1", "kind": "ValidatingAdmissionPolicyBinding", "metadata": manifest{"name": name},
			"spec": manifest{"policyName": name, "validationActions": []string{"Deny"}},
		},
	}
}

// operatorPolicies judge what is inside an object, which the deny gate cannot see. Together with the gate they are
// what makes a very wide customer role safe. They are file-loaded only: a wide role could delete API copies.
func operatorPolicies() []manifest {
	every := []string{"CREATE", "UPDATE", "DELETE"}
	target := manifest{"name": "target", "expression": "request.operation == 'CREATE' ? object : oldObject"}
	var result []manifest
	for _, r := range []admissionRule{
		{
			name:       "brimble-managed-objects",
			groups:     []string{"storage.k8s.io", "snapshot.storage.k8s.io", "scheduling.k8s.io", "networking.k8s.io", "node.k8s.io", "apiregistration.k8s.io"},
			resources:  []string{"storageclasses", "csidrivers", "volumesnapshotclasses", "priorityclasses", "ingressclasses", "runtimeclasses", "apiservices"},
			operations: every,
			variables:  []manifest{target},
			expression: "!" + owned("variables.target") + " && !variables.target.metadata.name.startsWith('system-')",
			message:    "Brimble or Kubernetes manages this object, so it can't be changed. Create your own under a name that doesn't start with brimble- or system",
		},
		{
			// hostPath and local volumes mount a machine's disk, which the pod rules refuse when written in the pod itself.
			name:       "brimble-volume-sources",
			groups:     []string{""},
			resources:  []string{"persistentvolumes"},
			operations: []string{"CREATE", "UPDATE"},
			expression: "has(object.spec.csi) || has(object.spec.nfs)",
			message:    "PersistentVolumes can't use the node's disk or other volume types. Use a CSI driver or NFS",
		},
		{
			// The local-path provisioner turns these parameters into a path on the machine.
			name:       "brimble-local-path-classes",
			groups:     []string{"storage.k8s.io"},
			resources:  []string{"storageclasses"},
			operations: []string{"CREATE", "UPDATE"},
			expression: "object.provisioner != 'rancher.io/local-path' || !has(object.parameters) || size(object.parameters) == 0",
			message:    "StorageClasses for rancher.io/local-path can't set parameters. Remove them, or use another provisioner",
		},
		{
			// An APIService takes over a whole API group, so customers may only add groups of their own and metrics.
			name:       "brimble-api-groups",
			groups:     []string{"apiregistration.k8s.io"},
			resources:  []string{"apiservices"},
			operations: every,
			variables: []manifest{target, {
				"name": "group", "expression": "has(variables.target.spec.group) ? variables.target.spec.group : ''",
			}},
			expression: "variables.group in ['metrics.k8s.io', 'custom.metrics.k8s.io', 'external.metrics.k8s.io'] || " +
				"(variables.group.contains('.') && !['k8s.io', 'cilium.io', 'cattle.io', 'brimble.app'].exists(g, variables.group == g || variables.group.endsWith('.' + g)))",
			message: "APIServices can't take over a Kubernetes or Brimble API group. Use a group under your own domain, or one of the metrics groups",
		},
		{
			// KEDA, metrics adapters and other aggregated API servers need this one binding to check their callers.
			name:       "brimble-system-bindings",
			groups:     []string{"rbac.authorization.k8s.io"},
			resources:  []string{"rolebindings"},
			operations: every,
			namespaces: nodegate.ProtectedNamespace("request.namespace"),
			variables:  []manifest{target},
			expression: "request.namespace == 'kube-system' && variables.target.roleRef.kind == 'Role' && variables.target.roleRef.name == 'extension-apiserver-authentication-reader'",
			message:    "RoleBindings can't be changed in Brimble's namespaces. The only one allowed is in kube-system, for the Role extension-apiserver-authentication-reader",
		},
		{
			name:       "brimble-binding-subjects",
			groups:     []string{"rbac.authorization.k8s.io"},
			resources:  []string{"rolebindings", "clusterrolebindings"},
			operations: []string{"CREATE", "UPDATE"},
			expression: "!has(object.subjects) || object.subjects.all(s, " + ownSubject("s") + ")",
			message: "Bindings can't name Brimble's or Kubernetes' own accounts, users or groups (system:*, or service accounts in brimble-* and kube-* namespaces). " +
				"Name your own, or the group system:serviceaccounts:<your namespace>",
		},
		{
			// Every login method is checked, so one that a later cert-manager adds is covered too.
			name:       "brimble-cluster-issuers",
			groups:     []string{"cert-manager.io"},
			resources:  []string{"clusterissuers"},
			operations: []string{"CREATE", "UPDATE"},
			expression: "!has(object.spec.vault) || !has(object.spec.vault.auth) || !object.spec.vault.auth.exists(m, has(object.spec.vault.auth[m].serviceAccountRef))",
			message:    "ClusterIssuers can't use serviceAccountRef under spec.vault.auth. Use an Issuer in your own namespace with appRole, tokenSecretRef or a secretRef",
		},
		{
			// Whoever controls these addresses receives every component's login token. Controllers are judged too: a
			// customer's webhook can change what a controller writes, and this sees the result. Only the API server
			// and Brimble's agent write these objects.
			name:       "brimble-api-address",
			callers:    "!(request.userInfo.username in ['system:apiserver', 'system:admin'])",
			groups:     []string{"", "discovery.k8s.io"},
			resources:  []string{"services", "endpoints", "endpointslices"},
			operations: every,
			namespaces: "request.namespace == 'default'",
			variables:  []manifest{target},
			expression: "![variables.target, request.operation == 'DELETE' ? oldObject : object].exists(o, (has(o.metadata.name) && o.metadata.name == 'kubernetes') || " +
				"(has(o.metadata.labels) && 'kubernetes.io/service-name' in o.metadata.labels && o.metadata.labels['kubernetes.io/service-name'] == 'kubernetes'))",
			message: "Brimble manages the kubernetes Service in the default namespace and its endpoints. Use another name for your own Service",
		},
	} {
		result = append(result, r.manifests()...)
	}
	return result
}

func patchOperation(path, value string) string {
	return "JSONPatch{op: 'add', path: " + path + ", value: " + value + "}"
}

// addSelector returns the patch that makes a selector skip Brimble's namespaces, keeping what the customer wrote.
func addSelector(parent, path string) string {
	selector := parent + ".namespaceSelector"
	// dyn() because Kubernetes' CEL refuses maps whose values have different types.
	requirement := "{'key': dyn('kubernetes.io/metadata.name'), 'operator': dyn('NotIn'), 'values': dyn(['" + strings.Join(
		nodenetguard.ExemptNamespaces,
		"', '",
	) + "'])}"
	return "(!has(" + selector + ") ? " + patchOperation(path+" + '/namespaceSelector'", "{'matchExpressions': ["+requirement+"]}") +
		" : !has(" + selector + ".matchExpressions) ? " + patchOperation(path+" + '/namespaceSelector/matchExpressions'", "["+requirement+"]") +
		" : " + patchOperation(path+" + '/namespaceSelector/matchExpressions/-'", requirement) + ")"
}

// limitScope returns the patches that keep rules on sensitive API groups to namespaced objects.
func limitScope(rules, path string) string {
	return rules + ".transformList(j, r, !" + ruleSafe("r") + ", " + patchOperation(path+" + string(j) + '/scope'", "'Namespaced'") + ")"
}

// skipAPIAddress is the match condition that keeps a customer's webhook or policy away from the objects that hold the
// API server's address. The API server's own writes pass through webhooks as well, and brimble-api-address lets those
// through, so a webhook that sees them could send every component's login token elsewhere.
const skipAPIAddress = "!(request.resource.group in ['', 'discovery.k8s.io'] && " +
	"request.resource.resource in ['services', 'endpoints', 'endpointslices'] && request.namespace == 'default')"

// AddressMessage tells a customer which condition their webhook or policy needs.
const AddressMessage = "Admission webhooks and policies can't see services, endpoints or endpointslices in the default namespace. Add this matchConditions expression: " + skipAPIAddress

// reachesAddresses tests that some rule covers services, endpoints or endpointslices.
func reachesAddresses(rules string) string {
	return "(has(" + rules + ") && " + rules + ".exists(r, " +
		"(!has(r.apiGroups) || r.apiGroups.exists(g, g in ['*', '', 'discovery.k8s.io'])) && " +
		"(!has(r.resources) || r.resources.exists(s, ['*', 'services', 'endpoints', 'endpointslices'].exists(n, s == n || s.startsWith(n + '/'))))))"
}

// skipsAddresses tests for exactly our condition. All conditions must hold, so having it is enough.
func skipsAddresses(parent string) string {
	conditions := parent + ".matchConditions"
	return "(has(" + conditions + ") && " + conditions + ".exists(c, c.expression == \"" + skipAPIAddress + "\"))"
}

// addSkip returns the patch that adds our condition, keeping the customer's own.
func addSkip(parent, path string) string {
	condition := "{'name': 'brimble-api-address', 'expression': \"" + skipAPIAddress + "\"}"
	return "(!has(" + parent + ".matchConditions) ? " + patchOperation(path+" + '/matchConditions'", "["+condition+"]") +
		" : " + patchOperation(path+" + '/matchConditions/-'", condition) + ")"
}

// StaticMutations fix customer webhooks and admission policies instead of refusing them. Most charts leave the
// selector out, and admissionScopePolicies would refuse every one of those. Those rules still run afterwards on the
// result, so nothing depends on this step being right.
func StaticMutations() ([]byte, error) {
	variables := scopeVariables()
	policy := func(name string, resources []string, expressions ...string) []manifest {
		name += StaticSuffix
		var mutations []manifest
		for _, expression := range expressions {
			mutations = append(mutations, manifest{"patchType": "JSONPatch", "jsonPatch": manifest{"expression": expression}})
		}
		return []manifest{
			{
				"apiVersion": "admissionregistration.k8s.io/v1", "kind": "MutatingAdmissionPolicy", "metadata": manifest{"name": name},
				"spec": manifest{
					"failurePolicy":      "Fail",
					"reinvocationPolicy": "IfNeeded",
					"matchConstraints": manifest{"resourceRules": []manifest{{
						"apiGroups": []string{"admissionregistration.k8s.io"}, "apiVersions": []string{"*"},
						"operations": []string{"CREATE", "UPDATE"}, "resources": resources,
					}}},
					"matchConditions": []manifest{{"name": "customer-identity", "expression": customerIdentity}},
					"variables":       variables,
					"mutations":       mutations,
				},
			},
			{
				"apiVersion": "admissionregistration.k8s.io/v1", "kind": "MutatingAdmissionPolicyBinding", "metadata": manifest{"name": name},
				"spec": manifest{"policyName": name},
			},
		}
	}
	const constraints = "object.spec.matchConstraints"
	items := append(
		policy("brimble-webhook-scope", []string{"validatingwebhookconfigurations", "mutatingwebhookconfigurations"},
			"has(object.webhooks) ? object.webhooks.transformList(i, w, !"+selectorSafe("w")+", "+addSelector("w", "'/webhooks/' + string(i)")+") : []",
			"has(object.webhooks) ? object.webhooks.transformList(i, w, has(w.rules), "+
				limitScope("w.rules", "'/webhooks/' + string(i) + '/rules/'")+").flatten() : []",
			"has(object.webhooks) ? object.webhooks.transformList(i, w, "+reachesAddresses("w.rules")+" && !"+skipsAddresses("w")+", "+
				addSkip("w", "'/webhooks/' + string(i)")+") : []",
		),
		policy("brimble-admission-policy-scope", []string{"validatingadmissionpolicies", "mutatingadmissionpolicies"},
			"has("+constraints+") && !"+selectorSafe(constraints)+" ? ["+addSelector(constraints, "'/spec/matchConstraints'")+"] : []",
			"has("+constraints+") && has("+constraints+".resourceRules) ? "+
				limitScope(constraints+".resourceRules", "'/spec/matchConstraints/resourceRules/'")+" : []",
			"has("+constraints+") && "+reachesAddresses(constraints+".resourceRules")+" && !"+skipsAddresses("object.spec")+" ? ["+
				addSkip("object.spec", "'/spec'")+"] : []",
		)...)
	return json.MarshalIndent(manifest{"apiVersion": "v1", "kind": "List", "items": items}, "", "  ")
}
