package nodestorage

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/brimblehq/anarchy/internal/nodeinstall"
	"github.com/brimblehq/anarchy/internal/nodepb"
)

func storagePlan() *nodepb.InstallPlan {
	p := &nodepb.InstallPlan{
		Phase:     "components",
		ClusterId: "cluster-a",
		Storage: &nodepb.StorageConfig{
			Driver:       "block.csi.brimble.app",
			StorageClass: "brimble-block",
			SecretData: map[string]string{
				"NOBUS_API_KEY":           "private-test-key-never-in-chart",
				"NOBUS_API_URL":           "https://cloud-api.nobus.io",
				"NOBUS_PROJECT_ID":        "project-a",
				"NOBUS_AVAILABILITY_ZONE": "ng1",
			},
			Parameters: map[string]string{"project_id": "project-a", "availability_zone": "ng1"},
		},
	}
	p.Storage.ResizeEnabled = true
	p.Storage.NodeSecretData = map[string]string{}
	for key, value := range p.Storage.SecretData {
		p.Storage.NodeSecretData[key] = value
	}
	p.Storage.NodeSecretData["NOBUS_API_KEY"] = "node-broker-token-with-no-cloud-rights"
	// Synthetic fixture only; the production limit must come from Nobus.
	p.Storage.NodeSecretData["NOBUS_MAX_VOLUMES_PER_NODE"] = "32"
	for _, name := range componentNames {
		p.Components = append(
			p.Components,
			&nodepb.Component{Name: name, Version: "0.1.0", Image: "ghcr.io/example/" + name + ":v0.1.0@sha256:" + strings.Repeat("a", 64)},
		)
	}
	return p
}

type kube struct {
	resources   []object
	definitions []object
	providerID  string
	applyErr    bool
	reads       int
	queries     []string
	applied     [][]byte
}

func fixture(t *testing.T, plan *nodepb.InstallPlan) *kube {
	t.Helper()
	resources, err := Resources(plan)
	if err != nil {
		t.Fatal(err)
	}
	items := resources["items"].([]object)
	for _, item := range items {
		kind := item["kind"]
		if kind != "Deployment" && kind != "DaemonSet" {
			continue
		}
		item["metadata"].(object)["generation"] = 2
		item["status"] = object{
			"observedGeneration":     2,
			"desiredNumberScheduled": 1,
			"updatedNumberScheduled": 1,
			"numberReady":            1,
			"updatedReplicas":        2,
			"availableReplicas":      2,
			"replicas":               2,
		}
	}
	return &kube{resources: items, providerID: "brimble://vm-a"}
}

func (k *kube) Run(_ context.Context, data []byte, args ...string) ([]byte, error) {
	if args[0] == "wait" {
		return []byte(`{}`), nil
	}
	if args[0] == "apply" {
		if k.applyErr && strings.Contains(string(data), `"kind":"Secret"`) {
			return nil, errors.New("API rejected private-test-key-never-in-chart")
		}
		k.applied = append(k.applied, data)
		return []byte(`{}`), nil
	}
	k.reads++
	k.queries = append(k.queries, strings.Join(args, " "))
	var items []object
	switch args[1] {
	case "deployments,daemonsets":
		for _, item := range k.resources {
			if item["kind"] == "Deployment" || item["kind"] == "DaemonSet" {
				items = append(items, item)
			}
		}
	case "csidrivers":
		for _, item := range k.resources {
			if item["kind"] == "CSIDriver" {
				items = append(items, item)
			}
		}
	case "customresourcedefinitions":
		items = k.definitions
	case "volumesnapshotclasses":
		for _, item := range k.resources {
			if item["kind"] == "VolumeSnapshotClass" {
				items = append(items, item)
			}
		}
	case "storageclasses":
		for _, item := range k.resources {
			if item["kind"] == "StorageClass" {
				items = append(items, item)
			}
		}
	case "nodes":
		items = []object{
			{
				"metadata": object{"name": "node-a"},
				"spec":     object{"providerID": k.providerID},
				"status":   object{"conditions": []object{{"type": "Ready", "status": "True"}}},
			},
		}
	case "csinodes":
		items = []object{{"metadata": object{"name": "node-a"}, "spec": object{"drivers": []object{{"name": "block.csi.brimble.app", "nodeID": "vm-a"}}}}}
	default:
		return nil, errors.New("unexpected kubectl request")
	}
	return json.Marshal(object{"items": items})
}

func TestManagedInstallAndResizeWiring(t *testing.T) {
	p := storagePlan()
	k := fixture(t, p)
	results, err := (Manager{Kubectl: k}).Apply(context.Background(), p)
	if err != nil || len(results) != 7 {
		t.Fatalf("install: %v", err)
	}
	for _, result := range results {
		if !result.Ready {
			t.Fatalf("component not ready: %s", result.Name)
		}
	}
	if len(k.applied) != 2 {
		t.Fatal("credentials and chart were not applied separately")
	}
	if !strings.Contains(string(k.applied[0]), base64.StdEncoding.EncodeToString([]byte(p.Storage.SecretData["NOBUS_API_KEY"]))) ||
		strings.Contains(string(k.applied[1]), p.Storage.SecretData["NOBUS_API_KEY"]) {
		t.Fatal("credential leaked into Helm values")
	}
	resources, err := Resources(p)
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(resources)
	if err != nil {
		t.Fatal(err)
	}
	for _, required := range []string{`"allowVolumeExpansion":true`, `"name":"resizer"`, `"--leader-election=true"`, `/run/cloud-init/instance-data.json`, `"readOnly":true`} {
		if !strings.Contains(string(encoded), strings.Trim(required, "\"")) {
			t.Fatalf("missing resize/identity deployment setting %s", required)
		}
	}
	archive, err := chartArchive()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := nodeinstall.ChartMetadata(archive, Release, ChartVersion); err != nil {
		t.Fatal(err)
	}
}

func TestReadinessRefusesIdentityPinAndResizeDrift(t *testing.T) {
	for _, scenario := range []string{"identity", "image", "resizing", "generation", "fsGroup"} {
		t.Run(scenario, func(t *testing.T) {
			p := storagePlan()
			k := fixture(t, p)
			switch scenario {
			case "fsGroup":
				for _, item := range k.resources {
					if item["kind"] == "CSIDriver" {
						item["spec"].(object)["fsGroupPolicy"] = "None"
					}
				}
			case "identity":
				k.providerID = "brimble://another-vm"
			case "image":
				for _, item := range k.resources {
					if item["kind"] == "Deployment" {
						item["spec"].(object)["template"].(object)["spec"].(object)["containers"].([]object)[0]["image"] = "driver:latest"
					}
				}
			case "resizing":
				for _, item := range k.resources {
					if item["kind"] == "StorageClass" {
						item["allowVolumeExpansion"] = false
					}
				}
			case "generation":
				for _, item := range k.resources {
					if item["kind"] == "DaemonSet" {
						item["status"].(object)["observedGeneration"] = 1
					}
				}
			}
			results, err := (Manager{Kubectl: k}).Observe(context.Background(), p)
			if err != nil {
				t.Fatal(err)
			}
			allReady := true
			for _, result := range results {
				allReady = allReady && result.Ready
			}
			if allReady {
				t.Fatal("drift reported ready")
			}
		})
	}
}

func TestRejectsUnsafePlanBeforeMutationAndRedactsSecrets(t *testing.T) {
	for _, scenario := range []string{"byo", "pin", "missing", "secret-ref", "version", "driver-version", "endpoint", "project"} {
		t.Run(scenario, func(t *testing.T) {
			p := storagePlan()
			k := fixture(t, p)
			switch scenario {
			case "endpoint":
				p.Storage.SecretData["NOBUS_API_URL"] = "http://cloud-api.nobus.io"
			case "project":
				p.Storage.Parameters["project_id"] = "another-project"
			case "version":
				p.Components[0].Version = "0.2.0"
			case "driver-version":
				p.Components[1].Version = "0.2.0"
				p.Components[1].Image = strings.ReplaceAll(p.Components[1].Image, "v0.1.0", "v0.2.0")
			case "byo":
				p.BringYourOwn = true
			case "pin":
				p.Components[0].Image = "driver:latest-controller"
			case "missing":
				p.Components = p.Components[:1]
			case "secret-ref":
				p.Storage.Parameters["csi.storage.k8s.io/controller-expand-secret-name"] = "other-key"
			}
			if _, err := (Manager{Kubectl: k}).Apply(context.Background(), p); err == nil {
				t.Fatal("unsafe plan accepted")
			}
			if len(k.applied) != 0 || k.reads != 0 {
				t.Fatal("invalid plan reached Kubernetes")
			}
		})
	}
	p := storagePlan()
	k := fixture(t, p)
	k.applyErr = true
	_, err := (Manager{Kubectl: k}).Apply(context.Background(), p)
	if err == nil || strings.Contains(err.Error(), "private-test-key") {
		t.Fatalf("unredacted Secret error: %v", err)
	}
}
