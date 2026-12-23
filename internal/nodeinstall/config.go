package nodeinstall

import (
	"encoding/json"
	"fmt"
	"net"
	"net/url"
	"regexp"
	"strings"

	"github.com/brimblehq/anarchy/internal/nodepb"
)

const IntentPath = "/var/lib/rancher/brimble/installation.json"
const BinaryPath = "/usr/local/bin/k3s"
const ConfigPath = "/etc/rancher/k3s/config.yaml"

type InstallRecord struct {
	Owner      string `json:"owner"`
	Role       Role   `json:"role"`
	ClusterID  string `json:"clusterId"`
	NodeName   string `json:"nodeName"`
	K3sVersion string `json:"k3sVersion"`
}

var releaseVersion = regexp.MustCompile(`^v([0-9]+\.[0-9]+\.[0-9]+)\+k3s[0-9]+$`)
var validLabelKey = regexp.MustCompile(`^([a-z0-9][a-z0-9.-]*/)?[A-Za-z0-9][A-Za-z0-9_.-]{0,62}$`)
var validLabelValue = regexp.MustCompile(`^([A-Za-z0-9][A-Za-z0-9_.-]{0,61}[A-Za-z0-9]|[A-Za-z0-9])?$`)

func ValidatePlan(plan *nodepb.InstallPlan, role Role, requireProviderID bool) error {
	if plan == nil || plan.GetPhase() != "install" || plan.GetAssignmentId() == "" || plan.GetClusterId() == "" {
		return fmt.Errorf("an install assignment with cluster identity is required")
	}
	if role != Server && role != Worker {
		return fmt.Errorf("invalid expected role")
	}
	if err := validateNetworkConfig(plan); err != nil {
		return err
	}
	server := plan.GetRole() == "server-init" || plan.GetRole() == "server-join"
	if !server && plan.GetRole() != "agent" || server != (role == Server) || plan.GetLabels()["brimble.app/role"] != string(role) ||
		plan.GetLabels()["brimble.app/cluster"] != plan.GetClusterId() {
		return fmt.Errorf("assignment role or cluster labels do not match this machine")
	}
	version := releaseVersion.FindStringSubmatch(plan.GetK3SVersion())
	if len(version) != 2 || version[1] != plan.GetKubernetesVersion() {
		return fmt.Errorf("k3s version does not match the assigned Kubernetes version")
	}
	if !validHostname.MatchString(plan.GetNodeName()) || len(plan.GetNodeName()) > 253 || strings.Contains(plan.GetNodeName(), "..") {
		return fmt.Errorf("invalid assigned node name")
	}
	ip := net.ParseIP(plan.GetNodeIp())
	if ip == nil || ip.IsUnspecified() || ip.IsLoopback() {
		return fmt.Errorf("a reachable node IP is required")
	}
	if len(plan.GetJoinToken()) < 32 || strings.ContainsAny(plan.GetJoinToken(), "\r\n") {
		return fmt.Errorf("invalid assigned join token")
	}
	if plan.GetRole() == "server-init" {
		if plan.GetJoinUrl() != "" {
			return fmt.Errorf("first control plane cannot join another server")
		}
	} else {
		u, err := url.Parse(plan.GetJoinUrl())
		if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
			return fmt.Errorf("joining nodes require an HTTPS join URL")
		}
	}
	if !validArtifact(plan.GetK3SBinary()) || !validArtifact(plan.GetK3SAirgapImages()) {
		return fmt.Errorf("k3s artifacts must be checksum-pinned")
	}
	if server && !validArtifact(plan.GetEtcdArchive()) {
		return fmt.Errorf("servers require pinned etcd tools")
	}
	if plan.GetRole() == "server-init" &&
		(!validArtifact(plan.GetCiliumChart()) || plan.GetCiliumVersion() == "" || plan.GetControlPlanes() != 1 && plan.GetControlPlanes() != 3 && plan.GetControlPlanes() != 5) {
		return fmt.Errorf("initial control plane requires pinned Cilium and a 1, 3 or 5 control-plane count")
	}
	if requireProviderID && plan.GetProviderId() == "" {
		return fmt.Errorf("provisioned nodes require a provider id from core")
	}
	for key, value := range plan.GetLabels() {
		if !validLabelKey.MatchString(key) || !validLabelValue.MatchString(value) {
			return fmt.Errorf("invalid node label")
		}
	}
	return nil
}

// BuildConfig uses JSON, a YAML subset, so tokens and labels cannot inject YAML keys or commands.
func BuildConfig(probe Probe, plan *nodepb.InstallPlan) ([]byte, error) {
	config := map[string]any{"token": plan.GetJoinToken(), "node-name": plan.GetNodeName(), "node-ip": plan.GetNodeIp()}
	if plan.GetAgentJoinToken() != "" && (plan.GetRole() == "server-init" || plan.GetRole() == "server-join") {
		config["agent-token"] = plan.GetAgentJoinToken()
	}
	var labels []string
	for key, value := range plan.GetLabels() {
		labels = append(labels, key+"="+value)
	}
	// Map iteration must not make a harmless rerun restart k3s.
	sortStrings(labels)
	config["node-label"] = labels
	if plan.GetRole() == "agent" {
		var taints []string
		for _, t := range plan.GetTaints() {
			if t.GetKey() == "" || t.GetEffect() != "NoSchedule" && t.GetEffect() != "PreferNoSchedule" {
				return nil, fmt.Errorf("invalid pool taint")
			}
			taints = append(taints, t.GetKey()+"="+t.GetValue()+":"+t.GetEffect())
		}
		sortStrings(taints)
		if len(taints) > 0 {
			config["node-taint"] = taints
		}
	}
	resources, err := reservations(probe, plan)
	if err != nil {
		return nil, err
	}
	args := reservationArgs(resources)
	if plan.GetProviderId() != "" {
		args = append(args, "provider-id="+plan.GetProviderId())
	}
	config["kubelet-arg"] = args
	if plan.GetRole() == "server-init" {
		config["cluster-init"] = true
	} else {
		config["server"] = plan.GetJoinUrl()
	}
	if plan.GetRole() != "agent" {
		if plan.GetPodCidr() != "" {
			config["cluster-cidr"] = plan.GetPodCidr()
		}
		if plan.GetServiceCidr() != "" {
			dns, err := serviceDNS(plan.GetServiceCidr())
			if err != nil {
				return nil, err
			}
			config["service-cidr"] = plan.GetServiceCidr()
			config["cluster-dns"] = dns
		}
		config["flannel-backend"] = "none"
		config["disable-network-policy"] = true
		config["disable-kube-proxy"] = true
		config["secrets-encryption"] = true
		config["write-kubeconfig-mode"] = "0600"
		// Provider clusters get a provider load balancer later; bring-your-own clusters keep k3s's bundled one.
		// Managed block storage is the sole default on newly provisioned storage-enabled clusters.
		config["disable"] = []string{"servicelb", "traefik", "metrics-server", "local-storage"}
		if plan.GetBringYourOwn() {
			config["disable"] = []string{"traefik"}
		}
		if plan.GetManagedStorage() && plan.GetBringYourOwn() {
			return nil, fmt.Errorf("managed storage is unavailable for bring-your-own nodes")
		}
		config["disable-cloud-controller"] = true
		config["tls-san"] = plan.GetTlsSans()
		config["etcd-snapshot-schedule-cron"] = "0 */6 * * *"
		config["etcd-snapshot-retention"] = 8
		config["etcd-expose-metrics"] = true
		// PodSecurity is on by default; the config file only sets its defaults. Never pass enable-admission-plugins:
		// k3s replaces its own value (NodeRestriction) with ours instead of adding to it.
		apiserver := []string{
			"admission-control-config-file=" + AdmissionConfigPath,
			"audit-policy-file=/var/lib/rancher/k3s/server/audit-policy.yaml",
			"audit-log-path=/var/lib/rancher/k3s/server/logs/audit.log",
			"audit-log-maxage=30",
			"audit-log-maxbackup=10",
			"audit-log-maxsize=100",
		}
		if supported, gate := staticAdmission(plan.GetKubernetesVersion()); supported {
			if gate {
				apiserver = append(apiserver, "feature-gates="+staticGate+"=true")
			}
		}
		config["kube-apiserver-arg"] = apiserver
		if plan.GetDedicatedControlPlane() {
			config["node-taint"] = []string{"CriticalAddonsOnly=true:NoExecute"}
		}
	}
	return json.MarshalIndent(config, "", "  ")
}

func Unit(role Role) []byte {
	command, kind := "server", "notify"
	if role == Worker {
		command, kind = "agent", "exec"
	}
	return []byte(
		fmt.Sprintf(
			"[Unit]\nDescription=k3s, installed by Brimble\nWants=network-online.target\nAfter=network-online.target\n[Install]\nWantedBy=multi-user.target\n[Service]\nType=%s\nKillMode=process\nDelegate=yes\nLimitNOFILE=1048576\nLimitNPROC=infinity\nTasksMax=infinity\nTimeoutStartSec=0\nRestart=always\nRestartSec=5s\nExecStartPre=-/sbin/modprobe br_netfilter\nExecStartPre=-/sbin/modprobe overlay\nExecStart=/usr/local/bin/k3s %s\n",
			kind,
			command,
		),
	)
}
