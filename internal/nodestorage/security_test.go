package nodestorage

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/brimblehq/anarchy/internal/nodepb"
)

func TestNodeCredentialAndRBACSeparation(t *testing.T) {
	p := storagePlan()
	manifest, err := Resources(p)
	if err != nil {
		t.Fatal(err)
	}
	items := manifest["items"].([]object)
	for _, item := range items {
		switch item["kind"] {
		case "ClusterRoleBinding":
			for _, subject := range item["subjects"].([]object) {
				if subject["name"] != Release+"-controller" {
					t.Fatal("node or shared identity received controller permissions")
				}
			}
		case "DaemonSet":
			spec := item["spec"].(object)["template"].(object)["spec"].(object)
			if spec["serviceAccountName"] != Release+"-node" || spec["automountServiceAccountToken"] != false {
				t.Fatal("privileged node has Kubernetes API access")
			}
			driver := spec["containers"].([]object)[0]
			ref := driver["envFrom"].([]object)[0]["secretRef"].(object)
			if ref["name"] != ClassSecret+"-node" {
				t.Fatal("node receives controller credential")
			}
		}
	}
	data, err := baseResources(p)
	if err != nil {
		t.Fatal(err)
	}
	var base struct {
		Items []struct {
			Metadata struct{ Name string }
			Data     map[string]string
		}
	}
	if err := json.Unmarshal(data, &base); err != nil {
		t.Fatal(err)
	}
	if len(base.Items) != 3 || base.Items[1].Metadata.Name != ClassSecret+"-node" ||
		base.Items[1].Data["NOBUS_API_KEY"] == base.Items[2].Data["NOBUS_API_KEY"] {
		t.Fatal("credential separation lost")
	}
	for _, resource := range []string{"pods", "persistentvolumeclaims", "persistentvolumeclaims/status", "volumesnapshots", "volumesnapshots/status", "volumesnapshotcontents", "volumesnapshotcontents/status", "volumesnapshotclasses"} {
		for _, verb := range []string{"get", "list", "watch"} {
			if strings.HasSuffix(resource, "/status") {
				verb = "patch"
			}
			if !permits(resource, verb) {
				t.Fatalf("missing sidecar permission %s %s", verb, resource)
			}
		}
	}
}

func permits(resource, verb string) bool {
	for _, rule := range rules() {
		found := false
		for _, name := range rule["resources"].([]string) {
			found = found || name == resource
		}
		if !found {
			continue
		}
		for _, allowed := range rule["verbs"].([]string) {
			if allowed == verb {
				return true
			}
		}
	}
	return false
}

func snapshotPlan() *nodepb.InstallPlan {
	p := storagePlan()
	p.Storage.SnapshotsEnabled = true
	for _, name := range []string{"storage-snapshotter", "storage-snapshot-controller"} {
		p.Components = append(
			p.Components,
			&nodepb.Component{Name: name, Version: "8.0.1", Image: "registry.k8s.io/sig-storage/" + name + ":v8.0.1@sha256:" + strings.Repeat("a", 64)},
		)
	}
	return p
}

func TestSnapshotStackAndReadiness(t *testing.T) {
	p := snapshotPlan()
	k := fixture(t, p)
	results, err := (Manager{Kubectl: k}).Apply(context.Background(), p)
	if err != nil {
		t.Fatal(err)
	}
	if len(results) != 9 {
		t.Fatal("snapshot components not observed")
	}
	for _, r := range results {
		if !r.Ready {
			t.Fatalf("not ready: %s", r.Name)
		}
	}
	for _, item := range k.resources {
		if item["kind"] == "VolumeSnapshotClass" {
			item["driver"] = "another.driver"
		}
	}
	results, err = (Manager{Kubectl: k}).Observe(context.Background(), p)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range results {
		if r.Ready {
			t.Fatal("snapshot class drift reported ready")
		}
	}
}

func TestBrokenDriverCapabilitiesStayDisabled(t *testing.T) {
	p := storagePlan()
	p.Storage.ResizeEnabled = false
	resources, err := Resources(p)
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range resources["items"].([]object) {
		if item["kind"] == "StorageClass" && item["allowVolumeExpansion"] != false {
			t.Fatal("resize advertised without validated capability")
		}
		if item["kind"] == "VolumeSnapshotClass" {
			t.Fatal("snapshot workflow advertised without validated capability")
		}
	}
}

func TestSnapshotInstallRefusesForeignClass(t *testing.T) {
	p := snapshotPlan()
	k := fixture(t, p)
	for _, item := range k.resources {
		if item["kind"] == "VolumeSnapshotClass" {
			item["metadata"].(object)["labels"].(map[string]string)["brimble.app/cluster"] = "another-owner"
		}
	}
	if _, err := (Manager{Kubectl: k}).Apply(context.Background(), p); err == nil {
		t.Fatal("foreign snapshot class was overwritten")
	}
	if len(k.applied) != 3 {
		t.Fatal("workloads or credentials changed before ownership check")
	}
}

func TestFSGroupAndOperationTimeouts(t *testing.T) {
	resources, err := Resources(storagePlan())
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range resources["items"].([]object) {
		if item["kind"] == "CSIDriver" && item["spec"].(object)["fsGroupPolicy"] != "File" {
			t.Fatal("pod fsGroup changes disabled")
		}
		if item["kind"] == "Deployment" {
			containers := item["spec"].(object)["template"].(object)["spec"].(object)["containers"].([]object)
			for _, container := range containers[1:] {
				if container["name"] == "liveness" {
					continue
				}
				found := false
				for _, arg := range container["args"].([]string) {
					found = found || arg == "--timeout=5m"
				}
				if !found {
					t.Fatalf("short default timeout for %s", container["name"])
				}
			}
		}
	}
}
func TestDisabledSnapshotsDoNotTouchDefinitions(t *testing.T) {
	p := storagePlan()
	k := fixture(t, p)
	if _, err := (Manager{Kubectl: k}).Apply(context.Background(), p); err != nil {
		t.Fatal(err)
	}
	if len(k.applied) != 2 {
		t.Fatal("snapshot CRDs installed while disabled")
	}
	for _, query := range k.queries {
		if strings.Contains(query, "customresourcedefinitions") || strings.Contains(query, "volumesnapshot") {
			t.Fatal("snapshot API touched while disabled")
		}
	}
}
func TestExistingSnapshotDefinitionsArePreserved(t *testing.T) {
	for _, compatible := range []bool{true, false} {
		p := snapshotPlan()
		k := fixture(t, p)
		for _, name := range []string{"volumesnapshotclasses", "volumesnapshotcontents", "volumesnapshots"} {
			k.definitions = append(
				k.definitions,
				object{
					"metadata": object{"name": name + ".snapshot.storage.k8s.io"},
					"spec":     object{"versions": []object{{"name": "v1", "served": compatible}}},
				},
			)
		}
		_, err := (Manager{Kubectl: k}).Apply(context.Background(), p)
		if compatible {
			if err != nil || len(k.applied) != 2 {
				t.Fatalf("compatible definitions replaced: %v", err)
			}
		} else if err == nil || len(k.applied) != 0 {
			t.Fatal("incompatible definitions were changed")
		}
	}
}
