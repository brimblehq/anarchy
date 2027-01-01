package nodescaling

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"regexp"
	"strconv"
	"strings"

	"github.com/brimblehq/anarchy/internal/nodepb"
)

const (
	Namespace              = "brimble-system"
	Autoscaler             = "cluster-autoscaler"
	Headroom               = "headroom-pause"
	controllerName         = "brimble-cluster-autoscaler"
	policyName             = "brimble-scaling-policy"
	credentialsName        = "brimble-autoscaler-credentials"
	priorityName           = "brimble-headroom"
	controllerPriorityName = "brimble-scaling-controller"
	maxHeadroomPods        = 1000
)

var imagePin = regexp.MustCompile(`^[a-zA-Z0-9./:_-]+:[a-zA-Z0-9._-]+@sha256:[a-f0-9]{64}$`)
var poolName = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
var kubernetesVersion = regexp.MustCompile(`^([0-9]+)\.([0-9]+)\.[0-9]+$`)

type rendered struct {
	deployments map[string]bool
	manifest    []byte
	items       []map[string]any
}

func Supports(name string) bool { return name == Autoscaler || name == Headroom }

func validate(plan *nodepb.InstallPlan) error {
	if plan == nil || plan.GetPhase() != "components" || plan.GetClusterId() == "" || len(plan.GetComponents()) == 0 {
		return fmt.Errorf("scaling component assignment required")
	}
	seen := map[string]bool{}
	for _, component := range plan.GetComponents() {
		name := component.GetName()
		if !Supports(name) || seen[name] {
			return fmt.Errorf("invalid or duplicate scaling component")
		}
		seen[name] = true
		if name == Autoscaler {
			release := kubernetesVersion.FindStringSubmatch(plan.GetKubernetesVersion())
			version := kubernetesVersion.FindStringSubmatch(strings.TrimPrefix(component.GetVersion(), "v"))
			if len(release) == 0 || len(version) == 0 || release[1] != version[1] || release[2] != version[2] || !imagePin.MatchString(component.GetImage()) ||
				!strings.Contains(component.GetImage(), ":v"+strings.TrimPrefix(component.GetVersion(), "v")+"@sha256:") {
				return fmt.Errorf("autoscaler requires a digest-pinned image/version matching the Kubernetes minor")
			}
		} else {
			pinned := imagePin.MatchString(component.GetImage()) && strings.Contains(component.GetImage(), ":"+component.GetVersion()+"@sha256:")
			bundled := component.GetBundled() && component.GetImage() == "docker.io/rancher/mirrored-pause:"+component.GetVersion()
			if component.GetVersion() == "" || !pinned && !bundled {
				return fmt.Errorf("headroom requires a digest pin or the assigned bundled pause image")
			}
		}
	}
	pools := map[string]bool{}
	for _, pool := range plan.GetNodePools() {
		if !poolName.MatchString(pool.GetName()) || pools[pool.GetName()] || pool.GetMin() < 0 || pool.GetMax() < pool.GetMin() {
			return fmt.Errorf("invalid or duplicate scaling node pool")
		}
		pools[pool.GetName()] = true
		pods, cpu, memory := pool.GetHeadroomPods(), pool.GetHeadroomCpuMillis(), pool.GetHeadroomMemoryMib()
		if pods < 0 || pods > maxHeadroomPods || cpu < 0 || memory < 0 || pods == 0 && (cpu != 0 || memory != 0) ||
			pods > 0 && (cpu == 0 || memory == 0 || pool.GetMin() == pool.GetMax() || !seen[Headroom] || !seen[Autoscaler]) {
			return fmt.Errorf("headroom must be explicitly sized on an autoscaled pool with both scaling components assigned")
		}
	}
	return nil
}

func labels(name string) map[string]string {
	return map[string]string{"app.kubernetes.io/name": name, "app.kubernetes.io/managed-by": "brimble", "app.kubernetes.io/part-of": "brimble-scaling"}
}

func object(kind, api, name string, body map[string]any) map[string]any {
	metadata := map[string]any{"name": name, "labels": labels(name)}
	if kind != "Namespace" && kind != "ClusterRole" && kind != "ClusterRoleBinding" && kind != "PriorityClass" {
		metadata["namespace"] = Namespace
	}
	result := map[string]any{"apiVersion": api, "kind": kind, "metadata": metadata}
	maps.Copy(result, body)
	return result
}

func render(plan *nodepb.InstallPlan, config *Config) (rendered, error) {
	items := []map[string]any{
		{
			"apiVersion": "v1",
			"kind":       "Namespace",
			"metadata":   map[string]any{"name": Namespace, "labels": map[string]string{"app.kubernetes.io/managed-by": "brimble"}},
		},
	}
	policy := map[string]string{}
	pools, err := json.Marshal(plan.GetNodePools())
	if err != nil {
		return rendered{}, err
	}
	policy["pools"] = string(pools)
	for _, component := range plan.GetComponents() {
		policy[component.GetName()+".version"], policy[component.GetName()+".image"] = component.GetVersion(), component.GetImage()
		if component.GetName() == Autoscaler {
			credentials, err := config.snapshot(plan.GetClusterId())
			if err != nil {
				return rendered{}, err
			}
			items = append(items, credentialSecret(credentials))
			resources := autoscalerResources(component.GetImage(), credentials.Checksum)
			for _, item := range resources {
				if item["kind"] == "Deployment" {
					objectMap(item["metadata"])["annotations"] = map[string]string{"brimble.app/cluster": plan.GetClusterId()}
				}
			}
			items = append(items, resources...)
		} else {
			items = append(items, object("PriorityClass", "scheduling.k8s.io/v1", priorityName, map[string]any{"value": -1, "preemptionPolicy": "Never", "description": "Explicit per-pool spare capacity; real workloads may preempt it."}))
			for _, pool := range plan.GetNodePools() {
				if pool.GetHeadroomPods() == 0 {
					continue
				}
				name := headroomName(pool.GetName())
				cpu := fmt.Sprintf("%dm", pool.GetHeadroomCpuMillis())
				if pool.GetHeadroomCpuMillis()%1000 == 0 {
					cpu = integerQuantity(int64(pool.GetHeadroomCpuMillis()/1000), 1000, []string{"", "k", "M"})
				}
				memory := integerQuantity(int64(pool.GetHeadroomMemoryMib()), 1024, []string{"Mi", "Gi", "Ti", "Pi"})
				spec := map[string]any{
					"automountServiceAccountToken":  false,
					"priorityClassName":             priorityName,
					"terminationGracePeriodSeconds": 0,
					"nodeSelector":                  map[string]string{"brimble.app/pool": pool.GetName(), "brimble.app/role": "worker"},
					"securityContext":               podSecurity(),
					"containers": []any{map[string]any{
						"name":            "reserve",
						"image":           component.GetImage(),
						"imagePullPolicy": "IfNotPresent",
						"resources":       map[string]any{"requests": map[string]string{"cpu": cpu, "memory": memory}},
						"securityContext": containerSecurity(),
					}},
				}
				items = append(items, deployment(name, int(pool.GetHeadroomPods()), spec, nil))
			}
		}
	}
	items = append(items, object("ConfigMap", "v1", policyName, map[string]any{"data": policy}))
	manifest, err := json.Marshal(map[string]any{"apiVersion": "v1", "kind": "List", "items": items})
	if err != nil {
		return rendered{}, err
	}
	// Normalize numbers and nested maps once, before polling Kubernetes.
	expected, err := readList(manifest)
	if err != nil {
		return rendered{}, err
	}
	deployments := make(map[string]bool)
	for _, item := range expected {
		if item["kind"] == "Deployment" {
			metadata := objectMap(item["metadata"])
			deployments[text(metadata["namespace"])+"/"+text(metadata["name"])] = true
		}
	}
	return rendered{manifest: manifest, items: expected, deployments: deployments}, nil
}

// Inputs are integer millicores/MiB; render their canonical units without a quantity-parser dependency.
func integerQuantity(value, base int64, units []string) string {
	unit := 0
	for unit+1 < len(units) && value != 0 && value%base == 0 {
		value /= base
		unit++
	}
	return strconv.FormatInt(value, 10) + units[unit]
}

func headroomName(pool string) string {
	prefix := pool
	if len(prefix) > 32 {
		prefix = prefix[:32]
	}
	digest := sha256.Sum256([]byte(pool))
	return "brimble-headroom-" + strings.TrimRight(prefix, "-") + "-" + hex.EncodeToString(digest[:6])
}

func podSecurity() map[string]any {
	return map[string]any{
		"runAsNonRoot":   true,
		"runAsUser":      65534,
		"runAsGroup":     65534,
		"fsGroup":        65534,
		"seccompProfile": map[string]string{"type": "RuntimeDefault"},
	}
}

func containerSecurity() map[string]any {
	return map[string]any{"allowPrivilegeEscalation": false, "readOnlyRootFilesystem": true, "capabilities": map[string]any{"drop": []string{"ALL"}}}
}

func deployment(name string, replicas int, spec map[string]any, annotations map[string]string) map[string]any {
	selector := map[string]string{"app.kubernetes.io/name": name}
	metadata := map[string]any{"labels": labels(name)}
	if len(annotations) > 0 {
		metadata["annotations"] = annotations
	}
	return object(
		"Deployment",
		"apps/v1",
		name,
		map[string]any{
			"spec": map[string]any{
				"replicas": replicas,
				"selector": map[string]any{"matchLabels": selector},
				"template": map[string]any{"metadata": metadata, "spec": spec},
			},
		},
	)
}

// autoscalerResources keeps the autoscaler from cordoning nodes: when a removal fails, it only uncordons a node that still has its taint,
// and the agent may have cleared it.
func autoscalerResources(image, checksum string) []map[string]any {
	readOnly := []string{"get", "list", "watch"}
	rules := []any{
		map[string]any{"apiGroups": []string{""}, "resources": []string{"events", "endpoints"}, "verbs": []string{"create", "patch"}},
		map[string]any{"apiGroups": []string{""}, "resources": []string{"pods/eviction"}, "verbs": []string{"create"}},
		map[string]any{"apiGroups": []string{""}, "resources": []string{"pods/status"}, "verbs": []string{"update"}},
		map[string]any{"apiGroups": []string{""}, "resources": []string{"nodes"}, "verbs": []string{"get", "list", "watch", "update"}},
		map[string]any{
			"apiGroups": []string{""},
			"resources": []string{"namespaces", "pods", "services", "replicationcontrollers", "persistentvolumeclaims", "persistentvolumes"},
			"verbs":     readOnly,
		},
		map[string]any{"apiGroups": []string{"policy"}, "resources": []string{"poddisruptionbudgets"}, "verbs": readOnly},
		map[string]any{"apiGroups": []string{"apps"}, "resources": []string{"statefulsets", "replicasets", "daemonsets"}, "verbs": readOnly},
		map[string]any{"apiGroups": []string{"resource.k8s.io"}, "resources": []string{"deviceclasses", "resourceslices", "resourceclaims"}, "verbs": readOnly},
		map[string]any{
			"apiGroups": []string{"storage.k8s.io"},
			"resources": []string{"storageclasses", "csinodes", "csidrivers", "csistoragecapacities", "volumeattachments"},
			"verbs":     readOnly,
		},
		map[string]any{"apiGroups": []string{"batch"}, "resources": []string{"jobs"}, "verbs": []string{"get", "list", "watch", "patch"}},
		map[string]any{"apiGroups": []string{"coordination.k8s.io"}, "resources": []string{"leases"}, "verbs": []string{"create"}},
		map[string]any{
			"apiGroups":     []string{"coordination.k8s.io"},
			"resources":     []string{"leases"},
			"resourceNames": []string{controllerName},
			"verbs":         []string{"get", "update"},
		},
	}
	subject := []any{map[string]string{"kind": "ServiceAccount", "name": controllerName, "namespace": Namespace}}
	items := []map[string]any{
		object(
			"PriorityClass",
			"scheduling.k8s.io/v1",
			controllerPriorityName,
			map[string]any{"value": 1000000000, "preemptionPolicy": "PreemptLowerPriority"},
		),
		object("ServiceAccount", "v1", controllerName, nil),
		object("ClusterRole", "rbac.authorization.k8s.io/v1", controllerName, map[string]any{"rules": rules}),
		object(
			"ClusterRoleBinding",
			"rbac.authorization.k8s.io/v1",
			controllerName,
			map[string]any{
				"subjects": subject,
				"roleRef":  map[string]string{"apiGroup": "rbac.authorization.k8s.io", "kind": "ClusterRole", "name": controllerName},
			},
		),
		object("Role", "rbac.authorization.k8s.io/v1", controllerName, map[string]any{"rules": []any{
			map[string]any{"apiGroups": []string{""}, "resources": []string{"configmaps"}, "verbs": []string{"create", "list", "watch"}},
			map[string]any{
				"apiGroups":     []string{""},
				"resources":     []string{"configmaps"},
				"resourceNames": []string{"cluster-autoscaler-status", "cluster-autoscaler-priority-expander"},
				"verbs":         []string{"delete", "get", "update", "watch"},
			},
		}}),
		object(
			"RoleBinding",
			"rbac.authorization.k8s.io/v1",
			controllerName,
			map[string]any{"subjects": subject, "roleRef": map[string]string{"apiGroup": "rbac.authorization.k8s.io", "kind": "Role", "name": controllerName}},
		),
	}
	// Discovery is closed during upgrades and while scaling is switched off. That must not make the controller unready,
	// because component steps wait for it. A controller that hangs is still caught by the default --max-inactivity.
	// Only one pool change can run at a time, so nodes that empty together must arrive in one delete request.
	args := []string{
		"--cloud-provider=externalgrpc",
		"--cloud-config=/config/cloud-config",
		"--namespace=" + Namespace,
		"--leader-elect-resource-name=" + controllerName,
		"--leader-elect-resource-namespace=" + Namespace,
		"--scan-interval=10s",
		"--scale-down-unneeded-time=10m",
		"--scale-down-delay-after-add=10m",
		"--max-node-provision-time=15m",
		"--max-failing-time=8760h",
		"--node-deletion-batcher-interval=10s",
		"--cordon-node-before-terminating=false",
		"--skip-nodes-with-system-pods=false",
		"--expander=least-waste",
		"--balance-similar-node-groups",
		"--logtostderr=true",
		"--v=2",
	}
	spec := map[string]any{
		"serviceAccountName": controllerName,
		"priorityClassName":  controllerPriorityName,
		"nodeSelector":       map[string]string{"node-role.kubernetes.io/control-plane": "true"},
		"tolerations":        []any{map[string]string{"key": "CriticalAddonsOnly", "operator": "Exists"}},
		"securityContext":    podSecurity(),
		"containers": []any{
			map[string]any{
				"name":            "autoscaler",
				"image":           image,
				"imagePullPolicy": "IfNotPresent",
				"command":         []string{"./cluster-autoscaler"},
				"args":            args,
				"volumeMounts":    []any{map[string]any{"name": "credentials", "mountPath": "/config", "readOnly": true}},
				"resources": map[string]any{
					"requests": map[string]string{"cpu": "50m", "memory": "128Mi"},
					"limits":   map[string]string{"memory": "512Mi"},
				},
				"securityContext": containerSecurity(),
				"readinessProbe":  map[string]any{"httpGet": map[string]any{"path": "/health-check", "port": 8085}, "periodSeconds": 10},
			},
		},
		"volumes": []any{map[string]any{"name": "credentials", "secret": map[string]any{"secretName": credentialsName, "defaultMode": 288}}},
	}
	// The autoscaler loads its key pair when it opens its connection, so new credentials need a new pod.
	items = append(items, deployment(controllerName, 1, spec, map[string]string{"brimble.app/scaling-config": checksum}))
	return items
}

func credentialSecret(credentials credentialSnapshot) map[string]any {
	data := map[string]string{}
	for key, value := range credentials.Data {
		data[key] = base64.StdEncoding.EncodeToString([]byte(value))
	}
	return object("Secret", "v1", credentialsName, map[string]any{"type": "Opaque", "data": data})
}
