package nodeinstall

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/brimblehq/anarchy/internal/nodepb"
)

// PhaseCiliumUpgrade moves the cluster's Cilium to a new release, before its nodes are upgraded. k3s applies the
// HelmChart manifest from the manifests folder of each control plane that has it, and re-applies that file when it
// restarts, so every control plane that holds the file must get the new one or a restart would roll Cilium back.
const PhaseCiliumUpgrade = "cilium-upgrade"

const ciliumManifestPath = "/var/lib/rancher/k3s/server/manifests/brimble-cilium.json"

// UpgradeCilium rewrites this control plane's Cilium manifest. The one given role server-init writes it even if it
// has none (it then owns the manifest) and waits for the new agents and operator to be ready. Others only replace a
// file they already hold.
func (i Installer) UpgradeCilium(ctx context.Context, plan *nodepb.InstallPlan) error {
	if i.Commands == nil || i.Options.Role != Server {
		return fmt.Errorf("only a control plane can upgrade Cilium")
	}
	chartArtifact := plan.GetCiliumChart()
	if plan.GetPhase() != PhaseCiliumUpgrade || plan.GetAssignmentId() == "" || plan.GetClusterId() == "" || plan.GetCiliumVersion() == "" ||
		chartArtifact == nil || !strings.HasPrefix(chartArtifact.GetUrl(), "https://") || len(chartArtifact.GetSha256()) != 64 {
		return fmt.Errorf("invalid Cilium upgrade assignment")
	}
	data, err := os.ReadFile(i.Files.Path(IntentPath))
	if err != nil {
		return fmt.Errorf("this node has no installation: %w", err)
	}
	var installed installation
	if json.Unmarshal(data, &installed) != nil || installed.ClusterID != plan.GetClusterId() || installed.Role != Server {
		return fmt.Errorf("this Cilium upgrade assignment does not match the node's installation")
	}
	lead := plan.GetRole() == "server-init"
	_, statErr := os.Stat(i.Files.Path(ciliumManifestPath))
	holds := statErr == nil
	if !lead && !holds {
		return nil
	}
	cache := i.Files.Path("/var/lib/rancher/brimble/cache/" + chartArtifact.GetSha256())
	if err := i.Fetcher.WithMirror(plan.GetDownloadMirror()).Fetch(ctx, chartArtifact, cache, 64<<20); err != nil {
		return err
	}
	chart, err := os.ReadFile(cache)
	if err != nil {
		return err
	}
	if err := checkChart(chart, "cilium", plan.GetCiliumVersion()); err != nil {
		return err
	}
	manifest, err := i.ciliumManifest(plan, chart)
	if err != nil {
		return err
	}
	if _, err := i.Files.Write(ciliumManifestPath, manifest, 0o600); err != nil {
		return err
	}
	if !lead {
		return nil
	}
	poll := i.Poll
	if poll <= 0 {
		poll = 5 * time.Second
	}
	for !i.ciliumReady(ctx, plan.GetCiliumVersion()) {
		select {
		case <-ctx.Done():
			return fmt.Errorf("waiting for Cilium %s to become ready: %w", plan.GetCiliumVersion(), ctx.Err())
		case <-time.After(poll):
		}
	}
	return nil
}
