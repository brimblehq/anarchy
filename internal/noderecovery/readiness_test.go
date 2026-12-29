package noderecovery

import (
	"encoding/json"
	pb "github.com/brimblehq/anarchy/internal/recoveryagentpb"
	"testing"
	"time"
)

func readinessFixture(t *testing.T) ([]recoveryObject, *pb.RecoveryInput, time.Time) {
	t.Helper()
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	var items []recoveryObject
	err := json.Unmarshal([]byte(`[
 {"kind":"Node","metadata":{"name":"node-a","uid":"node-uid"},"spec":{"providerID":"brimble://az/project/server"},"status":{"conditions":[{"type":"Ready","status":"True"}]}},
 {"kind":"Lease","metadata":{"name":"node-a","namespace":"kube-node-lease","ownerReferences":[{"kind":"Node","name":"node-a","uid":"node-uid"}]},"spec":{"holderIdentity":"node-a","renewTime":"2026-12-15T11:59:58Z"}},
 {"kind":"Deployment","metadata":{"name":"coredns","namespace":"kube-system","uid":"dns","generation":2},"spec":{"replicas":1},"status":{"observedGeneration":2,"readyReplicas":1}},
 {"kind":"ReplicaSet","metadata":{"uid":"dns-rs","ownerReferences":[{"kind":"Deployment","uid":"dns","controller":true}]}},
 {"kind":"DaemonSet","metadata":{"name":"cilium","namespace":"kube-system","uid":"cni","generation":2},"status":{"observedGeneration":2,"desiredNumberScheduled":1,"numberReady":1}},
 {"kind":"Pod","metadata":{"name":"dns","ownerReferences":[{"kind":"ReplicaSet","uid":"dns-rs","controller":true}]},"spec":{"nodeName":"node-a","containers":[{"name":"main"}]},"status":{"phase":"Running","conditions":[{"type":"Ready","status":"True"}],"containerStatuses":[{"name":"main","ready":true,"state":{"running":{"startedAt":"2026-12-15T11:59:30Z"}}}]}},
 {"kind":"Pod","metadata":{"name":"cni","ownerReferences":[{"kind":"DaemonSet","uid":"cni","controller":true}]},"spec":{"nodeName":"node-a","containers":[{"name":"main"}]},"status":{"phase":"Running","conditions":[{"type":"Ready","status":"True"}],"containerStatuses":[{"name":"main","ready":true,"state":{"running":{"startedAt":"2026-12-15T11:59:30Z"}}}]}}
 ]`), &items)
	if err != nil {
		t.Fatal(err)
	}
	return items, &pb.RecoveryInput{
		ExpectedNodes:       map[string]string{"node-a": "brimble://az/project/server"},
		RecoveryStartedUnix: now.Add(-time.Minute).Unix(),
		RestartedNodes:      map[string]bool{"node-a": true},
	}, now
}

func TestReadinessRequiresFreshNodeAndContainerEvidence(t *testing.T) {
	for _, kind := range []string{"valid", "cached-heartbeat", "old-container", "wrong-provider", "missing-lease", "wrong-node-uid", "future-heartbeat", "cached-controller", "missing-container-status", "pod-not-ready", "retired-node", "missing-node", "unknown-pod-node", "old-generation", "missing-dns", "duplicate-status"} {
		t.Run(kind, func(t *testing.T) {
			items, in, now := readinessFixture(t)
			switch kind {
			case "cached-heartbeat":
				old := now.Add(-2 * time.Minute)
				items[1].Spec.RenewTime = &old
			case "old-container":
				items[5].Status.ContainerStatuses[0].State.Running.StartedAt = now.Add(-2 * time.Minute)
			case "wrong-provider":
				items[0].Spec.ProviderID = "brimble://az/project/other"
			case "missing-lease":
				items = append(items[:1], items[2:]...)
			case "wrong-node-uid":
				items[1].Metadata.OwnerReferences[0].UID = "old-node"
			case "future-heartbeat":
				future := now.Add(time.Minute)
				items[1].Spec.RenewTime = &future
			case "cached-controller":
				items = items[:5]
			case "missing-container-status":
				items[5].Status.ContainerStatuses = nil
			case "pod-not-ready":
				items[5].Status.Conditions = nil
			case "retired-node":
				in.RetiredNodes = map[string]string{"node-a": in.ExpectedNodes["node-a"]}
			case "missing-node":
				items = items[1:]
			case "unknown-pod-node":
				items[5].Spec.NodeName = "unknown"
			case "old-generation":
				items[2].Status.ObservedGeneration = 1
			case "missing-dns":
				items[2].Metadata.Name = "other"
			case "duplicate-status":
				items[5].Status.ContainerStatuses = append(items[5].Status.ContainerStatuses, items[5].Status.ContainerStatuses[0])
			}
			facts, err := validateRecoveryObjects(items, in, now)
			if (err == nil) != (kind == "valid") || facts.ApplicationsReady != (kind == "valid") {
				t.Fatalf("unexpected readiness: %+v %v", facts, err)
			}
		})
	}
}

func TestReplacementAllowsRetainedContainersButRequiresFreshLeases(t *testing.T) {
	items, in, now := readinessFixture(t)
	in.RestartedNodes = nil
	for i := range items {
		for j := range items[i].Status.ContainerStatuses {
			items[i].Status.ContainerStatuses[j].State.Running.StartedAt = now.Add(-time.Hour)
		}
	}
	if _, err := validateRecoveryObjects(items, in, now); err != nil {
		t.Fatal(err)
	}
	old := now.Add(-time.Hour)
	items[1].Spec.RenewTime = &old
	if _, err := validateRecoveryObjects(items, in, now); err == nil {
		t.Fatal("retained node accepted with snapshot-cached heartbeat")
	}
}
