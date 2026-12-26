package noderecovery

import (
	"context"
	"github.com/brimblehq/anarchy/internal/nodeinstall"
	"github.com/brimblehq/anarchy/internal/nodepb"
	pb "github.com/brimblehq/anarchy/internal/recoveryagentpb"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type holdCommands struct {
	calls        []string
	runtimeError bool
	podLeft      bool
	reads        int
	killMode     string
}

func (c *holdCommands) Run(_ context.Context, _ []byte, name string, args ...string) ([]byte, error) {
	line := name + " " + strings.Join(args, " ")
	c.calls = append(c.calls, line)
	if strings.Contains(line, "KillMode") {
		return []byte(c.killMode), nil
	}
	if strings.Contains(line, "ActiveState") {
		return []byte("inactive"), nil
	}
	if strings.Contains(line, "pods -o json") {
		if c.runtimeError {
			return nil, ErrUnsafe
		}
		c.reads++
		if c.reads == 1 || c.podLeft {
			return []byte(`{"items":[{"id":"ab12","state":"SANDBOX_READY"}]}`), nil
		}
		return []byte(`{"items":[]}`), nil
	}
	return nil, nil
}
func TestHoldStopsServicesAndRemainingPodSandboxes(t *testing.T) {
	for _, kind := range []string{"valid", "runtime-unknown", "pod-running", "agent-processes-unknown"} {
		t.Run(kind, func(t *testing.T) {
			disk := Disk{Root: t.TempDir()}
			if err := disk.Write(nodeinstall.ConfigPath, []byte("existing")); err != nil {
				t.Fatal(err)
			}
			commands := &holdCommands{killMode: "control-group"}
			switch kind {
			case "runtime-unknown":
				commands.runtimeError = true
			case "pod-running":
				commands.podLeft = true
			case "agent-processes-unknown":
				commands.killMode = "process"
			}
			h := LocalHost{Disk: disk, Commands: commands}
			err := h.Hold(
				context.Background(),
				&pb.RecoveryInput{Install: &nodepb.InstallPlan{ClusterId: "cluster", Role: "server-init"}, PlanHash: strings.Repeat("a", 64)},
			)
			if (err == nil) != (kind == "valid") {
				t.Fatal(kind, err)
			}
			for _, path := range []string{HoldPath, K3sBlock} {
				if _, err = os.Stat(disk.Path(path)); err != nil {
					t.Fatal("failed hold removed interlock", err)
				}
			}
			if kind == "valid" && !strings.Contains(strings.Join(commands.calls, "\n"), "stopp ab12") {
				t.Fatal("left pod sandboxes running")
			}
			data, err := os.ReadFile(disk.Path("/etc/systemd/system/k3s.service.d/90-brimble-recovery.conf"))
			if err != nil || !strings.Contains(string(data), "ConditionPathExists=!"+K3sBlock) {
				t.Fatal("missing boot interlock", err)
			}
		})
	}
}
func TestPreserveNeverDeletesOriginalData(t *testing.T) {
	disk := Disk{Root: t.TempDir()}
	dir := StateDir + "/" + strings.Repeat("a", 24)
	if err := disk.PrivateDir(dir); err != nil {
		t.Fatal(err)
	}
	source := disk.Path(dataDir + "/etcd/member/snap/db")
	if err := os.MkdirAll(filepath.Dir(source), 0700); err != nil {
		t.Fatal(err)
	}
	original := []byte("original etcd data")
	_ = os.WriteFile(source, original, 0600)
	_ = disk.Write(nodeinstall.ConfigPath, []byte("original-config"))
	h := LocalHost{Disk: disk, FreeSpace: func(string) (uint64, error) { return 1 << 30, nil }}
	in := &pb.RecoveryInput{Install: &nodepb.InstallPlan{Role: "server-init"}, Mode: "quorum"}
	if err := h.Preserve(context.Background(), in, dir); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{source, disk.Path(dir + "/etcd-before/member/snap/db")} {
		data, err := os.ReadFile(path)
		if err != nil || string(data) != string(original) {
			t.Fatal("preservation lost data", err)
		}
	}
	if err := h.Preserve(context.Background(), in, dir); err == nil {
		t.Fatal("blindly repeated partially observable preservation")
	}
}
func TestWorkerConfigurationPreservedWithoutEtcdDirectory(t *testing.T) {
	disk := Disk{Root: t.TempDir()}
	dir := StateDir + "/" + strings.Repeat("a", 24)
	_ = disk.PrivateDir(dir)
	_ = disk.Write(nodeinstall.ConfigPath, []byte("worker-config"))
	h := LocalHost{Disk: disk}
	if err := h.Preserve(context.Background(), &pb.RecoveryInput{Install: &nodepb.InstallPlan{Role: "agent"}}, dir); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(disk.Path(dir + "/config-before.json"))
	if err != nil || string(data) != "worker-config" {
		t.Fatal("worker configuration not preserved", err)
	}
}
