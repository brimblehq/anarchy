package nodeaccess

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/brimblehq/anarchy/internal/nodepb"
)

// allows reports whether the rules let someone do verb on resource everywhere in the cluster.
func allows(rules []manifest, verb, group, name string) bool {
	return slices.ContainsFunc(rules, func(r manifest) bool {
		has := func(key, value string) bool { return slices.Contains(r[key].([]string), value) }
		return has("apiGroups", group) && has("resources", name) && has("verbs", verb)
	})
}

func TestClusterWideReads(t *testing.T) {
	for _, object := range [][2]string{{"", "namespaces"}, {"storage.k8s.io", "storageclasses"}, {"networking.k8s.io", "ingressclasses"}, {"cert-manager.io", "clusterissuers"}} {
		if !allows(memberRules(), "list", object[0], object[1]) || !allows(adminRules(), "list", object[0], object[1]) {
			t.Errorf("a member can't list %s", object[1])
		}
	}
	for _, object := range [][2]string{{"", "pods"}, {"", "services"}, {"", "events"}, {"apps", "deployments"}, {"metrics.k8s.io", "nodes"}} {
		if !allows(adminRules(), "list", object[0], object[1]) {
			t.Errorf("an admin can't list %s in every namespace", object[1])
		}
		if allows(memberRules(), "list", object[0], object[1]) {
			t.Errorf("a member can list %s in Brimble's namespaces", object[1])
		}
	}
	managed := []string{
		"namespaces", "customresourcedefinitions", "clusterroles", "clusterrolebindings", "validatingadmissionpolicies",
		"validatingadmissionpolicybindings", "validatingwebhookconfigurations", "mutatingwebhookconfigurations",
	}
	for _, r := range adminRules() {
		for _, name := range r["resources"].([]string) {
			if name == "*" || name == "secrets" || name == "configmaps" || strings.Contains(name, "/") {
				t.Errorf("an admin gets %s in Brimble's namespaces", name)
			}
			if !slices.Equal(r["verbs"].([]string), readVerbs) && !slices.Contains(managed, name) {
				t.Errorf("an admin may change %s in Brimble's namespaces", name)
			}
		}
	}
	for _, r := range memberRules() {
		if !slices.Equal(r["verbs"].([]string), readVerbs) {
			t.Errorf("a member may change %v", r["resources"])
		}
	}
}

// What Brimble installs must be usable, by everyone who may edit and only for reading by viewers.
func TestAddOnObjectsJoinTheBuiltInRoles(t *testing.T) {
	joined := map[string][]manifest{}
	for _, role := range customerRoles(adminRules()) {
		for label := range role["metadata"].(manifest)["labels"].(manifest) {
			if builtIn, ok := strings.CutPrefix(label, "rbac.authorization.k8s.io/aggregate-to-"); ok {
				joined[builtIn] = append(joined[builtIn], role["rules"].([]manifest)...)
			}
		}
	}
	for _, object := range [][2]string{
		{"snapshot.storage.k8s.io", "volumesnapshots"}, {"cilium.io", "ciliumnetworkpolicies"}, {"traefik.io", "middlewares"}, {"traefik.io", "ingressroutes"},
	} {
		if !allows(joined["admin"], "create", object[0], object[1]) || !allows(joined["edit"], "delete", object[0], object[1]) {
			t.Errorf("admins and members can't use %s", object[1])
		}
		if !allows(joined["view"], "list", object[0], object[1]) || allows(joined["view"], "create", object[0], object[1]) {
			t.Errorf("viewers must read %s and not change it", object[1])
		}
	}
	if allows(joined["admin"], "create", "cilium.io", "ciliumclusterwidenetworkpolicies") {
		t.Error("a customer may write rules for every namespace")
	}
}

func TestEveryLevelGetsItsClusterRole(t *testing.T) {
	now := time.Now()
	want := map[string]string{}
	task := &nodepb.ClusterAccessTask{Enabled: true}
	for i, level := range []string{"admin", "deploy", "view"} {
		account := "member-" + strings.Repeat(string("abc"[i]), 32)
		task.Leases = append(task.Leases, &nodepb.ClusterAccessLease{ServiceAccount: account, AccessLevel: level, ExpiresAtUnix: now.Add(time.Hour).Unix()})
		want["brimble-access-"+account] = readRole
		if level == "admin" {
			want["brimble-access-"+account] = adminRole
		}
	}
	k := &fakeKubectl{}
	if err := (Worker{Agent: &fakeAgent{task: task}, Kubectl: k, Now: func() time.Time { return now }}).Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, item := range k.applied {
		if item["kind"] != "ClusterRoleBinding" {
			continue
		}
		name := item["metadata"].(map[string]interface{})["name"].(string)
		if got := item["roleRef"].(map[string]interface{})["name"]; got != want[name] {
			t.Errorf("%s is bound to %v, want %s", name, got, want[name])
		}
		delete(want, name)
	}
	if len(want) != 0 {
		t.Errorf("no cluster role for %v", want)
	}
}
