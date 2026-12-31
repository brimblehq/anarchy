package nodetelemetry

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/brimblehq/anarchy/internal/nodepb"
)

var managedReleases = []string{"brimble-otel-agent", "brimble-otel-cluster", "brimble-kube-state-metrics", "brimble-node-exporter"}

func ownership(cluster, release string) map[string]string {
	return map[string]string{"brimble.app/cluster": cluster, "brimble.app/component": "telemetry", "brimble.app/telemetry-release": release}
}
func ownerSelector(cluster, release string) string {
	return "brimble.app/cluster=" + cluster + ",brimble.app/component=telemetry,brimble.app/telemetry-release=" + release
}

func ValidateRemoval(plan *nodepb.InstallPlan) error {
	if plan == nil || plan.GetPhase() != "components" || !identity.MatchString(plan.GetClusterId()) {
		return fmt.Errorf("a cluster-bound removal assignment is required")
	}
	seen := map[string]bool{}
	for _, name := range plan.GetRemoveComponents() {
		if !Supports(name) || seen[name] {
			return fmt.Errorf("unsupported or duplicate component removal")
		}
		seen[name] = true
	}
	if len(seen) != len(required) {
		return fmt.Errorf("telemetry must be removed as one complete group")
	}
	for _, c := range plan.GetComponents() {
		if Supports(c.GetName()) {
			return fmt.Errorf("telemetry cannot be installed and removed by the same assignment")
		}
	}
	return nil
}

func (m Manager) Remove(ctx context.Context, plan *nodepb.InstallPlan) ([]*nodepb.ComponentStatus, error) {
	if err := ValidateRemoval(plan); err != nil {
		return nil, err
	}
	if m.Kubectl == nil {
		return nil, fmt.Errorf("telemetry removal requires kubectl")
	}
	for _, release := range managedReleases {
		// Deleting HelmChart waits for k3s's Helm controller finalizer and uninstall; never delete the shared namespace.
		if _, err := m.Kubectl.Run(ctx, nil, "delete", "helmcharts.helm.cattle.io", "-n", "kube-system", "-l", ownerSelector(plan.GetClusterId(), release), "--ignore-not-found", "--wait=true", "--timeout=60s"); err != nil {
			return nil, fmt.Errorf("managed telemetry chart removal is pending")
		}
	}
	if _, err := m.Kubectl.Run(ctx, nil, "delete", "secrets", "-n", Namespace, "-l", ownerSelector(plan.GetClusterId(), credentialsName), "--ignore-not-found", "--wait=true", "--timeout=60s"); err != nil {
		return nil, fmt.Errorf("managed telemetry secret removal is pending")
	}
	return m.ObserveRemoved(ctx, plan)
}

func (m Manager) ObserveRemoved(ctx context.Context, plan *nodepb.InstallPlan) ([]*nodepb.ComponentStatus, error) {
	if err := ValidateRemoval(plan); err != nil {
		return nil, err
	}
	if m.Kubectl == nil {
		return nil, fmt.Errorf("telemetry removal observation requires kubectl")
	}
	for _, release := range managedReleases {
		queries := [][]string{
			{"get", "helmcharts.helm.cattle.io", "-n", "kube-system", "-l", ownerSelector(plan.GetClusterId(), release), "-o", "json"},
			{
				"get",
				"deployments,daemonsets,replicasets,pods,services,configmaps,secrets,serviceaccounts,roles,rolebindings",
				"-n",
				Namespace,
				"-l",
				"app.kubernetes.io/instance=" + release,
				"-o",
				"json",
			},
			{"get", "clusterroles,clusterrolebindings", "-l", "app.kubernetes.io/instance=" + release, "-o", "json"},
		}
		for _, args := range queries {
			if err := m.requireEmpty(ctx, args); err != nil {
				return nil, err
			}
		}
	}
	if err := m.requireEmpty(ctx, []string{"get", "secrets", "-n", Namespace, "-l", ownerSelector(plan.GetClusterId(), credentialsName), "-o", "json"}); err != nil {
		return nil, err
	}
	results := []*nodepb.ComponentStatus{}
	for _, name := range plan.GetRemoveComponents() {
		results = append(results, &nodepb.ComponentStatus{Name: name, Removed: true, Detail: "managed telemetry removed"})
	}
	return results, nil
}

func (m Manager) requireEmpty(ctx context.Context, args []string) error {
	data, err := m.Kubectl.Run(ctx, nil, args...)
	if err != nil {
		return fmt.Errorf("could not verify managed telemetry removal")
	}
	var list struct {
		Items *[]json.RawMessage `json:"items"`
	}
	if err := json.Unmarshal(data, &list); err != nil {
		return fmt.Errorf("invalid telemetry removal observation")
	}
	if list.Items == nil {
		return fmt.Errorf("invalid telemetry removal observation")
	}
	if len(*list.Items) != 0 {
		return fmt.Errorf("managed telemetry removal has not completed")
	}
	return nil
}
