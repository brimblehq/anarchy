package nodescaling

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/brimblehq/anarchy/internal/nodepb"
)

// workerKube is a cluster with three workers that applies the patches of the agent. The controller runs on node-1.
type workerKube struct {
	kubeFake
	workers []*workerNode
	volumes string
	patched []string
}

func newWorkerKube() *workerKube {
	k := &workerKube{volumes: `{"items":[]}`}
	for _, name := range []string{"w1", "w2", "w3"} {
		worker := &workerNode{}
		worker.Metadata.Name, worker.Metadata.UID, worker.Metadata.ResourceVersion = name, "uid-"+name, "1"
		worker.Metadata.Labels = map[string]string{"brimble.app/role": "worker", "brimble.app/cluster": "cluster-1"}
		k.workers = append(k.workers, worker)
	}
	return k
}

func (k *workerKube) Run(ctx context.Context, input []byte, args ...string) ([]byte, error) {
	switch command := strings.Join(args, " "); {
	case command == "get pv -o json":
		return []byte(k.volumes), nil
	case command == "get nodes -l brimble.app/role=worker -o json":
		labelled := slices.DeleteFunc(slices.Clone(k.workers), func(n *workerNode) bool { return n.Metadata.Labels["brimble.app/role"] != "worker" })
		return json.Marshal(map[string]any{"items": labelled})
	case command == "get nodes -o json":
		raw, err := k.kubeFake.Run(ctx, input, args...)
		if err != nil {
			return nil, err
		}
		var list struct{ Items []any }
		if err := json.Unmarshal(raw, &list); err != nil {
			return nil, err
		}
		for _, worker := range k.workers {
			list.Items = append(list.Items, worker)
		}
		return json.Marshal(map[string]any{"kind": "List", "items": list.Items})
	case strings.HasPrefix(command, "patch node "):
		return k.patch(args[2], input)
	}
	return k.kubeFake.Run(ctx, input, args...)
}

func (k *workerKube) patch(name string, input []byte) ([]byte, error) {
	var patches []struct {
		Op, Path string
		Value    json.RawMessage
	}
	if err := json.Unmarshal(input, &patches); err != nil {
		return nil, err
	}
	worker := k.workers[slices.IndexFunc(k.workers, func(n *workerNode) bool { return n.Metadata.Name == name })]
	for _, patch := range patches {
		var taint int
		if patch.Op == "test" {
			continue
		}
		if patch.Path == "/metadata/annotations" {
			worker.Metadata.Annotations = nil
			if err := json.Unmarshal(patch.Value, &worker.Metadata.Annotations); err != nil {
				return nil, err
			}
			continue
		}
		if _, err := fmt.Sscanf(patch.Path, "/spec/taints/%d", &taint); err != nil {
			return nil, err
		}
		worker.Spec.Taints = slices.Delete(worker.Spec.Taints, taint, taint+1)
	}
	k.patched = append(k.patched, name)
	return json.Marshal(worker)
}

// Heracle allows no removal when a worker it knows is missing from the confirmation.
func TestAgentConfirmsTheWorkersItProtected(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*workerKube)
		want   []string
	}{
		{"candidate left out", func(*workerKube) {}, []string{"w1", "w2"}},
		{"candidate with a claimed volume on its disk", func(k *workerKube) {
			k.volumes = `{"items":[{"spec":{"local":{},"nodeAffinity":{"required":{"nodeSelectorTerms":[{"matchFields":[{"key":"metadata.name","operator":"In","values":["w3"]}]}]}}},"status":{"phase":"Bound"}}]}`
		}, []string{"w1", "w2", "w3"}},
		{"worker without its role label", func(k *workerKube) { delete(k.workers[1].Metadata.Labels, "brimble.app/role") }, []string{"w1"}},
		{"protected worker that lost its role label", func(k *workerKube) {
			delete(k.workers[1].Metadata.Labels, "brimble.app/role")
			k.workers[1].Metadata.Annotations = map[string]string{scaleDownDisabled: "true"}
		}, []string{"w1", "w2"}},
		{"worker with another cluster's label", func(k *workerKube) { k.workers[1].Metadata.Labels["brimble.app/cluster"] = "other" }, []string{"w1"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			k, signer := newWorkerKube(), &policySigner{plan: scalingPlan()}
			tc.change(k)
			signer.plan.ScaleDownProtection = &nodepb.ScaleDownProtection{RemovalRequestId: "renewal/1", RemovableNodes: []string{"w3"}}
			issuer := &Issuer{Agent: signer}
			for range 2 {
				if err := issuer.reconcile(context.Background(), k); err != nil {
					t.Fatal(err)
				}
			}
			if signer.request.ProtectedRemovalRequestId != "renewal/1" || !slices.Equal(signer.request.ProtectedNodes, tc.want) {
				t.Fatal(signer.request)
			}

			k.failApply = true
			if err := issuer.reconcile(context.Background(), k); err == nil {
				t.Fatal("the failed write was not reported")
			}
			k.failApply = false
			if err := issuer.reconcile(context.Background(), k); err != nil {
				t.Fatal(err)
			}
			if signer.request.ProtectedRemovalRequestId != "" || len(signer.request.ProtectedNodes) != 0 {
				t.Fatal("confirmed a protection that was not applied", signer.request)
			}

			signer.plan.ScaleDownProtection = &nodepb.ScaleDownProtection{}
			for range 2 {
				if err := issuer.reconcile(context.Background(), k); err != nil {
					t.Fatal(err)
				}
			}
			if signer.request.ProtectedRemovalRequestId != "" || len(signer.request.ProtectedNodes) != 0 {
				t.Fatal("confirmed without a removal request", signer.request)
			}
		})
	}
}

// A worker may only become removable once the others are protected.
func TestProtectionIsAppliedAndTakenOffAgain(t *testing.T) {
	ctx, k := context.Background(), newWorkerKube()
	customers := map[string]string{scaleDownDisabled: "true", "team": "data"}
	k.workers[0].Metadata.Annotations = maps.Clone(customers)
	k.workers[1].Metadata.Annotations = map[string]string{scaleDownDisabled: "false"}
	k.workers[1].Spec.Taints = []struct{ Key string }{{"ToBeDeletedByClusterAutoscaler"}, {"customer"}, {"DeletionCandidateOfClusterAutoscaler"}}

	if err := protectWorkers(ctx, k, "cluster-1", &nodepb.ScaleDownProtection{ClearDeletionTaints: true}); err != nil {
		t.Fatal(err)
	}
	if protected, err := protectedNodes(ctx, k); err != nil || !slices.Equal(protected, []string{"w1", "w2", "w3"}) {
		t.Fatal(protected, err)
	}
	if taints := k.workers[1].Spec.Taints; len(taints) != 1 || taints[0].Key != "customer" {
		t.Fatal(taints)
	}

	k.workers[0].Metadata.Annotations, k.patched = nil, nil
	policy := &nodepb.ScaleDownProtection{RemovalRequestId: "renewal/1", RemovableNodes: []string{"w3"}}
	if err := protectWorkers(ctx, k, "cluster-1", policy); err != nil || !slices.Equal(k.patched, []string{"w1", "w3"}) {
		t.Fatal(k.patched, err)
	}

	k.workers[0].Metadata.Annotations = maps.Clone(customers)
	if err := protectWorkers(ctx, k, "cluster-1", nil); err != nil {
		t.Fatal(err)
	}
	if got := k.workers[0].Metadata.Annotations; !maps.Equal(got, customers) {
		t.Fatal("changed the customer's own exclusion", got)
	}
	if got := k.workers[1].Metadata.Annotations; !maps.Equal(got, map[string]string{scaleDownDisabled: "false"}) {
		t.Fatal("did not restore the customer's setting", got)
	}
	if got := k.workers[2].Metadata.Annotations; len(got) != 0 {
		t.Fatal(got)
	}
}

func TestAutoscalerDoesNotCordonWorkers(t *testing.T) {
	k := &kubeFake{}
	if _, err := (Manager{Kubectl: k, Config: fixtureConfig(t)}).Apply(context.Background(), scalingPlan()); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(k.resources["Deployment/"+Namespace+"/"+controllerName])
	if err != nil || !strings.Contains(string(raw), `"--cordon-node-before-terminating=false"`) {
		t.Fatal(string(raw), err)
	}
}
