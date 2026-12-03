package nodestorage

import (
	"context"
	"embed"
	"fmt"

	"github.com/brimblehq/anarchy/internal/nodepb"
)

// These are the unmodified external-snapshotter v8.0.1 CRDs; sources.json records provenance.
//
//go:embed crds/*.yaml
var snapshotDefinitions embed.FS

func (m Manager) installSnapshotDefinitions(ctx context.Context) error {
	var definitions struct {
		Items []struct {
			Metadata struct{ Name string }
			Spec     struct {
				Versions []struct {
					Name   string
					Served bool
				}
			}
		}
	}
	if err := m.read(ctx, &definitions, "get", "customresourcedefinitions", "-o", "json"); err != nil {
		return err
	}
	existing := map[string]bool{}
	for _, definition := range definitions.Items {
		compatible := false
		for _, version := range definition.Spec.Versions {
			compatible = compatible || version.Name == "v1" && version.Served
		}
		existing[definition.Metadata.Name] = compatible
	}
	for _, name := range []string{"volumesnapshotclasses", "volumesnapshotcontents", "volumesnapshots"} {
		fullName := name + ".snapshot.storage.k8s.io"
		if compatible, found := existing[fullName]; found {
			if !compatible {
				return fmt.Errorf("snapshot definition %s must serve v1; operator upgrade required", name)
			}
		} else {
			manifest, err := snapshotDefinitions.ReadFile("crds/" + name + ".yaml")
			if err != nil {
				return err
			}
			if _, err := m.Kubectl.Run(ctx, manifest, "apply", "--server-side", "--field-manager=brimble-storage", "-f", "-"); err != nil {
				return fmt.Errorf("apply snapshot definition %s: %w", name, err)
			}
		}
		if _, err := m.Kubectl.Run(ctx, nil, "wait", "--for=condition=Established", "--timeout=60s", "crd/"+fullName); err != nil {
			return fmt.Errorf("snapshot definition %s is not established: %w", name, err)
		}
	}
	return nil
}

func snapshotResources(plan *nodepb.InstallPlan, images map[string]string, hash string) []object {
	clusterID := plan.GetClusterId()
	class := metadata(plan.GetStorage().GetStorageClass(), clusterID, false)
	class["annotations"] = map[string]string{"snapshot.storage.kubernetes.io/is-default-class": "true"}
	parameters := map[string]string{
		"csi.storage.k8s.io/snapshotter-secret-name":      ClassSecret,
		"csi.storage.k8s.io/snapshotter-secret-namespace": Namespace,
	}
	t := template(plan, "controller", hash, []object{container("snapshot-controller", images["storage-snapshot-controller"], []string{"--leader-election=true", "--leader-election-namespace=" + Namespace}, nil)}, nil)
	podLabels := t["metadata"].(object)["labels"].(map[string]string)
	podLabels["app.kubernetes.io/component"] = "snapshot-controller"
	t["spec"].(object)["nodeSelector"] = map[string]string{"node-role.kubernetes.io/control-plane": "true"}
	return []object{
		{"apiVersion": "snapshot.storage.k8s.io/v1", "kind": "VolumeSnapshotClass", "metadata": class, "driver": plan.GetStorage().GetDriver(), "deletionPolicy": "Delete", "parameters": parameters},
		{"apiVersion": "apps/v1", "kind": "Deployment", "metadata": metadata(Release+"-snapshot-controller", clusterID, true), "spec": object{"replicas": 2, "selector": object{"matchLabels": object{"app.kubernetes.io/instance": Release, "app.kubernetes.io/component": "snapshot-controller"}}, "template": t}},
	}
}

func (m Manager) checkSnapshotDefault(ctx context.Context, plan *nodepb.InstallPlan) error {
	var list struct {
		Items []struct {
			Metadata struct {
				Name                string
				Labels, Annotations map[string]string
			}
			Driver string
		}
	}
	if err := m.read(ctx, &list, "get", "volumesnapshotclasses", "-o", "json"); err != nil {
		return err
	}
	for _, class := range list.Items {
		if class.Metadata.Name == plan.GetStorage().GetStorageClass() && class.Metadata.Labels["brimble.app/cluster"] != plan.GetClusterId() {
			return fmt.Errorf("the requested VolumeSnapshotClass is not owned by this cluster")
		}
		if class.Driver == plan.GetStorage().GetDriver() && class.Metadata.Name != plan.GetStorage().GetStorageClass() && class.Metadata.Annotations["snapshot.storage.kubernetes.io/is-default-class"] == "true" {
			return fmt.Errorf("another default VolumeSnapshotClass exists for this driver")
		}
	}
	return nil
}

func (m Manager) snapshotClassReady(ctx context.Context, plan *nodepb.InstallPlan) (bool, error) {
	var list struct {
		Items []struct {
			Metadata struct {
				Name                string
				Labels, Annotations map[string]string
			}
			Driver, DeletionPolicy string
			Parameters             map[string]string
		}
	}
	if err := m.read(ctx, &list, "get", "volumesnapshotclasses", "-o", "json"); err != nil {
		return false, err
	}
	ready := false
	for _, class := range list.Items {
		if class.Metadata.Annotations["snapshot.storage.kubernetes.io/is-default-class"] == "true" && class.Driver == plan.GetStorage().GetDriver() && class.Metadata.Name != plan.GetStorage().GetStorageClass() {
			return false, nil
		}
		if class.Metadata.Name == plan.GetStorage().GetStorageClass() {
			ready = class.Driver == plan.GetStorage().GetDriver() && class.DeletionPolicy == "Delete" && class.Metadata.Labels["brimble.app/cluster"] == plan.GetClusterId() && class.Metadata.Annotations["snapshot.storage.kubernetes.io/is-default-class"] == "true" && class.Parameters["csi.storage.k8s.io/snapshotter-secret-name"] == ClassSecret && class.Parameters["csi.storage.k8s.io/snapshotter-secret-namespace"] == Namespace
		}
	}
	return ready, nil
}
