package nodecomponents

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/brimblehq/anarchy/internal/nodepb"
)

const (
	// PhaseMaintenanceDrain and PhaseMaintenanceUncordon run on a control plane for a node being maintained.
	PhaseMaintenanceDrain    = "maintenance-drain"
	PhaseMaintenanceUncordon = "maintenance-uncordon"
	// CapabilityDrain is advertised by control planes, which can run both.
	CapabilityDrain = "drain"
)

// maintenanceCordonAnnotation marks a cordon made for maintenance, so only Brimble's own cordon is lifted
// afterwards, never one the customer made.
const maintenanceCordonAnnotation = "brimble.app/maintenance-cordon"

// MaintainNode cordons and drains a node before its reboot, or uncordons it afterwards. The node stays in the
// cluster: unlike a worker removal, local data is not a reason to refuse (it is still there after the reboot), and
// control planes can be drained too. Only an explicit, time-bounded maintenance assignment bypasses disruption budgets.
func MaintainNode(ctx context.Context, k Kubectl, plan *nodepb.InstallPlan) error {
	phase := plan.GetPhase()
	if plan.GetClusterId() == "" || len(plan.GetWorkerActions()) != 1 || phase != PhaseMaintenanceDrain && phase != PhaseMaintenanceUncordon {
		return fmt.Errorf("invalid node maintenance assignment")
	}
	action := plan.GetWorkerActions()[0]
	name := action.GetNodeName()
	if name == "" || strings.HasPrefix(name, "-") {
		return fmt.Errorf("node identity is required")
	}
	data, err := k.Run(ctx, nil, "get", "node", name, "--ignore-not-found", "-o", "json")
	if err != nil {
		return err
	}
	if len(strings.TrimSpace(string(data))) == 0 {
		if phase == PhaseMaintenanceUncordon {
			return nil // gone: nothing left cordoned
		}
		return fmt.Errorf("node %s is not in the cluster", name)
	}
	var node poolNode
	if err := json.Unmarshal(data, &node); err != nil {
		return fmt.Errorf("decode node: %w", err)
	}
	if node.Metadata.UID == "" || node.Metadata.Name != name || node.Metadata.Labels["brimble.app/cluster"] != plan.GetClusterId() ||
		action.GetProviderId() != "" && node.Spec.ProviderID != action.GetProviderId() {
		return fmt.Errorf("node Kubernetes identity does not match the assignment")
	}
	if phase == PhaseMaintenanceUncordon {
		return uncordonMaintenance(ctx, k, node)
	}
	if err := poolDNSGate(ctx, k, map[string]bool{name: true}); err != nil {
		return err
	}
	if err := cordonMaintenance(ctx, k, node); err != nil {
		return err
	}
	args := []string{"drain", name, "--ignore-daemonsets", "--delete-emptydir-data"}
	if !node.ready() {
		args = append(args, "--skip-wait-for-delete-timeout=60")
	}
	if action.GetForceEviction() {
		deadline := time.Unix(action.GetForceEvictionBeforeUnix(), 0)
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return fmt.Errorf("forced drain maintenance window closed")
		}
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, deadline)
		defer cancel()
		args = append(args, "--disable-eviction", "--timeout="+remaining.String())
	} else {
		args = append(args, "--timeout=90s")
	}
	if _, err := k.Run(ctx, nil, args...); err != nil {
		if !action.GetForceEviction() && strings.Contains(strings.ToLower(err.Error()), "disruption budget") {
			if names := blockingBudgets(ctx, k, name); len(names) > 0 {
				return fmt.Errorf("drain blocked by PodDisruptionBudget %s: %w", strings.Join(names, ", "), err)
			}
		}
		return fmt.Errorf("drain blocked: %w", err)
	}
	return nil
}

func cordonMaintenance(ctx context.Context, k Kubectl, node poolNode) error {
	if node.Spec.Unschedulable {
		return nil // already cordoned: by us on an earlier attempt (annotated) or by the customer (left alone)
	}
	annotations := map[string]string{}
	for key, value := range node.Metadata.Annotations {
		annotations[key] = value
	}
	annotations[maintenanceCordonAnnotation] = "true"
	patch, _ := json.Marshal(
		[]map[string]any{
			{"op": "test", "path": "/metadata/uid", "value": node.Metadata.UID},
			{"op": "test", "path": "/metadata/resourceVersion", "value": node.Metadata.ResourceVersion},
			{"op": "add", "path": "/metadata/annotations", "value": annotations},
			{"op": "add", "path": "/spec/unschedulable", "value": true},
		},
	)
	_, err := k.Run(ctx, patch, "patch", "node", node.Metadata.Name, "--type=json", "--patch-file=/dev/stdin")
	return err
}

func uncordonMaintenance(ctx context.Context, k Kubectl, node poolNode) error {
	if node.Metadata.Annotations[maintenanceCordonAnnotation] == "" {
		return nil // not cordoned for maintenance: leave it as the customer set it
	}
	annotations := map[string]string{}
	for key, value := range node.Metadata.Annotations {
		if key != maintenanceCordonAnnotation {
			annotations[key] = value
		}
	}
	patch, _ := json.Marshal(
		[]map[string]any{
			{"op": "test", "path": "/metadata/uid", "value": node.Metadata.UID},
			{"op": "test", "path": "/metadata/resourceVersion", "value": node.Metadata.ResourceVersion},
			{"op": "add", "path": "/metadata/annotations", "value": annotations},
			{"op": "add", "path": "/spec/unschedulable", "value": false},
		},
	)
	_, err := k.Run(ctx, patch, "patch", "node", node.Metadata.Name, "--type=json", "--patch-file=/dev/stdin")
	return err
}
