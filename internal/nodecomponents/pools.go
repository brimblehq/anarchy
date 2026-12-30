package nodecomponents

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"

	"github.com/brimblehq/anarchy/internal/nodeetcd"
	"github.com/brimblehq/anarchy/internal/nodepb"
)

type poolNode struct {
	Metadata struct {
		Name, UID, ResourceVersion string
		Labels                     map[string]string
		Annotations                map[string]string `json:"annotations"`
	} `json:"metadata"`
	Spec struct {
		ProviderID    string      `json:"providerID"`
		Taints        []poolTaint `json:"taints"`
		Unschedulable bool        `json:"unschedulable"`
	} `json:"spec"`
	Status struct {
		Addresses  []struct{ Type, Address string } `json:"addresses"`
		Conditions []struct{ Type, Status string }  `json:"conditions"`
	} `json:"status"`
}

// poolCordonAnnotation marks a cordon made by a pool change, so cancelling the change
// uncordons only what Brimble cordoned and never a node the customer cordoned.
const poolCordonAnnotation = "brimble.app/pool-cordon"

// autoscalerRemovalTaint is set by the Cluster Autoscaler before it asks for a removal. It clears the taint only when
// the request is refused or when it restarts, not when an accepted removal is cancelled later.
const autoscalerRemovalTaint = "ToBeDeletedByClusterAutoscaler"

// outOfServiceTaint makes Kubernetes delete the pods of a dead node and detach their volumes at once, instead of
// waiting for a kubelet that will never answer. Kubernetes only acts on it while the node is not Ready.
const outOfServiceTaint = "node.kubernetes.io/out-of-service"

// poolLostAnnotation marks an out-of-service taint set by a pool change, so an undo removes only Brimble's own.
const poolLostAnnotation = "brimble.app/pool-lost"

func (n poolNode) ready() bool {
	for _, condition := range n.Status.Conditions {
		if condition.Type == "Ready" {
			return condition.Status == "True"
		}
	}
	return false
}

type poolTaint struct {
	Key       string `json:"key"`
	Value     string `json:"value,omitempty"`
	Effect    string `json:"effect"`
	TimeAdded string `json:"timeAdded,omitempty"`
}

// MaintainWorkers runs on an existing control plane. It never bypasses an eviction budget or opts into deleting local
// application data. The only control plane it touches is a dead one that is being replaced.
func MaintainWorkers(ctx context.Context, k Kubectl, etcd nodeetcd.Commands, plan *nodepb.InstallPlan) error {
	if plan.GetRole() != "server-init" || plan.GetClusterId() == "" || len(plan.GetWorkerActions()) > 1000 ||
		plan.GetPhase() != "pool-drain" && plan.GetPhase() != "pool-configure" && plan.GetPhase() != "pool-rollback" {
		return fmt.Errorf("invalid worker maintenance assignment")
	}
	removing := map[string]bool{}
	for _, action := range plan.GetWorkerActions() {
		if action.GetRemove() {
			removing[action.GetNodeName()] = true
		}
	}
	for _, action := range plan.GetWorkerActions() {
		if plan.GetBringYourOwn() &&
			(len(plan.GetWorkerActions()) != 1 || !action.GetRemove() || action.GetNodeIp() == "" || action.GetProviderId() != "") {
			return fmt.Errorf("expected one selected BYO machine with an overlay address")
		}
		if action.GetNodeName() == "" || (!plan.GetBringYourOwn() && action.GetProviderId() == "") || (action.GetPool() == "") != action.GetControlPlane() || strings.HasPrefix(action.GetNodeName(), "-") {
			return fmt.Errorf("worker identity is required")
		}
		if action.GetFinalizeRemoval() && (!action.GetRemove() || plan.GetPhase() != "pool-configure") {
			return fmt.Errorf("worker deletion requires completed machine removal")
		}
		if (plan.GetPhase() == "pool-rollback") != (action.GetRollbackCordon() && action.GetRemove()) {
			return fmt.Errorf("cordon rollback is only valid for a cancelled worker removal")
		}
		if action.GetLost() && (!action.GetRemove() || plan.GetPhase() != "pool-drain") {
			return fmt.Errorf("a dead worker can only be released by a worker removal")
		}
		if action.GetAbandonLocalData() && (!plan.GetBringYourOwn() || !action.GetLost()) {
			return fmt.Errorf("local data can only be abandoned on a dead BYO machine")
		}
		if action.GetControlPlane() && (!action.GetRemove() || plan.GetPhase() == "pool-drain" && !action.GetLost()) {
			return fmt.Errorf("a control plane can only be removed when it is dead")
		}
		if action.GetControlPlane() && action.GetLost() {
			// Checked before its machine is deleted: with too few healthy members, its disk may be needed.
			if _, err := nodeetcd.DeadMember(ctx, etcd, action.GetNodeIp()); err != nil {
				return err
			}
		}
		data, err := k.Run(ctx, nil, "get", "node", action.GetNodeName(), "--ignore-not-found", "-o", "json")
		if err != nil {
			return err
		}
		if len(strings.TrimSpace(string(data))) == 0 {
			// A removed worker without a Kubernetes Node has nothing to drain, undo or delete. A dead one may still
			// hold volumes, which must be detached before its machine is deleted.
			if action.GetLost() {
				if err := poolVolumeGate(ctx, k, action.GetNodeName()); err != nil {
					return err
				}
			}
			if action.GetControlPlane() && action.GetFinalizeRemoval() {
				if err := nodeetcd.RemoveDeadMember(ctx, etcd, action.GetNodeIp()); err != nil {
					return err
				}
			}
			// A dead BYO machine may never have joined. One that should be healthy must have its Node.
			if plan.GetBringYourOwn() && plan.GetPhase() == "pool-drain" && !action.GetLost() {
				return fmt.Errorf("selected worker is missing; cannot confirm safe drain")
			}
			if action.GetRemove() {
				continue
			}
			return fmt.Errorf("worker is missing; reconcile it before changing its labels or taints")
		}
		var node poolNode
		if err := json.Unmarshal(data, &node); err != nil {
			return fmt.Errorf("decode worker: %w", err)
		}
		// Only a configure action can restore a missing pool label. Destructive actions
		// still require an exact match on every identity field.
		role := "worker"
		if action.GetControlPlane() {
			role = "server"
		}
		pool := node.Metadata.Labels["brimble.app/pool"]
		repair := pool == "" && !action.GetRemove() && plan.GetPhase() == "pool-configure"
		if node.Metadata.UID == "" || node.Metadata.Name != action.GetNodeName() || node.Metadata.Labels["brimble.app/cluster"] != plan.GetClusterId() ||
			node.Metadata.Labels["brimble.app/role"] != role ||
			(!repair && pool != action.GetPool()) ||
			(!plan.GetBringYourOwn() && node.Spec.ProviderID != action.GetProviderId()) {
			return fmt.Errorf("worker Kubernetes identity does not match the assignment")
		}
		// A BYO machine has no provider id. The kubelet sets this address and the labels above when it creates the Node,
		// so a machine that never finished joining has them too.
		if plan.GetBringYourOwn() && !node.matchesOverlay(action.GetNodeIp()) {
			return fmt.Errorf("worker Kubernetes identity does not match the assignment")
		}
		if !action.GetRemove() {
			if err := patchPoolMetadata(ctx, k, node, action); err != nil {
				return err
			}
			continue
		}
		if action.GetRollbackCordon() {
			if err := uncordonPoolNode(ctx, k, node); err != nil {
				return err
			}
			continue
		}
		if !action.GetFinalizeRemoval() {
			if plan.GetBringYourOwn() && !action.GetLost() && !node.ready() {
				return fmt.Errorf("waiting for selected worker to be Ready before draining")
			}
			if err := poolDNSGate(ctx, k, removing); err != nil {
				return err
			}
			if action.GetLost() {
				if err := releaseLostNode(ctx, k, node, plan.GetBringYourOwn(), action.GetAbandonLocalData()); err != nil {
					return err
				}
			} else if err := drainPoolNode(ctx, k, node, plan.GetBringYourOwn()); err != nil {
				return err
			}
		}
		if err := poolVolumeGate(ctx, k, action.GetNodeName()); err != nil {
			return err
		}
		if action.GetFinalizeRemoval() {
			// The Node of a machine that died while joining, or that came back after its removal began, was never
			// cordoned. It can go once it is not Ready, because its kubelet no longer answers.
			if plan.GetBringYourOwn() && node.ready() {
				if action.GetControlPlane() {
					return fmt.Errorf("control plane is Ready in Kubernetes, so it is not dead")
				}
				if !node.Spec.Unschedulable {
					return fmt.Errorf("worker is no longer cordoned")
				}
			}
			if action.GetControlPlane() {
				// Before its Node is deleted, so a retry still finds the Node if this fails.
				if err := nodeetcd.RemoveDeadMember(ctx, etcd, action.GetNodeIp()); err != nil {
					return err
				}
			}
			options, _ := json.Marshal(
				map[string]any{"apiVersion": "v1", "kind": "DeleteOptions", "preconditions": map[string]string{"uid": node.Metadata.UID}},
			)
			if _, err := k.Run(ctx, options, "delete", "--raw", "/api/v1/nodes/"+url.PathEscape(action.GetNodeName()), "-f", "-"); err != nil {
				return err
			}
		}
	}
	return nil
}

// poolVolumeGate passes once no volume is attached to the worker: a volume that is still attached could be lost with
// the machine.
func poolVolumeGate(ctx context.Context, k Kubectl, nodeName string) error {
	data, err := k.Run(ctx, nil, "get", "volumeattachments.storage.k8s.io", "-o", "json")
	if err != nil {
		return err
	}
	var attachments struct {
		Items []struct {
			Spec struct {
				NodeName string `json:"nodeName"`
			} `json:"spec"`
		} `json:"items"`
	}
	if err := json.Unmarshal(data, &attachments); err != nil {
		return fmt.Errorf("decode attachments: %w", err)
	}
	for _, attachment := range attachments.Items {
		if attachment.Spec.NodeName == nodeName {
			return fmt.Errorf("worker still has a volume attachment; waiting for safe detach")
		}
	}
	return nil
}

func drainPoolNode(ctx context.Context, k Kubectl, node poolNode, byo bool) error {
	if err := cordonPoolNode(ctx, k, node); err != nil {
		return err
	}
	if err := poolLocalDataGate(ctx, k, node.Metadata.Name, false, false); err != nil {
		return err
	}
	if byo {
		if err := boundLocalVolumeGate(ctx, k, node); err != nil {
			return err
		}
	}
	// emptyDir is scratch space that Kubernetes deletes whenever a pod moves, so it is
	// not customer data. Pods without a controller still block: deleting them is permanent.
	args := []string{"drain", node.Metadata.Name, "--ignore-daemonsets", "--delete-emptydir-data", "--timeout=90s"}
	if !node.ready() {
		// A dead kubelet never confirms deletion; don't wait forever for its pods.
		args = append(args, "--skip-wait-for-delete-timeout=60")
	}
	// Keep the cordoned Node until Core confirms VM removal, so the old kubelet
	// cannot recreate an uncordoned Node between drain and provider destruction.
	if _, err := k.Run(ctx, nil, args...); err != nil {
		return fmt.Errorf("worker drain blocked: %w", err)
	}
	return nil
}

// releaseLostNode frees the pods and volumes of a dead worker. Its pods are already down, so a disruption budget or a
// pod without a controller doesn't hold it back. A persistent volume that lives on the machine does: deleting the
// machine would destroy it, and that is a person's decision: abandonLocalData says the owner of a BYO machine made it.
// The caller then waits until every volume is detached.
func releaseLostNode(ctx context.Context, k Kubectl, node poolNode, byo, abandonLocalData bool) error {
	if node.ready() {
		return fmt.Errorf("worker is Ready in Kubernetes, so it is not dead")
	}
	if err := poolLocalDataGate(ctx, k, node.Metadata.Name, true, abandonLocalData); err != nil {
		return err
	}
	if byo && !abandonLocalData {
		if err := boundLocalVolumeGate(ctx, k, node); err != nil {
			return err
		}
	}
	for _, taint := range node.Spec.Taints {
		if taint.Key == outOfServiceTaint {
			return nil // Set by an earlier attempt or by the customer.
		}
	}
	annotations := map[string]string{}
	for key, value := range node.Metadata.Annotations {
		annotations[key] = value
	}
	annotations[poolLostAnnotation] = "true"
	if !node.Spec.Unschedulable {
		annotations[poolCordonAnnotation] = "true"
	}
	taints := append([]poolTaint{}, node.Spec.Taints...)
	taints = append(taints, poolTaint{Key: outOfServiceTaint, Value: "nodeshutdown", Effect: "NoExecute"})
	patch, _ := json.Marshal([]map[string]any{
		{"op": "test", "path": "/metadata/uid", "value": node.Metadata.UID},
		{"op": "test", "path": "/metadata/resourceVersion", "value": node.Metadata.ResourceVersion},
		{"op": "add", "path": "/metadata/annotations", "value": annotations},
		{"op": "add", "path": "/spec/unschedulable", "value": true},
		{"op": "add", "path": "/spec/taints", "value": taints},
	})
	_, err := k.Run(ctx, patch, "patch", "node", node.Metadata.Name, "--type=json", "--patch-file=/dev/stdin")
	return err
}

func cordonPoolNode(ctx context.Context, k Kubectl, node poolNode) error {
	if node.Spec.Unschedulable {
		return nil // Already cordoned, by us on an earlier attempt or by the customer.
	}
	annotations := map[string]string{}
	for key, value := range node.Metadata.Annotations {
		annotations[key] = value
	}
	annotations[poolCordonAnnotation] = "true"
	patch, _ := json.Marshal(
		[]map[string]any{
			{"op": "test", "path": "/metadata/uid", "value": node.Metadata.UID},
			{"op": "test", "path": "/metadata/resourceVersion", "value": node.Metadata.ResourceVersion},
			{"op": "add", "path": "/metadata/annotations", "value": annotations},
			{"op": "add", "path": "/spec/unschedulable", "value": true},
		},
	)
	_, err := k.Run(ctx, patch, "patch", "node", node.Metadata.Name, "--type=json", "--patch-file=/dev/stdin")
	return err
}

func uncordonPoolNode(ctx context.Context, k Kubectl, node poolNode) error {
	cordoned := node.Metadata.Annotations[poolCordonAnnotation] != ""
	lost := node.Metadata.Annotations[poolLostAnnotation] != ""
	taints := []poolTaint{}
	for _, taint := range node.Spec.Taints {
		if taint.Key != autoscalerRemovalTaint && (!lost || taint.Key != outOfServiceTaint) {
			taints = append(taints, taint)
		}
	}
	tainted := len(taints) != len(node.Spec.Taints)
	if !cordoned && !tainted && !lost {
		return nil
	}
	patches := []map[string]any{
		{"op": "test", "path": "/metadata/uid", "value": node.Metadata.UID},
		{"op": "test", "path": "/metadata/resourceVersion", "value": node.Metadata.ResourceVersion},
	}
	if tainted {
		patches = append(patches, map[string]any{"op": "add", "path": "/spec/taints", "value": taints})
	}
	if cordoned || lost {
		annotations := map[string]string{}
		for key, value := range node.Metadata.Annotations {
			if key != poolCordonAnnotation && key != poolLostAnnotation {
				annotations[key] = value
			}
		}
		patches = append(patches, map[string]any{"op": "add", "path": "/metadata/annotations", "value": annotations})
	}
	// Without the annotation the customer cordoned it: leave that as they set it.
	if cordoned {
		patches = append(patches, map[string]any{"op": "add", "path": "/spec/unschedulable", "value": false})
	}
	patch, _ := json.Marshal(patches)
	_, err := k.Run(ctx, patch, "patch", "node", node.Metadata.Name, "--type=json", "--patch-file=/dev/stdin")
	return err
}

// The cluster service looks for these words.
var errLocalVolume = errors.New("worker has a local persistent volume; migration is required")

func poolLocalDataGate(ctx context.Context, k Kubectl, nodeName string, lost, abandonLocalData bool) error {
	data, err := k.Run(ctx, nil, "get", "pods", "--all-namespaces", "--field-selector", "spec.nodeName="+nodeName, "-o", "json")
	if err != nil {
		return err
	}
	var pods struct {
		Items []struct {
			Metadata struct {
				Namespace       string
				OwnerReferences []struct{ Kind string }
			} `json:"metadata"`
			Spec struct {
				Volumes []struct {
					HostPath json.RawMessage `json:"hostPath"`
					Claim    *struct {
						ClaimName string `json:"claimName"`
					} `json:"persistentVolumeClaim"`
				} `json:"volumes"`
			} `json:"spec"`
		} `json:"items"`
	}
	if err := json.Unmarshal(data, &pods); err != nil {
		return fmt.Errorf("decode worker pods: %w", err)
	}
	for _, pod := range pods.Items {
		daemon := false
		for _, owner := range pod.Metadata.OwnerReferences {
			daemon = daemon || owner.Kind == "DaemonSet"
		}
		// DaemonSet pods (log shippers, node exporters, CSI node plugins) belong to the node
		// itself: drain skips them and their hostPath data is per machine, not moved work.
		if daemon {
			continue
		}
		for _, volume := range pod.Spec.Volumes {
			// A plain hostPath mount is not a promise of persistence, so it doesn't keep a dead machine.
			if !lost && len(volume.HostPath) > 0 && string(volume.HostPath) != "null" {
				return fmt.Errorf("worker has an application using hostPath storage; migration is required")
			}
			if volume.Claim == nil {
				continue
			}
			data, err := k.Run(ctx, nil, "get", "pvc", volume.Claim.ClaimName, "-n", pod.Metadata.Namespace, "-o", "json")
			if err != nil {
				return err
			}
			var claim struct {
				Spec struct {
					VolumeName string `json:"volumeName"`
				} `json:"spec"`
			}
			if err := json.Unmarshal(data, &claim); err != nil {
				return fmt.Errorf("decode volume claim: %w", err)
			}
			if claim.Spec.VolumeName == "" {
				return fmt.Errorf("worker volume claim is not bound")
			}
			data, err = k.Run(ctx, nil, "get", "pv", claim.Spec.VolumeName, "-o", "json")
			if err != nil {
				return err
			}
			var pv struct {
				Spec struct {
					Local    json.RawMessage `json:"local"`
					HostPath json.RawMessage `json:"hostPath"`
				} `json:"spec"`
			}
			if err := json.Unmarshal(data, &pv); err != nil {
				return fmt.Errorf("decode volume: %w", err)
			}
			if (isSet(pv.Spec.Local) || isSet(pv.Spec.HostPath)) && !abandonLocalData {
				return errLocalVolume
			}
		}
	}
	return nil
}

// boundLocalVolumeGate finds claimed volumes on the machine's own disk that no pod uses right now, for example of an
// app scaled to zero. A hostPath volume without a node affinity doesn't say which machine holds its data, so only a pod
// that uses it can block, in poolLocalDataGate.
func boundLocalVolumeGate(ctx context.Context, k Kubectl, node poolNode) error {
	data, err := k.Run(ctx, nil, "get", "pv", "-o", "json")
	if err != nil {
		return err
	}
	type match struct {
		Key, Operator string
		Values        []string
	}
	var volumes struct {
		Items []struct {
			Spec struct {
				Local        json.RawMessage `json:"local"`
				HostPath     json.RawMessage `json:"hostPath"`
				NodeAffinity struct {
					Required struct {
						NodeSelectorTerms []struct {
							MatchExpressions []match `json:"matchExpressions"`
							MatchFields      []match `json:"matchFields"`
						} `json:"nodeSelectorTerms"`
					} `json:"required"`
				} `json:"nodeAffinity"`
			} `json:"spec"`
			Status struct {
				Phase string `json:"phase"`
			} `json:"status"`
		} `json:"items"`
	}
	if err := json.Unmarshal(data, &volumes); err != nil {
		return fmt.Errorf("decode volumes: %w", err)
	}
	hostname := node.Metadata.Labels["kubernetes.io/hostname"]
	if hostname == "" {
		hostname = node.Metadata.Name
	}
	names := func(matches []match, key, value string) bool {
		return slices.ContainsFunc(matches, func(m match) bool {
			return m.Key == key && m.Operator == "In" && slices.Contains(m.Values, value)
		})
	}
	for _, volume := range volumes.Items {
		if volume.Status.Phase != "Bound" || !isSet(volume.Spec.Local) && !isSet(volume.Spec.HostPath) {
			continue
		}
		for _, term := range volume.Spec.NodeAffinity.Required.NodeSelectorTerms {
			if names(term.MatchExpressions, "kubernetes.io/hostname", hostname) || names(term.MatchFields, "metadata.name", node.Metadata.Name) {
				return errLocalVolume
			}
		}
	}
	return nil
}

func isSet(value json.RawMessage) bool { return len(value) > 0 && string(value) != "null" }

func poolDNSGate(ctx context.Context, k Kubectl, removing map[string]bool) error {
	data, err := k.Run(ctx, nil, "get", "pods", "-n", "kube-system", "-l", "k8s-app=kube-dns", "-o", "json")
	if err != nil {
		return err
	}
	var pods struct {
		Items []object `json:"items"`
	}
	if err := json.Unmarshal(data, &pods); err != nil {
		return fmt.Errorf("decode DNS pods: %w", err)
	}
	for _, pod := range pods.Items {
		if pod.Spec.NodeName != "" && !removing[pod.Spec.NodeName] && readyPod(pod) {
			return nil
		}
	}
	return fmt.Errorf("worker removal waits for a Ready DNS replica outside the removed workers")
}

func patchPoolMetadata(ctx context.Context, k Kubectl, node poolNode, action *nodepb.WorkerAction) error {
	labels := node.Metadata.Labels
	labels["brimble.app/pool"] = action.GetPool()
	for _, key := range action.GetPreviousLabelKeys() {
		if protectedPoolKey(key) {
			return fmt.Errorf("reserved custom label")
		}
		delete(labels, key)
	}
	for key, value := range action.GetLabels() {
		if protectedPoolKey(key) {
			return fmt.Errorf("reserved custom label")
		}
		labels[key] = value
	}
	removed := map[string]bool{}
	for _, t := range action.GetPreviousTaints() {
		if protectedPoolKey(t.GetKey()) {
			return fmt.Errorf("reserved custom taint")
		}
		removed[t.GetKey()+":"+t.GetEffect()] = true
	}
	taints := []poolTaint{}
	for _, t := range node.Spec.Taints {
		if !removed[t.Key+":"+t.Effect] {
			taints = append(taints, t)
		}
	}
	for _, t := range action.GetTaints() {
		if protectedPoolKey(t.GetKey()) || t.GetEffect() != "NoSchedule" && t.GetEffect() != "PreferNoSchedule" {
			return fmt.Errorf("unsupported custom taint")
		}
		for _, existing := range taints {
			if existing.Key == t.GetKey() && existing.Effect == t.GetEffect() {
				if existing.Value != t.GetValue() {
					return fmt.Errorf("custom taint conflicts with an unmanaged node taint")
				}
			}
		}
		found := false
		for _, existing := range taints {
			found = found || existing.Key == t.GetKey() && existing.Effect == t.GetEffect()
		}
		if !found {
			taints = append(taints, poolTaint{Key: t.GetKey(), Value: t.GetValue(), Effect: t.GetEffect()})
		}
	}
	patch, _ := json.Marshal([]map[string]any{
		{"op": "test", "path": "/metadata/uid", "value": node.Metadata.UID},
		{"op": "test", "path": "/metadata/resourceVersion", "value": node.Metadata.ResourceVersion},
		{"op": "add", "path": "/metadata/labels", "value": labels},
		{"op": "add", "path": "/spec/taints", "value": taints},
	})
	if _, err := k.Run(ctx, patch, "patch", "node", node.Metadata.Name, "--type=json", "--patch-file=/dev/stdin"); err != nil {
		return err
	}
	data, err := k.Run(ctx, nil, "get", "node", node.Metadata.Name, "-o", "json")
	if err != nil {
		return err
	}
	var observed poolNode
	if err := json.Unmarshal(data, &observed); err != nil {
		return fmt.Errorf("decode updated worker: %w", err)
	}
	if observed.Metadata.UID != node.Metadata.UID {
		return fmt.Errorf("worker identity changed during metadata update")
	}
	for key, value := range labels {
		if got, ok := observed.Metadata.Labels[key]; !ok || got != value {
			return fmt.Errorf("worker labels have not converged")
		}
	}
	for _, key := range action.GetPreviousLabelKeys() {
		if _, keep := action.GetLabels()[key]; !keep {
			if _, present := observed.Metadata.Labels[key]; present {
				return fmt.Errorf("removed worker label is still present")
			}
		}
	}
	if len(observed.Spec.Taints) != len(taints) {
		return fmt.Errorf("worker taints have not converged")
	}
	for _, wanted := range taints {
		found := false
		for _, got := range observed.Spec.Taints {
			found = found || got == wanted
		}
		if !found {
			return fmt.Errorf("worker taints have not converged")
		}
	}
	return nil
}

func protectedPoolKey(key string) bool {
	domain, _, qualified := strings.Cut(key, "/")
	if key == "" {
		return true
	}
	if !qualified {
		return false
	}
	for _, reserved := range []string{"brimble.app", "kubernetes.io", "k8s.io"} {
		if domain == reserved || strings.HasSuffix(domain, "."+reserved) {
			return true
		}
	}
	return false
}

func (n poolNode) matchesOverlay(ip string) bool {
	for _, a := range n.Status.Addresses {
		if a.Type == "InternalIP" && a.Address == ip && ip != "" {
			return true
		}
	}
	return false
}
