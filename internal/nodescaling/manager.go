package nodescaling

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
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
	if m.Kubectl == nil {
		return nil, fmt.Errorf("scaling kubectl is required")
	}
	manifest, err := json.Marshal(map[string]any{"apiVersion": "v1", "kind": "List", "items": desired.Items})
	if err != nil {
		return nil, err
	}
	if _, err := m.Kubectl.Run(ctx, manifest, "apply", "--server-side", "--field-manager=brimble-scaling", "--force-conflicts", "-f", "-"); err != nil {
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
		results, err := m.observe(ctx, plan, desired, manifest)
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
	if m.Kubectl == nil {
		return nil, fmt.Errorf("scaling kubectl is required")
	}
	manifest, err := json.Marshal(map[string]any{"apiVersion": "v1", "kind": "List", "items": desired.Items})
	if err != nil {
		return nil, err
	}
	return m.observe(ctx, plan, desired, manifest)
}

func (m Manager) deployments(ctx context.Context) ([]map[string]any, error) {
	data, err := m.Kubectl.Run(
		ctx,
		nil,
		"get",
		"deployments",
		"-n",
		Namespace,
		"-l",
		"app.kubernetes.io/part-of=brimble-scaling,app.kubernetes.io/managed-by=brimble",
		"-o",
		"json",
	)
	if err != nil {
		return nil, fmt.Errorf("cannot read managed scaling deployments")
	}
	return readList(data)
}

func (m Manager) obsoleteHeadroom(ctx context.Context, plan *nodepb.InstallPlan, desired rendered) ([]string, error) {
	assigned := false
	for _, c := range plan.GetComponents() {
		assigned = assigned || c.GetName() == Headroom
	}
	if !assigned {
		return nil, nil
	}
	wanted := map[string]bool{}
	for _, item := range desired.Items {
		if item["kind"] == "Deployment" {
			wanted[text(objectMap(item["metadata"])["name"])] = true
		}
	}
	deployments, err := m.deployments(ctx)
	if err != nil {
		return nil, err
	}
	var obsolete []string
	for _, deployment := range deployments {
		name := text(objectMap(deployment["metadata"])["name"])
		if strings.HasPrefix(name, "brimble-headroom-") && !wanted[name] {
			obsolete = append(obsolete, name)
		}
	}
	return obsolete, nil
}

func (m Manager) observe(ctx context.Context, plan *nodepb.InstallPlan, desired rendered, manifest []byte) ([]*nodepb.ComponentStatus, error) {
	data, err := m.Kubectl.Run(ctx, manifest, "get", "-f", "-", "-o", "json")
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
	// Marshal desired objects once so numbers/maps have the same representation as Kubernetes JSON.
	var expected struct {
		Items []map[string]any `json:"items"`
	}
	if json.Unmarshal(manifest, &expected) != nil {
		return nil, fmt.Errorf("cannot decode desired scaling resources")
	}
	var observedPolicy map[string]any
	matched := true
	for _, item := range expected.Items {
		actual := byID[resourceID(item)]
		if actual == nil || objectMap(actual["metadata"])["deletionTimestamp"] != nil || !contains(actual, item) {
			matched = false
		}
		if item["kind"] == "ClusterRole" && actual["aggregationRule"] != nil {
			matched = false
		}
		if item["kind"] == "PriorityClass" && actual["globalDefault"] == true {
			matched = false
		}
		if item["kind"] == "ConfigMap" && text(objectMap(item["metadata"])["name"]) == policyName {
			observedPolicy = objectMap(actual["data"])
		}
		if item["kind"] == "Deployment" && !DeploymentReady(actual) {
			matched = false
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
	livePods, err := readList(pods)
	if err != nil {
		return nil, err
	}
	liveNodes, err := readList(nodes)
	if err != nil {
		return nil, err
	}
	for _, item := range expected.Items {
		if item["kind"] == "Deployment" && !podsReady(item, livePods, liveNodes) {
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
	if json.Unmarshal(data, &list) != nil || list.Kind != "List" && !strings.HasSuffix(list.Kind, "List") {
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
		return reflect.DeepEqual(actual, desired)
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

func readyCondition(status map[string]any) bool {
	conditions, _ := status["conditions"].([]any)
	for _, condition := range conditions {
		entry := objectMap(condition)
		if entry["type"] == "Ready" && entry["status"] == "True" {
			return true
		}
	}
	return false
}

func podsReady(deployment map[string]any, pods, nodes []map[string]any) bool {
	spec, metadata := objectMap(deployment["spec"]), objectMap(deployment["metadata"])
	template := objectMap(spec["template"])
	wantedSpec := objectMap(template["spec"])
	name := text(metadata["name"])
	readyNodes := map[string]bool{}
	for _, node := range nodes {
		readyNodes[text(objectMap(node["metadata"])["name"])] = readyCondition(objectMap(node["status"]))
	}
	count := 0
	for _, pod := range pods {
		pm, ps, status := objectMap(pod["metadata"]), objectMap(pod["spec"]), objectMap(pod["status"])
		if objectMap(pm["labels"])["app.kubernetes.io/name"] != name || pm["deletionTimestamp"] != nil {
			continue
		}
		if status["phase"] != "Running" || !readyCondition(status) || !readyNodes[text(ps["nodeName"])] ||
			!contains(ps["containers"], wantedSpec["containers"]) ||
			!contains(ps["nodeSelector"], wantedSpec["nodeSelector"]) ||
			ps["priorityClassName"] != wantedSpec["priorityClassName"] {
			return false
		}
		annotations := objectMap(objectMap(template["metadata"])["annotations"])
		if len(annotations) > 0 && !contains(objectMap(pm["annotations"]), annotations) {
			return false
		}
		count++
	}
	return float64(count) == number(spec["replicas"])
}
