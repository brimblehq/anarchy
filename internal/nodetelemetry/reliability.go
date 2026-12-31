package nodetelemetry

const queueRoot = "/var/lib/brimble-telemetry"

func persistentQueue() map[string]any {
	return map[string]any{
		"enabled":           true,
		"storage":           "file_storage/queue",
		"sizer":             "bytes",
		"queue_size":        64 << 20,
		"num_consumers":     1,
		"block_on_overflow": false,
		"batch":             map[string]any{"sizer": "bytes", "min_size": 128 << 10, "max_size": 1 << 20, "flush_timeout": "1s"},
	}
}

func retryPolicy() map[string]any {
	return map[string]any{"enabled": true, "initial_interval": "5s", "max_interval": "30s", "max_elapsed_time": "0s"}
}

func queueStorage() map[string]any {
	return map[string]any{"directory": queueRoot + "/queue", "create_directory": true, "directory_permissions": "0700", "fsync": true, "max_size": 256 << 20}
}

func checkpointStorage() map[string]any {
	return map[string]any{
		"directory":             queueRoot + "/checkpoints",
		"create_directory":      true,
		"directory_permissions": "0700",
		"fsync":                 true,
		"max_size":              16 << 20,
	}
}
