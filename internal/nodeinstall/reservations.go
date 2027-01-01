package nodeinstall

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/brimblehq/anarchy/internal/nodepb"
)

const PhaseReservations = "reservations"

// Sum all tiers before rounding upward to whole millicores and MiB.
func floor(cores, mib int64) *nodepb.NodeResources {
	cpu := 60 + min(max(cores-1, 0), 1)*10 + min(max(cores-2, 0), 2)*5 + (max(cores-4, 0)*5+1)/2
	mem := (min(mib, 4096)*25 + min(max(mib-4096, 0), 4096)*20 + min(max(mib-8192, 0), 8192)*10 + min(max(mib-16384, 0), 114688)*6 + max(mib-131072, 0)*2 + 99) / 100
	return &nodepb.NodeResources{FloorCpuMillis: int32(cpu), FloorMemoryMib: int32(mem), CapacityCpuMillis: int32(cores * 1000), CapacityMemoryMib: int32(mib)}
}

func reservations(probe Probe, p *nodepb.InstallPlan) (*nodepb.NodeResources, error) {
	if probe == nil {
		return nil, fmt.Errorf("machine probe required")
	}
	_, _, _, cores := probe.Platform()
	data, err := probe.ReadFile("/proc/meminfo")
	if err != nil {
		return nil, fmt.Errorf("cannot determine machine capacity: %w", err)
	}
	var kb int64
	for line := range strings.SplitSeq(string(data), "\n") {
		if strings.HasPrefix(line, "MemTotal:") {
			_, err = fmt.Sscanf(line, "MemTotal: %d kB", &kb)
			break
		}
	}
	if err != nil || cores < 1 || cores > 1000000 || kb < 1024 || kb>>10 > 1<<30 {
		return nil, fmt.Errorf("cannot determine machine capacity")
	}
	r := floor(int64(cores), kb>>10)
	cpu, mem := max(r.FloorCpuMillis, p.GetReservedCpuMillis()), max(r.FloorMemoryMib, p.GetReservedMemoryMib())
	r.EvictionMemoryMib = min(1024, max(200, r.CapacityMemoryMib/20))
	if cpu >= r.CapacityCpuMillis || mem >= r.CapacityMemoryMib-r.EvictionMemoryMib {
		return nil, fmt.Errorf("reservations leave no allocatable capacity")
	}
	// Keep a third for host services including the node agent, WireGuard and SSH.
	r.SystemCpuMillis, r.SystemMemoryMib = cpu/3, mem/3
	r.KubeCpuMillis, r.KubeMemoryMib = cpu-r.SystemCpuMillis, mem-r.SystemMemoryMib
	return r, nil
}

func reservationArgs(r *nodepb.NodeResources) []string {
	return []string{fmt.Sprintf("kube-reserved=cpu=%dm,memory=%dMi", r.KubeCpuMillis, r.KubeMemoryMib),
		fmt.Sprintf("system-reserved=cpu=%dm,memory=%dMi", r.SystemCpuMillis, r.SystemMemoryMib),
		fmt.Sprintf(
			"eviction-hard=memory.available<%dMi,nodefs.available<10%%,nodefs.inodesFree<5%%,imagefs.available<15%%,imagefs.inodesFree<5%%",
			r.EvictionMemoryMib,
		),
		"enforce-node-allocatable=pods"}
}

func observedResources(probe Probe, args []string) *nodepb.NodeResources {
	r, err := reservations(probe, nil)
	if err != nil {
		return nil
	}
	r.KubeCpuMillis, r.KubeMemoryMib, r.SystemCpuMillis, r.SystemMemoryMib, r.EvictionMemoryMib = 0, 0, 0, 0, 0
	for _, s := range args {
		switch {
		case strings.HasPrefix(s, "kube-reserved="):
			_, err = fmt.Sscanf(s, "kube-reserved=cpu=%dm,memory=%dMi", &r.KubeCpuMillis, &r.KubeMemoryMib)
		case strings.HasPrefix(s, "system-reserved="):
			_, err = fmt.Sscanf(s, "system-reserved=cpu=%dm,memory=%dMi", &r.SystemCpuMillis, &r.SystemMemoryMib)
		case strings.HasPrefix(s, "eviction-hard="):
			_, err = fmt.Sscanf(s, "eviction-hard=memory.available<%dMi", &r.EvictionMemoryMib)
		}
		if err != nil {
			return nil
		}
	}
	return r
}

func (i Installer) ApplyReservations(ctx context.Context, p *nodepb.InstallPlan) error {
	if p.GetPhase() != PhaseReservations || p.GetAssignmentId() == "" || i.Commands == nil {
		return fmt.Errorf("invalid reservation assignment")
	}
	raw, err := os.ReadFile(i.Files.Path(IntentPath))
	if err != nil {
		return err
	}
	var record installation
	if json.Unmarshal(raw, &record) != nil || record.Owner != "brimble-node-installer-v1" || record.NodeName != p.GetNodeName() ||
		record.ClusterID != p.GetClusterId() ||
		record.Role != i.Options.Role {
		return fmt.Errorf("reservation assignment does not match installation")
	}
	r, err := reservations(i.Probe, p)
	if err != nil {
		return err
	}
	raw, err = os.ReadFile(i.Files.Path(ConfigPath))
	if err != nil {
		return err
	}
	var config map[string]any
	if json.Unmarshal(raw, &config) != nil || config == nil {
		return fmt.Errorf("invalid installed config")
	}
	var current []string
	if v, ok := config["kubelet-arg"]; ok {
		list, ok := v.([]any)
		if !ok {
			return fmt.Errorf("invalid kubelet arguments")
		}
		for _, v := range list {
			arg, ok := v.(string)
			if !ok {
				return fmt.Errorf("invalid kubelet argument")
			}
			current = append(current, arg)
		}
	}
	old := observedResources(i.Probe, current)
	if old == nil || old.KubeCpuMillis+old.SystemCpuMillis > r.KubeCpuMillis+r.SystemCpuMillis ||
		old.KubeMemoryMib+old.SystemMemoryMib > r.KubeMemoryMib+r.SystemMemoryMib {
		return fmt.Errorf("cannot reduce existing reservations")
	}
	args := reservationArgs(r)
	for _, arg := range current {
		key, _, _ := strings.Cut(arg, "=")
		switch key {
		case "kube-reserved", "system-reserved", "eviction-hard", "enforce-node-allocatable":
			continue
		}
		args = append(args, arg)
	}
	config["kubelet-arg"] = args
	encoded, err := json.MarshalIndent(config, "", "  ")
	if err != nil {
		return err
	}
	hash := fmt.Sprintf("%x", sha256.Sum256(encoded))
	// A matching intent is written only after the restart succeeds. A crash before
	// that point replays the restart even if the config was already written.
	if record.ConfigHash == hash && string(raw) == string(encoded) {
		return nil
	}
	if _, err = i.Files.Write(ConfigPath, encoded, 0600); err != nil {
		return err
	}
	if err = i.restartAndWait(ctx, record); err != nil {
		return err
	}
	record.ConfigHash, record.LoadedConfigHash = hash, hash
	if record.LoadedFilesHash, err = i.startupFilesHash(); err != nil {
		return err
	}
	return i.saveRecord(record)
}

// restartAndWait returns once k3s is healthy again, however long it takes within ctx. A plain "systemctl restart" waits
// too, but a control plane can need longer than one command may run.
func (i Installer) restartAndWait(ctx context.Context, record installation) error {
	unit := unitName(record.Role)
	before, err := i.invocation(ctx, unit)
	if err != nil {
		return err
	}
	if _, err := i.Commands.Run(ctx, nil, "systemctl", "restart", "--no-block", unit); err != nil {
		return err
	}
	poll := i.Poll
	if poll <= 0 {
		poll = 5 * time.Second
	}
	for {
		// Until the old process stops, its good health says nothing about the new settings.
		current, err := i.invocation(ctx, unit)
		if err == nil && current != "" && current != before && i.healthyAgain(ctx, unit, record) {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("node did not come back Ready after the restart: %w", ctx.Err())
		case <-time.After(poll):
		}
	}
}

func (i Installer) healthyAgain(ctx context.Context, unit string, record installation) bool {
	if _, err := i.Commands.Run(ctx, nil, "systemctl", "is-active", "--quiet", unit); err != nil {
		return false
	}
	health, err := i.Health(ctx)
	if err != nil || !health.GetReady() {
		return false
	}
	if record.Role == Worker {
		return true
	}
	for _, member := range health.GetEtcdMembers() {
		if member.GetName() == record.NodeName && member.GetHealthy() && !member.GetLearner() {
			return true
		}
	}
	return false
}

// invocation is systemd's ID for this start of the unit. It is empty when the unit hasn't started since boot.
func (i Installer) invocation(ctx context.Context, unit string) (string, error) {
	out, err := i.Commands.Run(ctx, nil, "systemctl", "show", "--property=InvocationID", "--value", unit)
	if err != nil {
		return "", fmt.Errorf("cannot read when %s last started: %w", unit, err)
	}
	return strings.TrimSpace(string(out)), nil
}
