package client

import (
	"encoding/json"
	"testing"
)

func TestBackupHealthPreservesNull(t *testing.T) {
	var settings ClusterBackupSettings
	if err := json.Unmarshal([]byte(`{"last_backup_at":null,"last_failed_at":null,"backup_problem":null}`), &settings); err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(settings)
	if err != nil {
		t.Fatal(err)
	}
	var out map[string]any
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"last_backup_at", "last_failed_at", "backup_problem"} {
		if v, ok := out[k]; !ok || v != nil {
			t.Fatalf("%s: %s", k, data)
		}
	}
}
