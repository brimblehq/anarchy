package nodestorage

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"maps"

	"github.com/brimblehq/anarchy/internal/nodeinstall"
	"github.com/brimblehq/anarchy/internal/nodepb"
)

type object = map[string]any

func labels(clusterID string) map[string]string {
	return map[string]string{"app.kubernetes.io/managed-by": "brimble", "brimble.app/cluster": clusterID, "app.kubernetes.io/instance": Release}
}

func metadata(name, clusterID string, namespaced bool) object {
	m := object{"name": name, "labels": labels(clusterID)}
	if namespaced {
		m["namespace"] = Namespace
	}
	return m
}

func checksum(plan *nodepb.InstallPlan) (string, error) {
	config := object{
		"chartVersion":      ChartVersion,
		"driver":            plan.GetStorage().GetDriver(),
		"storageClass":      plan.GetStorage().GetStorageClass(),
		"parameters":        plan.GetStorage().GetParameters(),
		"maxVolumesPerNode": plan.GetStorage().GetNodeSecretData()["NOBUS_MAX_VOLUMES_PER_NODE"],
		"resize":            plan.GetStorage().GetResizeEnabled(),
		"snapshots":         plan.GetStorage().GetSnapshotsEnabled(),
		"components":        plan.GetComponents(),
	}
	// Only when set: a new key in every hash would restart the driver on all existing clusters.
	if plan.GetStorage().GetProviderIdentity() {
		config["providerIdentity"] = true
	}
	encoded, err := json.Marshal(config)
	if err != nil {
		return "", fmt.Errorf("encode storage configuration: %w", err)
	}
	return fmt.Sprintf("%x", sha256.Sum256(encoded)), nil
}

func baseResources(plan *nodepb.InstallPlan) ([]byte, error) {
	nodeData := driverEnvironment(plan, plan.GetStorage().GetNodeSecretData())
	data := driverEnvironment(plan, plan.GetStorage().GetSecretData())
	return json.Marshal(object{"apiVersion": "v1", "kind": "List", "items": []object{
		{"apiVersion": "v1", "kind": "Namespace", "metadata": object{"name": Namespace}},
		{"apiVersion": "v1", "kind": "Secret", "metadata": metadata(ClassSecret+"-node", plan.GetClusterId(), true), "type": "Opaque", "data": nodeData},
		{"apiVersion": "v1", "kind": "Secret", "metadata": metadata(ClassSecret, plan.GetClusterId(), true), "type": "Opaque", "data": data},
	}})
}

// driverEnvironment holds every setting the driver reads. The driver's setting names contain the provider's name, so
// they stay in the Secret and never appear on the pods, which customers can read.
func driverEnvironment(plan *nodepb.InstallPlan, private map[string]string) map[string]string {
	settings := map[string]string{
		"NOBUS_DRIVER_VERSION": driverVersion(plan),
		"NOBUS_DRIVER_NAME":    plan.GetStorage().GetDriver(),
		"NOBUS_ALLOW_FAKE":     "false",
	}
	maps.Copy(settings, private)
	for key, value := range settings {
		settings[key] = base64.StdEncoding.EncodeToString([]byte(value))
	}
	return settings
}

// Resources returns only public deployment configuration. Credentials go to the API separately over stdin.
func Resources(plan *nodepb.InstallPlan) (object, error) {
	images, err := validate(plan)
	if err != nil {
		return nil, err
	}
	hash, err := checksum(plan)
	if err != nil {
		return nil, err
	}
	clusterID, config := plan.GetClusterId(), plan.GetStorage()
	parameters := map[string]string{}
	maps.Copy(parameters, config.GetParameters())

	items := []object{
		{"apiVersion": "v1", "kind": "ServiceAccount", "metadata": metadata(Release+"-controller", clusterID, true)},
		{"apiVersion": "v1", "kind": "ServiceAccount", "metadata": metadata(Release+"-node", clusterID, true), "automountServiceAccountToken": false},
		{"apiVersion": "rbac.authorization.k8s.io/v1", "kind": "ClusterRole", "metadata": metadata(Release, clusterID, false), "rules": rules()},
		{"apiVersion": "rbac.authorization.k8s.io/v1", "kind": "ClusterRoleBinding", "metadata": metadata(Release, clusterID, false),
			"roleRef":  object{"apiGroup": "rbac.authorization.k8s.io", "kind": "ClusterRole", "name": Release},
			"subjects": []object{{"kind": "ServiceAccount", "name": Release + "-controller", "namespace": Namespace}}},
		{"apiVersion": "storage.k8s.io/v1", "kind": "CSIDriver", "metadata": metadata(config.GetDriver(), clusterID, false),
			"spec": object{"attachRequired": true, "podInfoOnMount": false, "fsGroupPolicy": "File", "storageCapacity": false}},
		{"apiVersion": "storage.k8s.io/v1", "kind": "StorageClass", "metadata": classMetadata(config.GetStorageClass(), clusterID),
			"provisioner": config.GetDriver(), "reclaimPolicy": "Delete", "volumeBindingMode": "WaitForFirstConsumer", "allowVolumeExpansion": config.GetResizeEnabled(), "parameters": parameters},
		controller(plan, images, hash), node(plan, images, hash),
	}
	if config.GetSnapshotsEnabled() {
		items = append(items, snapshotResources(plan, images, hash)...)
	}
	return object{"apiVersion": "v1", "kind": "List", "items": items}, nil
}

func classMetadata(name, clusterID string) object {
	m := metadata(name, clusterID, false)
	m["annotations"] = map[string]string{"storageclass.kubernetes.io/is-default-class": "true"}
	return m
}

func rules() []object {
	return []object{
		{
			"apiGroups": []string{"snapshot.storage.k8s.io"},
			"resources": []string{"volumesnapshots", "volumesnapshotcontents", "volumesnapshotclasses"},
			"verbs":     []string{"get", "list", "watch"},
		},
		{
			"apiGroups": []string{"snapshot.storage.k8s.io"},
			"resources": []string{
				"volumesnapshots",
				"volumesnapshotcontents",
				"volumesnapshotcontents/status",
				"volumesnapshotcontents/finalizers",
				"volumesnapshots/status",
				"volumesnapshots/finalizers",
			},
			"verbs": []string{"create", "delete", "update", "patch"},
		},
		{
			"apiGroups": []string{""},
			"resources": []string{"persistentvolumes"},
			"verbs":     []string{"get", "list", "watch", "create", "delete", "patch", "update"},
		},
		{
			"apiGroups": []string{""},
			"resources": []string{"persistentvolumeclaims", "persistentvolumeclaims/status"},
			"verbs":     []string{"get", "list", "watch", "patch", "update"},
		},
		{"apiGroups": []string{""}, "resources": []string{"nodes", "pods"}, "verbs": []string{"get", "list", "watch"}},
		{"apiGroups": []string{""}, "resources": []string{"events"}, "verbs": []string{"get", "list", "watch", "create", "patch", "update"}},
		{
			"apiGroups": []string{"storage.k8s.io"},
			"resources": []string{"storageclasses", "csinodes", "volumeattachments"},
			"verbs":     []string{"get", "list", "watch"},
		},
		{"apiGroups": []string{"storage.k8s.io"}, "resources": []string{"volumeattachments", "volumeattachments/status"}, "verbs": []string{"patch", "update"}},
		{
			"apiGroups": []string{"coordination.k8s.io"},
			"resources": []string{"leases"},
			"verbs":     []string{"get", "list", "watch", "create", "update", "patch", "delete"},
		},
	}
}

func container(name, image string, args []string, mounts []object) object {
	return object{"name": name, "image": image, "args": args, "volumeMounts": mounts}
}

func driverContainer(image, mode string, mounts []object) object {
	c := container("driver", image, []string{"-mode=" + mode, "-endpoint=unix:///csi/csi.sock"}, mounts)
	secretName := ClassSecret
	if mode == "node" {
		secretName += "-node"
	}
	c["envFrom"] = []object{{"secretRef": object{"name": secretName}}}
	return c
}

func template(plan *nodepb.InstallPlan, role, hash string, containers, volumes []object) object {
	podLabels := labels(plan.GetClusterId())
	podLabels["app.kubernetes.io/component"] = role
	return object{
		"metadata": object{"labels": podLabels, "annotations": map[string]string{"brimble.app/storage-config": hash}},
		"spec": object{
			"serviceAccountName":           Release + "-" + role,
			"automountServiceAccountToken": role == "controller",
			"tolerations":                  []object{{"operator": "Exists"}},
			"containers":                   containers,
			"volumes":                      volumes,
		},
	}
}

func controller(plan *nodepb.InstallPlan, images map[string]string, hash string) object {
	mounts := []object{{"name": "socket", "mountPath": "/csi"}}
	driver := driverContainer(images["storage-controller"], "controller", mounts)
	driver["livenessProbe"] = livenessProbe()
	containers := []object{driver, livenessContainer(images["storage-liveness"], mounts)}
	for _, sidecar := range []string{"provisioner", "attacher", "resizer"} {
		args := []string{"--csi-address=/csi/csi.sock", "--leader-election=true", "--leader-election-namespace=" + Namespace, "--timeout=5m"}
		if sidecar == "provisioner" {
			// All machines of a cluster are in one zone, and the driver's zone label contains the provider's name.
			args = append(args, "--feature-gates=Topology=false")
		}
		containers = append(containers, container(sidecar, images["storage-"+sidecar], args, mounts))
	}
	if plan.GetStorage().GetSnapshotsEnabled() {
		containers = append(
			containers,
			container(
				"snapshotter",
				images["storage-snapshotter"],
				[]string{"--csi-address=/csi/csi.sock", "--leader-election=true", "--leader-election-namespace=" + Namespace, "--timeout=5m"},
				mounts,
			),
		)
	}
	t := template(plan, "controller", hash, containers, []object{{"name": "socket", "emptyDir": object{}}})
	t["spec"].(object)["nodeSelector"] = map[string]string{"node-role.kubernetes.io/control-plane": "true"}
	return object{"apiVersion": "apps/v1", "kind": "Deployment", "metadata": metadata(Release+"-controller", plan.GetClusterId(), true),
		"spec": object{
			"replicas": 2,
			"selector": object{"matchLabels": object{"app.kubernetes.io/instance": Release, "app.kubernetes.io/component": "controller"}},
			"template": t,
		}}
}

func node(plan *nodepb.InstallPlan, images map[string]string, hash string) object {
	pluginPath := "/var/lib/kubelet/plugins/" + plan.GetStorage().GetDriver()
	mounts := []object{{"name": "plugin", "mountPath": "/csi"}, {"name": "kubelet", "mountPath": "/var/lib/kubelet", "mountPropagation": "Bidirectional"},
		{"name": "dev", "mountPath": "/dev"}, {"name": "sys", "mountPath": "/sys"}, {"name": "udev", "mountPath": "/run/udev"},
		{"name": "identity", "mountPath": "/run/cloud-init/instance-data.json", "readOnly": true}}
	driver := driverContainer(images["storage-node"], "node", mounts)
	driver["securityContext"] = object{"privileged": true}
	driver["livenessProbe"] = livenessProbe()
	containers := []object{driver,
		container(
			"registrar",
			images["storage-registrar"],
			[]string{"--csi-address=/csi/csi.sock", "--kubelet-registration-path=" + pluginPath + "/csi.sock"},
			[]object{{"name": "plugin", "mountPath": "/csi"}, {"name": "registration", "mountPath": "/registration"}},
		),
		livenessContainer(images["storage-liveness"], []object{{"name": "plugin", "mountPath": "/csi"}}),
	}
	// The driver always reads cloud-init's path. Where cloud-init has another ID than the provider's API, it gets the
	// file the agent wrote at install.
	identity := "/run/cloud-init/instance-data.json"
	if plan.GetStorage().GetProviderIdentity() {
		identity = nodeinstall.MachineIdentityPath
	}
	volumes := []object{hostPath("plugin", pluginPath, "DirectoryOrCreate"), hostPath("registration", "/var/lib/kubelet/plugins_registry", "Directory"),
		hostPath("kubelet", "/var/lib/kubelet", "Directory"), hostPath("dev", "/dev", "Directory"), hostPath("sys", "/sys", "Directory"),
		hostPath("udev", "/run/udev", "Directory"), hostPath("identity", identity, "File")}
	return object{"apiVersion": "apps/v1", "kind": "DaemonSet", "metadata": metadata(Release+"-node", plan.GetClusterId(), true),
		"spec": object{
			"selector": object{"matchLabels": object{"app.kubernetes.io/instance": Release, "app.kubernetes.io/component": "node"}},
			"template": template(plan, "node", hash, containers, volumes),
		}}
}

func hostPath(name, path, kind string) object {
	return object{"name": name, "hostPath": object{"path": path, "type": kind}}
}

func driverVersion(plan *nodepb.InstallPlan) string {
	for _, component := range plan.GetComponents() {
		if component.GetName() == "storage-controller" {
			return component.GetVersion()
		}
	}
	return ""
}

func livenessContainer(image string, mounts []object) object {
	c := container("liveness", image, []string{"--csi-address=/csi/csi.sock", "--http-endpoint=:9808"}, mounts)
	c["ports"] = []object{{"name": "healthz", "containerPort": 9808}}
	return c
}

func livenessProbe() object {
	return object{
		"httpGet":             object{"path": "/healthz", "port": 9808},
		"initialDelaySeconds": 30,
		"periodSeconds":       10,
		"timeoutSeconds":      3,
		"failureThreshold":    3,
	}
}
