package nodeinstall

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"github.com/brimblehq/anarchy/internal/nodepb"
	"io"
	"os"
)

// CacheRecovery downloads only pinned artifacts into the private cache. It never
// starts k3s or replaces the running binary/configuration.
func (i Installer) CacheRecovery(ctx context.Context, p *nodepb.InstallPlan) error {
	if err := ValidatePlan(p, i.Options.Role, i.Options.RequireInstanceData); err != nil {
		return err
	}
	if old, err := os.ReadFile(i.Files.Path(IntentPath)); err == nil {
		var record InstallRecord
		if json.Unmarshal(old, &record) != nil || record.Owner != "brimble-node-installer-v1" || record.ClusterID != p.GetClusterId() ||
			record.NodeName != p.GetNodeName() ||
			record.K3sVersion != p.GetK3SVersion() {
			return errors.New("installed identity/version differs from recovery intent")
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	artifacts := []struct {
		a     *nodepb.Artifact
		limit int64
	}{{p.GetK3SBinary(), 256 << 20}, {p.GetK3SAirgapImages(), 2 << 30}}
	if i.Options.Role == Server {
		artifacts = append(artifacts, struct {
			a     *nodepb.Artifact
			limit int64
		}{p.GetEtcdArchive(), 256 << 20})
	}
	ctx = WithAssignmentDownloads(ctx)
	fetcher := i.Fetcher.WithMirror(p.GetDownloadMirror())
	for _, artifact := range artifacts {
		if err := fetcher.Fetch(ctx, artifact.a, i.Files.Path("/var/lib/rancher/brimble/cache/"+artifact.a.GetSha256()), artifact.limit); err != nil {
			return err
		}
	}
	if i.Options.Role == Server {
		if err := i.installEtcdInto(i.Files.Path("/var/lib/rancher/brimble/cache/"+p.GetEtcdArchive().GetSha256()), "/var/lib/rancher/brimble/cache/tools/"+p.GetEtcdArchive().GetSha256()+"/brimble-"); err != nil {
			return err
		}
	}
	return nil
}

// StageRecovery is callable only while the recovery executor holds this machine.
// It reuses the installer's artifacts/configuration and does not start a service.
func (i Installer) StageRecovery(ctx context.Context, p *nodepb.InstallPlan) error {
	if err := ValidatePlan(p, i.Options.Role, i.Options.RequireInstanceData); err != nil {
		return err
	}
	config, err := BuildConfig(i.Probe, p)
	if err != nil {
		return err
	}
	var values map[string]any
	if err = json.Unmarshal(config, &values); err != nil {
		return err
	}
	if i.Options.Role == Server {
		values["disable-agent"] = true
	}
	config, err = json.MarshalIndent(values, "", "  ")
	if err != nil {
		return err
	}
	cache := func(a *nodepb.Artifact) string {
		return i.Files.Path("/var/lib/rancher/brimble/cache/" + a.GetSha256())
	}
	if _, err = i.Files.Copy(cache(p.GetK3SBinary()), BinaryPath, p.GetK3SBinary().GetSha256(), 0755); err != nil {
		return err
	}
	if _, err = i.Files.Copy(cache(p.GetK3SAirgapImages()), "/var/lib/rancher/k3s/agent/images/brimble-images.tar.zst", p.GetK3SAirgapImages().GetSha256(), 0600); err != nil {
		return err
	}
	if i.Options.Role == Server {
		if err = i.installEtcd(cache(p.GetEtcdArchive())); err != nil {
			return err
		}
		if err := i.installStorageWarning(p); err != nil {
			return err
		}
		audit := recoveryAuditPolicy()
		if _, err = i.Files.Write("/var/lib/rancher/k3s/server/audit-policy.yaml", audit, 0600); err != nil {
			return err
		}
		if err = os.MkdirAll(i.Files.Path("/var/lib/rancher/k3s/server/logs"), 0700); err != nil {
			return err
		}
		// A replacement machine never ran Install, and the config below points the API server at these files.
		if _, err = i.installAdmission(p); err != nil {
			return err
		}
	}
	if i.wantsGate(p) {
		// The recovery executor reloads systemd and starts k3s, which starts the gate.
		files, err := i.gateFiles()
		if err != nil {
			return err
		}
		if err := i.writeGateFiles(files); err != nil {
			return err
		}
	}
	if _, err = i.Files.Write(ConfigPath, config, 0600); err != nil {
		return err
	}
	if _, err = i.writeRegistries(p); err != nil {
		return err
	}
	unit := "k3s"
	if i.Options.Role == Worker {
		unit = "k3s-agent"
	}
	if _, err = i.Files.Write("/etc/systemd/system/"+unit+".service", Unit(i.Options.Role), 0644); err != nil {
		return err
	}
	// Record the lifecycle-authorized identity without reusing normal install's
	// immutable intent guard to overwrite data or start a founder on a peer.
	hash := sha256.Sum256(config)
	record := installation{
		InstallRecord: InstallRecord{
			Owner:      "brimble-node-installer-v1",
			Role:       i.Options.Role,
			ClusterID:  p.GetClusterId(),
			NodeName:   p.GetNodeName(),
			K3sVersion: p.GetK3SVersion(),
		},
		ConfigHash:  hex.EncodeToString(hash[:]),
		BinaryHash:  p.GetK3SBinary().GetSha256(),
		ImagesHash:  p.GetK3SAirgapImages().GetSha256(),
		EtcdHash:    p.GetEtcdArchive().GetSha256(),
		CiliumHash:  p.GetCiliumChart().GetSha256(),
		PodCIDR:     p.GetPodCidr(),
		ServiceCIDR: p.GetServiceCidr(),
		CiliumMTU:   p.GetCiliumMtu(),
		Gate:        i.wantsGate(p),
		// A gate that was already running keeps its old files until the next install or upgrade restarts it.
		GatePending: i.wantsGate(p),
	}
	data, _ := json.Marshal(record)
	_, err = i.Files.Write(IntentPath, data, 0600)
	return err
}

// EnableRecoveryAgents restores the canonical ordinary configuration and its
// immutable intent together. The caller retains the host recovery hold until
// the new service state and external resource checks have been observed.
func (i Installer) EnableRecoveryAgents(p *nodepb.InstallPlan) error {
	if err := ValidatePlan(p, i.Options.Role, i.Options.RequireInstanceData); err != nil {
		return err
	}
	data, err := os.ReadFile(i.Files.Path(IntentPath))
	if err != nil {
		return err
	}
	var record installation
	if json.Unmarshal(data, &record) != nil || record.Owner != "brimble-node-installer-v1" || record.ClusterID != p.GetClusterId() ||
		record.NodeName != p.GetNodeName() ||
		record.K3sVersion != p.GetK3SVersion() ||
		record.BinaryHash != p.GetK3SBinary().GetSha256() ||
		record.ImagesHash != p.GetK3SAirgapImages().GetSha256() {
		return errors.New("recovery installation intent changed")
	}
	config, err := BuildConfig(i.Probe, p)
	if err != nil {
		return err
	}
	if _, err = i.Files.Write(ConfigPath, config, 0600); err != nil {
		return err
	}
	hash := sha256.Sum256(config)
	record.ConfigHash = hex.EncodeToString(hash[:])
	data, err = json.Marshal(record)
	if err != nil {
		return err
	}
	_, err = i.Files.Write(IntentPath, data, 0600)
	return err
}

// InspectRecoverySnapshot uses an isolated copy of the pinned etcd tools and
// leaves the tools of a running server unchanged.
func (i Installer) InspectRecoverySnapshot(ctx context.Context, p *nodepb.InstallPlan, snapshot string, revision *int64) error {
	archive := i.Files.Path("/var/lib/rancher/brimble/cache/" + p.GetEtcdArchive().GetSha256())
	f, err := os.Open(archive)
	if err != nil {
		return err
	}
	h := sha256.New()
	n, err := io.Copy(h, io.LimitReader(f, (256<<20)+1))
	_ = f.Close()
	if err != nil || n > 256<<20 || hex.EncodeToString(h.Sum(nil)) != p.GetEtcdArchive().GetSha256() {
		return errors.New("pinned etcd archive integrity failed")
	}
	prefix := "/var/lib/rancher/brimble/cache/tools/" + p.GetEtcdArchive().GetSha256() + "/brimble-"
	if err = i.installEtcdInto(archive, prefix); err != nil {
		return err
	}
	data, err := i.Commands.Run(ctx, nil, i.Files.Path(prefix+"etcdutl"), "snapshot", "status", snapshot, "--write-out=json")
	if err != nil {
		return errors.New("snapshot database inspection failed")
	}
	var status struct {
		Revision int64 `json:"revision"`
	}
	if json.Unmarshal(data, &status) != nil || status.Revision < 1 {
		return errors.New("invalid snapshot revision")
	}
	*revision = status.Revision
	return nil
}

func recoveryAuditPolicy() []byte {
	audit, _ := json.Marshal(
		map[string]any{
			"apiVersion": "audit.k8s.io/v1",
			"kind":       "Policy",
			"rules": []any{
				map[string]any{
					"level": "Metadata",
					"resources": []any{
						map[string]any{"group": "", "resources": []string{"secrets", "serviceaccounts/token"}},
						map[string]any{"group": "authentication.k8s.io", "resources": []string{"tokenreviews"}},
					},
				},
				map[string]any{"level": "Metadata", "verbs": []string{"create", "update", "patch", "delete", "deletecollection"}},
				map[string]any{"level": "Metadata"},
			},
		},
	)
	return audit
}
