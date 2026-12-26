package nodecomponents

import (
	"context"
	"strings"
	"testing"

	"github.com/brimblehq/anarchy/internal/nodepb"
)

type componentRecorder struct{ plans []*nodepb.InstallPlan }

func (r *componentRecorder) Apply(_ context.Context, p *nodepb.InstallPlan) ([]*nodepb.ComponentStatus, error) {
	r.plans = append(r.plans, p)
	var results []*nodepb.ComponentStatus
	for _, c := range p.Components {
		results = append(results, &nodepb.ComponentStatus{Name: c.Name, Version: c.Version, Image: c.Image, Ready: true})
	}
	return results, nil
}
func (r *componentRecorder) Observe(ctx context.Context, p *nodepb.InstallPlan) ([]*nodepb.ComponentStatus, error) {
	return r.Apply(ctx, p)
}
func TestRuntimeKeepsBatchAndRefusesUnsupportedComponents(t *testing.T) {
	p := dnsPlan()
	p.Components = append(
		p.Components,
		&nodepb.Component{Name: "node-exporter-chart", Version: "1"},
		&nodepb.Component{Name: "unknown-component", Version: "1"},
	)
	dns := &componentRecorder{}
	telemetry := &componentRecorder{}
	runtime := RuntimeComponents{DNS: dns, Telemetry: telemetry}
	results, err := runtime.Apply(context.Background(), p)
	if err == nil || !strings.Contains(err.Error(), "UNIMPLEMENTED") {
		t.Fatalf("unsupported batch succeeded: %v", err)
	}
	if len(results) != 3 || !results[0].Ready || !results[1].Ready || results[2].Ready {
		t.Fatalf("incorrect partial results: %+v", results)
	}
	for _, r := range []*componentRecorder{dns, telemetry} {
		if len(r.plans) != 1 || r.plans[0].AssignmentId != p.AssignmentId || len(r.plans[0].Components) != 1 {
			t.Fatal("lost assignment identity or failed partitioning")
		}
	}
	if len(p.Components) != 3 {
		t.Fatal("original batch mutated")
	}
}

func TestRuntimeIncludesScalingWithoutChangingAssignment(t *testing.T) {
	plan := dnsPlan()
	plan.Components = append(
		plan.Components,
		&nodepb.Component{Name: "cluster-autoscaler", Version: "1.36.2"},
		&nodepb.Component{Name: "headroom-pause", Version: "3.10.2"},
	)
	scaling := &componentRecorder{}
	runtime := RuntimeComponents{DNS: &componentRecorder{}, Scaling: scaling}
	results, err := runtime.Apply(context.Background(), plan)
	if err != nil || len(results) != 3 || !results[2].GetReady() || len(scaling.plans) != 1 || scaling.plans[0].AssignmentId != plan.AssignmentId ||
		len(scaling.plans[0].Components) != 2 {
		t.Fatalf("lost scaling assignment/results: %v %+v", err, results)
	}
}

func TestRuntimeRoutesStorageWithOriginalSecretPlan(t *testing.T) {
	plan := dnsPlan()
	plan.Storage = &nodepb.StorageConfig{Driver: "block.csi.brimble.app", StorageClass: "brimble-block"}
	plan.Components = append(plan.Components, &nodepb.Component{Name: "storage-controller", Version: "0.1.0"})
	storage := &componentRecorder{}
	runtime := RuntimeComponents{DNS: &componentRecorder{}, Storage: storage}
	results, err := runtime.Apply(context.Background(), plan)
	if err != nil || len(results) != 2 || len(storage.plans) != 1 || storage.plans[0].Storage.GetDriver() != "block.csi.brimble.app" ||
		storage.plans[0].AssignmentId != plan.AssignmentId {
		t.Fatalf("lost storage configuration/assignment: %v", err)
	}
}
