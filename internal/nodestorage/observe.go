package nodestorage

import (
	"context"
	"fmt"
	"strings"

	"github.com/brimblehq/anarchy/internal/nodepb"
)

type workload struct {
	Kind     string
	Metadata struct {
		Name       string
		Generation int64
		Labels     map[string]string
	}
	Spec struct {
		Replicas int
		Template struct {
			Metadata struct{ Annotations map[string]string }
			Spec     struct {
				Containers []struct{ Name, Image string }
			}
		}
	}
	Status struct {
		ObservedGeneration int64 `json:"observedGeneration"`
		Desired            int   `json:"desiredNumberScheduled"`
		Updated            int   `json:"updatedNumberScheduled"`
		Ready              int   `json:"numberReady"`
		UpdatedReplicas    int
		AvailableReplicas  int
		Replicas           int
	}
}

func (w workload) ready(hash string, images map[string]string, names map[string]string) bool {
	if w.Metadata.Generation < 1 || w.Status.ObservedGeneration < w.Metadata.Generation || w.Spec.Template.Metadata.Annotations["brimble.app/storage-config"] != hash {
		return false
	}
	if len(w.Spec.Template.Spec.Containers) != len(names) {
		return false
	}
	seen := map[string]bool{}
	for _, container := range w.Spec.Template.Spec.Containers {
		component := names[container.Name]
		if component == "" || seen[container.Name] || container.Image != images[component] {
			return false
		}
		seen[container.Name] = true
	}
	if w.Kind == "DaemonSet" {
		return w.Status.Desired > 0 && w.Status.Updated == w.Status.Desired && w.Status.Ready == w.Status.Desired
	}
	return w.Kind == "Deployment" && w.Spec.Replicas > 0 && w.Status.UpdatedReplicas == w.Spec.Replicas && w.Status.AvailableReplicas == w.Spec.Replicas && w.Status.Replicas == w.Spec.Replicas
}

var controllerContainers = map[string]string{"driver": "storage-controller", "provisioner": "storage-provisioner", "attacher": "storage-attacher", "resizer": "storage-resizer"}
var nodeContainers = map[string]string{"driver": "storage-node", "registrar": "storage-registrar", "liveness": "storage-liveness"}

func (m Manager) Observe(ctx context.Context, plan *nodepb.InstallPlan) ([]*nodepb.ComponentStatus, error) {
	images, err := validate(plan)
	if err != nil {
		return nil, err
	}
	if m.Kubectl == nil {
		return nil, fmt.Errorf("storage kubectl is required")
	}
	hash, err := checksum(plan)
	if err != nil {
		return nil, err
	}
	var workloads struct{ Items []workload }
	if err := m.read(ctx, &workloads, "get", "deployments,daemonsets", "-n", Namespace, "-l", "app.kubernetes.io/instance="+Release, "-o", "json"); err != nil {
		return nil, err
	}
	controllerReady, nodeReady := false, false
	expectedController := map[string]string{}
	for name, component := range controllerContainers {
		expectedController[name] = component
	}
	if plan.GetStorage().GetSnapshotsEnabled() {
		expectedController["snapshotter"] = "storage-snapshotter"
	}
	snapshotReady := !plan.GetStorage().GetSnapshotsEnabled()
	for _, w := range workloads.Items {
		if w.Metadata.Name == Release+"-snapshot-controller" && w.Metadata.Labels["brimble.app/cluster"] == plan.GetClusterId() {
			snapshotReady = w.ready(hash, images, map[string]string{"snapshot-controller": "storage-snapshot-controller"})
		}
		if w.Metadata.Labels["brimble.app/cluster"] != plan.GetClusterId() {
			continue
		}
		if w.Metadata.Name == Release+"-controller" {
			controllerReady = w.ready(hash, images, expectedController)
		}
		if w.Metadata.Name == Release+"-node" {
			nodeReady = w.ready(hash, images, nodeContainers)
		}
	}
	if plan.GetStorage().GetSnapshotsEnabled() {
		classReady, err := m.snapshotClassReady(ctx, plan)
		if err != nil {
			return nil, err
		}
		snapshotReady = snapshotReady && classReady
	}
	classReady, err := m.classReady(ctx, plan)
	if err != nil {
		return nil, err
	}
	driverReady, err := m.driverReady(ctx, plan)
	if err != nil {
		return nil, err
	}
	identitiesReady, err := m.identitiesReady(ctx, plan)
	if err != nil {
		return nil, err
	}
	results := make([]*nodepb.ComponentStatus, 0, len(plan.GetComponents()))
	for _, component := range plan.GetComponents() {
		ready := controllerReady
		if component.GetName() == "storage-node" || component.GetName() == "storage-registrar" || component.GetName() == "storage-liveness" {
			ready = nodeReady
		}
		ready = ready && classReady && driverReady && identitiesReady && snapshotReady
		detail := "waiting for pinned storage workloads, default class and node identities"
		if ready {
			detail = "managed storage ready"
			if plan.GetStorage().GetResizeEnabled() {
				detail += "; PVC expansion enabled"
			}
		}
		results = append(results, &nodepb.ComponentStatus{Name: component.GetName(), Version: component.GetVersion(), Image: component.GetImage(), Ready: ready, Detail: detail})
	}
	return results, nil
}

func (m Manager) classReady(ctx context.Context, plan *nodepb.InstallPlan) (bool, error) {
	var list struct {
		Items []struct {
			Metadata struct {
				Name                string
				Labels, Annotations map[string]string
			}
			Provisioner          string
			AllowVolumeExpansion bool
			VolumeBindingMode    string
			Parameters           map[string]string
		}
	}
	if err := m.read(ctx, &list, "get", "storageclasses", "-o", "json"); err != nil {
		return false, err
	}
	for _, class := range list.Items {
		if class.Metadata.Name != plan.GetStorage().GetStorageClass() {
			continue
		}
		if class.Provisioner != plan.GetStorage().GetDriver() || class.AllowVolumeExpansion != plan.GetStorage().GetResizeEnabled() || class.VolumeBindingMode != "WaitForFirstConsumer" || class.Metadata.Labels["brimble.app/cluster"] != plan.GetClusterId() || class.Metadata.Annotations["storageclass.kubernetes.io/is-default-class"] != "true" {
			return false, nil
		}
		for _, operation := range []string{"provisioner", "controller-publish", "controller-expand"} {
			if class.Parameters["csi.storage.k8s.io/"+operation+"-secret-name"] != ClassSecret || class.Parameters["csi.storage.k8s.io/"+operation+"-secret-namespace"] != Namespace {
				return false, nil
			}
		}
		for key, value := range plan.GetStorage().GetParameters() {
			if class.Parameters[key] != value {
				return false, nil
			}
		}
		return true, nil
	}
	return false, nil
}

func (m Manager) identitiesReady(ctx context.Context, plan *nodepb.InstallPlan) (bool, error) {
	var nodes struct {
		Items []struct {
			Metadata struct{ Name string }
			Spec     struct{ ProviderID string }
			Status   struct {
				Conditions []struct{ Type, Status string }
			}
		}
	}
	if err := m.read(ctx, &nodes, "get", "nodes", "-o", "json"); err != nil {
		return false, err
	}
	var drivers struct {
		Items []struct {
			Metadata struct{ Name string }
			Spec     struct {
				Drivers []struct{ Name, NodeID string }
			}
		}
	}
	if err := m.read(ctx, &drivers, "get", "csinodes", "-o", "json"); err != nil {
		return false, err
	}
	ids := map[string]string{}
	for _, node := range drivers.Items {
		for _, driver := range node.Spec.Drivers {
			if driver.Name == plan.GetStorage().GetDriver() {
				ids[node.Metadata.Name] = driver.NodeID
			}
		}
	}
	if len(nodes.Items) == 0 {
		return false, nil
	}
	for _, node := range nodes.Items {
		_, nativeID, ok := strings.Cut(node.Spec.ProviderID, "://")
		if !ok || nativeID == "" || ids[node.Metadata.Name] != nativeID {
			return false, nil
		}
		ready := false
		for _, condition := range node.Status.Conditions {
			if condition.Type == "Ready" && condition.Status == "True" {
				ready = true
			}
		}
		if !ready {
			return false, nil
		}
	}
	return true, nil
}

func (m Manager) driverReady(ctx context.Context, plan *nodepb.InstallPlan) (bool, error) {
	var list struct {
		Items []struct {
			Metadata struct {
				Name   string
				Labels map[string]string
			}
			Spec struct {
				FSGroupPolicy  string
				AttachRequired bool
				PodInfoOnMount bool
			}
		}
	}
	if err := m.read(ctx, &list, "get", "csidrivers", "-o", "json"); err != nil {
		return false, err
	}
	for _, driver := range list.Items {
		if driver.Metadata.Name == plan.GetStorage().GetDriver() {
			return driver.Metadata.Labels["brimble.app/cluster"] == plan.GetClusterId() && driver.Spec.FSGroupPolicy == "File" && driver.Spec.AttachRequired && !driver.Spec.PodInfoOnMount, nil
		}
	}
	return false, nil
}
