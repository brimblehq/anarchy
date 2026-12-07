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
}

func newPoolKubectl() *poolKubectl {
	return &poolKubectl{node: map[string]any{"metadata": map[string]any{"name": "worker", "uid": "original-uid", "resourceVersion": "10", "labels": map[string]any{"brimble.app/cluster": "c", "brimble.app/role": "worker", "brimble.app/pool": "web", "unmanaged": "keep"}}, "spec": map[string]any{"providerID": "test://worker", "taints": []any{}}}}
}
func (k *poolKubectl) Run(_ context.Context, input []byte, args ...string) ([]byte, error) {
	k.calls = append(k.calls, append([]string(nil), args...))
	switch args[0] {
	case "get":
		switch args[1] {
		case "node":
			return json.Marshal(k.node)
		case "pods":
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
	return &nodepb.InstallPlan{Role: "server-init", ClusterId: "c", Phase: phase, WorkerActions: []*nodepb.WorkerAction{{NodeName: "worker", ProviderId: "test://worker", Pool: "web", Remove: true, FinalizeRemoval: final}}}
}
func TestPoolDrainKeepsNodeUntilMachineRemoval(t *testing.T) {
	k := newPoolKubectl()
	if err := MaintainWorkers(context.Background(), k, removalPlan(false)); err != nil {
		t.Fatal(err)
	}
	for _, call := range k.calls {
		if call[0] == "delete" {
			t.Fatal("Node deleted before provider removal")
		}
		if call[0] == "drain" {
			for _, arg := range call {
				if strings.Contains(arg, "force") || strings.Contains(arg, "disable-eviction") || strings.Contains(arg, "delete-emptydir") {
					t.Fatalf("unsafe drain: %v", call)
				}
			}
		}
	}
	k.calls = nil
	if err := MaintainWorkers(context.Background(), k, removalPlan(true)); err != nil {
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
		if err := MaintainWorkers(context.Background(), k, removalPlan(false)); err == nil {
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
	k.node["spec"].(map[string]any)["taints"] = []any{map[string]any{"key": "node.kubernetes.io/unreachable", "effect": "NoExecute", "timeAdded": "2026-12-06T10:00:00Z"}}
	plan := &nodepb.InstallPlan{Role: "server-init", Phase: "pool-configure", ClusterId: "c", WorkerActions: []*nodepb.WorkerAction{{NodeName: "worker", ProviderId: "test://worker", Pool: "web", Labels: map[string]string{"workload": "web"}, Taints: []*nodepb.NodeTaint{{Key: "workload", Value: "web", Effect: "NoSchedule"}}}}}
	for i := 0; i < 2; i++ {
		if err := MaintainWorkers(context.Background(), k, plan); err != nil {
			t.Fatalf("metadata replay %d: %v", i, err)
		}
	}
	labels := k.node["metadata"].(map[string]any)["labels"].(map[string]any)
	if labels["unmanaged"] != "keep" || labels["brimble.app/role"] != "worker" {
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
	if err := MaintainWorkers(context.Background(), k, removalPlan(false)); err == nil {
		t.Fatal("accepted foreign machine")
	}
	for _, call := range k.calls {
		if call[0] != "get" {
			t.Fatal("mutated worker before verifying identity")
		}
	}
}
