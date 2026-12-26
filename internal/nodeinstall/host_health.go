package nodeinstall

import (
	"context"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/brimblehq/anarchy/internal/nodebaseline"
	"github.com/brimblehq/anarchy/internal/nodepatch"
	"github.com/brimblehq/anarchy/internal/nodepb"
)

// HostHealth is best effort. Missing probes remain absent/unknown; no command output or credentials are reported.
func (i Installer) HostHealth(ctx context.Context) *nodepb.HostHealth {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	host := i.Probe
	if host == nil {
		host = LocalProbe{}
	}
	health := &nodepb.HostHealth{K3SServiceState: "unknown"}
	o := (nodebaseline.Engine{Root: i.Files.Root}).Observe(!i.Options.RequireInstanceData)
	health.NodeOs = &nodepb.NodeOSHealth{
		BaselineVersion: o.Version,
		Status:          o.Status,
		OsRelease:       o.OS,
		Kernel:          o.Kernel,
		Arch:            o.Arch,
		InstanceId:      o.InstanceID,
		RebootRequired:  o.RebootRequired,
		PatchPolicy:     o.PatchPolicy,
	}
	health.NodeOs.AppliedPatchId, health.NodeOs.RuntimeRestartRequired = (nodepatch.Patcher{Root: i.Files.Root}).Observe()
	if data, err := host.ReadFile(i.Files.Path("/proc/meminfo")); err == nil {
		for _, line := range strings.Split(string(data), "\n") {
			fields := strings.Fields(line)
			if len(fields) != 3 || fields[2] != "kB" {
				continue
			}
			value, err := strconv.ParseUint(fields[1], 10, 64)
			if err != nil || value >= 1<<43 {
				continue
			}
			value *= 1024
			switch fields[0] {
			case "MemTotal:":
				health.MemoryTotalBytes = &value
			case "MemAvailable:":
				health.MemoryAvailableBytes = &value
			}
		}
	}
	if health.MemoryTotalBytes != nil && health.MemoryAvailableBytes != nil && *health.MemoryAvailableBytes > *health.MemoryTotalBytes {
		health.MemoryAvailableBytes = nil
	}
	unit := "k3s"
	if i.Options.Role == Worker {
		unit = "k3s-agent"
	}
	// systemctl is-active returns a nonzero exit status for known inactive/failed states; retain its bounded value.
	state, _ := host.Run(ctx, "systemctl", "is-active", unit)
	switch strings.TrimSpace(state) {
	case "active", "inactive", "failed", "activating", "deactivating":
		health.K3SServiceState = strings.TrimSpace(state)
	}
	if clock, err := host.Run(ctx, "timedatectl", "show", "--property=NTPSynchronized", "--value"); err == nil {
		switch strings.TrimSpace(clock) {
		case "yes":
			v := true
			health.ClockSynchronized = &v
		case "no":
			v := false
			health.ClockSynchronized = &v
		}
	}
	for _, path := range []string{"/", "/var/lib", "/var/lib/rancher/k3s"} {
		// df reports the containing filesystem for each actual data path; never substitute invented free space.
		entry := &nodepb.FilesystemHealth{Path: path}
		output, err := host.Run(ctx, "df", "--output=size,avail,itotal,iavail", "-B1", filepath.Clean(i.Files.Path(path)))
		if err == nil {
			entry = filesystemHealth(path, output)
		}
		health.Filesystems = append(health.Filesystems, entry)
	}
	return health
}

func filesystemHealth(path, output string) *nodepb.FilesystemHealth {
	entry := &nodepb.FilesystemHealth{Path: path}
	lines := strings.Split(strings.TrimSpace(output), "\n")
	if len(lines) < 2 {
		return entry
	}
	fields := strings.Fields(lines[len(lines)-1])
	if len(fields) != 4 {
		return entry
	}
	pair := func(total, available string) (*uint64, *uint64) {
		t, e1 := strconv.ParseUint(total, 10, 64)
		a, e2 := strconv.ParseUint(available, 10, 64)
		if e1 != nil || e2 != nil || t >= 1<<53 || a > t {
			return nil, nil
		}
		return &t, &a
	}
	entry.TotalBytes, entry.AvailableBytes = pair(fields[0], fields[1])
	// Some filesystems do not expose inode counts; preserve their valid byte measurements.
	entry.TotalInodes, entry.AvailableInodes = pair(fields[2], fields[3])
	return entry
}
