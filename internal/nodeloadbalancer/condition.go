package nodeloadbalancer

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/brimblehq/anarchy/internal/nodepb"
)

// conditionType is what customers read and wait for:
// kubectl wait --for=condition=BrimbleLoadBalancerReady service/shop
const conditionType = "BrimbleLoadBalancerReady"

const (
	statusReady   = "True"
	statusFailed  = "False"
	statusPending = "Unknown"
)

type condition struct {
	Type               string `json:"type"`
	Status             string `json:"status"`
	Reason             string `json:"reason"`
	Message            string `json:"message"`
	LastTransitionTime string `json:"lastTransitionTime"`
}

func (s service) condition() *condition {
	for i := range s.Status.Conditions {
		if s.Status.Conditions[i].Type == conditionType {
			return &s.Status.Conditions[i]
		}
	}
	return nil
}

// publishStates writes each Service's state as a condition, and an Event when it becomes ready or fails. One failed
// write does not stop the others.
func (p Publisher) publishStates(ctx context.Context, list serviceList, states []*nodepb.LoadBalancerServiceState) []error {
	var failed []error
	for _, item := range list.former {
		remove := map[string]string{"type": conditionType, "$patch": "delete"}
		if err := p.patchCondition(ctx, item, remove); err != nil {
			failed = append(failed, err)
		}
	}
	byService := make(map[string]*nodepb.LoadBalancerServiceState, len(states))
	for _, state := range states {
		byService[state.GetUid()] = state
	}
	for _, item := range list.services {
		state, ok := byService[item.Metadata.UID]
		if !ok {
			continue // not worked out yet, or an older cluster service
		}
		wanted, current := conditionFor(item, state), item.condition()
		if current != nil && current.Status == wanted.Status && current.Reason == wanted.Reason && current.Message == wanted.Message {
			continue
		}
		wanted.LastTransitionTime = p.now().UTC().Format(time.RFC3339)
		if current != nil && current.Status == wanted.Status {
			wanted.LastTransitionTime = current.LastTransitionTime
		}
		if err := p.patchCondition(ctx, item, wanted); err != nil {
			failed = append(failed, err)
			continue
		}
		if wanted.Status == statusPending {
			continue
		}
		if err := p.record(ctx, item, state, wanted); err != nil {
			failed = append(failed, err)
		}
	}
	return failed
}

// conditionFor never shows a state that is about older settings.
func conditionFor(item service, state *nodepb.LoadBalancerServiceState) condition {
	if state.GetSpecHash() != item.loadBalancer().GetSpecHash() {
		return condition{Type: conditionType, Status: statusPending, Reason: "SettingsChanged", Message: "Waiting for Brimble to read the new settings."}
	}
	wanted := condition{Type: conditionType, Status: statusPending, Reason: state.GetReason(), Message: state.GetMessage()}
	switch state.GetState() {
	case "ready":
		wanted.Status = statusReady
	case "failed":
		wanted.Status = statusFailed
	}
	return wanted
}

// patchCondition changes only Brimble's own condition. Like patch, the UID guard stops it touching a Service recreated
// under the same name since the list.
func (p Publisher) patchCondition(ctx context.Context, item service, change any) error {
	body, err := json.Marshal(map[string]any{
		"metadata": map[string]any{"uid": item.Metadata.UID},
		"status":   map[string]any{"conditions": []any{change}},
	})
	if err != nil {
		return err
	}
	if _, err := p.Kubectl.Run(ctx, nil, "patch", "service", "--namespace", item.Metadata.Namespace, item.Metadata.Name,
		"--subresource=status", "--type=strategic", "--patch", string(body)); err != nil {
		return fmt.Errorf("set the condition of Service %s/%s: %w", item.Metadata.Namespace, item.Metadata.Name, err)
	}
	return nil
}

// record adds an Event, which kubectl describe shows. Its name comes from what happened, so the other control planes,
// which see the same change, don't add it again.
func (p Publisher) record(ctx context.Context, item service, state *nodepb.LoadBalancerServiceState, wanted condition) error {
	kind := "Normal"
	if wanted.Status == statusFailed {
		kind = "Warning"
	}
	what := sha256.Sum256([]byte(strings.Join([]string{item.Metadata.UID, state.GetSpecHash(), wanted.Status, wanted.Reason}, "|")))
	at := p.now().UTC().Format(time.RFC3339)
	body, err := json.Marshal(map[string]any{
		"apiVersion": "v1", "kind": "Event", "type": kind, "reason": wanted.Reason, "message": wanted.Message, "count": 1,
		"firstTimestamp": at, "lastTimestamp": at,
		"metadata": map[string]any{"namespace": item.Metadata.Namespace, "name": fmt.Sprintf("%s.%x", item.Metadata.Name, what[:8])},
		"source":   map[string]any{"component": "brimble-load-balancer"},
		"involvedObject": map[string]any{
			"apiVersion": "v1", "kind": "Service", "namespace": item.Metadata.Namespace, "name": item.Metadata.Name, "uid": item.Metadata.UID,
		},
	})
	if err != nil {
		return err
	}
	if _, err := p.Kubectl.Run(ctx, body, "create", "-f", "-"); err != nil && !strings.Contains(err.Error(), "AlreadyExists") {
		return fmt.Errorf("record the state of Service %s/%s: %w", item.Metadata.Namespace, item.Metadata.Name, err)
	}
	return nil
}

func (p Publisher) now() time.Time {
	if p.Now != nil {
		return p.Now()
	}
	return time.Now()
}
