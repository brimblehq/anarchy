package nodecomponents

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/brimblehq/anarchy/internal/nodepb"
)

type poolKubectl struct {
	calls      [][]string
	node       map[string]any
	drainError bool
	attached   bool
	missing    bool
	pods       string
}

func newPoolKubectl() *poolKubectl {
	return &poolKubectl{
		node: map[string]any{
			"metadata": map[string]any{
				"name":            "worker",
				"uid":             "original-uid",
				"resourceVersion": "10",
				"labels":          map[string]any{"brimble.app/cluster": "c", "brimble.app/role": "worker", "brimble.app/pool": "web", "unmanaged": "keep"},
			},
			"spec": map[string]any{"providerID": "test://worker", "taints": []any{}},
		},
	}
}
func (k *poolKubectl) Run(_ context.Context, input []byte, args ...string) ([]byte, error) {
	k.calls = append(k.calls, append([]string(nil), args...))
	switch args[0] {
	case "get":
		switch args[1] {
		case "node":
			if k.missing {
				return nil, nil
			}
			return json.Marshal(k.node)
		case "pods":
			if k.pods != "" && args[2] != "-n" {
				return []byte(k.pods), nil
			}
			return []byte(`{"items":[{"metadata":{},"spec":{"nodeName":"server"},"status":{"conditions":[{"type":"Ready","status":"True"}]}}]}`), nil
		case "volumeattachments.storage.k8s.io":
			if k.attached {
				return []byte(`{"items":[{"spec":{"nodeName":"worker"}}]}`), nil
			}
			return []byte(`{"items":[]}`), nil
		}
	case "patch":
		var patches []struct {
			Op, Path string
			Value    any
		}
		if err := json.Unmarshal(input, &patches); err != nil {
			return nil, err
		}
		for _, patch := range patches {
			if patch.Op != "add" {
				continue
			}
			switch patch.Path {
			case "/metadata/labels":
				k.node["metadata"].(map[string]any)["labels"] = patch.Value
			case "/spec/taints":
				k.node["spec"].(map[string]any)["taints"] = patch.Value
			case "/metadata/annotations":
				k.node["metadata"].(map[string]any)["annotations"] = patch.Value
			case "/spec/unschedulable":
				k.node["spec"].(map[string]any)["unschedulable"] = patch.Value
			}
		}
		return []byte(`{}`), nil
	case "drain":
		if k.drainError {
			return nil, fmt.Errorf("disruption budget prevents eviction")
		}
		return nil, nil
	case "delete":
		return nil, nil
	}
	return nil, fmt.Errorf("unexpected kubectl call: %v", args)
}
func removalPlan(final bool) *nodepb.InstallPlan {
	phase := "pool-drain"
	if final {
		phase = "pool-configure"
	}
	return &nodepb.InstallPlan{
		Role:          "server-init",
		ClusterId:     "c",
		Phase:         phase,
		WorkerActions: []*nodepb.WorkerAction{{NodeName: "worker", ProviderId: "test://worker", Pool: "web", Remove: true, FinalizeRemoval: final}},
	}
}
func TestPoolDrainKeepsNodeUntilMachineRemoval(t *testing.T) {
	k := newPoolKubectl()
	if err := MaintainWorkers(context.Background(), k, nil, removalPlan(false)); err != nil {
		t.Fatal(err)
	}
	for _, call := range k.calls {
		if call[0] == "delete" {
			t.Fatal("Node deleted before provider removal")
		}
		if call[0] == "drain" {
			for _, arg := range call {
				if strings.Contains(arg, "force") || strings.Contains(arg, "disable-eviction") {
					t.Fatalf("unsafe drain: %v", call)
				}
			}
		}
	}
	k.calls = nil
	if err := MaintainWorkers(context.Background(), k, nil, removalPlan(true)); err != nil {
		t.Fatal(err)
	}
	deleted := false
	for _, call := range k.calls {
		deleted = deleted || call[0] == "delete"
		if call[0] == "drain" {
			t.Fatal("drained an already removed VM")
		}
	}
	if !deleted {
		t.Fatal("completed machine removal did not retire the Kubernetes Node")
	}
}
func TestPoolRemovalRefusesBlockedDrainAndAttachedStorage(t *testing.T) {
	for _, attached := range []bool{false, true} {
		k := newPoolKubectl()
		k.drainError = !attached
		k.attached = attached
		if err := MaintainWorkers(context.Background(), k, nil, removalPlan(false)); err == nil {
			t.Fatal("accepted unsafe removal")
		}
		for _, call := range k.calls {
			if call[0] == "delete" {
				t.Fatal("deleted blocked worker")
			}
		}
	}
}
func TestPoolMetadataReplaysAndPreservesUnmanagedLabels(t *testing.T) {
	k := newPoolKubectl()
	delete(k.node["metadata"].(map[string]any)["labels"].(map[string]any), "brimble.app/pool")
	k.node["spec"].(map[string]any)["taints"] = []any{
		map[string]any{"key": "node.kubernetes.io/unreachable", "effect": "NoExecute", "timeAdded": "2026-12-06T10:00:00Z"},
	}
	plan := &nodepb.InstallPlan{
		Role:      "server-init",
		Phase:     "pool-configure",
		ClusterId: "c",
		WorkerActions: []*nodepb.WorkerAction{
			{
				NodeName:   "worker",
				ProviderId: "test://worker",
				Pool:       "web",
				Labels:     map[string]string{"workload": "web"},
				Taints:     []*nodepb.NodeTaint{{Key: "workload", Value: "web", Effect: "NoSchedule"}},
			},
		},
	}
	for i := 0; i < 2; i++ {
		if err := MaintainWorkers(context.Background(), k, nil, plan); err != nil {
			t.Fatalf("metadata replay %d: %v", i, err)
		}
	}
	labels := k.node["metadata"].(map[string]any)["labels"].(map[string]any)
	if labels["brimble.app/pool"] != "web" || labels["unmanaged"] != "keep" || labels["brimble.app/role"] != "worker" {
		t.Fatal("metadata changed unmanaged/protected labels")
	}
	data, _ := json.Marshal(k.node)
	if !strings.Contains(string(data), "2026-12-06T10:00:00Z") {
		t.Fatal("reset an unmanaged NoExecute taint's eviction clock")
	}
}
func TestPoolMaintenanceRejectsForeignWorker(t *testing.T) {
	k := newPoolKubectl()
	k.node["spec"].(map[string]any)["providerID"] = "other://worker"
	if err := MaintainWorkers(context.Background(), k, nil, removalPlan(false)); err == nil {
		t.Fatal("accepted foreign machine")
	}
	for _, call := range k.calls {
		if call[0] != "get" {
			t.Fatal("mutated worker before verifying identity")
		}
	}
}

func drainCall(k *poolKubectl) []string {
	for _, call := range k.calls {
		if call[0] == "drain" {
			return call
		}
	}
	return nil
}

func TestPoolDrainAllowsScratchDataAndSkipsDeadKubeletWait(t *testing.T) {
	k := newPoolKubectl()
	k.node["status"] = map[string]any{"conditions": []any{map[string]any{"type": "Ready", "status": "True"}}}
	if err := MaintainWorkers(context.Background(), k, nil, removalPlan(false)); err != nil {
		t.Fatal(err)
	}
	call := strings.Join(drainCall(k), " ")
	if !strings.Contains(call, "--delete-emptydir-data") || strings.Contains(call, "skip-wait-for-delete") {
		t.Fatalf("ready worker drain: %s", call)
	}
	k = newPoolKubectl()
	k.node["status"] = map[string]any{"conditions": []any{map[string]any{"type": "Ready", "status": "Unknown"}}}
	if err := MaintainWorkers(context.Background(), k, nil, removalPlan(false)); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(drainCall(k), " "), "--skip-wait-for-delete-timeout=60") {
		t.Fatal("dead worker drain waits forever for its pods")
	}
}

func TestPoolDrainIgnoresDaemonSetHostPath(t *testing.T) {
	k := newPoolKubectl()
	k.pods = `{"items":[{"metadata":{"namespace":"logging","ownerReferences":[{"kind":"DaemonSet"}]},"spec":{"volumes":[{"hostPath":{"path":"/var/log"}}]}}]}`
	if err := MaintainWorkers(context.Background(), k, nil, removalPlan(false)); err != nil {
		t.Fatalf("customer log DaemonSet blocked removal: %v", err)
	}
	k = newPoolKubectl()
	k.pods = `{"items":[{"metadata":{"namespace":"app","ownerReferences":[{"kind":"ReplicaSet"}]},"spec":{"volumes":[{"hostPath":{"path":"/data"}}]}}]}`
	if err := MaintainWorkers(context.Background(), k, nil, removalPlan(false)); err == nil {
		t.Fatal("moved an application that keeps data on the host")
	}
}

func TestPoolRollbackUncordonsOnlyItsOwnCordon(t *testing.T) {
	rollback := removalPlan(false)
	rollback.Phase = "pool-rollback"
	rollback.WorkerActions[0].RollbackCordon = true

	k := newPoolKubectl()
	k.drainError = true
	if err := MaintainWorkers(context.Background(), k, nil, removalPlan(false)); err == nil {
		t.Fatal("blocked drain reported success")
	}
	if k.node["spec"].(map[string]any)["unschedulable"] != true {
		t.Fatal("worker was not cordoned")
	}
	if err := MaintainWorkers(context.Background(), k, nil, rollback); err != nil {
		t.Fatal(err)
	}
	if k.node["spec"].(map[string]any)["unschedulable"] != false {
		t.Fatal("cancelled change left the worker cordoned")
	}
	if _, ok := k.node["metadata"].(map[string]any)["annotations"].(map[string]any)[poolCordonAnnotation]; ok {
		t.Fatal("cancelled change left its cordon marker")
	}

	k = newPoolKubectl()
	k.node["spec"].(map[string]any)["unschedulable"] = true // cordoned by the customer
	k.drainError = true
	_ = MaintainWorkers(context.Background(), k, nil, removalPlan(false))
	if err := MaintainWorkers(context.Background(), k, nil, rollback); err != nil {
		t.Fatal(err)
	}
	if k.node["spec"].(map[string]any)["unschedulable"] != true {
		t.Fatal("uncordoned a node the customer cordoned")
	}
}

func TestPoolRollbackClearsTheAutoscalerRemovalTaint(t *testing.T) {
	rollback := removalPlan(false)
	rollback.Phase = "pool-rollback"
	rollback.WorkerActions[0].RollbackCordon = true
	k := newPoolKubectl()
	spec := k.node["spec"].(map[string]any)
	spec["unschedulable"] = true // cordoned by the customer
	spec["taints"] = []any{
		map[string]any{"key": autoscalerRemovalTaint, "value": "1766448000", "effect": "NoSchedule"},
		map[string]any{"key": "customer", "value": "keep", "effect": "NoSchedule"},
	}
	if err := MaintainWorkers(context.Background(), k, nil, rollback); err != nil {
		t.Fatal(err)
	}
	data, _ := json.Marshal(k.node["spec"])
	if strings.Contains(string(data), autoscalerRemovalTaint) || !strings.Contains(string(data), `"customer"`) ||
		!strings.Contains(string(data), `"unschedulable":true`) {
		t.Fatalf("a kept worker must accept pods again and keep the customer's settings: %s", data)
	}
}

func TestPoolRemovalOfWorkerWithoutNodeIsNoop(t *testing.T) {
	k := newPoolKubectl()
	k.missing = true
	if err := MaintainWorkers(context.Background(), k, nil, removalPlan(false)); err != nil {
		t.Fatalf("worker that never joined blocked its own removal: %v", err)
	}
	for _, call := range k.calls {
		if call[0] != "get" {
			t.Fatalf("touched a missing worker: %v", call)
		}
	}
}
