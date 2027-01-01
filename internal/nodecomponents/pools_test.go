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
	volumes    string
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
		case "pv":
			if k.volumes != "" {
				return []byte(k.volumes), nil
			}
			return []byte(`{"items":[]}`), nil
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

func TestBYODetachChecksOverlayAndCordon(t *testing.T) {
	k := newPoolKubectl()
	p := removalPlan(false)
	p.BringYourOwn = true
	a := p.WorkerActions[0]
	a.ProviderId = ""
	a.NodeIp = "10.9.0.2"
	k.node["status"] = map[string]any{"conditions": []map[string]string{{"type": "Ready", "status": "True"}}, "addresses": []map[string]string{{"type": "InternalIP", "address": "10.9.0.3"}}}
	if MaintainWorkers(context.Background(), k, nil, p) == nil {
		t.Fatal("accepted wrong IP")
	}
	a.NodeIp = "10.9.0.3"
	if err := MaintainWorkers(context.Background(), k, nil, p); err != nil {
		t.Fatal(err)
	}
	p.Phase = "pool-configure"
	a.FinalizeRemoval = true
	if err := MaintainWorkers(context.Background(), k, nil, p); err != nil {
		t.Fatal(err)
	}
	if k.calls[len(k.calls)-1][0] != "delete" {
		t.Fatal("node not removed")
	}
	k.node["spec"].(map[string]any)["unschedulable"] = false
	if MaintainWorkers(context.Background(), k, nil, p) == nil {
		t.Fatal("removed uncordoned node")
	}
}

const poolEtcdMembers = `{"members":[` +
	`{"ID":1,"peerURLs":["https://10.9.0.1:2380"],"clientURLs":["https://10.9.0.1:2379"]},` +
	`{"ID":2,"peerURLs":["https://10.9.0.2:2380"],"clientURLs":["https://10.9.0.2:2379"]},` +
	`{"ID":3,"peerURLs":["https://10.9.0.3:2380"],"clientURLs":["https://10.9.0.3:2379"]}]}`

// poolEtcd answers for a control plane whose members in down do not respond.
type poolEtcd struct {
	members string
	down    map[int]bool
	removed []string
}

func (e *poolEtcd) Run(_ context.Context, _ string, args ...string) ([]byte, error) {
	joined := strings.Join(args, " ")
	switch {
	case strings.Contains(joined, "member list"):
		return []byte(e.members), nil
	case strings.Contains(joined, "endpoint health"):
		var health []string
		for id := 1; id <= 3; id++ {
			health = append(health, fmt.Sprintf(`{"endpoint":"https://10.9.0.%d:2379","health":%t}`, id, !e.down[id]))
		}
		return []byte("[" + strings.Join(health, ",") + "]"), nil
	case strings.Contains(joined, "member remove"):
		e.removed = append(e.removed, joined)
		return []byte(`{}`), nil
	}
	return nil, fmt.Errorf("unexpected etcdctl call: %s", joined)
}

func byoPlan(final, server bool) *nodepb.InstallPlan {
	plan := removalPlan(final)
	plan.BringYourOwn = true
	action := plan.WorkerActions[0]
	action.ProviderId, action.NodeIp, action.Lost = "", "10.9.0.3", !final
	if server {
		action.Pool, action.ControlPlane = "", true
	}
	return plan
}

func byoKubectl(ready string, server bool) *poolKubectl {
	k := newPoolKubectl()
	delete(k.node["spec"].(map[string]any), "providerID")
	k.node["status"] = map[string]any{
		"conditions": []map[string]string{{"type": "Ready", "status": ready}},
		"addresses":  []map[string]string{{"type": "InternalIP", "address": "10.9.0.3"}},
	}
	if server {
		k.node["metadata"].(map[string]any)["labels"] = map[string]any{"brimble.app/cluster": "c", "brimble.app/role": "server"}
	}
	return k
}

func (k *poolKubectl) called(verb string) bool {
	for _, call := range k.calls {
		if call[0] == verb {
			return true
		}
	}
	return false
}

func TestBYODeadWorkerIsReleasedThenDeleted(t *testing.T) {
	k := byoKubectl("Unknown", false)
	if err := MaintainWorkers(context.Background(), k, nil, byoPlan(false, false)); err != nil {
		t.Fatal(err)
	}
	if k.node["spec"].(map[string]any)["unschedulable"] != true || k.called("drain") {
		t.Fatal("a dead worker must be cordoned and released without a drain")
	}
	if err := MaintainWorkers(context.Background(), k, nil, byoPlan(true, false)); err != nil || !k.called("delete") {
		t.Fatalf("dead worker kept its Node: %v", err)
	}

	k = byoKubectl("True", false)
	if err := MaintainWorkers(context.Background(), k, nil, byoPlan(false, false)); err == nil || k.called("patch") {
		t.Fatalf("released a Ready worker as dead: %v", err)
	}
}

func TestBYOMissingNodeOnlyPassesForADeadMachine(t *testing.T) {
	k := byoKubectl("Unknown", false)
	k.missing = true
	for _, final := range []bool{false, true} {
		if err := MaintainWorkers(context.Background(), k, nil, byoPlan(final, false)); err != nil {
			t.Fatalf("a server that never joined blocked its removal: %v", err)
		}
	}
	healthy := byoPlan(false, false)
	healthy.WorkerActions[0].Lost = false
	if err := MaintainWorkers(context.Background(), k, nil, healthy); err == nil {
		t.Fatal("drained a worker that has no Node")
	}
}

func TestBYOFinalizesAnUncordonedNodeOnlyWhenItIsNotReady(t *testing.T) {
	k := byoKubectl("Unknown", false)
	if err := MaintainWorkers(context.Background(), k, nil, byoPlan(true, false)); err != nil || !k.called("delete") {
		t.Fatalf("the Node of a removed server that is down was kept: %v", err)
	}
	k = byoKubectl("True", false)
	if err := MaintainWorkers(context.Background(), k, nil, byoPlan(true, false)); err == nil || k.called("delete") {
		t.Fatalf("deleted a Node that can run applications: %v", err)
	}
}

func TestBYOAbandonsLocalVolumesOnlyOnADeadMachine(t *testing.T) {
	local := `{"items":[{"metadata":{"namespace":"app"},"spec":{"volumes":[{"persistentVolumeClaim":{"claimName":"data"}}]}}]}`
	k := &localVolumeKubectl{poolKubectl: byoKubectl("Unknown", false)}
	k.pods = local
	plan := byoPlan(false, false)
	if err := MaintainWorkers(context.Background(), k, nil, plan); err == nil || !strings.Contains(err.Error(), "local persistent volume") || k.called("patch") {
		t.Fatalf("a local volume was not protected: %v", err)
	}
	plan.WorkerActions[0].AbandonLocalData = true
	k.attached = true
	if err := MaintainWorkers(context.Background(), k, nil, plan); err == nil || !strings.Contains(err.Error(), "volume attachment") {
		t.Fatalf("abandoning local data skipped the attachment check: %v", err)
	}
	k.attached = false
	if err := MaintainWorkers(context.Background(), k, nil, plan); err != nil {
		t.Fatal(err)
	}
	k.calls = nil
	plan.WorkerActions[0].Lost = false
	if err := MaintainWorkers(context.Background(), k, nil, plan); err == nil || len(k.calls) != 0 {
		t.Fatalf("abandoned the data of a machine that is not dead: %v", err)
	}
	managed := removalPlan(false)
	managed.WorkerActions[0].Lost, managed.WorkerActions[0].AbandonLocalData = true, true
	if err := MaintainWorkers(context.Background(), k, nil, managed); err == nil || len(k.calls) != 0 {
		t.Fatalf("abandoned the data of a managed machine: %v", err)
	}
}

func TestPoolRemovalProtectsLocalVolumesThatNoPodUses(t *testing.T) {
	volume := func(phase, source, affinity string) string {
		return fmt.Sprintf(`{"items":[{"spec":{%s,"nodeAffinity":{"required":{"nodeSelectorTerms":[%s]}}},"status":{"phase":%q}}]}`, source, affinity, phase)
	}
	const (
		hostPath = `"hostPath":{"path":"/data"}`
		here     = `{"matchExpressions":[{"key":"kubernetes.io/hostname","operator":"In","values":["worker"]}]}`
	)
	for name, tc := range map[string]struct {
		volumes string
		blocked bool
	}{
		"local-path volume":      {volume("Bound", hostPath, here), true},
		"local volume":           {volume("Bound", `"local":{"path":"/data"}`, here), true},
		"named by its Node":      {volume("Bound", hostPath, `{"matchFields":[{"key":"metadata.name","operator":"In","values":["worker"]}]}`), true},
		"on another server":      {volume("Bound", hostPath, `{"matchExpressions":[{"key":"kubernetes.io/hostname","operator":"In","values":["other"]}]}`), false},
		"no longer claimed":      {volume("Released", hostPath, here), false},
		"no machine named":       {volume("Bound", hostPath, ""), false},
		"network disk used here": {volume("Bound", `"csi":{"driver":"x"}`, here), false},
	} {
		for _, dead := range []bool{false, true} {
			ready := "True"
			if dead {
				ready = "Unknown"
			}
			k := byoKubectl(ready, false)
			k.volumes = tc.volumes
			plan := byoPlan(false, false)
			plan.WorkerActions[0].Lost = dead
			err := MaintainWorkers(context.Background(), k, nil, plan)
			if tc.blocked != (err != nil && strings.Contains(err.Error(), "local persistent volume")) || !tc.blocked && err != nil {
				t.Fatalf("%s, dead %v: %v", name, dead, err)
			}
			if tc.blocked && k.called("drain") {
				t.Fatalf("%s: drained before the check", name)
			}
			plan.WorkerActions[0].AbandonLocalData = true
			if err := MaintainWorkers(context.Background(), k, nil, plan); dead && err != nil {
				t.Fatalf("%s: given up, but still blocked: %v", name, err)
			}
		}
	}
	managed := newPoolKubectl()
	managed.volumes = volume("Bound", hostPath, here)
	if err := MaintainWorkers(context.Background(), managed, nil, removalPlan(false)); err != errLocalVolume || managed.called("drain") {
		t.Fatalf("managed worker with a claimed local volume was not protected: %v", err)
	}
}

// localVolumeKubectl binds every claim to a volume on the machine's own disk.
type localVolumeKubectl struct{ *poolKubectl }

func (k *localVolumeKubectl) Run(ctx context.Context, input []byte, args ...string) ([]byte, error) {
	if args[0] == "get" && args[1] == "pvc" {
		return []byte(`{"spec":{"volumeName":"pv"}}`), nil
	}
	if args[0] == "get" && args[1] == "pv" && args[2] == "-o" {
		return k.poolKubectl.Run(ctx, input, args...)
	}
	if args[0] == "get" && args[1] == "pv" {
		return []byte(`{"spec":{"hostPath":{"path":"/var/lib/rancher/k3s/storage/pv"}}}`), nil
	}
	return k.poolKubectl.Run(ctx, input, args...)
}

func TestBYODeadControlPlaneLeavesEtcdBeforeItsNode(t *testing.T) {
	k, etcd := byoKubectl("Unknown", true), &poolEtcd{members: poolEtcdMembers, down: map[int]bool{3: true}}
	if err := MaintainWorkers(context.Background(), k, etcd, byoPlan(false, true)); err != nil || len(etcd.removed) != 0 {
		t.Fatalf("release: %v, removed %v", err, etcd.removed)
	}
	if err := MaintainWorkers(context.Background(), k, etcd, byoPlan(true, true)); err != nil || len(etcd.removed) != 1 || !k.called("delete") {
		t.Fatalf("finalize: %v, removed %v", err, etcd.removed)
	}

	alive := byoPlan(false, true)
	alive.WorkerActions[0].Lost = false
	if err := MaintainWorkers(context.Background(), byoKubectl("Unknown", true), etcd, alive); err == nil {
		t.Fatal("drained a control plane that is not dead")
	}
	for name, down := range map[string]map[int]bool{"answers": {}, "no majority": {2: true, 3: true}} {
		for _, final := range []bool{false, true} {
			k, etcd := byoKubectl("Unknown", true), &poolEtcd{members: poolEtcdMembers, down: down}
			if err := MaintainWorkers(context.Background(), k, etcd, byoPlan(final, true)); err == nil || len(etcd.removed) != 0 || k.called("delete") {
				t.Fatalf("%s (final %t): %v, removed %v", name, final, err, etcd.removed)
			}
		}
	}
}

// A control plane that died while it was joining is removed by a configure action alone, without a drain first.
func TestBYORemovesAControlPlaneThatNeverFinishedJoining(t *testing.T) {
	learner := strings.Replace(poolEtcdMembers, `"ID":3,`, `"ID":3,"isLearner":true,`, 1)
	absent := strings.Replace(poolEtcdMembers, "10.9.0.3", "10.9.0.4", 2)
	for name, members := range map[string]string{"voter": poolEtcdMembers, "learner": learner, "absent": absent} {
		for _, missing := range []bool{false, true} {
			k, etcd := byoKubectl("Unknown", true), &poolEtcd{members: members, down: map[int]bool{3: true}}
			k.missing = missing
			if err := MaintainWorkers(context.Background(), k, etcd, byoPlan(true, true)); err != nil {
				t.Fatalf("%s, Node missing %t: %v", name, missing, err)
			}
			if (len(etcd.removed) == 1) == (name == "absent") || k.called("delete") == missing {
				t.Fatalf("%s, Node missing %t: removed %v, calls %v", name, missing, etcd.removed, k.calls)
			}
		}
	}
	k, etcd := byoKubectl("True", true), &poolEtcd{members: absent, down: map[int]bool{3: true}}
	if err := MaintainWorkers(context.Background(), k, etcd, byoPlan(true, true)); err == nil || k.called("delete") {
		t.Fatalf("removed a Ready control plane: %v", err)
	}
}
