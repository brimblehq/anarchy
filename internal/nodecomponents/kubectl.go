package nodecomponents

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
)

// Kubectl accepts a fixed argument vector and JSON stdin; no shell or plan secrets enter argv.
type Kubectl interface {
	Run(context.Context, []byte, ...string) ([]byte, error)
}

type LocalKubectl struct{ K3s, Kubeconfig string }

func (k LocalKubectl) Run(ctx context.Context, input []byte, args ...string) ([]byte, error) {
	if k.K3s == "" || k.Kubeconfig == "" {
		return nil, fmt.Errorf("k3s and kubeconfig paths are required")
	}
	base := []string{"kubectl", "--kubeconfig", k.Kubeconfig, "--request-timeout=20s"}
	cmd := exec.CommandContext(ctx, k.K3s, append(base, args...)...)
	cmd.Stdin = bytes.NewReader(input)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		detail := stderr.String()
		if len(detail) > 2000 {
			detail = detail[:2000]
		}
		return nil, fmt.Errorf("k3s kubectl: %w: %s", err, detail)
	}
	return out, nil
}

type object struct {
	Kind     string `json:"kind"`
	Metadata struct {
		Name              string            `json:"name"`
		Generation        int64             `json:"generation"`
		Labels            map[string]string `json:"labels"`
		DeletionTimestamp *string           `json:"deletionTimestamp"`
	} `json:"metadata"`
	Data map[string]string `json:"data"`
	Spec struct {
		Replicas   int                            `json:"replicas"`
		NodeName   string                         `json:"nodeName"`
		Containers []struct{ Name, Image string } `json:"containers"`
		Template   struct {
			Spec struct {
				Containers []struct{ Name, Image string } `json:"containers"`
			} `json:"spec"`
		} `json:"template"`
	} `json:"spec"`
	Status struct {
		ObservedGeneration int64                           `json:"observedGeneration"`
		UpdatedReplicas    int                             `json:"updatedReplicas"`
		AvailableReplicas  int                             `json:"availableReplicas"`
		Capacity           map[string]string               `json:"capacity"`
		Conditions         []struct{ Type, Status string } `json:"conditions"`
	} `json:"status"`
}

func getList(ctx context.Context, k Kubectl, input []byte, args ...string) ([]object, error) {
	out, err := k.Run(ctx, input, args...)
	if err != nil {
		return nil, err
	}
	var list struct {
		Items []object `json:"items"`
	}
	if err := json.Unmarshal(out, &list); err != nil {
		return nil, fmt.Errorf("decode Kubernetes objects: %w", err)
	}
	return list.Items, nil
}

func readyPod(pod object) bool {
	if pod.Metadata.DeletionTimestamp != nil {
		return false
	}
	for _, condition := range pod.Status.Conditions {
		if condition.Type == "Ready" && condition.Status == "True" {
			return true
		}
	}
	return false
}
