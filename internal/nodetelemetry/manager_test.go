package nodetelemetry

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/brimblehq/anarchy/internal/nodeinstall"
	"github.com/brimblehq/anarchy/internal/nodepb"
)

type telemetrySimulator struct {
	workloads, pods, nodes []map[string]any
	applied                [][]byte
}

func (k *telemetrySimulator) Run(_ context.Context, input []byte, args ...string) ([]byte, error) {
	if args[0] == "apply" {
		k.applied = append(k.applied, append([]byte{}, input...))
		return nil, nil
	}
	var items any
	switch args[1] {
	case "deployments,daemonsets":
		items = k.workloads
	case "pods":
		items = k.pods
	case "nodes":
		items = k.nodes
	default:
		return nil, fmt.Errorf("unexpected command %v", args)
	}
	return json.Marshal(map[string]any{"items": items})
}
func chartArchive(t *testing.T, name, version string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	data := "name: " + name + "\nversion: " + version + "\nappVersion: 0.165.0\n"
	if err := tw.WriteHeader(&tar.Header{Name: name + "/Chart.yaml", Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len(data))}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write([]byte(data)); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}
func telemetryFixture(t *testing.T) (Manager, *nodepb.InstallPlan, *telemetrySimulator) {
	t.Helper()
	root := t.TempDir()
	token := filepath.Join(root, "token")
	if err := os.WriteFile(token, []byte("a-long-private-cluster-token"), 0o600); err != nil {
		t.Fatal(err)
	}
	config := &Config{
		ClusterID:        "cluster-1",
		Tenant:           "tenant-1",
		MetricsEndpoint:  "https://metrics.example.com/api/v1/write",
		LogsEndpoint:     "https://logs.example.com/otlp",
		MetricsTokenFile: token,
		LogsTokenFile:    token,
	}
	k := &telemetrySimulator{}
	m := Manager{Config: config, Kubectl: k, Files: nodeinstall.Files{Root: root}, Poll: time.Millisecond}
	plan := &nodepb.InstallPlan{Phase: "components", ClusterId: "cluster-1", AssignmentId: "a-1"}
	image := &nodepb.Component{
		Name:    "otel-collector",
		Version: "0.165.0",
		Image:   "otel/opentelemetry-collector-contrib:0.165.0@sha256:" + strings.Repeat("a", 64),
	}
	plan.Components = append(plan.Components, image)
	checksum, err := configChecksum(config)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"node-exporter-chart", "kube-state-metrics-chart", "otel-collector-chart"} {
		spec := specs[name]
		data := chartArchive(t, spec.name, "1.2.3")
		hash := fmt.Sprintf("%x", sha256.Sum256(data))
		c := &nodepb.Component{Name: name, Version: "1.2.3", Chart: &nodepb.Artifact{Url: "https://charts.example.com/chart.tgz", Sha256: hash}}
		plan.Components = append(plan.Components, c)
		if _, err := m.Files.Write("/var/lib/rancher/brimble/cache/"+hash, data, 0o600); err != nil {
			t.Fatal(err)
		}
		releases := []chartSpec{spec}
		if name == "otel-collector-chart" {
			releases = append(releases, chartSpec{spec.name, "brimble-otel-cluster", "Deployment"})
		}
		for _, release := range releases {
			annotations := map[string]string{}
			runningImage := "exporter:1.2.3"
			workload := release.release
			if release.release == "brimble-otel-agent" {
				workload = "brimble-otel-agent-agent"
			}
			if name == "otel-collector-chart" {
				annotations["brimble.app/telemetry-config"] = checksum
				runningImage = image.Image
			}
			k.workloads = append(
				k.workloads,
				map[string]any{
					"kind":     release.kind,
					"metadata": map[string]any{"name": workload, "generation": 1, "labels": map[string]string{"helm.sh/chart": release.name + "-1.2.3"}},
					"spec": map[string]any{
						"replicas": 1,
						"template": map[string]any{
							"metadata": map[string]any{"annotations": annotations},
							"spec":     map[string]any{"containers": []any{map[string]string{"image": runningImage}}},
						},
					},
					"status": map[string]any{
						"observedGeneration":     1,
						"desiredNumberScheduled": 1,
						"updatedNumberScheduled": 1,
						"numberReady":            1,
						"updatedReplicas":        1,
						"availableReplicas":      1,
						"replicas":               1,
					},
				},
			)
			k.pods = append(
				k.pods,
				map[string]any{
					"metadata": map[string]any{"labels": map[string]string{"app.kubernetes.io/instance": release.release}, "annotations": annotations},
					"spec":     map[string]any{"nodeName": "node-1", "containers": []any{map[string]string{"image": runningImage}}},
					"status":   map[string]any{"phase": "Running", "conditions": []any{map[string]string{"type": "Ready", "status": "True"}}},
				},
			)
		}
	}
	k.nodes = []map[string]any{
		{"metadata": map[string]string{"name": "node-1"}, "status": map[string]any{"conditions": []any{map[string]string{"type": "Ready", "status": "True"}}}},
	}
	return m, plan, k
}
func allTelemetryReady(results []*nodepb.ComponentStatus) bool {
	if len(results) != 4 {
		return false
	}
	for _, r := range results {
		if !r.Ready {
			return false
		}
	}
	return true
}

func TestObserveRejectsLegacyPipelineWithUnchangedCredentials(t *testing.T) {
	m, p, k := telemetryFixture(t)
	baseline, err := m.Observe(context.Background(), p)
	if err != nil || !allTelemetryReady(baseline) {
		t.Fatalf("current pipeline is not ready: %v", err)
	}
	credentials, err := m.Config.credentials()
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal([]any{m.Config, credentials})
	if err != nil {
		t.Fatal(err)
	}
	legacyChecksum := fmt.Sprintf("%x", sha256.Sum256(encoded))
	for _, workload := range k.workloads {
		annotations := workload["spec"].(map[string]any)["template"].(map[string]any)["metadata"].(map[string]any)["annotations"].(map[string]string)
		if _, ok := annotations["brimble.app/telemetry-config"]; ok {
			annotations["brimble.app/telemetry-config"] = legacyChecksum
		}
	}
	for _, pod := range k.pods {
		annotations := pod["metadata"].(map[string]any)["annotations"].(map[string]string)
		if _, ok := annotations["brimble.app/telemetry-config"]; ok {
			annotations["brimble.app/telemetry-config"] = legacyChecksum
		}
	}
	results, err := m.Observe(context.Background(), p)
	if err != nil {
		t.Fatal(err)
	}
	if allTelemetryReady(results) {
		t.Fatal("legacy in-memory collectors acknowledged the persistent pipeline before rollout")
	}
}
func TestObserveRequiresActualWorkloadsPodsAndCurrentCredentials(t *testing.T) {
	for _, mode := range []string{"ready", "missing", "wrong-version", "stale", "node-down", "wrong-image", "rotated-credentials", "missing-cache"} {
		t.Run(mode, func(t *testing.T) {
			m, p, k := telemetryFixture(t)
			switch mode {
			case "missing":
				k.workloads = k.workloads[:2]
			case "wrong-version":
				k.workloads[2]["metadata"].(map[string]any)["labels"] = map[string]string{"helm.sh/chart": "opentelemetry-collector-99"}
			case "stale":
				k.workloads[2]["status"].(map[string]any)["observedGeneration"] = 0
			case "node-down":
				k.nodes[0]["status"].(map[string]any)["conditions"] = []any{map[string]string{"type": "Ready", "status": "False"}}
			case "wrong-image":
				k.pods[2]["spec"].(map[string]any)["containers"] = []any{map[string]string{"image": "other:latest"}}
			case "rotated-credentials":
				if err := os.WriteFile(m.Config.MetricsTokenFile, []byte("new-private-cluster-token"), 0o600); err != nil {
					t.Fatal(err)
				}
			case "missing-cache":
				if err := os.Remove(m.Files.Path("/var/lib/rancher/brimble/cache/" + p.Components[3].Chart.Sha256)); err != nil {
					t.Fatal(err)
				}
			}
			results, err := m.Observe(context.Background(), p)
			if err != nil {
				t.Fatal(err)
			}
			if allTelemetryReady(results) != (mode == "ready") {
				t.Fatalf("%s readiness: %+v", mode, results)
			}
			if len(k.applied) != 0 {
				t.Fatal("observation modified the cluster")
			}
		})
	}
}
func TestApplyVerifiedChartsAndPrivateSecrets(t *testing.T) {
	m, p, k := telemetryFixture(t)
	results, err := m.Apply(context.Background(), p)
	if err != nil || !allTelemetryReady(results) {
		t.Fatalf("apply: %+v %v", results, err)
	}
	if len(k.applied) != 5 {
		t.Fatalf("expected namespace/secret and four charts, got %d", len(k.applied))
	}
	for index, manifest := range k.applied {
		if index > 0 && bytes.Contains(manifest, []byte("a-long-private-cluster-token")) {
			t.Fatal("credential leaked into chart values")
		}
		var object map[string]any
		if err := json.Unmarshal(manifest, &object); err != nil {
			t.Fatal(err)
		}
		if index > 0 {
			spec := object["spec"].(map[string]any)
			if spec["chartContent"] == "" || spec["version"] != "1.2.3" {
				t.Fatal("chart not embedded/pinned")
			}
			if strings.Contains(string(manifest), "opentelemetry-collector") {
				var values map[string]any
				if err := json.Unmarshal([]byte(spec["valuesContent"].(string)), &values); err != nil {
					t.Fatal(err)
				}
				if values["alternateConfig"] == nil || values["podAnnotations"] == nil {
					t.Fatal("collector config or rotation rollout missing")
				}
			}
		}
	}
	var base struct {
		Items []struct {
			Data map[string]string `json:"data"`
		} `json:"items"`
	}
	if err := json.Unmarshal(k.applied[0], &base); err != nil {
		t.Fatal(err)
	}
	decoded, err := base64.StdEncoding.DecodeString(base.Items[1].Data["metrics-token"])
	if err != nil || string(decoded) != "a-long-private-cluster-token" {
		t.Fatal("secret contents not encoded correctly")
	}
}
func TestInvalidTelemetryPlanDoesNotApply(t *testing.T) {
	for _, mode := range []string{"identity", "endpoint", "image", "missing-image", "credential"} {
		t.Run(mode, func(t *testing.T) {
			m, p, k := telemetryFixture(t)
			switch mode {
			case "identity":
				m.Config.ClusterID = "other"
			case "endpoint":
				m.Config.MetricsEndpoint = "http://insecure"
			case "image":
				p.Components[0].Image = "otel:latest"
			case "missing-image":
				p.Components = p.Components[1:]
			case "credential":
				m.Config.LogsTokenFile = "missing"
			}
			if _, err := m.Apply(context.Background(), p); err == nil {
				t.Fatal("invalid configuration accepted")
			}
			if len(k.applied) > 0 {
				t.Fatal("invalid plan changed cluster")
			}
		})
	}
}
func TestTelemetryFetchesOnlyPinnedChart(t *testing.T) {
	m, p, k := telemetryFixture(t)
	p.Components = p.Components[1:2]
	archive := chartArchive(t, "prometheus-node-exporter", "1.2.3")
	calls := 0
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { calls++; _, _ = w.Write(archive) }))
	defer server.Close()
	p.Components[0].Chart.Url = server.URL
	if err := os.Remove(m.Files.Path("/var/lib/rancher/brimble/cache/" + p.Components[0].Chart.Sha256)); err != nil {
		t.Fatal(err)
	}
	m.Fetcher = nodeinstall.Fetcher{Client: server.Client()}
	if _, err := m.Apply(context.Background(), p); err != nil {
		t.Fatal(err)
	}
	if calls != 1 || len(k.applied) != 2 {
		t.Fatal("chart not fetched and applied")
	}
}
