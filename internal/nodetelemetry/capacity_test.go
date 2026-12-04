package nodetelemetry

import "testing"

func TestCollectorsHaveBoundedQueuesAndLogRetryLifetime(t *testing.T) {
	config := collectorConfig(&Config{ClusterID: "a", Tenant: "owner"}, true)
	exporters := config["exporters"].(map[string]any)
	logs := exporters["otlphttp/loki"].(map[string]any)
	queue := logs["sending_queue"].(map[string]any)
	retry := logs["retry_on_failure"].(map[string]any)
	if queue["queue_size"] != 64 || queue["num_consumers"] != 1 || retry["max_elapsed_time"] != "60s" {
		t.Fatalf("unbounded retries or concurrent senders: %v", logs)
	}
	metrics := exporters["prometheusremotewrite"].(map[string]any)
	if metrics["remote_write_queue"].(map[string]any)["queue_size"] != 64 {
		t.Fatal("unbounded metrics queue")
	}
}
