package nodebaseline

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeFixture(t *testing.T, e Engine, path, content string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(e.path(path)), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(e.path(path), []byte(content), mode); err != nil {
		t.Fatal(err)
	}
}

func hostFixture(t *testing.T) Engine {
	t.Helper()
	e := Engine{Root: t.TempDir()}
	writeFixture(t, e, "/etc/os-release", "ID=ubuntu\nVERSION_ID=24.04\n", 0644)
	writeFixture(t, e, "/proc/sys/kernel/osrelease", "6.8.0-ubuntu\n", 0644)
	writeFixture(t, e, "/run/cloud-init/instance-data.json", `{"v1":{"instance_id":"current-instance"}}`, 0644)
	return e
}

func TestCompletionRecordIsBoundToItsInstance(t *testing.T) {
	e := hostFixture(t)
	r := Record{
		Owner:      "brimble-node-os-baseline",
		Version:    Version,
		ConfigHash: strings.Repeat("a", 64),
		InstanceID: "different-instance",
		Files:      map[string]string{},
	}
	for i := 0; i < len(files())+2; i++ {
		r.Files[fmt.Sprintf("file-%d", i)] = strings.Repeat("b", 64)
	}
	data, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	writeFixture(t, e, RecordPath, string(data), 0600)
	if err := e.Verify(context.Background(), config(), false); err == nil || !strings.Contains(err.Error(), "another instance") {
		t.Fatalf("copied completion record accepted: %v", err)
	}
	if observation := e.Observe(false); observation.Status != "Drift" {
		t.Fatalf("copied completion record status: %s", observation.Status)
	}
}
