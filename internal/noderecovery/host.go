package noderecovery

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/brimblehq/anarchy/internal/nodeinstall"
	pb "github.com/brimblehq/anarchy/internal/recoveryagentpb"
)

const dataDir = "/var/lib/rancher/k3s/server/db"
const serverCA = "/var/lib/rancher/k3s/server/tls/server-ca.crt"

type Commands interface {
	Run(context.Context, []byte, string, ...string) ([]byte, error)
}
type SnapshotSource interface {
	Download(context.Context, *pb.RecoveryTask, string, int64) error
}
type LocalHost struct {
	Disk      Disk
	Commands  Commands
	Installer nodeinstall.Installer
	Snapshots SnapshotSource
	FreeSpace func(string) (uint64, error)
}

func (h LocalHost) run(ctx context.Context, name string, args ...string) ([]byte, error) {
	if h.Commands == nil {
		return nil, ErrUnsafe
	}
	return h.Commands.Run(ctx, nil, name, args...)
}
func (h LocalHost) space(path string, need int64) error {
	f := h.FreeSpace
	if f == nil {
		f = freeBytes
	}
	have, err := f(h.Disk.Path(path))
	if err != nil {
		return err
	}
	if need < 0 || uint64(need) > have {
		return errors.New("insufficient recovery disk space")
	}
	return nil
}
func (h LocalHost) Prepare(ctx context.Context, t *pb.RecoveryTask, in *pb.RecoveryInput, directory string) (Facts, error) {
	var facts Facts
	p := in.GetInstall()
	if p == nil || p.GetNodeName() == "" || p.GetClusterId() != t.GetClusterId() {
		return facts, ErrUnsafe
	}
	if p.GetRole() != "agent" {
		if err := ValidateToken(in.GetServerToken(), in.GetTokenFingerprint()); err != nil {
			return facts, err
		}
		if p.GetJoinToken() != in.GetServerToken() {
			return facts, errors.New("install token differs from snapshot token")
		}
	}
	// Reserve bounded artifact space before downloading; a late ENOSPC must
	// not be the first check on the machine selected for recovery.
	if err := h.space(directory, (256<<20)+(2<<30)+(256<<20)+(64<<20)); err != nil {
		return facts, err
	}
	if err := h.Installer.CacheRecovery(ctx, p); err != nil {
		return facts, err
	}
	cached := h.Disk.Path("/var/lib/rancher/brimble/cache/" + p.GetK3SBinary().GetSha256())
	version, err := h.run(ctx, cached, "--version")
	matchedVersion := false
	for field := range strings.FieldsSeq(string(version)) {
		if field == p.GetK3SVersion() {
			matchedVersion = true
		}
	}
	if err != nil || !matchedVersion {
		return facts, errors.New("pinned k3s version mismatch")
	}
	if p.GetRole() != "agent" {
		help, err := h.run(ctx, cached, "server", "--help")
		if err != nil || !strings.Contains(string(help), "--cluster-reset") || !strings.Contains(string(help), "--disable-agent") {
			return facts, errors.New("pinned k3s recovery flags unavailable")
		}
	}
	if in.GetSnapshotId() != "" && in.GetMode() == "snapshot" && p.GetRole() == "server-init" {
		max := in.GetMaxSnapshotBytes()
		if max <= 32 || max > 32<<30 || h.Snapshots == nil {
			return facts, ErrUnsafe
		}
		if err = h.space(directory, max*3+64<<20); err != nil {
			return facts, err
		}
		raw := h.Disk.Path(directory + "/snapshot.db")
		if _, err = os.Lstat(raw); err == nil {
			if err = h.verifyPreparedSnapshot(in, directory); err != nil {
				return facts, err
			}
		} else if errors.Is(err, os.ErrNotExist) {
			temp, err := os.CreateTemp(h.Disk.Path(directory), "download-*")
			if err != nil {
				return facts, err
			}
			download := temp.Name()
			_ = temp.Close()
			_ = os.Remove(download)
			defer os.Remove(download)
			if err = h.Snapshots.Download(ctx, t, download, max); err != nil {
				return facts, err
			}
			if err = NormalizeSnapshot(download, raw, max); err != nil {
				return facts, err
			}
			if err = h.recordPreparedSnapshot(in, directory); err != nil {
				return facts, err
			}
		} else {
			return facts, err
		}
		// Inspect with the pinned cached tool. Preparing must not replace tools
		// used by a running server before the machine has been held.
		if err = h.Installer.InspectRecoverySnapshot(ctx, p, raw, &facts.Revision); err != nil {
			return facts, err
		}
	}
	facts.CAHash = in.GetCaSha256()
	return facts, nil
}

func (h LocalHost) Hold(ctx context.Context, in *pb.RecoveryInput) error {
	marker, _ := json.Marshal(map[string]string{"cluster": in.GetInstall().GetClusterId(), "plan": in.GetPlanHash()})
	if err := h.Disk.Write(HoldPath, marker); err != nil {
		return err
	}
	if err := h.Disk.Write(K3sBlock, marker); err != nil {
		return err
	}
	for _, unit := range []string{"brimble-node", "k3s", "k3s-agent"} {
		dropin := "[Unit]\nConditionPathExists=!" + K3sBlock + "\n"
		if unit == "brimble-node" {
			dropin = "[Unit]\nConditionPathExists=!" + HoldPath + "\n"
		}
		if err := h.Disk.Write("/etc/systemd/system/"+unit+".service.d/90-brimble-recovery.conf", []byte(dropin)); err != nil {
			return err
		}
	}
	if _, err := h.run(ctx, "systemctl", "daemon-reload"); err != nil {
		return err
	}
	killMode, err := h.run(ctx, "systemctl", "show", "brimble-node.service", "--property=KillMode", "--value")
	if err != nil || strings.TrimSpace(string(killMode)) != "control-group" {
		return errors.New("normal agent process-group shutdown is unproved")
	}
	if _, err = h.run(ctx, "systemctl", "stop", "brimble-node.service"); err != nil {
		return err
	}
	if h.pristine(ctx) {
		return nil
	}
	unit := "k3s"
	if in.GetInstall().GetRole() == "agent" {
		unit = "k3s-agent"
	}
	if _, err = h.run(ctx, "systemctl", "stop", unit+".service"); err != nil {
		return err
	}
	for _, name := range []string{"brimble-node", unit} {
		active, err := h.run(ctx, "systemctl", "show", name+".service", "--property=ActiveState", "--value")
		if err != nil || strings.TrimSpace(string(active)) != "inactive" {
			return errors.New("host service did not stop")
		}
	}
	// k3s uses KillMode=process. Stop remaining pod sandboxes through its exact
	// CRI endpoint; a missing/unreadable runtime is unknown, not proof of no pods.
	raw, err := h.run(ctx, nodeinstall.BinaryPath, "crictl", "--runtime-endpoint=unix:///run/k3s/containerd/containerd.sock", "pods", "-o", "json")
	if err != nil {
		return errors.New("pod runtime shutdown is unproved")
	}
	var pods struct {
		Items []struct{ ID, State string } `json:"items"`
	}
	if json.Unmarshal(raw, &pods) != nil {
		return ErrUnsafe
	}
	for _, pod := range pods.Items {
		if pod.State != "SANDBOX_READY" {
			continue
		}
		if !hexIdentifier(pod.ID) {
			return ErrUnsafe
		}
		if _, err = h.run(ctx, nodeinstall.BinaryPath, "crictl", "--runtime-endpoint=unix:///run/k3s/containerd/containerd.sock", "stopp", pod.ID); err != nil {
			return err
		}
	}
	raw, err = h.run(ctx, nodeinstall.BinaryPath, "crictl", "--runtime-endpoint=unix:///run/k3s/containerd/containerd.sock", "pods", "-o", "json")
	if err != nil || json.Unmarshal(raw, &pods) != nil {
		return ErrUnsafe
	}
	for _, pod := range pods.Items {
		if pod.State == "SANDBOX_READY" {
			return errors.New("pod sandbox remains running")
		}
	}
	return nil
}

// Only a machine with neither installation history, data, services nor k3s
// processes can bypass CRI shutdown. An unreadable existing runtime never does.
func (h LocalHost) pristine(ctx context.Context) bool {
	for _, path := range []string{nodeinstall.IntentPath, nodeinstall.ConfigPath, "/var/lib/rancher/k3s", "/run/k3s", nodeinstall.BinaryPath} {
		if _, err := os.Lstat(h.Disk.Path(path)); !errors.Is(err, os.ErrNotExist) {
			return false
		}
	}
	for _, unit := range []string{"k3s", "k3s-agent"} {
		v, err := h.run(ctx, "systemctl", "show", unit+".service", "--property=LoadState", "--value")
		if err != nil || strings.TrimSpace(string(v)) != "not-found" {
			return false
		}
	}
	// pgrep exit status 1 is ambiguous in the abstraction; require a successful
	// /proc inventory instead of treating a command error as an empty result.
	entries, err := os.ReadDir(h.Disk.Path("/proc"))
	if err != nil || len(entries) == 0 {
		return false
	}
	for _, entry := range entries {
		if _, err := strconv.ParseUint(entry.Name(), 10, 32); err != nil {
			continue
		}
		comm, err := os.ReadFile(h.Disk.Path("/proc/" + entry.Name() + "/comm"))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return false
		}
		name := strings.TrimSpace(string(comm))
		if strings.Contains(name, "k3s") || name == "containerd" || strings.Contains(name, "containerd-shim") {
			return false
		}
	}
	return true
}

func (h LocalHost) ResumeWorker(ctx context.Context, in *pb.RecoveryInput) (Facts, error) {
	if in.GetInstall().GetRole() != "agent" {
		return Facts{}, ErrUnsafe
	}
	if err := h.Installer.StageRecovery(ctx, in.GetInstall()); err != nil {
		return Facts{}, err
	}
	return h.Start(ctx, in, false)
}

func (h LocalHost) Preserve(ctx context.Context, in *pb.RecoveryInput, directory string) error {
	for _, name := range []string{nodeinstall.ConfigPath, nodeinstall.IntentPath, "/var/lib/rancher/k3s/server/token"} {
		if _, err := os.Lstat(h.Disk.Path(name)); err == nil {
			base := filepath.Base(name)
			if name == nodeinstall.ConfigPath {
				base = "config-before.json"
			}
			if err = copyRegular(h.Disk.Path(name), h.Disk.Path(directory+"/"+base), 1<<20); err != nil {
				return err
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	source := h.Disk.Path(dataDir + "/etcd")
	info, err := os.Lstat(source)
	if errors.Is(err, os.ErrNotExist) {
		if in.GetMode() == "quorum" && in.GetInstall().GetRole() == "server-init" {
			return errors.New("survivor datastore is missing")
		}
		return nil
	}
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return ErrUnsafe
	}
	var bytes int64
	err = filepath.WalkDir(source, func(path string, e os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if e.Type()&os.ModeSymlink != 0 {
			return ErrUnsafe
		}
		if !e.IsDir() {
			s, err := e.Info()
			if err != nil {
				return err
			}
			bytes += s.Size()
		}
		return nil
	})
	if err != nil {
		return err
	}
	if err = h.space(directory, bytes+64<<20); err != nil {
		return err
	}
	target := h.Disk.Path(directory + "/etcd-before")
	if _, err = os.Lstat(target); err == nil {
		return errors.New("preservation outcome already exists; inspect it before retrying")
	}
	if err = copyTree(source, target, bytes+1); err != nil {
		return err
	}
	return ctx.Err()
}

func (h LocalHost) Reset(ctx context.Context, in *pb.RecoveryInput, directory string) error {
	if in.GetInstall().GetRole() != "server-init" || in.GetMode() == "replace" {
		return ErrUnsafe
	}
	if err := h.Installer.StageRecovery(ctx, in.GetInstall()); err != nil {
		return err
	}
	args := []string{"server", "--config", nodeinstall.ConfigPath, "--cluster-reset", "--etcd-s3=false"}
	if in.GetMode() == "snapshot" {
		path := h.Disk.Path(directory + "/snapshot.db")
		if err := h.verifyPreparedSnapshot(in, directory); err != nil {
			return err
		}
		args = append(args, "--cluster-reset-restore-path", path)
	} else if in.GetMode() != "quorum" {
		return ErrUnsafe
	}
	if _, err := h.run(ctx, nodeinstall.BinaryPath, args...); err != nil {
		return errors.New("k3s reset outcome requires inspection")
	}
	if info, err := os.Lstat(h.Disk.Path(dataDir + "/reset-flag")); err != nil || !info.Mode().IsRegular() {
		return errors.New("k3s reset completion flag was not observed")
	}
	return nil
}

func (h LocalHost) Rejoin(ctx context.Context, in *pb.RecoveryInput, directory string) (Facts, error) {
	if in.GetInstall().GetRole() != "server-join" {
		return Facts{}, ErrUnsafe
	}
	db := h.Disk.Path(dataDir)
	old := h.Disk.Path(directory + "/db-before-rejoin")
	if _, err := os.Lstat(old); err == nil {
		return Facts{}, errors.New("rejoin directory already moved; inspect before retry")
	}
	if info, err := os.Lstat(db); err == nil {
		if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return Facts{}, ErrUnsafe
		}
		if err = os.Rename(db, old); err != nil {
			return Facts{}, err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return Facts{}, err
	}
	if err := h.Installer.StageRecovery(ctx, in.GetInstall()); err != nil {
		return Facts{}, err
	}
	return h.Start(ctx, in, false)
}

func (h LocalHost) Start(ctx context.Context, in *pb.RecoveryInput, agents bool) (Facts, error) {
	if agents {
		if in.GetInstall().GetRole() != "agent" {
			facts, err := h.Inspect(ctx, in, true)
			if err != nil {
				return Facts{}, err
			}
			for _, member := range facts.Members {
				if !member.Healthy || member.Learner {
					return Facts{}, errors.New("another etcd member is unhealthy")
				}
			}
		}
		if err := h.Installer.EnableRecoveryAgents(in.GetInstall()); err != nil {
			return Facts{}, err
		}
	}
	if err := os.Remove(h.Disk.Path(K3sBlock)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return Facts{}, err
	}
	unit := "k3s"
	if in.GetInstall().GetRole() == "agent" {
		unit = "k3s-agent"
	}
	if _, err := h.run(ctx, "systemctl", "daemon-reload"); err != nil {
		return Facts{}, err
	}
	if _, err := h.run(ctx, "systemctl", "enable", unit); err != nil {
		return Facts{}, err
	}
	action := "start"
	if agents {
		action = "restart"
	}
	if _, err := h.run(ctx, "systemctl", action, unit); err != nil {
		return Facts{}, err
	}
	if unit == "k3s-agent" {
		return Facts{}, nil
	}
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for {
		facts, err := h.Inspect(ctx, in, true)
		if err == nil && facts.APIReady {
			return facts, nil
		}
		select {
		case <-ctx.Done():
			return Facts{}, ctx.Err()
		case <-ticker.C:
		}
	}
}

func (h LocalHost) Release(ctx context.Context, in *pb.RecoveryInput) error {
	if err := os.Remove(h.Disk.Path(HoldPath)); err != nil {
		return err
	}
	if _, err := h.run(ctx, "systemctl", "daemon-reload"); err != nil {
		return err
	}
	_, err := h.run(ctx, "systemctl", "start", "brimble-node.service")
	return err
}

type preparedSnapshot struct {
	Plan, Snapshot, Token, Hash string
}

func (h LocalHost) recordPreparedSnapshot(in *pb.RecoveryInput, directory string) error {
	digest, err := fileHash(h.Disk.Path(directory+"/snapshot.db"), in.GetMaxSnapshotBytes())
	if err != nil {
		return err
	}
	value, err := json.Marshal(preparedSnapshot{in.GetPlanHash(), in.GetSnapshotId(), in.GetTokenFingerprint(), digest})
	if err != nil {
		return err
	}
	return h.Disk.Write(directory+"/snapshot-binding.json", value)
}

func (h LocalHost) verifyPreparedSnapshot(in *pb.RecoveryInput, directory string) error {
	if err := VerifySnapshotHash(h.Disk.Path(directory+"/snapshot.db"), in.GetMaxSnapshotBytes()); err != nil {
		return err
	}
	data, err := os.ReadFile(h.Disk.Path(directory + "/snapshot-binding.json"))
	if err != nil || len(data) > 4096 {
		return ErrUnsafe
	}
	var expected preparedSnapshot
	if json.Unmarshal(data, &expected) != nil || expected.Plan != in.GetPlanHash() || expected.Snapshot != in.GetSnapshotId() ||
		expected.Token != in.GetTokenFingerprint() {
		return ErrUnsafe
	}
	actual, err := fileHash(h.Disk.Path(directory+"/snapshot.db"), in.GetMaxSnapshotBytes())
	if err != nil || actual != expected.Hash {
		return ErrUnsafe
	}
	return nil
}

func hexIdentifier(id string) bool {
	if len(id) < 1 || len(id) > 64 {
		return false
	}
	for _, c := range id {
		if !(c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F' || c >= '0' && c <= '9') {
			return false
		}
	}
	return true
}
func memberID(id json.Number) string {
	n, err := strconv.ParseUint(string(id), 10, 64)
	if err != nil {
		return ""
	}
	return strconv.FormatUint(n, 16)
}
