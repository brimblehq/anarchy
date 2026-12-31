package clusteregress

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/brimblehq/anarchy/internal/nodecomponents"
)

func ciliumConfigRevision(data []byte, apps bool) (string, error) {
	var config struct {
		Metadata struct {
			ResourceVersion string `json:"resourceVersion"`
		} `json:"metadata"`
		Data map[string]string `json:"data"`
	}
	if json.Unmarshal(data, &config) != nil || config.Metadata.ResourceVersion == "" {
		return "", errors.New("invalid installed Cilium ConfigMap")
	}
	if config.Data["enable-host-legacy-routing"] != "true" {
		return "", nil
	}
	if apps &&
		(config.Data["enable-egress-gateway"] != "true" || config.Data["enable-bpf-masquerade"] != "true" || config.Data["enable-cilium-endpoint-slice"] == "true") {
		return "", nil
	}
	return config.Metadata.ResourceVersion, nil
}

// HelmChart updates are asynchronous. Do not restart Cilium against its old
// ConfigMap and mistake Ready old pods for the newly requested configuration.
func waitCiliumConfig(ctx context.Context, k nodecomponents.Kubectl, apps bool) (string, error) {
	for {
		data, err := k.Run(ctx, nil, "-n", "kube-system", "get", "configmap", "cilium-config", "-o", "json")
		if err != nil {
			return "", err
		}
		revision, err := ciliumConfigRevision(data, apps)
		if err != nil || revision != "" {
			return revision, err
		}
		timer := time.NewTimer(time.Second)
		select {
		case <-ctx.Done():
			timer.Stop()
			return "", ctx.Err()
		case <-timer.C:
		}
	}
}

const (
	// ciliumConfigurationAnnotation is on the pod template, so every pod carries the configuration it was started with.
	ciliumConfigurationAnnotation = "egress.brimble.io/configuration"
	ciliumRolloutWait             = 20 * time.Second
	ciliumRolloutPoll             = 2 * time.Second
)

// rollOutCilium restarts Cilium's agents and operator when the configuration changed, and returns once they run it.
// The pods themselves show what they run, not a saved "done" note, so a change that was interrupted is still waited for
// at the next run. Nodes that aren't ready are left out: nothing can restart there, and waiting for a dead worker would
// keep its apps' outgoing IPs on it. When such a node is ready again, its agent has to run the configuration too.
func rollOutCilium(ctx context.Context, k nodecomponents.Kubectl, configuration string, wait time.Duration) error {
	patch, _ := json.Marshal(
		map[string]any{
			"spec": map[string]any{
				"template": map[string]any{"metadata": map[string]any{"annotations": map[string]string{ciliumConfigurationAnnotation: configuration}}},
			},
		},
	)
	// Identical annotations are idempotent across CP replicas/restarts.
	for _, resource := range []string{"daemonset/cilium", "deployment/cilium-operator"} {
		data, err := k.Run(ctx, nil, "-n", "kube-system", "patch", resource, "--type=merge", "-p", string(patch), "-o", "json")
		if err != nil {
			return err
		}
		if err = waitCiliumPods(ctx, k, data, configuration, wait); err != nil {
			return fmt.Errorf("%s: %w", resource, err)
		}
	}
	return nil
}

type ciliumWorkload struct {
	Kind string `json:"kind"`
	Spec struct {
		Selector struct {
			MatchLabels map[string]string `json:"matchLabels"`
		} `json:"selector"`
		Template struct {
			Spec struct {
				NodeSelector map[string]string `json:"nodeSelector"`
			} `json:"spec"`
		} `json:"template"`
	} `json:"spec"`
}

func waitCiliumPods(ctx context.Context, k nodecomponents.Kubectl, data []byte, configuration string, wait time.Duration) error {
	var workload ciliumWorkload
	if json.Unmarshal(data, &workload) != nil || len(workload.Spec.Selector.MatchLabels) == 0 {
		return errors.New("invalid installed Cilium workload")
	}
	selector := make([]string, 0, len(workload.Spec.Selector.MatchLabels))
	for key, value := range workload.Spec.Selector.MatchLabels {
		selector = append(selector, key+"="+value)
	}
	sort.Strings(selector)
	deadline := time.Now().Add(wait)
	for {
		nodes, err := k.Run(ctx, nil, "get", "nodes", "-o", "json")
		if err != nil {
			return err
		}
		pods, err := k.Run(ctx, nil, "-n", "kube-system", "get", "pods", "-l", strings.Join(selector, ","), "-o", "json")
		if err != nil {
			return err
		}
		waiting, err := workload.waitingFor(nodes, pods, configuration)
		if err != nil || waiting == "" {
			return err
		}
		if !time.Now().Before(deadline) {
			return fmt.Errorf("Cilium does not run the current egress configuration yet, waiting for %s", waiting)
		}
		timer := time.NewTimer(ciliumRolloutPoll)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

type ciliumCondition struct{ Type, Status string }

func isReady(conditions []ciliumCondition) bool {
	for _, condition := range conditions {
		if condition.Type == "Ready" {
			return condition.Status == "True"
		}
	}
	return false
}

// waitingFor names the first thing that doesn't run the configuration yet, or returns "" when the rollout is finished.
func (w ciliumWorkload) waitingFor(nodeData, podData []byte, configuration string) (string, error) {
	var nodes struct {
		Items []struct {
			Metadata struct {
				Name              string            `json:"name"`
				Labels            map[string]string `json:"labels"`
				DeletionTimestamp *string           `json:"deletionTimestamp"`
			} `json:"metadata"`
			Status struct {
				Conditions []ciliumCondition `json:"conditions"`
			} `json:"status"`
		} `json:"items"`
	}
	var pods struct {
		Items []struct {
			Metadata struct {
				Name              string            `json:"name"`
				Annotations       map[string]string `json:"annotations"`
				DeletionTimestamp *string           `json:"deletionTimestamp"`
			} `json:"metadata"`
			Spec struct {
				NodeName string `json:"nodeName"`
			} `json:"spec"`
			Status struct {
				Phase      string            `json:"phase"`
				Conditions []ciliumCondition `json:"conditions"`
			} `json:"status"`
		} `json:"items"`
	}
	if json.Unmarshal(nodeData, &nodes) != nil || json.Unmarshal(podData, &pods) != nil {
		return "", errors.New("invalid Cilium rollout inventory")
	}
	ready := map[string]bool{}
	for _, node := range nodes.Items {
		if node.Metadata.DeletionTimestamp == nil && isReady(node.Status.Conditions) {
			ready[node.Metadata.Name] = true
		}
	}
	started, covered := false, map[string]bool{}
	for _, pod := range pods.Items {
		if pod.Status.Phase == "Succeeded" || pod.Status.Phase == "Failed" {
			continue
		}
		current := pod.Metadata.Annotations[ciliumConfigurationAnnotation] == configuration
		// The only operator may have been on the worker that died. It still counts until its replacement is placed.
		started = started || current && pod.Status.Phase == "Running"
		if !ready[pod.Spec.NodeName] {
			continue
		}
		if !current || pod.Metadata.DeletionTimestamp != nil || !isReady(pod.Status.Conditions) {
			return fmt.Sprintf("pod %s on %s", pod.Metadata.Name, pod.Spec.NodeName), nil
		}
		covered[pod.Spec.NodeName] = true
	}
	if w.Kind == "DaemonSet" {
		// A restarting agent has no pod for a moment, so every node must be seen with one.
		for _, node := range nodes.Items {
			if ready[node.Metadata.Name] && !covered[node.Metadata.Name] && hasLabels(node.Metadata.Labels, w.Spec.Template.Spec.NodeSelector) {
				return "node " + node.Metadata.Name, nil
			}
		}
		started = len(covered) > 0
	}
	if !started {
		return "the first pod with it", nil
	}
	return "", nil
}

func hasLabels(labels, wanted map[string]string) bool {
	for key, value := range wanted {
		if actual, ok := labels[key]; !ok || actual != value {
			return false
		}
	}
	return true
}
