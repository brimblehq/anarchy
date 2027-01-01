package noderecovery

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"

	pb "github.com/brimblehq/anarchy/internal/recoveryagentpb"
)

func (h LocalHost) etcd(ctx context.Context, in *pb.RecoveryInput, args ...string) ([]byte, error) {
	common := []string{
		"--endpoints=https://127.0.0.1:2379",
		"--cacert=/var/lib/rancher/k3s/server/tls/etcd/server-ca.crt",
		"--cert=/var/lib/rancher/k3s/server/tls/etcd/client.crt",
		"--key=/var/lib/rancher/k3s/server/tls/etcd/client.key",
		"--dial-timeout=5s",
		"--command-timeout=5s",
		"--write-out=json",
	}
	return h.run(
		ctx,
		h.Disk.Path("/var/lib/rancher/brimble/cache/tools/"+in.GetInstall().GetEtcdArchive().GetSha256()+"/brimble-etcdctl"),
		append(common, args...)...)
}
func (h LocalHost) Inspect(ctx context.Context, in *pb.RecoveryInput, live bool) (Facts, error) {
	var facts Facts
	if !live {
		if err := h.Installer.InspectRecoverySnapshot(ctx, in.GetInstall(), h.Disk.Path(dataDir+"/etcd/member/snap/db"), &facts.Revision); err != nil {
			return facts, errors.New("offline datastore is unreadable")
		}
		entries, err := os.ReadDir(h.Disk.Path(dataDir + "/etcd/member/wal"))
		if err != nil {
			return facts, err
		}
		facts.WALPresent = len(entries) > 0
		_, err = os.Stat(h.Disk.Path(dataDir + "/reset-flag"))
		facts.ResetFlag = err == nil
		return facts, nil
	}
	cert, err := os.ReadFile(h.Disk.Path(serverCA))
	if err != nil {
		return facts, err
	}
	facts.CAHash, err = CertificateHash(cert)
	if err != nil || facts.CAHash != in.GetCaSha256() {
		return facts, errors.New("restored CA differs from original cluster")
	}
	ready, err := h.run(ctx, "/usr/local/bin/k3s", "kubectl", "--kubeconfig=/etc/rancher/k3s/k3s.yaml", "get", "--raw=/readyz")
	if err != nil || strings.TrimSpace(string(ready)) != "ok" {
		return facts, errors.New("restored API is not ready")
	}
	facts.APIReady = true
	data, err := h.etcd(ctx, in, "member", "list")
	if err != nil {
		return facts, err
	}
	var list struct {
		Members []struct {
			ID         json.Number `json:"ID"`
			Name       string      `json:"name"`
			Learner    bool        `json:"isLearner"`
			ClientURLs []string    `json:"clientURLs"`
		} `json:"members"`
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	if decoder.Decode(&list) != nil || len(list.Members) == 0 || len(list.Members) > 5 {
		return facts, ErrUnsafe
	}
	data, err = h.etcd(ctx, in, "endpoint", "health", "--cluster")
	if err != nil && in.GetMode() != "replace" {
		return facts, errors.New("etcd health is not confirmed")
	}
	var health []struct {
		Endpoint string `json:"endpoint"`
		Health   bool   `json:"health"`
	}
	if json.Unmarshal(data, &health) != nil || len(health) == 0 || len(health) > 10 {
		return facts, ErrUnsafe
	}
	for _, m := range list.Members {
		up := false
		for _, url := range m.ClientURLs {
			for _, r := range health {
				if r.Endpoint == url && r.Health {
					up = true
				}
			}
		}
		id := memberID(m.ID)
		if id == "" {
			return facts, ErrUnsafe
		}
		facts.Members = append(facts.Members, Member{ID: id, Name: m.Name, Healthy: up, Learner: m.Learner})
	}
	data, err = h.etcd(ctx, in, "endpoint", "status")
	if err != nil {
		return facts, err
	}
	var statuses []struct {
		Status struct {
			Header struct {
				Revision int64 `json:"revision"`
			} `json:"header"`
		} `json:"Status"`
	}
	if json.Unmarshal(data, &statuses) != nil || len(statuses) != 1 {
		return facts, ErrUnsafe
	}
	facts.Revision = statuses[0].Status.Header.Revision
	if facts.Revision < in.GetExpectedRevision() {
		return facts, errors.New("recovered datastore revision is older than approved recovery point")
	}
	return facts, nil
}

func (h LocalHost) RemoveMember(ctx context.Context, in *pb.RecoveryInput) (Facts, error) {
	if in.GetMode() != "replace" || !hexIdentifier.MatchString(in.GetMemberId()) || in.GetSnapshotId() == "" {
		return Facts{}, ErrUnsafe
	}
	facts, err := h.Inspect(ctx, in, true)
	if err != nil {
		return facts, err
	}
	healthy := 0
	targetFound := false
	for _, m := range facts.Members {
		if m.Healthy && !m.Learner {
			healthy++
		}
		if m.ID == in.GetMemberId() {
			targetFound = true
			if m.Healthy || m.Learner {
				return Facts{}, errors.New("replacement target is not an unhealthy voter")
			}
		}
	}
	if len(facts.Members) < 3 || !targetFound || healthy < len(facts.Members)/2+1 || healthy < (len(facts.Members)-1)/2+1 {
		return Facts{}, errors.New("membership removal would violate quorum")
	}
	if len(in.GetExpectedMemberIds()) != len(facts.Members) {
		return Facts{}, ErrUnsafe
	}
	for _, m := range facts.Members {
		matched := false
		for _, expected := range in.GetExpectedMemberIds() {
			if m.ID == expected {
				matched = true
			}
		}
		if !matched {
			return Facts{}, errors.New("etcd membership changed since approval")
		}
	}
	if _, err = h.etcd(ctx, in, "member", "remove", in.GetMemberId()); err != nil {
		return Facts{}, errors.New("member removal outcome requires inspection")
	}
	return h.Inspect(ctx, in, true)
}

// CollectResources emits only reconciliation identities, never Secrets or raw
// manifests. Bound/truncated/unsupported input fails rather than omitting objects.
func (h LocalHost) CollectResources(ctx context.Context) ([]Resource, error) {
	data, err := h.run(
		ctx,
		"/usr/local/bin/k3s",
		"kubectl",
		"--kubeconfig=/etc/rancher/k3s/k3s.yaml",
		"get",
		"nodes,persistentvolumes,persistentvolumeclaims,volumeattachments.storage.k8s.io,services",
		"--all-namespaces",
		"-o",
		"json",
	)
	if err != nil {
		return nil, err
	}
	var list struct {
		Items []struct {
			Kind     string                                `json:"kind"`
			Metadata struct{ Name, Namespace, UID string } `json:"metadata"`
			Spec     struct {
				ExternalTrafficPolicy string
				Ports                 []struct {
					Name, Protocol string
					Port, NodePort int32
				}
				Type, NodeName, VolumeName, ProviderID string
				CSI                                    *struct{ VolumeHandle string }
				Source                                 struct{ PersistentVolumeName string }
				ClaimRef                               *struct{ UID string }
			} `json:"spec"`
			Status struct {
				Phase        string
				LoadBalancer struct{ Ingress []struct{ IP string } }
				Conditions   []struct{ Type, Status string }
			} `json:"status"`
		} `json:"items"`
	}
	if json.Unmarshal(data, &list) != nil || list.Items == nil || len(list.Items) > 4000 {
		return nil, ErrUnsafe
	}
	result := make([]Resource, 0, len(list.Items))
	for _, item := range list.Items {
		r := Resource{Kind: item.Kind, Name: item.Metadata.Name, Namespace: item.Metadata.Namespace, UID: item.Metadata.UID, Phase: item.Status.Phase}
		switch item.Kind {
		case "Node":
			r.ProviderID = item.Spec.ProviderID
			for _, c := range item.Status.Conditions {
				if c.Type == "Ready" {
					r.Phase = c.Status
				}
			}
		case "PersistentVolume":
			if item.Spec.CSI == nil {
				return nil, errors.New("non-CSI volume needs explicit recovery review")
			}
			r.Handle = item.Spec.CSI.VolumeHandle
			if item.Spec.ClaimRef != nil {
				r.ClaimUID = item.Spec.ClaimRef.UID
			}
		case "PersistentVolumeClaim":
			r.Handle = item.Spec.VolumeName
		case "VolumeAttachment":
			r.Handle = item.Spec.Source.PersistentVolumeName
			r.Node = item.Spec.NodeName
		case "Service":
			if item.Spec.Type != "LoadBalancer" {
				continue
			}
			if len(item.Status.LoadBalancer.Ingress) > 1 {
				return nil, errors.New("load balancer identity is unresolved")
			}
			if len(item.Status.LoadBalancer.Ingress) == 1 {
				r.Address = item.Status.LoadBalancer.Ingress[0].IP
			}
			r.SpecSHA256 = recoveryServiceDigest(item.Spec.ExternalTrafficPolicy, item.Spec.Ports)
		default:
			return nil, ErrUnsafe
		}
		result = append(result, r)
	}
	return result, nil
}
