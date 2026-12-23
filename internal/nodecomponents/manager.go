package nodecomponents

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/brimblehq/anarchy/internal/nodepb"
)

var ErrUnsupported = errors.New("UNIMPLEMENTED: this command installs the DNS autoscaler only")

type Manager struct {
	Kubectl Kubectl
	Poll    time.Duration
}

// Apply verifies every supported component and reports unsupported batch entries honestly.
// No success is returned for a partial batch.
func (m Manager) Apply(ctx context.Context, plan *nodepb.InstallPlan) ([]*nodepb.ComponentStatus, error) {
	if plan == nil || plan.GetPhase() != "components" || len(plan.GetComponents()) == 0 {
		return nil, ErrUnsupported
	}
	seen := map[string]bool{}
	for _, component := range plan.GetComponents() {
		if component.GetName() == "" || seen[component.GetName()] {
			return nil, fmt.Errorf("invalid or duplicate component name")
		}
		seen[component.GetName()] = true
		if component.GetName() == DNS {
			if _, err := RenderDNS(component); err != nil {
				return nil, err
			}
		}
	}
	var failures []error
	for _, component := range plan.GetComponents() {
		if component.GetName() != DNS {
			failures = append(failures, ErrUnsupported)
			continue
		}
		manifest, err := RenderDNS(component)
		if err != nil {
			return nil, err
		}
		// The coredns entry is partial (only the fields Brimble owns), which kubectl's client-side check rejects.
		// The API server still validates everything it creates or merges.
		if _, err := m.Kubectl.Run(ctx, manifest, "apply", "--server-side", "--field-manager=brimble-dns", "--force-conflicts", "--validate=false", "-f", "-"); err != nil {
			return nil, err
		}
	}
	poll := m.Poll
	if poll <= 0 {
		poll = 2 * time.Second
	}
	for {
		observed, err := m.Observe(ctx, plan)
		if err != nil {
			return observed, err
		}
		dnsReady := false
		for _, result := range observed {
			if result.GetName() == DNS {
				dnsReady = result.GetReady()
			}
		}
		if dnsReady {
			return observed, errors.Join(failures...)
		}
		if len(failures) == len(plan.GetComponents()) {
			return observed, ErrUnsupported
		}
		select {
		case <-ctx.Done():
			return observed, ctx.Err()
		case <-time.After(poll):
		}
	}
}

func (m Manager) Observe(ctx context.Context, plan *nodepb.InstallPlan) ([]*nodepb.ComponentStatus, error) {
	if plan == nil || plan.GetPhase() != "components" || len(plan.GetComponents()) == 0 {
		return nil, ErrUnsupported
	}
	var results []*nodepb.ComponentStatus
	for _, component := range plan.GetComponents() {
		if component.GetName() != DNS {
			results = append(results, &nodepb.ComponentStatus{Name: component.GetName(), Detail: "UNIMPLEMENTED: no installer for this component"})
			continue
		}
		result, err := m.observeDNS(ctx, component)
		results = append(results, result)
		if err != nil {
			return results, err
		}
	}
	return results, nil
}

func (m Manager) observeDNS(ctx context.Context, component *nodepb.Component) (*nodepb.ComponentStatus, error) {
	result := &nodepb.ComponentStatus{Name: DNS}
	manifest, err := RenderDNS(component)
	if err != nil {
		return result, err
	}
	objects, err := getList(ctx, m.Kubectl, manifest, "get", "-f", "-", "--ignore-not-found", "-o", "json")
	if err != nil {
		return result, err
	}
	byName := map[string]object{}
	for _, obj := range objects {
		byName[obj.Kind+"/"+obj.Metadata.Name] = obj
	}
	var desired struct {
		Items []object `json:"items"`
	}
	if err := json.Unmarshal(manifest, &desired); err != nil {
		return result, err
	}
	for _, obj := range desired.Items {
		if _, ok := byName[obj.Kind+"/"+obj.Metadata.Name]; !ok {
			result.Detail = "missing managed resource: " + obj.Kind + "/" + obj.Metadata.Name
			return result, nil
		}
	}
	deployment := byName["Deployment/"+controller]
	for _, container := range deployment.Spec.Template.Spec.Containers {
		if container.Name == "autoscaler" {
			result.Image = container.Image
		}
	}
	if match := pinnedImage.FindStringSubmatch(result.Image); len(match) == 2 {
		result.Version = match[1]
	}
	if result.Image != component.GetImage() || result.Version != component.GetVersion() {
		result.Detail = "observed autoscaler image differs from the release pin"
		return result, nil
	}
	if deployment.Status.ObservedGeneration < deployment.Metadata.Generation || deployment.Status.UpdatedReplicas != 1 ||
		deployment.Status.AvailableReplicas < 1 {
		result.Detail = "autoscaler rollout is not ready"
		return result, nil
	}
	config := byName["ConfigMap/"+controller]
	for _, obj := range desired.Items {
		if obj.Kind == "ConfigMap" && config.Data["linear"] != obj.Data["linear"] {
			result.Detail = "DNS scaling policy has drifted"
			return result, nil
		}
	}
	nodes, err := getList(ctx, m.Kubectl, nil, "get", "nodes", "-o", "json")
	if err != nil {
		return result, err
	}
	var cores float64
	readyNodes := map[string]bool{}
	for _, node := range nodes {
		cpu := node.Status.Capacity["cpu"]
		value, err := strconv.ParseFloat(strings.TrimSuffix(cpu, "m"), 64)
		if err != nil || value <= 0 || math.IsNaN(value) || math.IsInf(value, 0) {
			return result, fmt.Errorf("node has invalid CPU capacity")
		}
		if strings.HasSuffix(cpu, "m") {
			value /= 1000
		}
		cores += value
		if readyPod(node) {
			readyNodes[node.Metadata.Name] = true
		}
	}
	pods, err := getList(ctx, m.Kubectl, nil, "get", "pods", "-n", "kube-system", "-o", "json")
	if err != nil {
		return result, err
	}
	readyDNS, readyController := 0, false
	dnsNodes := map[string]bool{}
	for _, pod := range pods {
		if !readyPod(pod) || !readyNodes[pod.Spec.NodeName] {
			continue
		}
		if pod.Metadata.Labels["k8s-app"] == "kube-dns" && pod.Spec.NodeName != "" {
			readyDNS++
			dnsNodes[pod.Spec.NodeName] = true
		}
		if pod.Metadata.Labels["app.kubernetes.io/name"] == controller {
			for _, container := range pod.Spec.Containers {
				if container.Image == result.Image {
					readyController = true
				}
			}
		}
	}
	if !readyController || len(nodes) == 0 || readyDNS < DesiredDNS(len(nodes), cores) || len(dnsNodes) < min(2, len(nodes)) {
		result.Detail = "waiting for autoscaler and CoreDNS readiness on separate nodes"
		return result, nil
	}
	result.Ready = true
	result.Detail = "DNS autoscaler and CoreDNS are ready"
	return result, nil
}

// CheckDrain refuses removal unless at least one Ready DNS copy is on another machine.
func (m Manager) CheckDrain(ctx context.Context, nodeName string) error {
	if nodeName == "" {
		return fmt.Errorf("node name is required")
	}
	pods, err := getList(ctx, m.Kubectl, nil, "get", "pods", "-n", "kube-system", "-l", "k8s-app=kube-dns", "-o", "json")
	if err != nil {
		return err
	}
	nodes, err := getList(ctx, m.Kubectl, nil, "get", "nodes", "-o", "json")
	if err != nil {
		return err
	}
	readyNodes := map[string]bool{}
	for _, node := range nodes {
		if readyPod(node) {
			readyNodes[node.Metadata.Name] = true
		}
	}
	for _, pod := range pods {
		if pod.Metadata.Labels["k8s-app"] == "kube-dns" && readyPod(pod) && readyNodes[pod.Spec.NodeName] && pod.Spec.NodeName != nodeName {
			return nil
		}
	}
	return fmt.Errorf("refusing drain of %s: no Ready CoreDNS copy on another node", nodeName)
}
