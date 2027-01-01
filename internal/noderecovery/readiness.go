package noderecovery

import (
	"context"
	"encoding/json"
	"errors"
	pb "github.com/brimblehq/anarchy/internal/recoveryagentpb"
	"net/url"
	"regexp"
	"time"
)

type recoveryObject struct {
	Kind     string
	Metadata struct {
		DeletionTimestamp *time.Time
		OwnerReferences   []struct {
			UID, Kind, Name string
			Controller      *bool
		}
		Name, Namespace, UID, ResourceVersion string
		Generation                            int64
	}
	Spec struct {
		Containers           []struct{ Name string }
		RenewTime            *time.Time
		HolderIdentity       string
		ProviderID, NodeName string
		Replicas             *int64
	}
	Status struct {
		Phase             string
		ContainerStatuses []struct {
			Name  string
			Ready bool
			State struct {
				Running *struct{ StartedAt time.Time }
			}
		}
		ObservedGeneration, ReadyReplicas, AvailableReplicas, DesiredNumberScheduled, NumberReady int64
		Conditions                                                                                []struct{ Type, Status string }
	}
}

func (h LocalHost) objects(ctx context.Context, kinds string) ([]recoveryObject, error) {
	data, err := h.run(ctx, "/usr/local/bin/k3s", "kubectl", "--kubeconfig=/etc/rancher/k3s/k3s.yaml", "get", kinds, "--all-namespaces", "-o", "json")
	if err != nil {
		return nil, err
	}
	var list struct{ Items []recoveryObject }
	if json.Unmarshal(data, &list) != nil || list.Items == nil || len(list.Items) > 4000 {
		return nil, ErrUnsafe
	}
	return list.Items, nil
}

var kubeNodeName = regexp.MustCompile(`^[a-z0-9]([a-z0-9.-]{0,251}[a-z0-9])?$`)

func (h LocalHost) CleanupRetiredNodes(ctx context.Context, in *pb.RecoveryInput) (Facts, error) {
	facts, err := h.Inspect(ctx, in, true)
	if err != nil {
		return facts, err
	}
	items, err := h.objects(ctx, "nodes,volumeattachments.storage.k8s.io")
	if err != nil {
		return facts, err
	}
	for _, item := range items {
		if item.Kind == "VolumeAttachment" && in.GetRetiredNodes()[item.Spec.NodeName] != "" {
			return facts, errors.New("retired node has a restored attachment record; storage reconciliation required")
		}
	}
	for _, item := range items {
		if item.Kind != "Node" {
			continue
		}
		expected, retired := in.GetRetiredNodes()[item.Metadata.Name]
		if !retired {
			continue
		}
		if !kubeNodeName.MatchString(item.Metadata.Name) || item.Spec.ProviderID != expected || item.Metadata.UID == "" ||
			in.GetRetiredNodeUids()[item.Metadata.Name] != item.Metadata.UID ||
			item.Metadata.ResourceVersion == "" {
			return facts, errors.New("retired node identity changed after the approved cleanup task")
		}
		body, _ := json.Marshal(
			map[string]any{
				"apiVersion":    "v1",
				"kind":          "DeleteOptions",
				"preconditions": map[string]string{"uid": item.Metadata.UID, "resourceVersion": item.Metadata.ResourceVersion},
			},
		)
		// A raw DELETE carries server-enforced UID/resource-version preconditions.
		// Ordinary kubectl delete by name does not provide this guarantee.
		_, err = h.Commands.Run(
			ctx,
			body,
			"/usr/local/bin/k3s",
			"kubectl",
			"--kubeconfig=/etc/rancher/k3s/k3s.yaml",
			"delete",
			"--raw=/api/v1/nodes/"+url.PathEscape(item.Metadata.Name),
			"-f",
			"-",
		)
		if err != nil {
			return facts, errors.New("retired node deletion outcome requires inspection")
		}
	}
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for {
		current, err := h.objects(ctx, "nodes")
		if err != nil {
			return facts, err
		}
		left := false
		for _, node := range current {
			if in.GetRetiredNodes()[node.Metadata.Name] != "" {
				left = true
			}
		}
		if !left {
			facts.RetiredNodesCleared = true
			return facts, nil
		}
		select {
		case <-ctx.Done():
			return facts, ctx.Err()
		case <-ticker.C:
		}
	}
}

func (h LocalHost) ValidateApplications(ctx context.Context, in *pb.RecoveryInput) (Facts, error) {
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for {
		facts, err := h.readinessOnce(ctx, in)
		if err == nil {
			return facts, nil
		}
		select {
		case <-ctx.Done():
			return Facts{}, ctx.Err()
		case <-ticker.C:
		}
	}
}
func (h LocalHost) readinessOnce(ctx context.Context, in *pb.RecoveryInput) (Facts, error) {
	facts, err := h.Inspect(ctx, in, true)
	if err != nil {
		return facts, err
	}
	items, err := h.objects(ctx, "nodes,leases.coordination.k8s.io,pods,replicasets.apps,deployments.apps,daemonsets.apps,statefulsets.apps")
	if err != nil {
		return facts, err
	}
	if _, err = validateRecoveryObjects(items, in, time.Now()); err != nil {
		return facts, err
	}
	facts.ApplicationsReady = true
	return facts, nil
}

// podWorkload is the UID of the Deployment, StatefulSet, DaemonSet or other controller that runs the pod.
func podWorkload(pod recoveryObject, deployments map[string]string) string {
	for _, owner := range pod.Metadata.OwnerReferences {
		if owner.Controller == nil || !*owner.Controller {
			continue
		}
		if owner.Kind == "ReplicaSet" {
			return deployments[owner.UID]
		}
		return owner.UID
	}
	return ""
}

func validateRecoveryObjects(items []recoveryObject, in *pb.RecoveryInput, now time.Time) (Facts, error) {
	var facts Facts
	if len(in.GetExpectedNodes()) == 0 {
		return facts, ErrUnsafe
	}
	seen := map[string]bool{}
	nodeUIDs := map[string]string{}
	leases := map[string]recoveryObject{}
	minimum := time.Unix(in.GetRecoveryStartedUnix()+1, 0)
	parents := map[string]string{}
	readyPods := map[string]int64{}
	absentPods := map[string]int64{}
	if in.GetRecoveryStartedUnix() < 1 {
		return facts, ErrUnsafe
	}
	for _, item := range items {
		if item.Kind == "Lease" && item.Metadata.Namespace == "kube-node-lease" {
			if _, duplicate := leases[item.Metadata.Name]; duplicate {
				return facts, ErrUnsafe
			}
			leases[item.Metadata.Name] = item
		}
	}
	for _, item := range items {
		if item.Kind == "ReplicaSet" {
			for _, owner := range item.Metadata.OwnerReferences {
				if owner.Kind == "Deployment" && owner.Controller != nil && *owner.Controller {
					if parents[item.Metadata.UID] != "" {
						return facts, ErrUnsafe
					}
					parents[item.Metadata.UID] = owner.UID
				}
			}
		}
	}
	for _, item := range items {
		if item.Kind == "Pod" && in.GetAbsentNodes()[item.Spec.NodeName] != "" {
			if id := podWorkload(item, parents); id != "" {
				absentPods[id]++
			}
		}
	}
	for _, item := range items {
		if item.Kind != "Pod" || in.GetAbsentNodes()[item.Spec.NodeName] != "" || item.Status.Phase != "Running" || item.Metadata.DeletionTimestamp != nil || len(item.Status.ContainerStatuses) == 0 {
			continue
		}
		ready := true
		for _, container := range item.Status.ContainerStatuses {
			if !container.Ready || container.State.Running == nil ||
				(in.GetRestartedNodes()[item.Spec.NodeName] && container.State.Running.StartedAt.Before(minimum)) {
				ready = false
			}
		}
		if !ready {
			continue
		}
		owners := 0
		for _, owner := range item.Metadata.OwnerReferences {
			if owner.Controller == nil || !*owner.Controller {
				continue
			}
			owners++
			id := owner.UID
			if owner.Kind == "ReplicaSet" {
				id = parents[id]
			}
			if id != "" {
				readyPods[id]++
			}
		}
		if owners > 1 {
			return facts, ErrUnsafe
		}
	}
	dns, cni := false, false
	for _, item := range items {
		switch item.Kind {
		case "Node":
			if _, retired := in.GetRetiredNodes()[item.Metadata.Name]; retired {
				return facts, errors.New("fenced retired node record has not been reconciled")
			}
			if provider, absent := in.GetAbsentNodes()[item.Metadata.Name]; absent {
				if provider != item.Spec.ProviderID {
					return facts, errors.New("the Kubernetes node inventory differs from the approved machine set")
				}
				continue
			}
			expected, ok := in.GetExpectedNodes()[item.Metadata.Name]
			if !ok || expected != item.Spec.ProviderID || seen[item.Metadata.Name] {
				return facts, errors.New("the Kubernetes node inventory differs from the approved machine set")
			}
			ready := false
			for _, condition := range item.Status.Conditions {
				if condition.Type == "Ready" && condition.Status == "True" {
					ready = true
				}
			}
			if !ready {
				return facts, ErrUnsafe
			}
			seen[item.Metadata.Name] = true
			nodeUIDs[item.Metadata.Name] = item.Metadata.UID
		case "Lease":
			continue
		case "ReplicaSet":
			continue
		case "Pod":
			if item.Status.Phase == "Succeeded" || item.Status.Phase == "Failed" {
				continue
			}
			if item.Metadata.DeletionTimestamp != nil {
				continue
			}
			if in.GetRetiredNodes()[item.Spec.NodeName] != "" {
				return facts, ErrUnsafe
			}
			// Kubernetes may not be able to move a pod off a dead worker, for example when its volume is still attached
			// there. That is settled when the worker is replaced, after the recovery.
			if in.GetAbsentNodes()[item.Spec.NodeName] != "" || absentPods[podWorkload(item, parents)] > 0 {
				continue
			}
			if in.GetExpectedNodes()[item.Spec.NodeName] == "" || item.Status.Phase != "Running" || len(item.Status.ContainerStatuses) == 0 {
				return facts, ErrUnsafe
			}
			ready := false
			for _, condition := range item.Status.Conditions {
				if condition.Type == "Ready" && condition.Status == "True" {
					ready = true
				}
			}
			if !ready || len(item.Spec.Containers) == 0 || len(item.Spec.Containers) != len(item.Status.ContainerStatuses) {
				return facts, ErrUnsafe
			}
			names := map[string]bool{}
			for _, container := range item.Spec.Containers {
				if container.Name == "" || names[container.Name] {
					return facts, ErrUnsafe
				}
				names[container.Name] = true
			}
			for _, container := range item.Status.ContainerStatuses {
				if !names[container.Name] || !container.Ready || container.State.Running == nil {
					return facts, ErrUnsafe
				}
				delete(names, container.Name)
				if in.GetRestartedNodes()[item.Spec.NodeName] && container.State.Running.StartedAt.Before(minimum) {
					return facts, ErrUnsafe
				}
			}
		case "Deployment", "StatefulSet":
			desired := int64(1)
			if item.Spec.Replicas != nil {
				desired = *item.Spec.Replicas
			}
			isDNS := item.Kind == "Deployment" && item.Metadata.Namespace == "kube-system" && item.Metadata.Name == "coredns"
			if absentPods[item.Metadata.UID] > 0 {
				if isDNS && readyPods[item.Metadata.UID] > 0 {
					dns = true
				}
				continue
			}
			if item.Metadata.UID == "" || readyPods[item.Metadata.UID] < desired || item.Status.ObservedGeneration < item.Metadata.Generation ||
				item.Status.ReadyReplicas < desired {
				return facts, ErrUnsafe
			}
			if isDNS && desired > 0 {
				dns = true
			}
		case "DaemonSet":
			desired := item.Status.DesiredNumberScheduled - absentPods[item.Metadata.UID]
			if item.Metadata.UID == "" || readyPods[item.Metadata.UID] < desired ||
				item.Status.ObservedGeneration < item.Metadata.Generation ||
				item.Status.NumberReady < desired {
				return facts, ErrUnsafe
			}
			if item.Metadata.Namespace == "kube-system" && item.Metadata.Name == "cilium" && readyPods[item.Metadata.UID] > 0 {
				cni = true
			}
		default:
			return facts, ErrUnsafe
		}
	}
	for name, uid := range nodeUIDs {
		lease, ok := leases[name]
		if !ok || uid == "" || lease.Spec.RenewTime == nil || lease.Spec.RenewTime.Before(minimum) || lease.Spec.RenewTime.After(now.Add(5*time.Second)) ||
			now.Sub(*lease.Spec.RenewTime) > 40*time.Second ||
			lease.Spec.HolderIdentity != name {
			return facts, ErrUnsafe
		}
		owned := false
		for _, owner := range lease.Metadata.OwnerReferences {
			if owner.UID == uid && owner.Kind == "Node" && owner.Name == name {
				owned = true
			}
		}
		if !owned {
			return facts, ErrUnsafe
		}
	}
	if len(seen) != len(in.GetExpectedNodes()) || !dns || !cni {
		return facts, ErrUnsafe
	}
	facts.ApplicationsReady = true
	return facts, nil
}
