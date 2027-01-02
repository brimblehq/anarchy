package nodestorage

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/brimblehq/anarchy/internal/nodeinstall"
	"github.com/brimblehq/anarchy/internal/nodepb"
)

func TestWorkloadsProbeLivenessAndDoNotGrantSidecarsSecrets(t *testing.T) {
	plan := snapshotPlan()
	manifest, err := Resources(plan)
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range manifest["items"].([]object) {
		if item["kind"] == "StorageClass" || item["kind"] == "VolumeSnapshotClass" {
			for key := range item["parameters"].(map[string]string) {
				if len(key) >= 19 && key[:19] == "csi.storage.k8s.io/" {
					t.Fatal("sidecar receives an unused secret")
				}
			}
		}
		if item["kind"] != "DaemonSet" && (item["kind"] != "Deployment" || item["metadata"].(object)["name"] != Release+"-controller") {
			continue
		}
		containers := item["spec"].(object)["template"].(object)["spec"].(object)["containers"].([]object)
		if containers[0]["livenessProbe"].(object)["httpGet"].(object)["path"] != "/healthz" {
			t.Fatal("missing driver health probe")
		}
		found := false
		for _, c := range containers[1:] {
			if c["envFrom"] != nil {
				t.Fatal("sidecar received credentials")
			}
			if c["name"] == "liveness" {
				found = c["ports"].([]object)[0]["containerPort"] == 9808
			}
		}
		if !found {
			t.Fatal("probe has no listening sidecar")
		}
	}
	if permits("secrets", "get") {
		t.Fatal("sidecars can still read credentials")
	}
}

func TestPublicChecksumDoesNotDependOnTokens(t *testing.T) {
	p := storagePlan()
	first, err := checksum(p)
	if err != nil {
		t.Fatal(err)
	}
	p.Storage.SecretData["NOBUS_API_KEY"] = "new-controller-token"
	p.Storage.NodeSecretData["NOBUS_API_KEY"] = "new-node-token"
	second, err := checksum(p)
	if err != nil || first != second {
		t.Fatalf("private tokens affect a public annotation: %v", err)
	}
	p.Storage.ResizeEnabled = !p.Storage.ResizeEnabled
	third, err := checksum(p)
	if err != nil || third == second {
		t.Fatalf("public configuration change did not update checksum: %v", err)
	}
}

func TestAttachmentLimitMustBeConfiguredAndReachNode(t *testing.T) {
	for _, limit := range []string{"", "0", "-1", "many"} {
		p := storagePlan()
		p.Storage.NodeSecretData["NOBUS_MAX_VOLUMES_PER_NODE"] = limit
		if _, err := Resources(p); err == nil {
			t.Fatalf("accepted unknown limit %q", limit)
		}
	}
	p := storagePlan()
	settings := driverEnvironment(p, p.Storage.NodeSecretData)
	if settings["NOBUS_MAX_VOLUMES_PER_NODE"] != base64.StdEncoding.EncodeToString([]byte("32")) ||
		settings["NOBUS_DRIVER_NAME"] != base64.StdEncoding.EncodeToString([]byte(p.Storage.Driver)) {
		t.Fatal("the attachment limit or driver name never reaches the node driver")
	}
	resources, err := Resources(p)
	if err != nil {
		t.Fatal(err)
	}
	public, err := json.Marshal(resources)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(strings.ToLower(string(public)), "nobus") {
		t.Fatal("resources customers can read name the provider")
	}
}

// identityMount returns the machine's file the node driver gets, and where the driver sees it.
func identityMount(t *testing.T, plan *nodepb.InstallPlan) (source, target string) {
	t.Helper()
	manifest, err := Resources(plan)
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range manifest["items"].([]object) {
		if item["kind"] != "DaemonSet" {
			continue
		}
		spec := item["spec"].(object)["template"].(object)["spec"].(object)
		for _, volume := range spec["volumes"].([]object) {
			if volume["name"] == "identity" {
				if volume["hostPath"].(object)["type"] != "File" {
					t.Fatal("a missing identity file would become a directory")
				}
				source = volume["hostPath"].(object)["path"].(string)
			}
		}
		for _, mount := range spec["containers"].([]object)[0]["volumeMounts"].([]object) {
			if mount["name"] == "identity" {
				target = mount["mountPath"].(string)
			}
		}
	}
	return source, target
}

func TestProviderIdentityReplacesTheCloudInitFile(t *testing.T) {
	const cloudInit = "/run/cloud-init/instance-data.json"
	p := storagePlan()
	if source, target := identityMount(t, p); source != cloudInit || target != cloudInit {
		t.Fatalf("existing clusters mount %s at %s", source, target)
	}
	p.Storage.ProviderIdentity = true
	if source, target := identityMount(t, p); source != nodeinstall.MachineIdentityPath || target != cloudInit {
		t.Fatalf("provider identity mounts %s at %s", source, target)
	}
}

// The hash is on the driver's pods: one more key in it would restart the driver on every existing cluster.
func TestChecksumIsUnchangedWithoutProviderIdentity(t *testing.T) {
	p := storagePlan()
	before, err := json.Marshal(object{
		"chartVersion":      ChartVersion,
		"driver":            p.Storage.Driver,
		"storageClass":      p.Storage.StorageClass,
		"parameters":        p.Storage.Parameters,
		"maxVolumesPerNode": "32",
		"resize":            true,
		"snapshots":         false,
		"components":        p.Components,
	})
	if err != nil {
		t.Fatal(err)
	}
	hash, err := checksum(p)
	if err != nil || hash != fmt.Sprintf("%x", sha256.Sum256(before)) {
		t.Fatalf("checksum of an existing cluster changed: %v", err)
	}
	p.Storage.ProviderIdentity = true
	changed, err := checksum(p)
	if err != nil || changed == hash {
		t.Fatalf("provider identity does not restart the driver: %v", err)
	}
}
