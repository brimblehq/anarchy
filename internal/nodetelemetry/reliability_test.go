package nodetelemetry

import (
	"bytes"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/brimblehq/anarchy/internal/nodepb"
)

func TestReliabilityKeepsDurableAcknowledgementBeforeSynchronousMetricsEgress(t *testing.T) {
	c := collectorConfig(
		&Config{ClusterID: "cluster-a", Tenant: "tenant-a", MetricsEndpoint: "https://telemetry.test/metrics", LogsEndpoint: "https://telemetry.test/otlp"},
		false,
	)
	service := c["service"].(map[string]any)
	pipelines := service["pipelines"].(map[string]any)
	for _, name := range []string{"metrics", "metrics/egress", "logs"} {
		if strings.Contains(strings.Join(pipelines[name].(map[string]any)["processors"].([]string), ","), "batch") {
			t.Fatal("async batching breaks durable acknowledgement")
		}
	}
	exporters := c["exporters"].(map[string]any)
	for _, name := range []string{"otlphttp/loki", "otlphttp/buffered_metrics"} {
		q := exporters[name].(map[string]any)["sending_queue"].(map[string]any)
		if q["storage"] != "file_storage/queue" || q["num_consumers"] != 1 || q["sizer"] != "bytes" || q["queue_size"] != 64<<20 {
			t.Fatal("queue is not bounded, persistent and serialized")
		}
	}
	remote := exporters["prometheusremotewrite"].(map[string]any)
	if remote["remote_write_queue"].(map[string]bool)["enabled"] || remote["retry_on_failure"].(map[string]bool)["enabled"] || remote["wal"] != nil ||
		remote["max_batch_request_parallelism"] != 1 {
		t.Fatal("remote write acknowledges asynchronously or retries out of order")
	}
	storage := c["extensions"].(map[string]any)["file_storage/queue"].(map[string]any)
	if storage["fsync"] != true || storage["max_size"] != 256<<20 {
		t.Fatal("disk persistence is unbounded or unsynced")
	}
	agent := collectorConfig(&Config{}, true)
	if agent["receivers"].(map[string]any)["otlp/metrics_egress"] != nil {
		t.Fatal("agent exposes unnecessary receiver")
	}
	for _, name := range []string{"filelog", "filelog/audit"} {
		if agent["receivers"].(map[string]any)[name].(map[string]any)["storage"] != "file_storage/checkpoints" {
			t.Fatal("log offsets are not persisted")
		}
	}
}

func TestBufferStorageSeparatesOwnersAndReleasesButSurvivesTokenRotation(t *testing.T) {
	config := Config{
		ClusterID:          "cluster-a",
		Tenant:             "user-a",
		MetricsEndpoint:    "https://telemetry.test/metrics",
		LogsEndpoint:       "https://telemetry.test/otlp",
		credentialSnapshot: map[string]string{"metrics-token": "metrics-one", "logs-token": "logs-one"},
	}
	renderPath := func(config Config, release string) string {
		t.Helper()
		data, err := RenderChart(
			Chart{Component: &nodepb.Component{Version: "0.183.2"}, ChartName: "opentelemetry-collector", Release: release},
			&config,
			&nodepb.Component{Image: "otel/opentelemetry-collector-contrib:0.165.0@sha256:" + strings.Repeat("a", 64)},
			release == "brimble-otel-agent",
		)
		if err != nil {
			t.Fatal(err)
		}
		var chart struct {
			Spec struct {
				ValuesContent string `json:"valuesContent"`
			} `json:"spec"`
		}
		if err := json.Unmarshal(data, &chart); err != nil {
			t.Fatal(err)
		}
		var values struct {
			Volumes []struct {
				Name     string `json:"name"`
				HostPath struct {
					Path string `json:"path"`
				} `json:"hostPath"`
			} `json:"extraVolumes"`
		}
		if err := json.Unmarshal([]byte(chart.Spec.ValuesContent), &values); err != nil {
			t.Fatal(err)
		}
		for _, volume := range values.Volumes {
			if volume.Name == "telemetry-buffer" {
				return volume.HostPath.Path
			}
		}
		t.Fatal("buffer volume missing")
		return ""
	}
	path := renderPath(config, "brimble-otel-cluster")
	otherCluster := config
	otherCluster.ClusterID = "cluster-b"
	otherTenant := config
	otherTenant.Tenant = "user-b"
	if path == renderPath(otherCluster, "brimble-otel-cluster") || path == renderPath(otherTenant, "brimble-otel-cluster") ||
		path == renderPath(config, "brimble-otel-agent") {
		t.Fatal("retained buffers cross an ownership or release boundary")
	}
	config.credentialSnapshot = map[string]string{"metrics-token": "metrics-two", "logs-token": "logs-two"}
	if path != renderPath(config, "brimble-otel-cluster") {
		t.Fatal("credential rotation loses access to the same owner's buffer")
	}
}

// Optional integration: use the actual pinned chart and collector binary rather than asserting YAML keys.
// No credentials, cluster access or downloads are performed by this test.
func TestPinnedCollectorChartValidation(t *testing.T) {
	helm, collector, archive := os.Getenv("BRIMBLE_TELEMETRY_HELM"), os.Getenv("BRIMBLE_TELEMETRY_COLLECTOR"), os.Getenv("BRIMBLE_TELEMETRY_CHART")
	if helm == "" || collector == "" || archive == "" {
		t.Skip("set BRIMBLE_TELEMETRY_HELM, BRIMBLE_TELEMETRY_COLLECTOR and BRIMBLE_TELEMETRY_CHART for pinned configuration validation")
	}
	data, err := os.ReadFile(archive)
	if err != nil {
		t.Fatal(err)
	}
	for _, agent := range []bool{true, false} {
		name := "brimble-otel-cluster"
		if agent {
			name = "brimble-otel-agent"
		}
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			config := &Config{
				ClusterID:          "cluster-a",
				Tenant:             "user-a",
				MetricsEndpoint:    "https://telemetry.test/metrics",
				LogsEndpoint:       "https://telemetry.test/otlp",
				credentialSnapshot: map[string]string{"metrics-token": "metrics-test", "logs-token": "logs-test"},
			}
			manifest, err := RenderChart(
				Chart{Component: &nodepb.Component{Version: "0.183.2"}, ChartName: "opentelemetry-collector", Release: name, Data: data},
				config,
				&nodepb.Component{Image: "otel/opentelemetry-collector-contrib:0.165.0@sha256:" + strings.Repeat("a", 64)},
				agent,
			)
			if err != nil {
				t.Fatal(err)
			}
			var object struct {
				Spec struct {
					ValuesContent string `json:"valuesContent"`
				} `json:"spec"`
			}
			if err := json.Unmarshal(manifest, &object); err != nil {
				t.Fatal(err)
			}
			valuesPath := filepath.Join(root, "values.json")
			if err := os.WriteFile(valuesPath, []byte(object.Spec.ValuesContent), 0600); err != nil {
				t.Fatal(err)
			}
			command := exec.Command(helm, "template", name, archive, "--namespace", Namespace, "-f", valuesPath)
			output, err := command.CombinedOutput()
			if err != nil {
				t.Fatalf("helm: %v\n%s", err, output)
			}
			if !agent && !bytes.Contains(output, []byte("type: Recreate")) {
				t.Fatal("chart rollout would share a writable queue between pods")
			}
			if bytes.Contains(output, []byte("nodePort:")) || bytes.Contains(output, []byte("hostPort:")) {
				t.Fatal("collector exposes node ports")
			}
			text := string(output)
			_, block, ok := strings.Cut(text, "relay: |")
			if !ok {
				t.Fatal("collector configuration missing")
			}
			var lines []string
			for _, line := range strings.Split(strings.TrimPrefix(block, "\n"), "\n") {
				if line != "" && !strings.HasPrefix(line, "    ") {
					break
				}
				lines = append(lines, strings.TrimPrefix(line, "    "))
			}
			text = strings.Join(lines, "\n")
			text = strings.ReplaceAll(text, queueRoot, filepath.ToSlash(filepath.Join(root, "storage")))
			// Supply the Kubernetes-mounted files/env for validation on a developer machine.
			server := httptest.NewTLSServer(http.NotFoundHandler())
			defer server.Close()
			caPath, tokenPath := filepath.Join(root, "ca.pem"), filepath.Join(root, "token")
			if err := os.WriteFile(caPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}), 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(tokenPath, []byte("test-service-account"), 0600); err != nil {
				t.Fatal(err)
			}
			text = strings.ReplaceAll(text, serviceAccountCA, filepath.ToSlash(caPath))
			text = strings.ReplaceAll(text, serviceAccountToken, filepath.ToSlash(tokenPath))
			configPath := filepath.Join(root, "collector.yaml")
			if err := os.WriteFile(configPath, []byte(text), 0600); err != nil {
				t.Fatal(err)
			}
			command = exec.Command(collector, "validate", "--config", configPath)
			command.Env = append(
				os.Environ(),
				"MY_POD_IP=127.0.0.1",
				"K8S_NODE_NAME=test-node",
				"BRIMBLE_METRICS_TOKEN=metrics-test",
				"BRIMBLE_LOGS_TOKEN=logs-test",
			)
			output, err = command.CombinedOutput()
			if err != nil {
				t.Fatalf("collector validation: %v\n%s", err, output)
			}
		})
	}
}
