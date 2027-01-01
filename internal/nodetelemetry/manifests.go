package nodetelemetry

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/brimblehq/anarchy/internal/nodepb"
)

const Namespace = "brimble-system"
const credentialsName = "brimble-telemetry"
const serviceAccountCA = "/var/run/secrets/kubernetes.io/serviceaccount/ca.crt"
const serviceAccountToken = "/var/run/secrets/kubernetes.io/serviceaccount/token"

type Chart struct {
	Component *nodepb.Component
	ChartName string
	Release   string
	Data      []byte
	Metadata  map[string]string
}

func baseManifest(config *Config) ([]byte, error) {
	credentials, err := config.credentials()
	if err != nil {
		return nil, err
	}
	data := map[string]string{}
	for key, value := range credentials {
		data[key] = base64.StdEncoding.EncodeToString([]byte(value))
	}
	return json.Marshal(
		map[string]any{
			"apiVersion": "v1",
			"kind":       "List",
			"items": []any{
				map[string]any{
					"apiVersion": "v1",
					"kind":       "Namespace",
					"metadata":   map[string]any{"name": Namespace, "labels": map[string]string{"app.kubernetes.io/managed-by": "brimble"}},
				},
				map[string]any{
					"apiVersion": "v1",
					"kind":       "Secret",
					"metadata":   map[string]any{"name": credentialsName, "namespace": Namespace, "labels": ownership(config.ClusterID, credentialsName)},
					"type":       "Opaque",
					"data":       data,
				},
			},
		},
	)
}

func configChecksum(config *Config) (string, error) {
	secrets, err := config.credentials()
	if err != nil {
		return "", err
	}
	// Bind readiness to the rendered pipeline as well as credentials: an older CLI's
	// otherwise healthy collector must not acknowledge this configuration before rollout.
	data, err := json.Marshal([]any{config, secrets, collectorConfig(config, true), collectorConfig(config, false)})
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", sha256.Sum256(data)), nil
}

func RenderChart(chart Chart, config *Config, image *nodepb.Component, agent bool) ([]byte, error) {
	values := map[string]any{"fullnameOverride": chart.Release, "tolerations": []any{map[string]any{"operator": "Exists"}}}
	switch chart.ChartName {
	case "prometheus-node-exporter":
		values["extraArgs"] = []string{
			"--collector.filesystem.mount-points-exclude=^/(dev|proc|sys|run/containerd/.+|var/lib/docker/.+|var/lib/kubelet/.+)($|/)",
			"--collector.filesystem.fs-types-exclude=^(autofs|binfmt_misc|bpf|cgroup2?|configfs|debugfs|devpts|devtmpfs|fusectl|hugetlbfs|iso9660|mqueue|nsfs|overlay|proc|procfs|pstore|rpc_pipefs|securityfs|selinuxfs|squashfs|sysfs|tracefs|erofs)$",
			"--collector.textfile.directory=/host/root/var/lib/rancher/brimble/metrics",
		}
	case "kube-state-metrics":
		values["nodeSelector"] = map[string]string{"node-role.kubernetes.io/control-plane": "true"}
	case "opentelemetry-collector":
		checksum, err := configChecksum(config)
		if err != nil {
			return nil, err
		}
		values["podAnnotations"] = map[string]string{"brimble.app/telemetry-config": checksum}
		if image == nil || !strings.Contains(image.GetImage(), "@sha256:") {
			return nil, fmt.Errorf("the collector chart requires its pinned image component")
		}
		withoutDigest, _, _ := strings.Cut(image.GetImage(), "@")
		colon := strings.LastIndex(withoutDigest, ":")
		if colon < 0 {
			return nil, fmt.Errorf("collector image requires a version tag")
		}
		values["image"] = map[string]any{"repository": withoutDigest[:colon], "tag": image.GetImage()[colon+1:]}
		values["command"] = map[string]string{"name": "otelcol-contrib"}
		values["ports"] = map[string]any{
			"jaeger-compact": map[string]bool{"enabled": false},
			"jaeger-thrift":  map[string]bool{"enabled": false},
			"jaeger-grpc":    map[string]bool{"enabled": false},
			"zipkin":         map[string]bool{"enabled": false},
		}
		values["extraEnvs"] = []any{secretEnv("BRIMBLE_METRICS_TOKEN", "metrics-token"), secretEnv("BRIMBLE_LOGS_TOKEN", "logs-token")}
		values["ports"].(map[string]any)["otlp"] = map[string]bool{"enabled": false}
		values["ports"].(map[string]any)["otlp-http"] = map[string]bool{"enabled": false}
		values["service"] = map[string]bool{"enabled": false}
		// Root on purpose: Kubernetes creates the hostPath buffer directory owned by root, and the agent reads pod logs
		// that only root can read. Everything else is taken away: no capabilities, no escalation, read-only root.
		values["securityContext"] = map[string]any{
			"runAsUser":                0,
			"runAsGroup":               0,
			"allowPrivilegeEscalation": false,
			"capabilities":             map[string]any{"drop": []string{"ALL"}},
			"readOnlyRootFilesystem":   true,
		}
		values["terminationGracePeriodSeconds"] = 60
		volumes := []any{}
		mounts := []any{}
		// Bind retained data to its owner even if a machine is later enrolled into another cluster.
		storageIdentity := sha256.Sum256([]byte(config.ClusterID + "\x00" + config.Tenant))
		storagePath := fmt.Sprintf("/var/lib/rancher/brimble/telemetry/%x/%s", storageIdentity, chart.Release)
		volumes = append(volumes, map[string]any{"name": "telemetry-buffer", "hostPath": map[string]string{"path": storagePath, "type": "DirectoryOrCreate"}})
		mounts = append(mounts, map[string]any{"name": "telemetry-buffer", "mountPath": queueRoot})
		if config.CAFile != "" {
			volumes = append(
				volumes,
				map[string]any{
					"name":   "brimble-telemetry-ca",
					"secret": map[string]any{"secretName": credentialsName, "items": []any{map[string]string{"key": "ca.crt", "path": "ca.crt"}}},
				},
			)
			mounts = append(mounts, map[string]any{"name": "brimble-telemetry-ca", "mountPath": "/etc/brimble-telemetry", "readOnly": true})
		}
		if agent {
			values["mode"] = "daemonset"
			values["presets"] = map[string]any{"logsCollection": map[string]bool{"enabled": true}, "kubernetesAttributes": map[string]bool{"enabled": true}}
			values["resources"] = map[string]any{"requests": map[string]string{"cpu": "50m", "memory": "128Mi"}, "limits": map[string]string{"memory": "512Mi"}}
			volumes = append(
				volumes,
				map[string]any{"name": "k3s-audit", "hostPath": map[string]string{"path": "/var/lib/rancher/k3s/server/logs", "type": "DirectoryOrCreate"}},
			)
			mounts = append(mounts, map[string]any{"name": "k3s-audit", "mountPath": "/var/lib/rancher/k3s/server/logs", "readOnly": true})
		} else {
			values["mode"] = "deployment"
			values["rollout"] = map[string]any{"strategy": "Recreate"}
			values["replicaCount"] = 1
			values["nodeSelector"] = map[string]string{"node-role.kubernetes.io/control-plane": "true"}
			values["presets"] = map[string]any{"kubernetesEvents": map[string]bool{"enabled": true}, "kubernetesAttributes": map[string]bool{"enabled": true}}
			values["resources"] = map[string]any{"requests": map[string]string{"cpu": "100m", "memory": "512Mi"}, "limits": map[string]string{"memory": "1536Mi"}}
			values["clusterRole"] = map[string]any{"create": true, "rules": []any{map[string]any{"apiGroups": []string{""}, "resources": []string{"nodes", "nodes/metrics", "nodes/proxy", "pods", "endpoints", "services"}, "verbs": []string{"get", "list", "watch"}}, map[string]any{"apiGroups": []string{"discovery.k8s.io"}, "resources": []string{"endpointslices"}, "verbs": []string{"get", "list", "watch"}}, map[string]any{"nonResourceURLs": []string{"/metrics", "/metrics/cadvisor"}, "verbs": []string{"get"}}}}
		}
		values["extraVolumes"] = volumes
		values["extraVolumeMounts"] = mounts
		values["alternateConfig"] = collectorConfig(config, agent)
	default:
		return nil, fmt.Errorf("unsupported telemetry chart")
	}
	encoded, err := json.Marshal(values)
	if err != nil {
		return nil, err
	}
	return json.Marshal(
		map[string]any{
			"apiVersion": "helm.cattle.io/v1",
			"kind":       "HelmChart",
			"metadata":   map[string]any{"name": chart.Release, "namespace": "kube-system", "labels": ownership(config.ClusterID, chart.Release)},
			"spec": map[string]any{
				"chart":           chart.ChartName,
				"version":         chart.Component.GetVersion(),
				"targetNamespace": Namespace,
				"chartContent":    base64.StdEncoding.EncodeToString(chart.Data),
				"valuesContent":   string(encoded),
			},
		},
	)
}

func secretEnv(name, key string) map[string]any {
	return map[string]any{"name": name, "valueFrom": map[string]any{"secretKeyRef": map[string]string{"name": credentialsName, "key": key}}}
}

func collectorConfig(config *Config, agent bool) map[string]any {
	processors := map[string]any{
		"memory_limiter": map[string]any{"check_interval": "5s", "limit_percentage": 80, "spike_limit_percentage": 25},
		"resource": map[string]any{
			"attributes": []any{
				map[string]string{"key": "k8s.cluster.name", "value": config.ClusterID, "action": "upsert"},
				map[string]string{"key": "brimble.tenant", "value": config.Tenant, "action": "upsert"},
			},
		},
	}
	logsExporter := map[string]any{
		"endpoint":         config.LogsEndpoint,
		"headers":          map[string]string{"Authorization": "Bearer ${env:BRIMBLE_LOGS_TOKEN}"},
		"timeout":          "25s",
		"sending_queue":    persistentQueue(),
		"retry_on_failure": retryPolicy(),
	}
	metricsExporter := map[string]any{
		"endpoint": config.MetricsEndpoint, "headers": map[string]string{"Authorization": "Bearer ${env:BRIMBLE_METRICS_TOKEN}"},
		"external_labels":    map[string]string{"cluster": config.ClusterID, "tenant": config.Tenant},
		"remote_write_queue": map[string]bool{"enabled": false}, "retry_on_failure": map[string]bool{"enabled": false},
		"timeout": "25s", "max_batch_request_parallelism": 1, "max_batch_size_bytes": 3 << 20,
	}
	if config.CAFile != "" {
		tls := map[string]string{"ca_file": "/etc/brimble-telemetry/ca.crt"}
		logsExporter["tls"] = tls
		metricsExporter["tls"] = tls
	}
	receivers := map[string]any{}
	pipelines := map[string]any{}
	exporters := map[string]any{"otlphttp/loki": logsExporter}
	extensions := map[string]any{"health_check": map[string]string{"endpoint": "0.0.0.0:13133"}, "file_storage/queue": queueStorage()}
	enabledExtensions := []string{"health_check", "file_storage/queue"}
	if agent {
		extensions["file_storage/checkpoints"] = checkpointStorage()
		enabledExtensions = append(enabledExtensions, "file_storage/checkpoints")
		// The chart preset merges the pod-log parser into this receiver.
		receivers["filelog"] = map[string]any{"storage": "file_storage/checkpoints", "max_log_size": "256KiB", "retry_on_failure": retryPolicy()}
		receivers["filelog/audit"] = map[string]any{
			"include": []string{"/var/lib/rancher/k3s/server/logs/audit.log"}, "start_at": "end", "resource": map[string]string{"log.source": "k8s-audit"},
			"storage": "file_storage/checkpoints", "max_log_size": "256KiB", "retry_on_failure": retryPolicy(),
		}
		pipelines["logs"] = map[string]any{
			"receivers":  []string{"filelog/audit"},
			"processors": []string{"memory_limiter", "resource"},
			"exporters":  []string{"otlphttp/loki"},
		}
	} else {
		receivers["prometheus"] = map[string]any{"config": map[string]any{"scrape_configs": scrapeJobs()}}
		// A synchronous egress acknowledges the local persistent OTLP queue only after remote write returns.
		receivers["otlp/metrics_egress"] = map[string]any{"protocols": map[string]any{"http": map[string]any{"endpoint": "127.0.0.1:14318", "max_request_body_size": 32 << 20}}}
		exporters["otlphttp/buffered_metrics"] = map[string]any{"endpoint": "http://127.0.0.1:14318", "timeout": "30s", "sending_queue": persistentQueue(), "retry_on_failure": retryPolicy(), "compression": "none"}
		exporters["prometheusremotewrite"] = metricsExporter
		pipelines["metrics"] = map[string]any{"receivers": []string{"prometheus"}, "processors": []string{"memory_limiter"}, "exporters": []string{"otlphttp/buffered_metrics"}}
		pipelines["metrics/egress"] = map[string]any{"receivers": []string{"otlp/metrics_egress"}, "processors": []string{"memory_limiter"}, "exporters": []string{"prometheusremotewrite"}}
		pipelines["logs"] = map[string]any{"receivers": []string{}, "processors": []string{"memory_limiter", "resource"}, "exporters": []string{"otlphttp/loki"}}
	}
	return map[string]any{
		"extensions": extensions, "receivers": receivers, "processors": processors, "exporters": exporters,
		"service": map[string]any{
			"extensions": enabledExtensions,
			"pipelines":  pipelines,
			"telemetry": map[string]any{
				"metrics": map[string]any{
					"readers": []any{
						map[string]any{
							"pull": map[string]any{"exporter": map[string]any{"prometheus": map[string]any{"host": "${env:MY_POD_IP}", "port": 8888}}},
						},
					},
				},
			},
		},
	}
}

func podJob(name, namespace, label, value string, port int, honor bool) map[string]any {
	return map[string]any{
		"job_name":              name,
		"scrape_interval":       "30s",
		"honor_labels":          honor,
		"kubernetes_sd_configs": []any{map[string]any{"role": "pod", "namespaces": map[string]any{"names": []string{namespace}}}},
		"relabel_configs": []any{
			map[string]any{"source_labels": []string{"__meta_kubernetes_pod_label_" + label}, "regex": value, "action": "keep"},
			map[string]any{"source_labels": []string{"__meta_kubernetes_pod_phase"}, "regex": "Running", "action": "keep"},
			map[string]any{"source_labels": []string{"__meta_kubernetes_pod_ip"}, "target_label": "__address__", "replacement": fmt.Sprintf("$$1:%d", port)},
			map[string]any{
				"source_labels": []string{"__meta_kubernetes_pod_ip"},
				"regex":         "(.+:.*)",
				"target_label":  "__address__",
				"replacement":   fmt.Sprintf("[$$1]:%d", port),
			},
			map[string]any{"source_labels": []string{"__meta_kubernetes_pod_node_name"}, "target_label": "node"},
			map[string]any{"source_labels": []string{"__meta_kubernetes_pod_name"}, "target_label": "pod"},
		},
	}
}

func scrapeJobs() []any {
	jobs := []any{
		podJob("node-exporter", Namespace, "app_kubernetes_io_name", "prometheus-node-exporter", 9100, false),
		podJob("kube-state-metrics", Namespace, "app_kubernetes_io_name", "kube-state-metrics", 8080, true),
		podJob("cilium-agent", "kube-system", "k8s_app", "cilium", 9962, false),
		podJob("hubble", "kube-system", "k8s_app", "cilium", 9965, false),
		podJob("cilium-operator", "kube-system", "io_cilium_app", "operator", 9963, false),
		podJob("coredns", "kube-system", "k8s_app", "kube-dns", 9153, false),
	}
	jobs = append(jobs, podJob("otel-collectors", Namespace, "app_kubernetes_io_name", "opentelemetry-collector", 8888, false))
	for _, endpoint := range []struct{ name, path string }{{"kubelet", "/metrics"}, {"cadvisor", "/metrics/cadvisor"}} {
		jobs = append(
			jobs,
			map[string]any{
				"job_name":              endpoint.name,
				"scrape_interval":       "30s",
				"metrics_path":          endpoint.path,
				"scheme":                "https",
				"tls_config":            map[string]string{"ca_file": serviceAccountCA},
				"authorization":         map[string]string{"credentials_file": serviceAccountToken},
				"kubernetes_sd_configs": []any{map[string]string{"role": "node"}},
				"relabel_configs":       []any{map[string]any{"source_labels": []string{"__meta_kubernetes_node_name"}, "target_label": "node"}},
				"metric_relabel_configs": []any{
					map[string]any{
						"source_labels": []string{"__name__"},
						"regex":         "container_(tasks_state|memory_failures_total|blkio_.*|network_(tcp|udp)_usage_total)",
						"action":        "drop",
					},
				},
			},
		)
	}
	jobs = append(
		jobs,
		map[string]any{
			"job_name":              "apiserver",
			"scrape_interval":       "30s",
			"scheme":                "https",
			"tls_config":            map[string]string{"ca_file": serviceAccountCA},
			"authorization":         map[string]string{"credentials_file": serviceAccountToken},
			"kubernetes_sd_configs": []any{map[string]any{"role": "endpoints", "namespaces": map[string]any{"names": []string{"default"}}}},
			"relabel_configs": []any{
				map[string]any{
					"source_labels": []string{"__meta_kubernetes_service_name", "__meta_kubernetes_endpoint_port_name"},
					"regex":         "kubernetes;https",
					"action":        "keep",
				},
			},
		},
	)
	jobs = append(
		jobs,
		map[string]any{
			"job_name":              "etcd",
			"scrape_interval":       "30s",
			"kubernetes_sd_configs": []any{map[string]string{"role": "node"}},
			"relabel_configs": []any{
				map[string]any{"source_labels": []string{"__meta_kubernetes_node_label_node_role_kubernetes_io_etcd"}, "regex": "true", "action": "keep"},
				map[string]any{"source_labels": []string{"__address__"}, "regex": "(.+):\\d+", "target_label": "__address__", "replacement": "$$1:2381"},
				map[string]any{"source_labels": []string{"__meta_kubernetes_node_name"}, "target_label": "node"},
			},
		},
	)
	return jobs
}
