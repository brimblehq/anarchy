package nodetelemetry

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func localEndpoint(t *testing.T) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := listener.Addr().String()
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	return address
}

func awaitCollector(t *testing.T, description string, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Minute)
	for time.Now().Before(deadline) {
		if condition() {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", description)
}

func collectorProcess(t *testing.T, binary, config, root string) func() {
	t.Helper()
	logFile, err := os.CreateTemp(root, "collector-*.log")
	if err != nil {
		t.Fatal(err)
	}
	command := exec.Command(binary, "--config", config)
	command.Env = append(os.Environ(), "MY_POD_IP=127.0.0.1", "BRIMBLE_METRICS_TOKEN=metrics-test", "BRIMBLE_LOGS_TOKEN=logs-test")
	command.Stdout, command.Stderr = logFile, logFile
	if err := command.Start(); err != nil {
		_ = logFile.Close()
		t.Fatal(err)
	}
	var once sync.Once
	stop := func() {
		once.Do(func() {
			_ = command.Process.Kill()
			_ = command.Wait()
			_ = logFile.Close()
			if t.Failed() {
				data, _ := os.ReadFile(logFile.Name())
				t.Log(string(data))
			}
		})
	}
	t.Cleanup(stop)
	return stop
}

// Opt-in process acceptance for the generated pipeline, without a Kubernetes cluster or production backend.
// A killed process must replay persisted records; no producer sends a second copy after restart.
func TestCollectorReplaysMetricsAndLogsAfterOutageAndCrash(t *testing.T) {
	binary := os.Getenv("BRIMBLE_TELEMETRY_COLLECTOR")
	if binary == "" {
		t.Skip("set BRIMBLE_TELEMETRY_COLLECTOR to the pinned collector binary")
	}
	var available atomic.Bool
	var metricsFailed, logsFailed, metricsDelivered, logsDelivered atomic.Int64
	backend := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, _ := io.ReadAll(r.Body)
		if r.Header.Get("Content-Encoding") == "gzip" {
			reader, err := gzip.NewReader(bytes.NewReader(data))
			if err != nil {
				t.Error(err)
				w.WriteHeader(400)
				return
			}
			data, _ = io.ReadAll(reader)
			_ = reader.Close()
		}
		metrics := r.URL.Path == "/metrics"
		if !available.Load() {
			if metrics {
				metricsFailed.Add(1)
			} else {
				logsFailed.Add(1)
			}
			w.WriteHeader(503)
			return
		}
		if metrics {
			if r.Header.Get("Content-Encoding") != "snappy" {
				t.Error("metrics were not remote write")
			}
			metricsDelivered.Add(1)
			w.WriteHeader(204)
		} else {
			if bytes.Contains(data, []byte("persisted-reliability-probe")) {
				logsDelivered.Add(1)
			}
			w.WriteHeader(200)
		}
	}))
	defer backend.Close()
	root := t.TempDir()
	input, egress, health, telemetry := localEndpoint(t), localEndpoint(t), localEndpoint(t), localEndpoint(t)
	c := collectorConfig(
		&Config{ClusterID: "reliability-test", Tenant: "user-test", MetricsEndpoint: backend.URL + "/metrics", LogsEndpoint: backend.URL + "/otlp"},
		false,
	)
	receivers := c["receivers"].(map[string]any)
	delete(receivers, "prometheus")
	receivers["otlp/test"] = map[string]any{"protocols": map[string]any{"http": map[string]string{"endpoint": input}}}
	receivers["otlp/metrics_egress"].(map[string]any)["protocols"].(map[string]any)["http"].(map[string]any)["endpoint"] = egress
	exporters := c["exporters"].(map[string]any)
	exporters["otlphttp/buffered_metrics"].(map[string]any)["endpoint"] = "http://" + egress
	for _, name := range []string{"otlphttp/loki", "prometheusremotewrite"} {
		exporters[name].(map[string]any)["tls"] = map[string]bool{"insecure_skip_verify": true} // Local test certificate only.
	}
	// Use a small queue to exercise the same production overflow/backpressure path quickly.
	exporters["otlphttp/loki"].(map[string]any)["sending_queue"].(map[string]any)["queue_size"] = 1 << 20
	extensions := c["extensions"].(map[string]any)
	extensions["file_storage/queue"].(map[string]any)["directory"] = filepath.Join(root, "queue")
	extensions["health_check"].(map[string]string)["endpoint"] = health
	service := c["service"].(map[string]any)
	port, _ := strconv.Atoi(strings.Split(telemetry, ":")[1])
	service["telemetry"] = map[string]any{
		"metrics": map[string]any{
			"readers": []any{
				map[string]any{"pull": map[string]any{"exporter": map[string]any{"prometheus": map[string]any{"host": "127.0.0.1", "port": port}}}},
			},
		},
	}
	pipelines := service["pipelines"].(map[string]any)
	for _, name := range []string{"metrics", "logs"} {
		pipelines[name].(map[string]any)["receivers"] = []string{"otlp/test"}
	}
	data, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(root, "collector.json")
	if err := os.WriteFile(configPath, data, 0600); err != nil {
		t.Fatal(err)
	}
	stop := collectorProcess(t, binary, configPath, root)
	client := &http.Client{Timeout: 15 * time.Second}
	ready := func() bool {
		response, err := client.Get("http://" + health)
		if err != nil {
			return false
		}
		_ = response.Body.Close()
		return response.StatusCode == 200
	}
	awaitCollector(t, "collector startup", ready)
	for signal, payload := range map[string]string{
		"metrics": `{"resourceMetrics":[{"resource":{},"scopeMetrics":[{"metrics":[{"name":"reliability_probe","gauge":{"dataPoints":[{"asDouble":1,"timeUnixNano":"1000000000"}]}}]}]}]}`,
		"logs":    `{"resourceLogs":[{"resource":{},"scopeLogs":[{"logRecords":[{"body":{"stringValue":"persisted-reliability-probe"},"timeUnixNano":"1000000000"}]}]}]}`,
	} {
		response, err := client.Post("http://"+input+"/v1/"+signal, "application/json", bytes.NewBufferString(payload))
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(response.Body)
		_ = response.Body.Close()
		var reply struct {
			PartialSuccess map[string]json.RawMessage `json:"partialSuccess"`
		}
		if err := json.Unmarshal(body, &reply); err != nil {
			t.Fatal(err)
		}
		rejected := false
		for _, key := range []string{"rejectedDataPoints", "rejectedLogRecords"} {
			raw := reply.PartialSuccess[key]
			if len(raw) > 0 && strings.Trim(string(raw), "\"") != "0" {
				rejected = true
			}
		}
		if response.StatusCode != 200 || rejected {
			t.Fatalf("enqueue %s: %d %s", signal, response.StatusCode, body)
		}
	}
	awaitCollector(t, "both exporters encountering the outage", func() bool { return metricsFailed.Load() > 0 && logsFailed.Load() > 0 })
	largeLog := `{"resourceLogs":[{"resource":{},"scopeLogs":[{"logRecords":[{"body":{"stringValue":"` + strings.Repeat("x", 256<<10) + `"}}]}]}]}`
	full := false
	for i := 0; i < 12; i++ {
		response, err := client.Post("http://"+input+"/v1/logs", "application/json", strings.NewReader(largeLog))
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, response.Body)
		_ = response.Body.Close()
		if response.StatusCode == 503 || response.StatusCode == 429 {
			full = true
			break
		}
		if response.StatusCode != 200 {
			t.Fatalf("unexpected overflow status: %d", response.StatusCode)
		}
	}
	if !full {
		t.Fatal("bounded queue did not apply retryable backpressure")
	}
	if metricsDelivered.Load() != 0 || logsDelivered.Load() != 0 {
		t.Fatal("test backend unexpectedly acknowledged outage")
	}
	stop()
	available.Store(true)
	collectorProcess(t, binary, configPath, root)
	awaitCollector(t, "persisted metrics and logs after restart", func() bool { return metricsDelivered.Load() > 0 && logsDelivered.Load() > 0 })
}
