package nodecomponents

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/brimblehq/anarchy/internal/nodepb"
)

func dnsComponent() *nodepb.Component {
	return &nodepb.Component{
		Name:    DNS,
		Version: "1.10.3",
		Image:   "registry.k8s.io/cpa/cluster-proportional-autoscaler:v1.10.3@sha256:" + strings.Repeat("a", 64),
	}
}
func dnsPlan() *nodepb.InstallPlan {
	return &nodepb.InstallPlan{AssignmentId: "op/components/1", Phase: "components", Components: []*nodepb.Component{dnsComponent()}}
}

func node(name, cpu string) map[string]any {
	return map[string]any{
		"kind":     "Node",
		"metadata": map[string]any{"name": name},
		"status":   map[string]any{"capacity": map[string]any{"cpu": cpu}, "conditions": []any{map[string]any{"type": "Ready", "status": "True"}}},
	}
}

type kubernetesSimulator struct {
	resources []map[string]any
	pods      []map[string]any
	nodes     []map[string]any
	applied   [][]byte
	getErr    error
}

func pod(name, node, labelKey, labelValue, image string) map[string]any {
	return map[string]any{
		"kind":     "Pod",
		"metadata": map[string]any{"name": name, "labels": map[string]any{labelKey: labelValue}},
		"spec":     map[string]any{"nodeName": node, "containers": []any{map[string]any{"name": "container", "image": image}}},
		"status":   map[string]any{"conditions": []any{map[string]any{"type": "Ready", "status": "True"}}},
	}
}

func newKubernetesSimulator(t *testing.T) *kubernetesSimulator {
	t.Helper()
	manifest, err := RenderDNS(dnsComponent())
	if err != nil {
		t.Fatal(err)
	}
	var list struct {
		Items []map[string]any `json:"items"`
	}
	if err := json.Unmarshal(manifest, &list); err != nil {
		t.Fatal(err)
	}
	for _, resource := range list.Items {
		if resource["kind"] == "Deployment" {
			resource["metadata"].(map[string]any)["generation"] = 1
			resource["status"] = map[string]any{"observedGeneration": 1, "updatedReplicas": 1, "availableReplicas": 1}
		}
	}
	return &kubernetesSimulator{resources: list.Items,
		nodes: []map[string]any{node("cp1", "4"), node("worker1", "4000m")},
		pods: []map[string]any{
			pod("dns1", "cp1", "k8s-app", "kube-dns", "coredns"),
			pod("dns2", "worker1", "k8s-app", "kube-dns", "coredns"),
			pod("autoscaler", "cp1", "app.kubernetes.io/name", controller, dnsComponent().Image),
		}}
}

func (k *kubernetesSimulator) Run(_ context.Context, input []byte, args ...string) ([]byte, error) {
	if args[0] == "apply" {
		if !slices.Contains(args, "--server-side") || !slices.Contains(args, "--field-manager=brimble-dns") || !slices.Contains(args, "--validate=false") {
			return nil, fmt.Errorf("apply must use explicit server-side field ownership")
		}
		k.applied = append(k.applied, slices.Clone(input))
		return nil, nil
	}
	if k.getErr != nil {
		return nil, k.getErr
	}
	items := k.resources
	if args[1] == "pods" {
		items = k.pods
	}
	if args[1] == "nodes" {
		items = k.nodes
	}
	return json.Marshal(map[string]any{"kind": "List", "items": items})
}

func TestRenderUsesPinsAndLeavesDNSReplicasToAutoscaler(t *testing.T) {
	manifest, err := RenderDNS(dnsComponent())
	if err != nil {
		t.Fatal(err)
	}
	var list struct {
		Items []map[string]any `json:"items"`
	}
	if err := json.Unmarshal(manifest, &list); err != nil {
		t.Fatal(err)
	}
	for _, obj := range list.Items {
		if obj["kind"] == "Deployment" && obj["metadata"].(map[string]any)["name"] == "coredns" {
			if _, exists := obj["spec"].(map[string]any)["replicas"]; exists {
				t.Fatal("installer owns CoreDNS replicas")
			}
		}
	}
	for _, image := range []string{"registry.k8s.io/cpa/cluster-proportional-autoscaler:latest", strings.Replace(dnsComponent().Image, "1.10.3", "1.10.4", 1), dnsComponent().Image + "\""} {
		component := dnsComponent()
		component.Image = image
		if _, err := RenderDNS(component); err == nil {
			t.Fatalf("accepted unpinned or wrong version image %q", image)
		}
	}
}

func TestApplyTwiceUsesSameManifestAndReportsObservedVersion(t *testing.T) {
	k := newKubernetesSimulator(t)
	m := Manager{Kubectl: k}
	for i := 0; i < 2; i++ {
		results, err := m.Apply(context.Background(), dnsPlan())
		if err != nil || !allReady(dnsPlan(), results) {
			t.Fatalf("apply %d: %+v %v", i, results, err)
		}
	}
	if len(k.applied) != 2 || !reflect.DeepEqual(k.applied[0], k.applied[1]) {
		t.Fatal("repeat install changed manifests")
	}
}

func TestEveryRemovedResourceIsDetectedWithoutWriting(t *testing.T) {
	initial := newKubernetesSimulator(t)
	for index, resource := range initial.resources {
		name := resource["kind"].(string) + "/" + resource["metadata"].(map[string]any)["name"].(string)
		t.Run(name, func(t *testing.T) {
			k := newKubernetesSimulator(t)
			k.resources = append(k.resources[:index], k.resources[index+1:]...)
			results, err := (Manager{Kubectl: k}).Observe(context.Background(), dnsPlan())
			if err != nil || results[0].GetReady() || !strings.Contains(results[0].GetDetail(), name) || len(k.applied) != 0 {
				t.Fatalf("missing resource: %+v %v", results, err)
			}
		})
	}
}

func TestReadinessRejectsWorkerFailureAndAPIErrors(t *testing.T) {
	k := newKubernetesSimulator(t)
	k.pods = k.pods[:1]
	results, err := (Manager{Kubectl: k}).Observe(context.Background(), dnsPlan())
	if err != nil || results[0].GetReady() {
		t.Fatalf("one DNS copy marked ready: %+v %v", results, err)
	}
	k.getErr = errors.New("API unavailable")
	if _, err := (Manager{Kubectl: k}).Observe(context.Background(), dnsPlan()); err == nil {
		t.Fatal("API error swallowed")
	}
}

func TestDNSOnNotReadyNodeDoesNotProtectDrain(t *testing.T) {
	k := newKubernetesSimulator(t)
	k.nodes[1]["status"].(map[string]any)["conditions"] = []any{map[string]any{"type": "Ready", "status": "False"}}
	m := Manager{Kubectl: k}
	results, err := m.Observe(context.Background(), dnsPlan())
	if err != nil || results[0].GetReady() {
		t.Fatalf("failed node counted ready: %+v %v", results, err)
	}
	if err := m.CheckDrain(context.Background(), "cp1"); err == nil {
		t.Fatal("DNS on a NotReady node allowed a drain")
	}
}

func TestDriftReportsActualImage(t *testing.T) {
	k := newKubernetesSimulator(t)
	for _, resource := range k.resources {
		if resource["kind"] == "Deployment" && resource["metadata"].(map[string]any)["name"] == controller {
			spec := resource["spec"].(map[string]any)["template"].(map[string]any)["spec"].(map[string]any)
			spec["containers"].([]any)[0].(map[string]any)["image"] = strings.Replace(dnsComponent().Image, "1.10.3", "1.10.2", 1)
		}
	}
	results, err := (Manager{Kubectl: k}).Observe(context.Background(), dnsPlan())
	if err != nil || results[0].GetReady() || results[0].GetVersion() != "1.10.2" {
		t.Fatalf("observed: %+v %v", results, err)
	}
}

func TestPartialBatchNeverSucceeds(t *testing.T) {
	k := newKubernetesSimulator(t)
	plan := dnsPlan()
	plan.Components = append(plan.Components, &nodepb.Component{Name: "unimplemented-component", Version: "1"})
	results, err := (Manager{Kubectl: k}).Apply(context.Background(), plan)
	if !errors.Is(err, ErrUnsupported) || !results[0].GetReady() || results[1].GetReady() || allReady(plan, results) {
		t.Fatalf("partial batch: %+v %v", results, err)
	}
}

func TestReadinessTimeoutAndDrainGate(t *testing.T) {
	k := newKubernetesSimulator(t)
	k.pods = k.pods[:1]
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()
	if _, err := (Manager{Kubectl: k, Poll: time.Millisecond}).Apply(ctx, dnsPlan()); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("timeout: %v", err)
	}
	m := Manager{Kubectl: k}
	if err := m.CheckDrain(context.Background(), "cp1"); err == nil {
		t.Fatal("allowed losing final DNS copy")
	}
	k.pods = append(k.pods, pod("dns2", "worker1", "k8s-app", "kube-dns", "coredns"))
	if err := m.CheckDrain(context.Background(), "cp1"); err != nil {
		t.Fatal(err)
	}
	k.pods[1]["metadata"].(map[string]any)["deletionTimestamp"] = "2026-11-29T00:00:00Z"
	if err := m.CheckDrain(context.Background(), "cp1"); err == nil {
		t.Fatal("terminating DNS copy counted as protection")
	}
}

func TestDesiredDNS(t *testing.T) {
	for _, test := range []struct {
		nodes int
		cores float64
		want  int
	}{{1, 4, 1}, {2, 8, 2}, {5, 20, 2}, {60, 240, 8}, {2, 256, 4}} {
		if got := DesiredDNS(test.nodes, test.cores); got != test.want {
			t.Fatalf("%+v: %d", test, got)
		}
	}
}
