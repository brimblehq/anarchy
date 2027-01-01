package nodescaling

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/brimblehq/anarchy/internal/nodepb"
)

type Kubernetes interface {
	Run(context.Context, []byte, ...string) ([]byte, error)
}

type Manager struct {
	Issuer  *Issuer
	Kubectl Kubernetes
	Config  *Config
	Poll    time.Duration
}

func (m Manager) Apply(ctx context.Context, plan *nodepb.InstallPlan) ([]*nodepb.ComponentStatus, error) {
	desired, err := m.render(ctx, plan)
	if err != nil {
		return nil, err
	}
	return m.apply(ctx, plan, desired)
}

func (m Manager) apply(ctx context.Context, plan *nodepb.InstallPlan, desired rendered) ([]*nodepb.ComponentStatus, error) {
	if _, err := m.Kubectl.Run(ctx, desired.manifest, "apply", "--server-side", "--field-manager=brimble-scaling", "--force-conflicts", "-f", "-"); err != nil {
		// Admission errors may echo the Secret's data. Keep raw kubectl errors out of reports/logs.
		return nil, fmt.Errorf("applying scaling resources failed (details redacted because the request includes credentials)")
	}
	obsolete, err := m.obsoleteHeadroom(ctx, plan, desired)
	if err != nil {
		return nil, err
	}
	for _, name := range obsolete {
		if _, err := m.Kubectl.Run(ctx, nil, "delete", "deployment", name, "-n", Namespace, "--ignore-not-found=true", "--wait=false"); err != nil {
			return nil, fmt.Errorf("removing obsolete managed headroom failed")
		}
	}
	poll := m.Poll
	if poll <= 0 {
		poll = 2 * time.Second
	}
	for {
		results, err := m.observe(ctx, plan, desired)
		if err != nil {
			return results, err
		}
		ready := len(results) == len(plan.GetComponents())
		for _, result := range results {
			ready = ready && result.GetReady()
		}
		if ready {
			return results, nil
		}
		timer := time.NewTimer(poll)
		select {
		case <-ctx.Done():
			timer.Stop()
			return results, ctx.Err()
		case <-timer.C:
		}
	}
}

func (m Manager) Observe(ctx context.Context, plan *nodepb.InstallPlan) ([]*nodepb.ComponentStatus, error) {
	desired, err := m.render(ctx, plan)
	if err != nil {
		return nil, err
	}
	return m.observe(ctx, plan, desired)
}

type managedDeployment struct {
	Metadata struct{ Namespace, Name string }
}

func (m Manager) deployments(ctx context.Context) ([]managedDeployment, error) {
	const selector = "app.kubernetes.io/part-of=brimble-scaling,app.kubernetes.io/managed-by=brimble"
	data, err := m.Kubectl.Run(ctx, nil, "get", "deployments", "-n", Namespace, "-l", selector, "-o", "json")
	if err != nil {
		return nil, fmt.Errorf("cannot read managed scaling deployments")
	}
	var list struct {
		Kind  string
		Items []managedDeployment
	}
	if json.Unmarshal(data, &list) != nil || !strings.HasSuffix(list.Kind, "List") {
		return nil, fmt.Errorf("invalid Kubernetes scaling response")
	}
	return list.Items, nil
}

func (m Manager) obsoleteHeadroom(ctx context.Context, plan *nodepb.InstallPlan, desired rendered) ([]string, error) {
	assigned := false
	for _, c := range plan.GetComponents() {
		assigned = assigned || c.GetName() == Headroom
	}
	if !assigned {
		return nil, nil
	}
	deployments, err := m.deployments(ctx)
	if err != nil {
		return nil, err
	}
	var obsolete []string
	for _, deployment := range deployments {
		name := deployment.Metadata.Name
		if strings.HasPrefix(name, "brimble-headroom-") && !desired.deployments[Namespace+"/"+name] {
			obsolete = append(obsolete, name)
		}
	}
	return obsolete, nil
}

func (m Manager) observe(ctx context.Context, plan *nodepb.InstallPlan, desired rendered) ([]*nodepb.ComponentStatus, error) {
	data, err := m.Kubectl.Run(ctx, desired.manifest, "get", "-f", "-", "-o", "json")
	if err != nil {
		return nil, fmt.Errorf("a managed scaling resource is missing or unreadable")
	}
	live, err := readList(data)
	if err != nil {
		return nil, err
	}
	byID := map[string]map[string]any{}
	for _, item := range live {
		byID[resourceID(item)] = item
	}
	var observedPolicy map[string]any
	matched := true
	for _, item := range desired.items {
		actual := byID[resourceID(item)]
		if actual == nil || objectMap(actual["metadata"])["deletionTimestamp"] != nil || !contains(actual, item) {
			matched = false
		}
		switch item["kind"] {
		case "ClusterRole":
			matched = matched && actual["aggregationRule"] == nil
		case "PriorityClass":
			matched = matched && actual["globalDefault"] != true
		case "ConfigMap":
			if objectMap(item["metadata"])["name"] == policyName {
				observedPolicy = objectMap(actual["data"])
			}
		case "Deployment":
			matched = matched && DeploymentReady(actual)
		}
	}
	obsolete, err := m.obsoleteHeadroom(ctx, plan, desired)
	if err != nil {
		return nil, err
	}
	if len(obsolete) > 0 {
		matched = false
	}
	pods, err := m.Kubectl.Run(ctx, nil, "get", "pods", "-n", Namespace, "-l", "app.kubernetes.io/part-of=brimble-scaling", "-o", "json")
	if err != nil {
		return nil, fmt.Errorf("cannot read scaling pods")
	}
	nodes, err := m.Kubectl.Run(ctx, nil, "get", "nodes", "-o", "json")
	if err != nil {
		return nil, fmt.Errorf("cannot read scaling node readiness")
	}
	var livePods struct {
		Kind  string
		Items []scalingPod
	}
	var liveNodes struct {
		Kind  string
		Items []struct {
			Metadata struct{ Name string }
			Status   workloadStatus
		}
	}
	if json.Unmarshal(pods, &livePods) != nil || !strings.HasSuffix(livePods.Kind, "List") ||
		json.Unmarshal(nodes, &liveNodes) != nil || !strings.HasSuffix(liveNodes.Kind, "List") {
		return nil, fmt.Errorf("invalid Kubernetes scaling response")
	}
	readyNodes := make(map[string]bool, len(liveNodes.Items))
	for _, node := range liveNodes.Items {
		readyNodes[node.Metadata.Name] = node.Status.ready()
	}
	for _, item := range desired.items {
		if item["kind"] == "Deployment" && !podsReady(item, livePods.Items, readyNodes) {
			matched = false
		}
	}
	results := make([]*nodepb.ComponentStatus, 0, len(plan.GetComponents()))
	for _, component := range plan.GetComponents() {
		result := &nodepb.ComponentStatus{
			Name:    component.GetName(),
			Version: text(observedPolicy[component.GetName()+".version"]),
			Image:   text(observedPolicy[component.GetName()+".image"]),
			Ready:   matched,
			Detail:  "scaling resources are missing, changed, stale or not ready",
		}
		if matched {
			result.Detail = "assigned scaling configuration and workloads are observed ready; real worker scaling requires separate validation"
		}
		results = append(results, result)
	}
	return results, nil
}

func readList(data []byte) ([]map[string]any, error) {
	var list struct {
		Kind  string           `json:"kind"`
		Items []map[string]any `json:"items"`
	}
	if json.Unmarshal(data, &list) != nil || !strings.HasSuffix(list.Kind, "List") {
		return nil, fmt.Errorf("invalid Kubernetes scaling response")
	}
	return list.Items, nil
}

func objectMap(value any) map[string]any { result, _ := value.(map[string]any); return result }
func text(value any) string              { result, _ := value.(string); return result }
func number(value any) float64           { result, _ := value.(float64); return result }

func resourceID(item map[string]any) string {
	metadata := objectMap(item["metadata"])
	return text(item["kind"]) + "/" + text(metadata["namespace"]) + "/" + text(metadata["name"])
}

func contains(actual, desired any) bool {
	switch expected := desired.(type) {
	case map[string]any:
		found := objectMap(actual)
		if found == nil {
			return false
		}
		for key, value := range expected {
			if !contains(found[key], value) {
				return false
			}
		}
		return true
	case []any:
		found, ok := actual.([]any)
		if !ok || len(found) != len(expected) {
			return false
		}
		for i := range expected {
			if !contains(found[i], expected[i]) {
				return false
			}
		}
		return true
	default:
		return actual == desired
	}
}

// DeploymentReady requires all replicas of the current generation to be available.
func DeploymentReady(item map[string]any) bool {
	if item == nil {
		return false
	}
	metadata, status, spec := objectMap(item["metadata"]), objectMap(item["status"]), objectMap(item["spec"])
	generation, desired := number(metadata["generation"]), number(spec["replicas"])
	return metadata["deletionTimestamp"] == nil && generation >= 1 && number(status["observedGeneration"]) >= generation && desired > 0 &&
		number(status["replicas"]) == desired &&
		number(status["updatedReplicas"]) == desired &&
		number(status["availableReplicas"]) == desired
}

type workloadStatus struct {
	Phase      string
	Conditions []struct{ Type, Status string }
}

func (s workloadStatus) ready() bool {
	for _, condition := range s.Conditions {
		if condition.Type == "Ready" && condition.Status == "True" {
			return true
		}
	}
	return false
}

type scalingPod struct {
	Metadata struct {
		Labels            map[string]string
		Annotations       map[string]any
		DeletionTimestamp *string
	}
	Spec struct {
		NodeName          string
		PriorityClassName string
		NodeSelector      map[string]any
		Containers        []any
	}
	Status workloadStatus
}

func podsReady(deployment map[string]any, pods []scalingPod, readyNodes map[string]bool) bool {
	spec := objectMap(deployment["spec"])
	template := objectMap(spec["template"])
	wanted := objectMap(template["spec"])
	annotations := objectMap(objectMap(template["metadata"])["annotations"])
	name := text(objectMap(deployment["metadata"])["name"])
	count := 0
	for _, pod := range pods {
		if pod.Metadata.Labels["app.kubernetes.io/name"] != name || pod.Metadata.DeletionTimestamp != nil {
			continue
		}
		if pod.Status.Phase != "Running" || !pod.Status.ready() || !readyNodes[pod.Spec.NodeName] {
			return false
		}
		if !contains(pod.Spec.Containers, wanted["containers"]) || !contains(pod.Spec.NodeSelector, wanted["nodeSelector"]) ||
			pod.Spec.PriorityClassName != text(wanted["priorityClassName"]) {
			return false
		}
		if len(annotations) > 0 && !contains(pod.Metadata.Annotations, annotations) {
			return false
		}
		count++
	}
	return float64(count) == number(spec["replicas"])
}
