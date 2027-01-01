package nodescaling

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"strings"

	"github.com/brimblehq/anarchy/internal/nodepb"
	"github.com/brimblehq/anarchy/internal/nodevolume"
)

const (
	scaleDownDisabled = "cluster-autoscaler.kubernetes.io/scale-down-disabled"
	previousScaleDown = "brimble.app/previous-scale-down-disabled"
)

type workerNode struct {
	Metadata struct {
		Name, UID, ResourceVersion string
		Labels, Annotations        map[string]string
	}
	Spec struct {
		Taints []struct{ Key string }
	}
}

// protectWorkers protects the retained workers before it releases any candidates from the previous policy.
func protectWorkers(ctx context.Context, k Kubernetes, cluster string, policy *nodepb.ScaleDownProtection) error {
	if policy.GetRemovalRequestId() == "" && len(policy.GetRemovableNodes()) > 0 {
		return fmt.Errorf("removable workers require a removal request")
	}
	raw, err := k.Run(ctx, nil, "get", "nodes", "-l", "brimble.app/role=worker", "-o", "json")
	if err != nil {
		return err
	}
	var nodes struct{ Items []workerNode }
	if err := json.Unmarshal(raw, &nodes); err != nil {
		return fmt.Errorf("read workers for scale-down: %w", err)
	}
	if policy != nil && nodes.Items == nil {
		return fmt.Errorf("missing worker list for scale-down")
	}
	removable := make(map[string]bool, len(policy.GetRemovableNodes()))
	for _, name := range policy.GetRemovableNodes() {
		removable[name] = true
	}
	var volumes nodevolume.LocalVolumes
	if len(removable) > 0 {
		volumes, err = nodevolume.BoundLocal(ctx, k)
		if err != nil {
			return err
		}
	}
	var release []workerNode
	for _, node := range nodes.Items {
		labels := node.Metadata.Labels
		if labels["brimble.app/cluster"] != cluster || labels["brimble.app/role"] != "worker" {
			continue
		}
		candidate := removable[node.Metadata.Name] && !volumes.Unplaced && !volumes.OnNode(node.Metadata.Name, labels)
		if policy == nil || candidate {
			release = append(release, node)
			continue
		}
		if err := node.applyProtection(ctx, k, policy); err != nil {
			return err
		}
	}
	for _, node := range release {
		if err := node.applyProtection(ctx, k, nil); err != nil {
			return err
		}
	}
	return nil
}

// protectedNodes reads back which nodes the autoscaler has to leave alone. It looks at every node, so Heracle notices a
// worker that protectWorkers skipped because its labels are wrong.
func protectedNodes(ctx context.Context, k Kubernetes) ([]string, error) {
	raw, err := k.Run(ctx, nil, "get", "nodes", "-o", "json")
	if err != nil {
		return nil, err
	}
	var nodes struct{ Items []workerNode }
	if err := json.Unmarshal(raw, &nodes); err != nil {
		return nil, fmt.Errorf("read protected workers: %w", err)
	}
	var names []string
	for _, node := range nodes.Items {
		if node.Metadata.Annotations[scaleDownDisabled] == "true" {
			names = append(names, node.Metadata.Name)
		}
	}
	return names, nil
}

func scaleDownAnnotations(annotations map[string]string, protect bool) map[string]string {
	current, exists := annotations[scaleDownDisabled]
	if protect {
		if current == "true" {
			return annotations
		}
		updated := make(map[string]string, len(annotations)+2)
		maps.Copy(updated, annotations)
		updated[previousScaleDown] = "absent"
		if exists {
			updated[previousScaleDown] = "value:" + current
		}
		updated[scaleDownDisabled] = "true"
		return updated
	}
	previous, owned := annotations[previousScaleDown]
	if !owned {
		return annotations
	}
	updated := maps.Clone(annotations)
	delete(updated, previousScaleDown)
	if current == "true" {
		if value, ok := strings.CutPrefix(previous, "value:"); ok {
			updated[scaleDownDisabled] = value
		} else if previous == "absent" {
			delete(updated, scaleDownDisabled)
		}
	}
	return updated
}

type workerPatch struct {
	Op    string `json:"op"`
	Path  string `json:"path"`
	Value any    `json:"value,omitempty"`
}

func (n workerNode) protectionChanges(protect *nodepb.ScaleDownProtection) []workerPatch {
	meta := n.Metadata
	annotations := scaleDownAnnotations(meta.Annotations, protect != nil)
	var patches []workerPatch
	if !maps.Equal(meta.Annotations, annotations) {
		patches = append(patches, workerPatch{Op: "add", Path: "/metadata/annotations", Value: annotations})
	}
	if protect.GetClearDeletionTaints() {
		for i := len(n.Spec.Taints) - 1; i >= 0; i-- {
			switch n.Spec.Taints[i].Key {
			case "ToBeDeletedByClusterAutoscaler", "DeletionCandidateOfClusterAutoscaler":
				patches = append(patches, workerPatch{Op: "remove", Path: fmt.Sprintf("/spec/taints/%d", i)})
			}
		}
	}
	return patches
}

func (n workerNode) applyProtection(ctx context.Context, k Kubernetes, protect *nodepb.ScaleDownProtection) error {
	patches := n.protectionChanges(protect)
	if len(patches) == 0 {
		return nil
	}
	meta := n.Metadata
	if meta.Name == "" || strings.HasPrefix(meta.Name, "-") || meta.UID == "" || meta.ResourceVersion == "" {
		return fmt.Errorf("incomplete worker identity for scale-down")
	}
	tests := []workerPatch{
		{Op: "test", Path: "/metadata/uid", Value: meta.UID},
		{Op: "test", Path: "/metadata/resourceVersion", Value: meta.ResourceVersion},
	}
	patch, err := json.Marshal(append(tests, patches...))
	if err != nil {
		return err
	}
	raw, err := k.Run(ctx, patch, "patch", "node", meta.Name, "--type=json", "--patch-file=/dev/stdin", "-o", "json")
	if err != nil {
		return err
	}
	var updated workerNode
	if err := json.Unmarshal(raw, &updated); err != nil {
		return fmt.Errorf("read patched worker: %w", err)
	}
	if updated.Metadata.UID != meta.UID || len(updated.protectionChanges(protect)) != 0 {
		return fmt.Errorf("worker %s did not apply scale-down protection changes", meta.Name)
	}
	return nil
}
