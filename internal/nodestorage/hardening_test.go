package nodestorage

import (
	"testing"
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
	resources, err := Resources(p)
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range resources["items"].([]object) {
		if item["kind"] != "DaemonSet" {
			continue
		}
		driver := item["spec"].(object)["template"].(object)["spec"].(object)["containers"].([]object)[0]
		for _, env := range driver["env"].([]object) {
			if env["name"] == "NOBUS_MAX_VOLUMES_PER_NODE" && env["value"] == "32" {
				return
			}
		}
	}
	t.Fatal("configured attachment limit never reaches the node driver")
}
