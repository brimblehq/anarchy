package nodeinstall

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/brimblehq/anarchy/internal/nodepb"
)

// PhaseUpgrade moves an installed node to a new k3s release. Only the k3s version and its pinned files (binary,
// airgap images and, on control planes, the etcd tools) change: the node's identity, network settings and k3s config
// stay exactly as installed. The cluster service drains the node first and checks the order (control planes before
// workers, one minor at a time).
const PhaseUpgrade = "upgrade"

// Upgrade is safe to run twice: files already in place are left alone, and k3s is restarted only while the running
// kubelet isn't on the new version yet. It returns once the node is Ready on the new version (and, on a control
// plane, its etcd member is healthy and voting).
func (i Installer) Upgrade(ctx context.Context, plan *nodepb.InstallPlan) error {
	if i.Commands == nil {
		return fmt.Errorf("command runner is required")
	}
	if err := validateUpgradePlan(plan, i.Options.Role); err != nil {
		return err
	}
	data, err := os.ReadFile(i.Files.Path(IntentPath))
	if err != nil {
		return fmt.Errorf("this node has no installation to upgrade: %w", err)
	}
	var installed installation
	if err := json.Unmarshal(data, &installed); err != nil {
		return fmt.Errorf("installation record is unreadable: %w", err)
	}
	if installed.Owner != "brimble-node-installer-v1" || installed.Role != i.Options.Role || installed.ClusterID != plan.GetClusterId() ||
		installed.NodeName != plan.GetNodeName() {
		return fmt.Errorf("upgrade assignment does not match this node's installation")
	}
	if err := upgradeAllowed(installed.K3sVersion, plan.GetK3SVersion()); err != nil {
		return err
	}
	cache := func(a *nodepb.Artifact) string {
		return i.Files.Path("/var/lib/rancher/brimble/cache/" + a.GetSha256())
	}
	artifacts := []struct {
		a     *nodepb.Artifact
		limit int64
	}{{plan.GetK3SBinary(), 256 << 20}, {plan.GetK3SAirgapImages(), 2 << 30}}
	if i.Options.Role == Server {
		artifacts = append(artifacts, struct {
			a     *nodepb.Artifact
			limit int64
		}{plan.GetEtcdArchive(), 256 << 20})
	}
	// Everything is downloaded and checked before anything on the node changes.
	fetcher := i.Fetcher.WithMirror(plan.GetDownloadMirror())
	for _, artifact := range artifacts {
		if err := fetcher.Fetch(ctx, artifact.a, cache(artifact.a), artifact.limit); err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	next := installed
	next.K3sVersion, next.BinaryHash, next.ImagesHash = plan.GetK3SVersion(), plan.GetK3SBinary().GetSha256(), plan.GetK3SAirgapImages().GetSha256()
	if i.Options.Role == Server {
		next.EtcdHash = plan.GetEtcdArchive().GetSha256()
	}
	// The gate needs a k3s restart, which a real upgrade does anyway with the other control planes still serving.
	if i.wantsGate(plan) && i.runningVersion(ctx) != plan.GetK3SVersion() {
		admission, err := os.ReadFile(i.Files.Path(AdmissionConfigPath))
		next.Gate = next.Gate || err == nil && strings.Contains(string(admission), StaticPolicyDir)
	}
	// The record moves first, so a restart part way through still knows which release the node is going to.
	if next != installed {
		if err := i.saveRecord(next); err != nil {
			return err
		}
	}
	if _, err := i.Files.Copy(cache(plan.GetK3SAirgapImages()), "/var/lib/rancher/k3s/agent/images/brimble-images.tar.zst", plan.GetK3SAirgapImages().GetSha256(), 0o600); err != nil {
		return err
	}
	if _, err := i.Files.Copy(cache(plan.GetK3SBinary()), BinaryPath, plan.GetK3SBinary().GetSha256(), 0o755); err != nil {
		return err
	}
	if i.Options.Role == Server {
		if err := i.installEtcd(cache(plan.GetEtcdArchive())); err != nil {
			return err
		}
	}
	if next.Gate {
		// Nodes installed by an older agent also lack the automatic webhook fixes, which need the same restart.
		if _, err := i.installAdmission(plan); err != nil {
			return err
		}
		if err := i.updateGate(ctx, &next); err != nil {
			return err
		}
	}
	unit := "k3s"
	if i.Options.Role == Worker {
		unit = "k3s-agent"
	}
	if next.GatePending || i.runningVersion(ctx) != plan.GetK3SVersion() {
		if _, err := i.writeRegistries(plan); err != nil {
			return err
		}
		if _, err := i.Commands.Run(ctx, nil, "systemctl", "restart", "--no-block", unit); err != nil {
			return err
		}
	}
	if err := i.gateDone(&next); err != nil {
		return err
	}
	poll := i.Poll
	if poll <= 0 {
		poll = 5 * time.Second
	}
	for {
		health, err := i.Health(ctx)
		if err == nil && health.GetReady() && health.GetK3SVersion() == plan.GetK3SVersion() && i.runningVersion(ctx) == plan.GetK3SVersion() {
			if i.Options.Role == Worker {
				return nil
			}
			for _, member := range health.GetEtcdMembers() {
				if member.GetName() == plan.GetNodeName() && member.GetHealthy() && !member.GetLearner() {
					return nil
				}
			}
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("node did not come back Ready on %s: %w", plan.GetK3SVersion(), ctx.Err())
		case <-time.After(poll):
		}
	}
}

// runningVersion is the version the running kubelet reports for this node, empty when it can't be read. The binary
// on disk may already be newer than what runs.
func (i Installer) runningVersion(ctx context.Context) string {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	data, err := os.ReadFile(i.Files.Path(IntentPath))
	if err != nil {
		return ""
	}
	var record installation
	if json.Unmarshal(data, &record) != nil {
		return ""
	}
	kubeconfig := "/etc/rancher/k3s/k3s.yaml"
	if record.Role == Worker {
		kubeconfig = "/var/lib/rancher/k3s/agent/kubelet.kubeconfig"
	}
	out, err := i.Commands.Run(
		ctx,
		nil,
		i.Files.Path(BinaryPath),
		"kubectl",
		"--kubeconfig",
		i.Files.Path(kubeconfig),
		"--request-timeout=10s",
		"get",
		"node",
		record.NodeName,
		"-o",
		"jsonpath={.status.nodeInfo.kubeletVersion}",
	)
	if err != nil {
		return ""
	}
	version := strings.TrimSpace(string(out))
	if !releaseVersion.MatchString(version) {
		return ""
	}
	return version
}

func validateUpgradePlan(plan *nodepb.InstallPlan, role Role) error {
	if plan == nil || plan.GetPhase() != PhaseUpgrade || plan.GetAssignmentId() == "" || plan.GetClusterId() == "" || plan.GetNodeName() == "" {
		return fmt.Errorf("invalid upgrade assignment")
	}
	if !releaseVersion.MatchString(plan.GetK3SVersion()) {
		return fmt.Errorf("invalid k3s version %q", plan.GetK3SVersion())
	}
	pinned := []*nodepb.Artifact{plan.GetK3SBinary(), plan.GetK3SAirgapImages()}
	if role == Server {
		pinned = append(pinned, plan.GetEtcdArchive())
	}
	for _, artifact := range pinned {
		if artifact == nil || !strings.HasPrefix(artifact.GetUrl(), "https://") || len(artifact.GetSha256()) != 64 {
			return fmt.Errorf("upgrade assignment needs every pinned file with an https URL and a SHA-256")
		}
	}
	return nil
}

// upgradeAllowed refuses a downgrade and a skipped minor, whatever the cluster service sent. The same version is
// allowed, so a repeated assignment just checks the node.
func upgradeAllowed(from, to string) error {
	current, err := parseRelease(from)
	if err != nil {
		return fmt.Errorf("installed version: %w", err)
	}
	next, err := parseRelease(to)
	if err != nil {
		return err
	}
	switch {
	case next[0] != current[0]:
		return fmt.Errorf("a major version change (%s -> %s) is not supported", from, to)
	case next[1] > current[1]+1:
		return fmt.Errorf("upgrades move one minor at a time (%s -> %s)", from, to)
	case compareRelease(next, current) < 0:
		return fmt.Errorf("downgrades are not supported (%s -> %s)", from, to)
	}
	return nil
}

// parseRelease reads v1.36.6+k3s1 as [1 36 6 1].
func parseRelease(version string) ([4]int, error) {
	var parsed [4]int
	if !releaseVersion.MatchString(version) {
		return parsed, fmt.Errorf("invalid k3s version %q", version)
	}
	core, revision, _ := strings.Cut(strings.TrimPrefix(version, "v"), "+k3s")
	parts := strings.Split(core, ".")
	for index, part := range append(parts, revision) {
		value, err := strconv.Atoi(part)
		if err != nil {
			return parsed, fmt.Errorf("invalid k3s version %q", version)
		}
		parsed[index] = value
	}
	return parsed, nil
}

func compareRelease(a, b [4]int) int {
	for index := range a {
		if a[index] != b[index] {
			if a[index] < b[index] {
				return -1
			}
			return 1
		}
	}
	return 0
}
