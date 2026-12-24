package nodeaccess

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"strings"
)

// customerRole is what a cluster admin may do across the whole cluster.
const customerRole = "brimble-customer-access"

// probeUser is a customer identity that never exists, used to ask the API server what it would refuse a customer.
const probeUser = "system:serviceaccount:" + Namespace + ":member-00000000000000000000000000000000"

// narrowRules name every kind of object a customer may touch. Operators do not fit in it: Kubernetes lets nobody
// grant a permission they do not hold, and each operator needs a different set.
func narrowRules() []manifest {
	all := []string{"get", "list", "watch", "create", "update", "patch", "delete"}
	read := []string{"get", "list", "watch"}
	return []manifest{
		{"apiGroups": []string{""}, "resources": []string{"nodes", "persistentvolumes"}, "verbs": read},
		{"apiGroups": []string{""}, "resources": []string{"namespaces"}, "verbs": all},
		{"apiGroups": []string{"apiextensions.k8s.io"}, "resources": []string{"customresourcedefinitions"}, "verbs": all},
		{
			"apiGroups": []string{"admissionregistration.k8s.io"},
			"resources": []string{
				"validatingadmissionpolicies",
				"validatingadmissionpolicybindings",
				"validatingwebhookconfigurations",
				"mutatingwebhookconfigurations",
			},
			"verbs": all,
		},
		{"apiGroups": []string{"rbac.authorization.k8s.io"}, "resources": []string{"clusterroles", "clusterrolebindings"}, "verbs": all},
		{"apiGroups": []string{"storage.k8s.io"}, "resources": []string{"storageclasses"}, "verbs": read},
	}
}

// wideRules allow everything. The deny gate and the file-loaded admission rules take the platform's part back, so
// these are only safe where both are running.
func wideRules() []manifest {
	every := []string{"*"}
	return []manifest{
		{"apiGroups": every, "resources": every, "verbs": every},
		{"nonResourceURLs": every, "verbs": every},
	}
}

type protection int

const (
	unknown protection = iota // the API server did not answer
	missing
	enforced
)

// customerRules chooses the role, and reports whether it is the wide one. A role is shared by the whole cluster while
// each control plane enforces its own rules, so one unprotected control plane is enough to stay narrow.
func (w Worker) customerRules(ctx context.Context, enabled bool) ([]manifest, bool, error) {
	if !enabled {
		return narrowRules(), false, nil
	}
	raw, err := w.Kubectl.Run(ctx, nil, "get", "nodes", "-l", "node-role.kubernetes.io/control-plane", "-o", "json")
	if err != nil {
		return nil, false, fmt.Errorf("list control planes failed")
	}
	var nodes struct {
		Items []struct {
			Metadata struct{ Name string }
			Status   struct {
				Addresses []struct{ Type, Address string }
			}
		}
	}
	if json.Unmarshal(raw, &nodes) != nil {
		return nil, false, fmt.Errorf("decode control planes failed")
	}
	result := enforced
	if len(nodes.Items) == 0 {
		result = unknown
	}
	for _, node := range nodes.Items {
		state := unknown
		for _, address := range node.Status.Addresses {
			if address.Type == "InternalIP" {
				state = w.protection(ctx, "https://"+net.JoinHostPort(address.Address, "6443"))
				break
			}
		}
		if state != enforced && w.Logf != nil {
			w.Logf("control plane %s: customer protection is %s", node.Metadata.Name, map[protection]string{unknown: "not known", missing: "missing"}[state])
		}
		if state == missing {
			return narrowRules(), false, nil
		}
		if state == unknown {
			result = unknown
		}
	}
	if result == enforced {
		return wideRules(), true, nil
	}
	// A control plane that is down serves nobody, so an outage must not take a customer's permissions away.
	raw, err = w.Kubectl.Run(ctx, nil, "get", "clusterrole", customerRole, "--ignore-not-found", "-o", "json")
	if err != nil {
		return nil, false, fmt.Errorf("read the customer role failed")
	}
	var current struct {
		Rules []struct{ APIGroups []string }
	}
	if len(strings.TrimSpace(string(raw))) != 0 && json.Unmarshal(raw, &current) != nil {
		return nil, false, fmt.Errorf("decode the customer role failed")
	}
	if len(current.Rules) != 0 && len(current.Rules[0].APIGroups) == 1 && current.Rules[0].APIGroups[0] == "*" {
		return wideRules(), true, nil
	}
	return narrowRules(), false, nil
}

// protection asks one control plane whether it refuses a customer two things: reading a platform Secret, which only
// the deny gate stops, and taking over a Kubernetes API group, which only the file-loaded rules stop.
func (w Worker) protection(ctx context.Context, server string) protection {
	target := []string{"--server=" + server, "--request-timeout=5s"}
	review, _ := json.Marshal(manifest{
		"apiVersion": "authorization.k8s.io/v1", "kind": "SubjectAccessReview",
		"spec": manifest{
			"user":               probeUser,
			"groups":             []string{"system:serviceaccounts", "system:serviceaccounts:" + Namespace, "system:authenticated"},
			"resourceAttributes": manifest{"verb": "get", "resource": "secrets", "version": "v1", "namespace": "kube-system", "name": "brimble-probe"},
		},
	})
	raw, err := w.Kubectl.Run(ctx, review, append([]string{"create", "-f", "-", "-o", "json"}, target...)...)
	if err != nil {
		return unknown
	}
	var answer struct{ Status struct{ Denied bool } }
	if json.Unmarshal(raw, &answer) != nil {
		return unknown
	}
	if !answer.Status.Denied {
		return missing
	}
	const group = "brimble-probe.k8s.io"
	service, _ := json.Marshal(manifest{
		"apiVersion": "apiregistration.k8s.io/v1", "kind": "APIService", "metadata": manifest{"name": "v1." + group},
		"spec": manifest{
			"group": group, "version": "v1", "groupPriorityMinimum": 1, "versionPriority": 1,
			"service": manifest{"name": "brimble-probe", "namespace": Namespace},
		},
	})
	// system:masters passes authorization, so what answers is admission. A dry run stores nothing either way.
	_, err = w.Kubectl.Run(ctx, service, append([]string{
		"create", "-f", "-", "--dry-run=server", "--validate=false", "--as=" + probeUser, "--as-group=system:masters",
	}, target...)...)
	switch {
	case err == nil:
		return missing
	case strings.Contains(err.Error(), "brimble-api-groups"+StaticSuffix):
		return enforced
	}
	return unknown
}
