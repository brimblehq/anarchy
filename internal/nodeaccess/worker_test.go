package nodeaccess

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/brimblehq/anarchy/internal/nodepb"
	"google.golang.org/grpc"
)

type fakeAgent struct {
	task    *nodepb.ClusterAccessTask
	reports []*nodepb.ClusterAccessReport
}

func (a *fakeAgent) GetClusterAccessTask(context.Context, *nodepb.GetClusterAccessTaskRequest, ...grpc.CallOption) (*nodepb.ClusterAccessTask, error) {
	return a.task, nil
}
func (a *fakeAgent) ReportClusterAccessTask(_ context.Context, r *nodepb.ClusterAccessReport, _ ...grpc.CallOption) (*nodepb.ClusterAccessReceipt, error) {
	a.reports = append(a.reports, r)
	return &nodepb.ClusterAccessReceipt{Accepted: true}, nil
}

type fakeKubectl struct {
	applied     []manifest
	tokenCalls  int
	tokenExpiry time.Time
	fail        bool
}

func (k *fakeKubectl) Run(_ context.Context, input []byte, args ...string) ([]byte, error) {
	if k.fail {
		return nil, fmt.Errorf("API unavailable")
	}
	if args[0] == "apply" {
		var list struct{ Items []manifest }
		if err := json.Unmarshal(input, &list); err != nil {
			return nil, err
		}
		k.applied = append(k.applied, list.Items...)
		return nil, nil
	}
	if args[0] == "patch" {
		return nil, nil
	}
	if args[0] == "get" && args[1] == "validatingadmissionpolicy" {
		return []byte("{\"metadata\":{\"generation\":1},\"status\":{\"observedGeneration\":1,\"typeChecking\":{\"expressionWarnings\":[]}}}"), nil
	}
	if args[0] == "get" && args[1] == "namespaces" {
		return []byte(
			"{\"items\":[{\"metadata\":{\"name\":\"default\"}},{\"metadata\":{\"name\":\"kube-system\"}},{\"metadata\":{\"name\":\"brimble-storage\"}},{\"metadata\":{\"name\":\"customer\"}}]}",
		), nil
	}
	if args[0] == "get" && args[1] == "serviceaccounts" {
		return []byte("{\"items\":[]}"), nil
	}
	if args[0] == "create" && args[1] == "token" {
		k.tokenCalls++
		return json.Marshal(map[string]interface{}{"status": map[string]interface{}{"token": strings.Repeat("s", 64), "expirationTimestamp": k.tokenExpiry}})
	}
	return nil, fmt.Errorf("unexpected command")
}
func TestIssuanceIsNamespaceScopedAndNeverBindsAdministratorGlobally(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	account := "member-" + strings.Repeat("a", 32)
	agent := &fakeAgent{
		task: &nodepb.ClusterAccessTask{
			Enabled:                true,
			DedicatedControlPlanes: true,
			TaskId:                 strings.Repeat("b", 64),
			Claim:                  strings.Repeat("c", 64),
			PolicyClaim:            strings.Repeat("d", 64),
			ServiceAccount:         account,
			ExpiresAtUnix:          now.Add(15 * time.Minute).Unix(),
			Leases: []*nodepb.ClusterAccessLease{
				{ServiceAccount: account, AccessLevel: "admin", ExpiresAtUnix: now.Add(15 * time.Minute).Unix()},
			},
		},
	}
	k := &fakeKubectl{tokenExpiry: now.Add(14 * time.Minute)}
	worker := Worker{Agent: agent, Kubectl: k, Now: func() time.Time { return now }}
	if err := worker.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	scoped := 0
	for _, item := range k.applied {
		kind := item["kind"].(string)
		if kind == "RoleBinding" {
			meta := item["metadata"].(map[string]interface{})
			if Protected(meta["namespace"].(string)) {
				t.Fatal("customer binding in a protected namespace")
			}
			scoped++
		}
		if kind == "ClusterRoleBinding" && item["roleRef"].(map[string]interface{})["name"] != "brimble-customer-access" {
			t.Fatal("globally privileged member")
		}
	}
	if scoped != 2 || k.tokenCalls != 1 || len(agent.reports) != 1 || agent.reports[0].Token == "" {
		t.Fatal("missing scoped permissions or receipt")
	}
}
func TestUnexpectedExpiryOrPolicyFailureNeverPublishesCredential(t *testing.T) {
	now := time.Now()
	account := "member-" + strings.Repeat("a", 32)
	for _, fail := range []bool{false, true} {
		agent := &fakeAgent{
			task: &nodepb.ClusterAccessTask{
				Enabled:        true,
				TaskId:         strings.Repeat("b", 64),
				Claim:          strings.Repeat("c", 64),
				ServiceAccount: account,
				ExpiresAtUnix:  now.Add(15 * time.Minute).Unix(),
				Leases:         []*nodepb.ClusterAccessLease{{ServiceAccount: account, AccessLevel: "admin", ExpiresAtUnix: now.Add(15 * time.Minute).Unix()}},
			},
		}
		k := &fakeKubectl{tokenExpiry: now.Add(time.Hour), fail: fail}
		if err := (Worker{Agent: agent, Kubectl: k, Now: func() time.Time { return now }}).Tick(context.Background()); err == nil {
			t.Fatal("unsafe issuance succeeded")
		}
		for _, report := range agent.reports {
			if report.Token != "" {
				t.Fatal("credential escaped failed policy or expiry validation")
			}
		}
	}
}
func TestDedicatedRulesCoverControllerCreatedPodsAndBindingBypass(t *testing.T) {
	policies, err := Policies(true)
	if err != nil {
		t.Fatal(err)
	}
	data, _ := json.Marshal(policies)
	for _, required := range []string{"pods/ephemeralcontainers", "CriticalAddonsOnly", "pods/binding", "system:kube-scheduler", "nodeName"} {
		if !strings.Contains(string(data), required) {
			t.Fatalf("missing guard %s", required)
		}
	}
	nonDedicated, _ := Policies(false)
	data, _ = json.Marshal(nonDedicated)
	if strings.Contains(string(data), "CriticalAddonsOnly") {
		t.Fatal("dedicated-node rules applied to shared/BYO machines")
	}
}

// The CRDs Brimble runs on, the built-in roles and Service externalIPs (CVE-2020-8554) are closed to customers.
func TestPoliciesProtectSharedCRDsBuiltInRolesAndExternalIPs(t *testing.T) {
	for _, dedicated := range []bool{false, true} {
		policies, err := Policies(dedicated)
		if err != nil {
			t.Fatal(err)
		}
		expressions := map[string]string{}
		for _, p := range policies {
			if p["kind"] != "ValidatingAdmissionPolicy" {
				continue
			}
			raw, _ := json.Marshal(p)
			expressions[p["metadata"].(map[string]interface{})["name"].(string)] = string(raw)
		}
		crds := expressions["brimble-managed-crds"]
		for _, group := range []string{"cilium.io", "helm.cattle.io", "k3s.cattle.io", "snapshot.storage.k8s.io", ".brimble.app", "app.kubernetes.io/managed-by", "oldObject", "DELETE"} {
			if !strings.Contains(crds, group) {
				t.Fatalf("dedicated=%v: CRD policy is missing %q", dedicated, group)
			}
		}
		if !strings.Contains(expressions["brimble-managed-rbac"], "rbac-defaults") {
			t.Fatalf("dedicated=%v: built-in roles (admin, edit, view, cluster-admin) are not protected", dedicated)
		}
		if !strings.Contains(expressions["brimble-service-external-ips"], "externalIPs") {
			t.Fatalf("dedicated=%v: Services may still set externalIPs", dedicated)
		}
		if !strings.Contains(expressions["brimble-load-balancer-services"], "externalTrafficPolicy != 'Local'") {
			t.Fatalf("dedicated=%v: a load balancer with Local traffic gets an address that never answers", dedicated)
		}
	}
}

// Host isolation must apply to controller-created pods as well as direct member
// requests, and remain present when dedicated control planes are disabled.
func TestHostIsolationCoversControllerPodsAndDebugContainers(t *testing.T) {
	for _, dedicated := range []bool{false, true} {
		policies, err := Policies(dedicated)
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for _, policy := range policies {
			if policy["kind"] != "ValidatingAdmissionPolicy" || policy["metadata"].(map[string]interface{})["name"] != "brimble-worker-host-access" {
				continue
			}
			found = true
			spec := policy["spec"].(map[string]interface{})
			if spec["failurePolicy"] != "Fail" {
				t.Fatal("host policy must fail closed")
			}
			conditions, _ := json.Marshal(spec["matchConditions"])
			if strings.Contains(string(conditions), "userInfo") || strings.Contains(string(conditions), "startsWith") {
				t.Fatal("host policy must use exact system namespaces and apply to controller identities")
			}
			rules, _ := json.Marshal(spec["matchConstraints"])
			for _, resource := range []string{"pods", "pods/ephemeralcontainers", "CREATE", "UPDATE"} {
				if !strings.Contains(string(rules), resource) {
					t.Fatalf("missing %s admission", resource)
				}
			}
			variables, _ := json.Marshal(spec["variables"])
			for _, group := range []string{"containers", "initContainers", "ephemeralContainers"} {
				if !strings.Contains(string(variables), group) {
					t.Fatalf("unchecked %s", group)
				}
			}
		}
		if !found {
			t.Fatalf("host policy missing with dedicated=%v", dedicated)
		}
	}
}
