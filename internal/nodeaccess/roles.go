package nodeaccess

const (
	// adminRole is what a cluster admin may do outside their namespaces.
	adminRole = "brimble-customer-access"
	// readRole is what every member may read outside their namespaces.
	readRole = "brimble-customer-read"
)

var readVerbs = []string{"get", "list", "watch"}
var allVerbs = []string{"get", "list", "watch", "create", "update", "patch", "delete"}

func rule(group string, verbs []string, resources ...string) manifest {
	return manifest{"apiGroups": []string{group}, "resources": resources, "verbs": verbs}
}

// memberRules let every member find their namespaces and the classes their objects can name.
func memberRules() []manifest {
	return []manifest{
		rule("", readVerbs, "namespaces"),
		rule("storage.k8s.io", readVerbs, "storageclasses"),
		rule("networking.k8s.io", readVerbs, "ingressclasses"),
		rule("scheduling.k8s.io", readVerbs, "priorityclasses"),
		rule("snapshot.storage.k8s.io", readVerbs, "volumesnapshotclasses"),
		rule("cert-manager.io", readVerbs, "clusterissuers"),
	}
}

// adminRules let an admin list workloads in every namespace, Brimble's included, as "kubectl get pods -A" does.
// Secrets, ConfigMaps, logs and exec stay out: those hold or reach platform keys. Operators do not fit in these rules:
// Kubernetes lets nobody grant a permission they do not hold, and each operator needs a different set.
func adminRules() []manifest {
	return append(memberRules(),
		rule("", readVerbs, "nodes", "persistentvolumes", "persistentvolumeclaims", "pods", "services", "endpoints", "events",
			"replicationcontrollers", "serviceaccounts", "resourcequotas", "limitranges"),
		rule("events.k8s.io", readVerbs, "events"),
		rule("apps", readVerbs, "deployments", "daemonsets", "replicasets", "statefulsets", "controllerrevisions"),
		rule("batch", readVerbs, "jobs", "cronjobs"),
		rule("autoscaling", readVerbs, "horizontalpodautoscalers"),
		rule("policy", readVerbs, "poddisruptionbudgets"),
		rule("networking.k8s.io", readVerbs, "ingresses", "networkpolicies"),
		rule("discovery.k8s.io", readVerbs, "endpointslices"),
		rule("metrics.k8s.io", readVerbs, "nodes", "pods"),
		rule("", allVerbs, "namespaces"),
		rule("apiextensions.k8s.io", allVerbs, "customresourcedefinitions"),
		rule("admissionregistration.k8s.io", allVerbs, "validatingadmissionpolicies", "validatingadmissionpolicybindings",
			"validatingwebhookconfigurations", "mutatingwebhookconfigurations"),
		rule("rbac.authorization.k8s.io", allVerbs, "clusterroles", "clusterrolebindings"),
	)
}

// addOnRules cover the namespaced objects of what Brimble installs. Kubernetes' built-in roles don't know them.
func addOnRules(verbs []string) []manifest {
	return []manifest{
		rule("snapshot.storage.k8s.io", verbs, "volumesnapshots"),
		// Safe only while Cilium doesn't copy the Secrets a policy names: see CiliumManifest.
		rule("cilium.io", verbs, "ciliumnetworkpolicies"),
		rule("traefik.io", verbs, "ingressroutes", "ingressroutetcps", "ingressrouteudps", "middlewares", "middlewaretcps",
			"serverstransports", "serverstransporttcps", "tlsoptions", "tlsstores", "traefikservices"),
	}
}

// addOnRoles join the built-in roles by label, so they apply only in the namespaces where a member holds those.
func addOnRoles() []manifest {
	role := func(name string, verbs []string, builtIn ...string) manifest {
		r := resource("rbac.authorization.k8s.io/v1", "ClusterRole", name, "")
		for _, b := range builtIn {
			r["metadata"].(manifest)["labels"].(manifest)["rbac.authorization.k8s.io/aggregate-to-"+b] = "true"
		}
		r["rules"] = addOnRules(verbs)
		return r
	}
	return []manifest{
		role("brimble-customer-add-ons-edit", allVerbs, "edit", "admin"),
		role("brimble-customer-add-ons-view", readVerbs, "view"),
	}
}

// customerRoles are the cluster roles members are given on top of the built-in ones in their namespaces.
// forAdmins are the narrow or the wide rules, see customerRules.
func customerRoles(forAdmins []manifest) []manifest {
	admin := resource("rbac.authorization.k8s.io/v1", "ClusterRole", adminRole, "")
	admin["rules"] = forAdmins
	member := resource("rbac.authorization.k8s.io/v1", "ClusterRole", readRole, "")
	member["rules"] = memberRules()
	return append(addOnRoles(), admin, member)
}
