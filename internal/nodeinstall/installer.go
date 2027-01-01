package nodeinstall

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/brimblehq/anarchy/internal/nodenetguard"
	"github.com/brimblehq/anarchy/internal/nodepb"
	"github.com/brimblehq/anarchy/internal/nodeuninstall"
)

type CommandRunner interface {
	Run(context.Context, []byte, string, ...string) ([]byte, error)
}
type LocalRunner struct{}

type Installer struct {
	// AppEgress is explicit opt-in; ordinary managed and BYO installs retain
	// their baseline Cilium and systemd configuration.
	AppEgress bool
	Files     Files
	Probe     Probe
	Commands  CommandRunner
	Fetcher   Fetcher
	Options   Options
	Poll      time.Duration
	// Peers reports what this node's WireGuard sees of the other nodes, sent with every health report.
	Peers PeerReporter
	// AgentVersion and Capabilities go with every health report: the cluster service only assigns maintenance
	// phases this agent listed.
	AgentVersion string
	Capabilities []string
	// GateServing waits until the deny gate answers with this certificate; nil asks the gate on this machine.
	GateServing func(ctx context.Context, certificate []byte) error
}

type PeerReporter interface {
	PeerStatus(ctx context.Context) ([]*nodepb.WireGuardPeerStatus, error)
	PeerRuleDrops(ctx context.Context) ([]*nodepb.PeerRuleDrops, error)
}

type installation struct {
	AppEgress bool `json:"appEgress,omitempty"`
	// Gate is set where the deny gate is installed. Nodes installed before it existed get it at their next upgrade.
	Gate bool `json:"gate,omitempty"`
	// GatePending is set before the gate's files change, until the gate and k3s have both been restarted with them.
	GatePending bool `json:"gatePending,omitempty"`
	InstallRecord
	ConfigHash string `json:"configHash"`
	// LoadedConfigHash is the config k3s last became healthy with. It differs from ConfigHash when the agent stopped
	// between writing the config and restarting k3s, which may then still run with the old settings.
	LoadedConfigHash string `json:"loadedConfigHash,omitempty"`
	// LoadedFilesHash is the same for every file in startupFiles.
	LoadedFilesHash string `json:"loadedFilesHash,omitempty"`

	BinaryHash  string `json:"binaryHash"`
	ImagesHash  string `json:"imagesHash"`
	EtcdHash    string `json:"etcdHash"`
	CiliumHash  string `json:"ciliumHash"`
	PodCIDR     string `json:"podCidr,omitempty"`
	ServiceCIDR string `json:"serviceCidr,omitempty"`
	CiliumMTU   uint32 `json:"ciliumMtu,omitempty"`
}

func (i Installer) Install(ctx context.Context, plan *nodepb.InstallPlan) (*nodepb.Health, error) {
	if i.Probe == nil || i.Commands == nil {
		return nil, fmt.Errorf("preflight probe and command runner are required")
	}
	if err := ValidatePlan(plan, i.Options.Role, i.Options.RequireInstanceData); err != nil {
		return nil, err
	}
	config, err := BuildConfig(i.Probe, plan)
	if err != nil {
		return nil, err
	}
	configHash := sha256.Sum256(config)
	intent := installation{
		InstallRecord: InstallRecord{
			Owner:      "brimble-node-installer-v1",
			Role:       i.Options.Role,
			ClusterID:  plan.GetClusterId(),
			NodeName:   plan.GetNodeName(),
			K3sVersion: plan.GetK3SVersion(),
		},
		ConfigHash:  hex.EncodeToString(configHash[:]),
		BinaryHash:  plan.GetK3SBinary().GetSha256(),
		ImagesHash:  plan.GetK3SAirgapImages().GetSha256(),
		EtcdHash:    plan.GetEtcdArchive().GetSha256(),
		CiliumHash:  plan.GetCiliumChart().GetSha256(),
		PodCIDR:     plan.GetPodCidr(),
		ServiceCIDR: plan.GetServiceCidr(),
		CiliumMTU:   plan.GetCiliumMtu(),
	}
	intent.AppEgress, intent.Gate = i.AppEgress, i.wantsGate(plan)
	if old, err := os.ReadFile(i.Files.Path(IntentPath)); err == nil {
		var existing installation
		decodeErr := json.Unmarshal(old, &existing)
		intent.Gate, intent.GatePending = existing.Gate, existing.GatePending
		intent.LoadedConfigHash, intent.LoadedFilesHash = existing.LoadedConfigHash, existing.LoadedFilesHash
		// k3s was never healthy with the saved config, so nothing depends on it yet. The control plane this server had to
		// join through may be gone by now, and only a new address lets it join at all.
		if plan.GetBringYourOwn() && existing.LoadedConfigHash == "" {
			existing.ConfigHash = intent.ConfigHash
		}
		if decodeErr != nil || existing != intent {
			return nil, fmt.Errorf("UNIMPLEMENTED: changing an installed node's identity, version or configuration requires a lifecycle operation")
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	options := i.Options
	options.JoinURL = plan.GetJoinUrl()
	preflight, err := Preflight(ctx, i.Probe, options)
	if err != nil {
		return nil, err
	}
	if !preflight.Passed() {
		return nil, fmt.Errorf("preflight failed before mutation: %s", strings.Join(preflight.Failures(), "; "))
	}
	hostname, err := i.Probe.Run(ctx, "hostname")
	if err != nil || strings.ToLower(strings.TrimSpace(hostname)) != plan.GetNodeName() {
		return nil, fmt.Errorf("assigned node name does not match this machine's hostname")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if intent.LoadedFilesHash == "" && intent.LoadedConfigHash == intent.ConfigHash {
		// Installed before this hash existed: k3s runs with the files as they are now, before the writes below.
		if intent.LoadedFilesHash, err = i.startupFilesHash(); err != nil {
			return nil, err
		}
	}
	if err := i.saveRecord(intent); err != nil {
		return nil, err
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
	if plan.GetRole() == "server-init" {
		artifacts = append(artifacts, struct {
			a     *nodepb.Artifact
			limit int64
		}{plan.GetCiliumChart(), 64 << 20})
	}
	fetcher := i.Fetcher.WithMirror(plan.GetDownloadMirror())
	for _, artifact := range artifacts {
		if err := fetcher.Fetch(ctx, artifact.a, cache(artifact.a), artifact.limit); err != nil {
			return nil, err
		}
	}
	var cilium []byte
	if plan.GetRole() == "server-init" {
		chart, err := os.ReadFile(cache(plan.GetCiliumChart()))
		if err != nil {
			return nil, err
		}
		if err := checkChart(chart, "cilium", plan.GetCiliumVersion()); err != nil {
			return nil, err
		}
		cilium, err = i.ciliumManifest(plan, chart)
		if err != nil {
			return nil, err
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	changed, err := i.Files.Copy(cache(plan.GetK3SBinary()), BinaryPath, plan.GetK3SBinary().GetSha256(), 0o755)
	if err != nil {
		return nil, err
	}
	imagesChanged, err := i.Files.Copy(
		cache(plan.GetK3SAirgapImages()),
		"/var/lib/rancher/k3s/agent/images/brimble-images.tar.zst",
		plan.GetK3SAirgapImages().GetSha256(),
		0o600,
	)
	if err != nil {
		return nil, err
	}
	changed = changed || imagesChanged
	if i.Options.Role == Server {
		admissionChanged, err := i.installAdmission(plan)
		if err != nil {
			return nil, err
		}
		changed = changed || admissionChanged
	}
	if intent.Gate {
		if err := i.updateGate(ctx, &intent); err != nil {
			return nil, err
		}
		changed = changed || intent.GatePending
	}
	configChanged, err := i.Files.Write(ConfigPath, config, 0o600)
	if err != nil {
		return nil, err
	}
	changed = changed || configChanged
	registriesChanged, err := i.writeRegistries(plan)
	if err != nil {
		return nil, err
	}
	changed = changed || registriesChanged
	unit := unitName(i.Options.Role)
	unitChanged, err := i.Files.Write(unitPath(i.Options.Role), Unit(i.Options.Role), 0o644)
	if err != nil {
		return nil, err
	}
	changed = changed || unitChanged
	if i.Options.Role == Server {
		if err := i.installEtcd(cache(plan.GetEtcdArchive())); err != nil {
			return nil, err
		}
		if err := i.installStorageWarning(plan); err != nil {
			return nil, err
		}
		audit := recoveryAuditPolicy()
		auditChanged, err := i.Files.Write(auditPolicyPath, audit, 0o600)
		if err != nil {
			return nil, err
		}
		changed = changed || auditChanged
		if err := os.MkdirAll(i.Files.Path("/var/lib/rancher/k3s/server/logs"), 0o700); err != nil {
			return nil, err
		}
		if cilium != nil {
			if _, err := i.Files.Write("/var/lib/rancher/k3s/server/manifests/brimble-cilium.json", cilium, 0o600); err != nil {
				return nil, err
			}
		}
		// Every server writes the network rules (not only the first), so losing the first server loses nothing.
		// k3s applies the file and retries until Cilium's policy types exist; no restart is needed.
		guardrails, err := nodenetguard.Manifest()
		if err != nil {
			return nil, err
		}
		if _, err := i.Files.Write(nodenetguard.ManifestPath, guardrails, 0o600); err != nil {
			return nil, err
		}
	}
	if _, err := i.Commands.Run(ctx, nil, "systemctl", "daemon-reload"); err != nil {
		return nil, err
	}
	if _, err := i.Commands.Run(ctx, nil, "systemctl", "enable", unit); err != nil {
		return nil, err
	}
	filesHash, err := i.startupFilesHash()
	if err != nil {
		return nil, err
	}
	_, activeErr := i.Commands.Run(ctx, nil, "systemctl", "is-active", "--quiet", unit)
	if changed || activeErr != nil || intent.LoadedConfigHash != intent.ConfigHash || intent.LoadedFilesHash != filesHash {
		if _, err := i.Commands.Run(ctx, nil, "systemctl", "restart", "--no-block", unit); err != nil {
			return nil, err
		}
	}
	if err := i.gateDone(&intent); err != nil {
		return nil, err
	}
	poll := i.Poll
	if poll <= 0 {
		poll = 5 * time.Second
	}
	for {
		health, err := i.Health(ctx)
		if err == nil && health.GetReady() && health.GetK3SVersion() == plan.GetK3SVersion() &&
			(plan.GetRole() != "server-init" || i.ciliumReady(ctx, plan.GetCiliumVersion())) {
			healthy := i.Options.Role == Worker
			for _, member := range health.GetEtcdMembers() {
				if member.GetName() == plan.GetNodeName() && member.GetHealthy() && !member.GetLearner() && health.GetCaCertificate() != "" {
					healthy = true
				}
			}
			if healthy {
				intent.LoadedConfigHash, intent.LoadedFilesHash = intent.ConfigHash, filesHash
				return health, i.saveRecord(intent)
			}
		}
		select {
		case <-ctx.Done():
			return health, ctx.Err()
		case <-time.After(poll):
		}
	}
}

const auditPolicyPath = "/var/lib/rancher/k3s/server/audit-policy.yaml"

// startupFiles are the files k3s reads only when it starts. The binary and images have their own hashes.
func (i Installer) startupFiles() []string {
	files := []string{ConfigPath, unitPath(Server), AdmissionConfigPath, auditPolicyPath}
	if i.Options.Role == Worker {
		files = []string{ConfigPath, unitPath(Worker)}
	}
	// Listed only where it exists, so nodes without a mirror keep the hash they already saved and aren't restarted.
	if _, err := os.Stat(i.Files.Path(RegistriesPath)); err == nil {
		files = append(files, RegistriesPath)
	}
	return files
}

func (i Installer) startupFilesHash() (string, error) {
	sum := sha256.New()
	for _, name := range i.startupFiles() {
		data, err := os.ReadFile(i.Files.Path(name))
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		fmt.Fprintf(sum, "%s %d %x\n", name, len(data), sha256.Sum256(data))
	}
	return hex.EncodeToString(sum.Sum(nil)), nil
}

func unitName(role Role) string {
	if role == Worker {
		return "k3s-agent"
	}
	return "k3s"
}

func unitPath(role Role) string { return "/etc/systemd/system/" + unitName(role) + ".service" }

func (i Installer) saveRecord(record installation) error {
	encoded, err := json.MarshalIndent(record, "", "  ")
	if err != nil {
		return err
	}
	_, err = i.Files.Write(IntentPath, encoded, 0o600)
	return err
}

func (i Installer) installEtcd(path string) error {
	return i.installEtcdInto(path, "/usr/local/bin/brimble-")
}

func (i Installer) installEtcdInto(path, prefix string) error {
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer func() { _ = file.Close() }()
	compressed, err := gzip.NewReader(file)
	if err != nil {
		return err
	}
	defer func() { _ = compressed.Close() }()
	reader := tar.NewReader(io.LimitReader(compressed, 256<<20))
	found := map[string]bool{}
	for {
		header, err := reader.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		name := filepath.Base(header.Name)
		if name != "etcdctl" && name != "etcdutl" {
			continue
		}
		if header.Typeflag != tar.TypeReg || header.Size < 1 || header.Size > 128<<20 {
			return fmt.Errorf("invalid etcd tool archive entry")
		}
		data, err := io.ReadAll(io.LimitReader(reader, (128<<20)+1))
		if err != nil {
			return err
		}
		if _, err := i.Files.Write(prefix+name, data, 0o755); err != nil {
			return err
		}
		found[name] = true
	}
	if !found["etcdctl"] || !found["etcdutl"] {
		return fmt.Errorf("pinned archive is missing etcd tools")
	}
	return nil
}

func checkChart(data []byte, name, version string) error {
	_, err := ChartMetadata(data, name, version)
	return err
}

// ChartMetadata validates the root metadata of a checksum-verified Helm archive.
func ChartMetadata(data []byte, name, version string) (map[string]string, error) {
	reader, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("invalid Helm chart: %w", err)
	}
	defer func() { _ = reader.Close() }()
	archive := tar.NewReader(io.LimitReader(reader, 128<<20))
	for {
		header, err := archive.Next()
		if err != nil {
			return nil, fmt.Errorf("chart metadata not found: %w", err)
		}
		if header.Name != name+"/Chart.yaml" {
			continue
		}
		if header.Typeflag != tar.TypeReg || header.Size > 65536 {
			return nil, fmt.Errorf("invalid chart metadata")
		}
		metadata, err := io.ReadAll(io.LimitReader(archive, 65537))
		if err != nil {
			return nil, err
		}
		values := map[string]string{}
		for line := range strings.SplitSeq(string(metadata), "\n") {
			if len(line) > 0 && line[0] != ' ' && line[0] != '\t' {
				key, value, ok := strings.Cut(line, ":")
				if ok {
					values[key] = strings.Trim(strings.TrimSpace(value), "\"'")
				}
			}
		}
		if values["name"] != name || values["version"] != version {
			return nil, fmt.Errorf("chart name or version does not match the release pin")
		}
		return values, nil
	}
}

const PhaseDetachWorker = "detach-byo-worker"

// DetachWorker runs after a successful drain, or on a worker that never joined. Its install may have failed before there
// was a k3s to stop, which counts as stopped. Keep the server, binaries and data intact.
func (i Installer) DetachWorker(ctx context.Context, plan *nodepb.InstallPlan) error {
	if i.Options.Role != Worker || i.Options.RequireInstanceData || !plan.GetBringYourOwn() || plan.GetRole() != "agent" || plan.GetPhase() != PhaseDetachWorker || plan.GetNodeName() == "" || plan.GetClusterId() == "" {
		return fmt.Errorf("expected a bring-your-own worker detach assignment")
	}
	unit, unitErr := i.Probe.ReadFile(unitPath(Worker))
	if errors.Is(unitErr, os.ErrNotExist) {
		return i.confirmNoWorker(ctx)
	}
	hostname, err := i.Probe.Run(ctx, "hostname")
	if err != nil || !strings.EqualFold(strings.TrimSpace(hostname), plan.GetNodeName()) {
		return fmt.Errorf("worker hostname does not match the detach assignment")
	}
	data, err := i.Probe.ReadFile(IntentPath)
	var record InstallRecord
	if err != nil || json.Unmarshal(data, &record) != nil || record.Owner != "brimble-node-installer-v1" || record.Role != Worker || record.ClusterID != plan.GetClusterId() || record.NodeName != plan.GetNodeName() {
		return fmt.Errorf("worker install record does not match this cluster and node")
	}
	if unitErr != nil || !strings.Contains(string(unit), "installed by Brimble") || !strings.Contains(string(unit), "ExecStart=/usr/local/bin/k3s agent") {
		return fmt.Errorf("refusing to stop an unrecognized worker service")
	}
	if _, err = i.Commands.Run(ctx, nil, "systemctl", "disable", "--now", unitName(Worker)); err != nil {
		return err
	}
	// Only DaemonSet pods are left after the drain. Failing here would hold the removal for them, so it is best effort.
	_ = nodeuninstall.KillContainers(ctx, i.Commands)
	return nil
}

// confirmNoWorker asks systemd too: a service can come from another directory, or run on after its file was deleted.
func (i Installer) confirmNoWorker(ctx context.Context) error {
	service := unitName(Worker) + ".service"
	state, err := i.Probe.Run(ctx, "systemctl", "show", service, "--property=LoadState", "--property=ActiveState")
	if err != nil {
		return fmt.Errorf("check for %s: %w", service, err)
	}
	properties := strings.Fields(state)
	if !slices.Contains(properties, "LoadState=not-found") || !slices.Contains(properties, "ActiveState=inactive") {
		return fmt.Errorf("%s has no service file but still exists: %s", service, strings.Join(properties, " "))
	}
	return nil
}
