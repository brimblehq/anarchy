package nodeinstall

import (
	"context"
	"errors"
	"testing"
)

type inactiveHostProbe struct{ *probeSimulator }

func (p inactiveHostProbe) Run(ctx context.Context, name string, args ...string) (string, error) {
	if name == "systemctl" {
		return "inactive\n", errors.New("exit status 3")
	}
	return p.probeSimulator.Run(ctx, name, args...)
}

func TestHostHealthPreservesKnownZeroFalseAndInactive(t *testing.T) {
	probe := healthyProbe()
	files := Files{}
	probe.files[files.Path("/proc/meminfo")] = "MemTotal: 1024 kB\nMemAvailable: 0 kB\n"
	probe.commands["timedatectl show --property=NTPSynchronized --value"] = "no"
	health := (Installer{Files: files, Probe: inactiveHostProbe{probe}, Options: Options{Role: Worker}}).HostHealth(context.Background())
	if health.MemoryTotalBytes == nil || *health.MemoryTotalBytes != 1024*1024 || health.MemoryAvailableBytes == nil || *health.MemoryAvailableBytes != 0 {
		t.Fatalf("memory measurements lost: %v", health)
	}
	if health.ClockSynchronized == nil || *health.ClockSynchronized || health.GetK3SServiceState() != "inactive" {
		t.Fatalf("known negative observations lost: %v", health)
	}
	if len(health.Filesystems) != 3 || health.Filesystems[0].AvailableBytes != nil {
		t.Fatal("missing disk probe must remain unknown")
	}
}

func TestFilesystemHealthKeepsByteCapacityWithoutInodeSupport(t *testing.T) {
	disk := filesystemHealth("/", "Size Avail Inodes IAvail\n100 0 - -\n")
	if disk.TotalBytes == nil || *disk.TotalBytes != 100 || disk.AvailableBytes == nil || *disk.AvailableBytes != 0 || disk.TotalInodes != nil ||
		disk.AvailableInodes != nil {
		t.Fatalf("partially supported filesystem: %v", disk)
	}
	for _, output := range []string{"header\n100 101 20 21", "header\n9007199254740992 0 - -", "malformed"} {
		if invalid := filesystemHealth("/", output); invalid.TotalBytes != nil || invalid.AvailableBytes != nil {
			t.Fatalf("invalid measurements were fabricated: %v", invalid)
		}
	}
}
