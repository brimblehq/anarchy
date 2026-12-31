package nodeinstall

import (
	"context"
	"encoding/json"
)

func (i Installer) ciliumReady(ctx context.Context, version string) bool {
	base := []string{"kubectl", "--kubeconfig", i.Files.Path("/etc/rancher/k3s/k3s.yaml"), "--request-timeout=10s"}
	data, err := i.Commands.Run(
		ctx,
		nil,
		i.Files.Path(BinaryPath),
		append(base, "get", "daemonsets", "-n", "kube-system", "-l", "k8s-app=cilium", "-o", "json")...)
	if err != nil {
		return false
	}
	var agents struct {
		Items []struct {
			Metadata struct {
				Generation int64
				Labels     map[string]string
			}
			Status struct {
				ObservedGeneration                                          int64
				DesiredNumberScheduled, UpdatedNumberScheduled, NumberReady int
			}
		}
	}
	if json.Unmarshal(data, &agents) != nil || len(agents.Items) != 1 {
		return false
	}
	agent := agents.Items[0]
	if agent.Metadata.Generation < 1 || agent.Metadata.Labels["helm.sh/chart"] != "cilium-"+version ||
		agent.Status.ObservedGeneration < agent.Metadata.Generation ||
		agent.Status.DesiredNumberScheduled < 1 ||
		agent.Status.NumberReady < agent.Status.DesiredNumberScheduled ||
		agent.Status.UpdatedNumberScheduled < agent.Status.DesiredNumberScheduled {
		return false
	}
	data, err = i.Commands.Run(
		ctx,
		nil,
		i.Files.Path(BinaryPath),
		append(base, "get", "deployments", "-n", "kube-system", "-l", "io.cilium/app=operator", "-o", "json")...)
	if err != nil {
		return false
	}
	var operators struct {
		Items []struct {
			Metadata struct {
				Generation int64
				Labels     map[string]string
			}
			Status struct {
				ObservedGeneration int64
				AvailableReplicas  int
			}
		}
	}
	if json.Unmarshal(data, &operators) != nil || len(operators.Items) != 1 {
		return false
	}
	// At bootstrap the first server may be the only schedulable machine; the second operator can start as peers join.
	operator := operators.Items[0]
	return operator.Metadata.Generation > 0 && operator.Metadata.Labels["helm.sh/chart"] == "cilium-"+version &&
		operator.Status.ObservedGeneration >= operator.Metadata.Generation &&
		operator.Status.AvailableReplicas >= 1
}
