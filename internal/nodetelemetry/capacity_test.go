package nodetelemetry

import "testing"

func TestCollectorsHaveBoundedPersistentQueues(t *testing.T) {
	config := collectorConfig(&Config{ClusterID: "a", Tenant: "owner"}, true)
	exporters := config["exporters"].(map[string]any)
	logs := exporters["otlphttp/loki"].(map[string]any)
	queue := logs["sending_queue"].(map[string]any)
	retry := logs["retry_on_failure"].(map[string]any)
	if queue["queue_size"] != 64<<20 || queue["sizer"] != "bytes" || queue["storage"] != "file_storage/queue" || queue["num_consumers"] != 1 ||
		retry["max_elapsed_time"] != "0s" {
		t.Fatalf("unexpected durable queue capacity or concurrent senders: %v", logs)
	}
	metrics := collectorConfig(&Config{ClusterID: "a", Tenant: "owner"}, false)["exporters"].(map[string]any)["otlphttp/buffered_metrics"].(map[string]any)
	if metrics["sending_queue"].(map[string]any)["queue_size"] != 64<<20 {
		t.Fatal("unbounded metrics queue")
	}
}
