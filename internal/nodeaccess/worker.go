// Package nodeaccess reconciles customer access without exporting the host's administrator kubeconfig.
package nodeaccess

import (
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/brimblehq/anarchy/internal/nodepb"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const Namespace = "brimble-access"
const Label = "brimble.io/member-access"

//go:embed policy.json
var policyJSON []byte

//go:embed rbac-policy.json
var rbacPolicyJSON []byte
var accountPattern = regexp.MustCompile("^member-[a-f0-9]{32}$")
var digestPattern = regexp.MustCompile("^[a-f0-9]{64}$")

type Agent interface {
	GetClusterAccessTask(context.Context, *nodepb.GetClusterAccessTaskRequest, ...grpc.CallOption) (*nodepb.ClusterAccessTask, error)
	ReportClusterAccessTask(context.Context, *nodepb.ClusterAccessReport, ...grpc.CallOption) (*nodepb.ClusterAccessReceipt, error)
}
type Kubectl interface {
	Run(context.Context, []byte, ...string) ([]byte, error)
}
type Worker struct {
	Agent   Agent
	Kubectl Kubectl
	Logf    func(string, ...interface{})
	Now     func() time.Time
}
type manifest map[string]interface{}

func Protected(name string) bool {
	return strings.HasPrefix(name, "brimble-") || strings.HasPrefix(name, "kube-") || name == "brimble"
}
func resource(version, kind, name, namespace string) manifest {
	meta := manifest{"name": name, "labels": manifest{Label: "true"}}
	if namespace != "" {
		meta["namespace"] = namespace
	}
	return manifest{"apiVersion": version, "kind": kind, "metadata": meta}
}
func (w Worker) apply(ctx context.Context, items []manifest) error {
	data, err := json.Marshal(manifest{"apiVersion": "v1", "kind": "List", "items": items})
	if err != nil {
		return err
	}
	_, err = w.Kubectl.Run(ctx, data, "apply", "--server-side", "--force-conflicts", "--field-manager=brimble-member-access", "-f", "-")
	return err
}
func Policies(dedicated bool) ([]manifest, error) {
	// The files name these expressions, so every rule judges the same people and objects.
	fill := func(data []byte) []byte {
		return []byte(strings.NewReplacer("CUSTOMER_IDENTITY", customerIdentity, "OWNED_TARGET", owned("variables.target")).Replace(string(data)))
	}
	var p struct{ Common, Dedicated []manifest }
	if err := json.Unmarshal(fill(policyJSON), &p); err != nil {
		return nil, err
	}
	result := p.Common
	var rbac []manifest
	if err := json.Unmarshal(fill(rbacPolicyJSON), &rbac); err != nil {
		return nil, err
	}
	result = append(result, rbac...)
	if dedicated {
		result = append(result, p.Dedicated...)
	}
	return result, nil
}

// reconcile applies the managed rules, roles and leases. It reports whether customers now hold the wide role.
func (w Worker) reconcile(ctx context.Context, task *nodepb.ClusterAccessTask) (wide bool, err error) {
	policies, err := Policies(task.GetDedicatedControlPlanes())
	if err != nil {
		return false, err
	}
	if err := w.apply(ctx, policies); err != nil {
		return false, fmt.Errorf("apply managed access policies failed")
	}
	// Replace whole specs: SSA alone retains an attacker's unowned matchConditions/paramKind.
	for _, p := range policies {
		meta := p["metadata"].(map[string]interface{})
		kind := p["kind"].(string)
		name := meta["name"].(string)
		patch, _ := json.Marshal([]manifest{{"op": "replace", "path": "/spec", "value": p["spec"]}})
		if _, err := w.Kubectl.Run(ctx, patch, "patch", strings.ToLower(kind), name, "--type=json", "--patch-file=/dev/stdin"); err != nil {
			return false, fmt.Errorf("restore managed policy spec failed")
		}
		if kind == "ValidatingAdmissionPolicy" {
			raw, err := w.Kubectl.Run(ctx, nil, "get", "validatingadmissionpolicy", name, "-o", "json")
			if err != nil {
				return false, fmt.Errorf("observe managed policy failed")
			}
			var observed struct {
				Metadata struct{ Generation int64 }
				Status   struct {
					ObservedGeneration int64
					TypeChecking       *struct{ ExpressionWarnings []json.RawMessage }
				}
			}
			if json.Unmarshal(raw, &observed) != nil || observed.Status.TypeChecking == nil || len(observed.Status.TypeChecking.ExpressionWarnings) != 0 ||
				observed.Status.ObservedGeneration != observed.Metadata.Generation {
				return false, fmt.Errorf("managed policy has not passed API-server type checking")
			}
		}
	}
	if err := w.apply(ctx, []manifest{resource("v1", "Namespace", Namespace, "")}); err != nil {
		return false, fmt.Errorf("prepare member access namespace failed")
	}
	rules, wide, err := w.customerRules(ctx, task.GetCustomerOperators())
	if err != nil {
		return false, err
	}
	role := resource("rbac.authorization.k8s.io/v1", "ClusterRole", customerRole, "")
	role["rules"] = rules
	objects := []manifest{role}
	raw, err := w.Kubectl.Run(ctx, nil, "get", "namespaces", "-o", "json")
	if err != nil {
		return false, fmt.Errorf("list customer namespaces failed")
	}
	var namespaces struct {
		Items []struct {
			Metadata struct {
				Name              string
				DeletionTimestamp *string
			}
		}
	}
	if len(raw) > 4<<20 || json.Unmarshal(raw, &namespaces) != nil || len(namespaces.Items) > 1000 {
		return false, fmt.Errorf("namespace inventory exceeds access capacity")
	}
	accounts := map[string]bool{}
	if len(namespaces.Items)*len(task.GetLeases()) > 10000 {
		return false, fmt.Errorf("customer binding inventory exceeds access capacity")
	}
	now := w.Now()
	for _, lease := range task.GetLeases() {
		if (lease.GetAccessLevel() != "admin" && lease.GetAccessLevel() != "deploy" && lease.GetAccessLevel() != "view") ||
			!accountPattern.MatchString(lease.GetServiceAccount()) ||
			!time.Unix(lease.GetExpiresAtUnix(), 0).After(now) {
			continue
		}
		name := lease.GetServiceAccount()
		accounts[name] = true
		sa := resource("v1", "ServiceAccount", name, Namespace)
		sa["automountServiceAccountToken"] = false
		objects = append(objects, sa)
		subject := []manifest{{"kind": "ServiceAccount", "name": name, "namespace": Namespace}}
		binding := resource("rbac.authorization.k8s.io/v1", "ClusterRoleBinding", "brimble-access-"+name, "")
		binding["subjects"] = subject
		if lease.GetAccessLevel() == "admin" {
			binding["roleRef"] = manifest{"apiGroup": "rbac.authorization.k8s.io", "kind": "ClusterRole", "name": customerRole}
			objects = append(objects, binding)
		}
		for _, ns := range namespaces.Items {
			if Protected(ns.Metadata.Name) || ns.Metadata.DeletionTimestamp != nil {
				continue
			}
			scoped := resource("rbac.authorization.k8s.io/v1", "RoleBinding", "brimble-access-"+name, ns.Metadata.Name)
			scoped["subjects"] = subject
			roleName := "view"
			switch lease.GetAccessLevel() {
			case "admin":
				roleName = "admin"
			case "deploy":
				roleName = "edit"
			}
			scoped["roleRef"] = manifest{"apiGroup": "rbac.authorization.k8s.io", "kind": "ClusterRole", "name": roleName}
			objects = append(objects, scoped)
		}
	}
	// Revoke missing or changed leases before adding new grants.
	raw, err = w.Kubectl.Run(ctx, nil, "get", "serviceaccounts", "-n", Namespace, "-l", Label+"=true", "-o", "json")
	if err != nil {
		return false, fmt.Errorf("list expiring customer identities failed")
	}
	var saved struct {
		Items []struct{ Metadata struct{ Name string } }
	}
	if json.Unmarshal(raw, &saved) != nil {
		return false, fmt.Errorf("decode customer identities failed")
	}
	for _, item := range saved.Items {
		name := item.Metadata.Name
		if accounts[name] || !accountPattern.MatchString(name) {
			continue
		}
		if _, err := w.Kubectl.Run(ctx, nil, "delete", "serviceaccount", name, "-n", Namespace, "--ignore-not-found"); err != nil {
			return false, fmt.Errorf("revoke expired customer identity failed")
		}
		if _, err := w.Kubectl.Run(ctx, nil, "delete", "clusterrolebinding", "brimble-access-"+name, "--ignore-not-found"); err != nil {
			return false, fmt.Errorf("revoke expired cluster binding failed")
		}
		for _, ns := range namespaces.Items {
			if Protected(ns.Metadata.Name) {
				continue
			}
			if _, err := w.Kubectl.Run(ctx, nil, "delete", "rolebinding", "brimble-access-"+name, "-n", ns.Metadata.Name, "--ignore-not-found"); err != nil {
				return false, fmt.Errorf("revoke expired namespace binding failed")
			}
		}
	}
	if err := w.apply(ctx, objects); err != nil {
		return false, fmt.Errorf("reconcile customer permissions failed")
	}
	return wide, nil
}

func (w Worker) Tick(ctx context.Context) (resultErr error) {
	task, err := w.Agent.GetClusterAccessTask(ctx, &nodepb.GetClusterAccessTaskRequest{ScopedRoles: true})
	if err != nil {
		return fmt.Errorf("member access task unavailable: %w", err)
	}
	if !task.GetEnabled() {
		return nil
	}
	defer func() {
		if resultErr != nil {
			_, _ = w.Agent.ReportClusterAccessTask(ctx, &nodepb.ClusterAccessReport{PolicyClaim: task.GetPolicyClaim(), ErrorCode: "reconcile_failed"})
		}
	}()
	wide, err := w.reconcile(ctx, task)
	if err != nil {
		return err
	}
	if task.GetTaskId() == "" {
		receipt, err := w.Agent.ReportClusterAccessTask(ctx, &nodepb.ClusterAccessReport{PolicyClaim: task.GetPolicyClaim(), CustomerOperators: wide})
		if err != nil || !receipt.GetAccepted() {
			return fmt.Errorf("policy reconciliation receipt was not accepted")
		}
		return nil
	}
	if !digestPattern.MatchString(task.GetTaskId()) || !digestPattern.MatchString(task.GetClaim()) || !accountPattern.MatchString(task.GetServiceAccount()) {
		return fmt.Errorf("invalid member access task")
	}
	remaining := time.Unix(task.GetExpiresAtUnix(), 0).Sub(w.Now()) - 5*time.Second
	if remaining < time.Minute {
		return fmt.Errorf("member access task expires too soon")
	}
	raw, err := w.Kubectl.Run(
		ctx,
		nil,
		"create",
		"token",
		task.GetServiceAccount(),
		"-n",
		Namespace,
		"--duration="+strconv.Itoa(int(remaining.Seconds()))+"s",
		"-o",
		"json",
	)
	if err != nil {
		return fmt.Errorf("member credential issuance failed")
	}
	var result struct {
		Status struct {
			Token               string
			ExpirationTimestamp time.Time
		}
	}
	if len(raw) > 65536 || json.Unmarshal(raw, &result) != nil || result.Status.Token == "" ||
		result.Status.ExpirationTimestamp.After(time.Unix(task.GetExpiresAtUnix(), 0)) ||
		!result.Status.ExpirationTimestamp.After(w.Now().Add(time.Minute)) {
		return fmt.Errorf("member token has an unexpected validity interval")
	}
	receipt, err := w.Agent.ReportClusterAccessTask(
		ctx,
		&nodepb.ClusterAccessReport{
			TaskId:            task.GetTaskId(),
			Claim:             task.GetClaim(),
			Token:             result.Status.Token,
			ExpiresAtUnix:     result.Status.ExpirationTimestamp.Unix(),
			PolicyClaim:       task.GetPolicyClaim(),
			CustomerOperators: wide,
		},
	)
	if err != nil || !receipt.GetAccepted() {
		return fmt.Errorf("member credential result was not accepted")
	}
	return nil
}

func (w Worker) Run(ctx context.Context) {
	if w.Now == nil {
		w.Now = time.Now
	}
	for {
		call, cancel := context.WithTimeout(ctx, 90*time.Second)
		err := w.Tick(call)
		cancel()
		if err != nil && w.Logf != nil {
			w.Logf("member access reconciliation incomplete; retrying: %v", err)
		}
		pause := 30 * time.Second
		if status.Code(err) == codes.Unimplemented {
			pause = 10 * time.Minute
		}
		timer := time.NewTimer(pause)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}
