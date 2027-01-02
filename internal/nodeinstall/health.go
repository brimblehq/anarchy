package nodeinstall

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/brimblehq/anarchy/internal/nodeagent"
	"github.com/brimblehq/anarchy/internal/nodeetcd"
	"github.com/brimblehq/anarchy/internal/nodepb"
	"github.com/brimblehq/anarchy/internal/nodescaling"
)

func (LocalRunner) Run(ctx context.Context, input []byte, name string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	command := exec.CommandContext(ctx, name, args...)
	command.Stdin = bytes.NewReader(input)
	var stderr bytes.Buffer
	command.Stderr = &stderr
	data, err := command.Output()
	if err != nil {
		return data, fmt.Errorf("%s failed: %w", name, err)
	}
	return data, nil
}

type nodeView struct {
	Metadata struct {
		Name string `json:"name"`
	} `json:"metadata"`
	Status struct {
		Allocatable map[string]string                `json:"allocatable"`
		Conditions  []struct{ Type, Status string }  `json:"conditions"`
		Addresses   []struct{ Type, Address string } `json:"addresses"`
		NodeInfo    struct {
			KubeletVersion string `json:"kubeletVersion"`
		} `json:"nodeInfo"`
	} `json:"status"`
}

// peerStatus returns the peers and whether they are unknown. When WireGuard can't be read, for example because wg0 is
// missing, no peers are sent and they are reported unknown: the cluster service then blames none of them, and can
// alert on a node whose private network stays broken instead of reading it as a node without peers.
func (i Installer) peerStatus(ctx context.Context) ([]*nodepb.WireGuardPeerStatus, bool) {
	if i.Peers == nil {
		return nil, false
	}
	peers, err := i.Peers.PeerStatus(ctx)
	if err != nil {
		return nil, true
	}
	return peers, false
}

// peerRuleDrops returns the counts and whether they are unknown. When the counters can't be read the counts are
// left out and reported unknown: a missing count is not a zero, and saying so lets the cluster service alert on a
// node whose probe detection has stopped working instead of reading it as a quiet node.
func (i Installer) peerRuleDrops(ctx context.Context) ([]*nodepb.PeerRuleDrops, bool) {
	if i.Peers == nil {
		return nil, false
	}
	drops, err := i.Peers.PeerRuleDrops(ctx)
	if err != nil {
		return nil, true
	}
	return drops, false
}

func (i Installer) Health(ctx context.Context) (*nodepb.Health, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	health := &nodepb.Health{
		Host:             i.HostHealth(ctx),
		ReadinessUnknown: true,
		AgentVersion:     nodeagent.ConfirmedVersion(i.AgentVersion),
		Capabilities:     i.Capabilities,
	}
	var configHash string
	if configData, e := os.ReadFile(i.Files.Path(ConfigPath)); e == nil {
		var config struct {
			AgentToken  string   `json:"agent-token"`
			Token       string   `json:"token"`
			KubeletArgs []string `json:"kubelet-arg"`
		}
		if json.Unmarshal(configData, &config) == nil {
			configHash = fmt.Sprintf("%x", sha256.Sum256(configData))
			health.Resources = observedResources(i.Probe, config.KubeletArgs)
			health.AgentTokenConfigured = len(config.AgentToken) >= 32 && config.AgentToken != config.Token
		}
	}
	data, err := os.ReadFile(i.Files.Path(IntentPath))
	if err != nil {
		return health, err
	}
	var record installation
	if err := json.Unmarshal(data, &record); err != nil {
		return health, err
	}
	// A config write can survive a failed restart. Keep capacity visible for
	// retries, but do not report the unapplied settings as active.
	if r := health.Resources; r != nil && record.ConfigHash != configHash {
		r.KubeCpuMillis, r.SystemCpuMillis, r.KubeMemoryMib, r.SystemMemoryMib, r.EvictionMemoryMib = 0, 0, 0, 0, 0
	}
	// Before the commands below, which can fail or use up the time limit.
	if record.Role == Worker {
		health.Disks, health.DisksUnknown = i.diskStatus(ctx)
	}
	version, err := i.Commands.Run(ctx, nil, i.Files.Path(BinaryPath), "--version")
	if err != nil {
		return health, nil
	}
	for field := range strings.FieldsSeq(string(version)) {
		if releaseVersion.MatchString(field) {
			health.K3SVersion = field
			break
		}
	}
	kubeconfig := "/etc/rancher/k3s/k3s.yaml"
	if record.Role == Worker {
		kubeconfig = "/var/lib/rancher/k3s/agent/kubelet.kubeconfig"
	}
	kubectl := func(args ...string) ([]byte, error) {
		base := []string{"kubectl", "--kubeconfig", i.Files.Path(kubeconfig), "--request-timeout=10s"}
		return i.Commands.Run(ctx, nil, i.Files.Path(BinaryPath), append(base, args...)...)
	}
	nodeData, nodeErr := kubectl("get", "node", record.NodeName, "-o", "json")
	var current nodeView
	if nodeErr == nil && json.Unmarshal(nodeData, &current) == nil && current.Metadata.Name == record.NodeName {
		if health.Resources != nil {
			health.Resources.AllocatableCpu = current.Status.Allocatable["cpu"]
			health.Resources.AllocatableMemory = current.Status.Allocatable["memory"]
		}
		for _, condition := range current.Status.Conditions {
			if condition.Type == "Ready" && (condition.Status == "True" || condition.Status == "False") {
				health.Ready = condition.Status == "True"
				health.ReadinessUnknown = false
			}
		}
		// The running kubelet's version wins over the binary on disk, which an upgrade replaces before the restart.
		if running := current.Status.NodeInfo.KubeletVersion; releaseVersion.MatchString(running) {
			health.K3SVersion = running
		}
	}
	health.WireguardPeers, health.WireguardPeersUnknown = i.peerStatus(ctx)
	health.PeerRuleDrops, health.PeerRuleDropsUnknown = i.peerRuleDrops(ctx)
	if record.Role == Worker {
		return health, nil
	}
	if raw, err := kubectl("get", "deployment", "brimble-cluster-autoscaler", "-n", "brimble-system", "--ignore-not-found", "-o", "json"); err == nil {
		health.AutoscalerStatus = autoscalerStatus(raw)
		if health.AutoscalerStatus == "ready" {
			status, err := kubectl("get", "configmap", "cluster-autoscaler-status", "-n", "brimble-system", "--ignore-not-found", "-o", "json")
			if err != nil || !recentAutoscalerStatus(status, time.Now()) {
				health.AutoscalerStatus = "stale"
			}
		}
	}
	ca, err := os.ReadFile(i.Files.Path("/var/lib/rancher/k3s/server/tls/server-ca.crt"))
	if err == nil {
		health.CaCertificate = string(ca)
	}
	health.DeprecatedApis = deprecatedAPIs(func() ([]byte, error) { return kubectl("get", "--raw", "/metrics") }, time.Now())
	base := []string{
		"--endpoints=https://127.0.0.1:2379",
		"--cacert=" + i.Files.Path("/var/lib/rancher/k3s/server/tls/etcd/server-ca.crt"),
		"--cert=" + i.Files.Path("/var/lib/rancher/k3s/server/tls/etcd/client.crt"),
		"--key=" + i.Files.Path("/var/lib/rancher/k3s/server/tls/etcd/client.key"),
	}
	membersData, err := i.Commands.Run(ctx, nil, i.Files.Path("/usr/local/bin/brimble-etcdctl"), append(base, "member", "list", "-w", "json")...)
	if err != nil {
		return health, nil
	}
	var members struct {
		Members []struct {
			ID         uint64   `json:"ID"`
			Name       string   `json:"name"`
			Learner    bool     `json:"isLearner"`
			ClientURLs []string `json:"clientURLs"`
		} `json:"members"`
	}
	if json.Unmarshal(membersData, &members) != nil {
		return health, nil
	}
	healthData, _ := i.Commands.Run(ctx, nil, i.Files.Path("/usr/local/bin/brimble-etcdctl"), append(base, "endpoint", "health", "--cluster", "-w", "json")...)
	var endpoints []struct {
		Endpoint string `json:"endpoint"`
		Health   bool   `json:"health"`
	}
	_ = json.Unmarshal(healthData, &endpoints)
	endpointHealth := map[string]bool{}
	for _, endpoint := range endpoints {
		endpointHealth[endpoint.Endpoint] = endpoint.Health
	}
	if statusData, err := i.Commands.Run(ctx, nil, i.Files.Path(nodeetcd.Etcdctl), append(base, "endpoint", "status", "-w", "json")...); err == nil {
		if storage, err := nodeetcd.ParseStatus(statusData); err == nil {
			storage.QuotaBytes = nodeetcd.Quota(ctx, nil)
			health.EtcdStorage = storage
		}
	}
	allNodesData, err := kubectl("get", "nodes", "-o", "json")
	if err != nil {
		return health, nil
	}
	var allNodes struct {
		Items []nodeView `json:"items"`
	}
	if json.Unmarshal(allNodesData, &allNodes) != nil {
		return health, nil
	}
	namesByIP := map[string]string{}
	for _, node := range allNodes.Items {
		for _, address := range node.Status.Addresses {
			if address.Type == "InternalIP" {
				namesByIP[address.Address] = node.Metadata.Name
			}
		}
	}
	for _, member := range members.Members {
		name := member.Name
		healthy := false
		for _, endpoint := range member.ClientURLs {
			if parsed, err := url.Parse(endpoint); err == nil {
				if nodeName, ok := namesByIP[parsed.Hostname()]; ok {
					name = nodeName
				}
			}
			healthy = healthy || endpointHealth[endpoint]
		}
		health.EtcdMembers = append(health.EtcdMembers, &nodepb.EtcdMember{Name: name, Learner: member.Learner, Healthy: healthy})
	}
	return health, nil
}

// Upstream writes this annotation when publishing cluster state. A recent
// report proves activity, not that a particular scaling request succeeded.
func recentAutoscalerStatus(raw []byte, now time.Time) bool {
	var cm struct {
		Metadata struct{ Annotations map[string]string }
	}
	if json.Unmarshal(raw, &cm) != nil {
		return false
	}
	updated, err := time.Parse("2006-01-02 15:04:05.999999999 -0700 MST", cm.Metadata.Annotations["cluster-autoscaler.kubernetes.io/last-updated"])
	return err == nil && !updated.After(now.Add(30*time.Second)) && now.Sub(updated) <= 2*time.Minute
}

func autoscalerStatus(raw []byte) string {
	if len(strings.TrimSpace(string(raw))) == 0 {
		return "absent"
	}
	var deployment map[string]any
	if json.Unmarshal(raw, &deployment) != nil {
		return ""
	}
	metadata, _ := deployment["metadata"].(map[string]any)
	labels, _ := metadata["labels"].(map[string]any)
	if labels["app.kubernetes.io/managed-by"] != "brimble" || labels["app.kubernetes.io/part-of"] != "brimble-scaling" {
		return ""
	}
	if nodescaling.DeploymentReady(deployment) {
		return "ready"
	}
	return "pending"
}
