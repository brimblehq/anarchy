package ciliumegress

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"sort"
	"time"
)

func (a Assignment) denyPolicy(suffix string, cidrs []any) []byte {
	// A deny-only policy must not turn unrelated IPv4 traffic into default deny.
	// Explicit denies still win: https://docs.cilium.io/en/stable/security/policy/intro/
	data, _ := json.Marshal(
		map[string]any{
			"apiVersion": "cilium.io/v2",
			"kind":       "CiliumNetworkPolicy",
			"metadata": map[string]any{
				"name":      "brimble-app-" + a.ID + suffix,
				"namespace": a.Namespace,
				"labels":    map[string]string{"app.kubernetes.io/managed-by": "brimble-egress"},
			},
			"spec": map[string]any{
				"enableDefaultDeny": map[string]bool{"egress": false, "ingress": false},
				"endpointSelector":  map[string]any{"matchLabels": map[string]string{AssignmentLabel: a.ID}},
				"egressDeny":        []any{map[string]any{"toCIDRSet": cidrs}},
			},
		},
	)
	return data
}
func (a Assignment) BlockPolicy() []byte {
	return a.denyPolicy("-withdraw", []any{map[string]any{"cidr": "0.0.0.0/0", "except": a.ExcludedCIDRs}})
}
func (a Assignment) IPv6DenyPolicy() []byte {
	return a.denyPolicy("-ipv6", []any{map[string]any{"cidr": "::/0"}})
}

// SelectReadyGateways follows actual Kubernetes readiness locally; Heracle is
// not required to select a surviving configured gateway worker.
func SelectReadyGateways(ctx context.Context, k Kubectl, s Snapshot) (Snapshot, error) {
	data, err := k.Run(ctx, nil, "get", "nodes", "-o", "json")
	if err != nil {
		return s, err
	}
	var nodes struct {
		Items []struct {
			Metadata struct {
				Name              string  `json:"name"`
				DeletionTimestamp *string `json:"deletionTimestamp"`
			} `json:"metadata"`
			Status struct {
				Conditions []struct{ Type, Status string } `json:"conditions"`
			} `json:"status"`
		} `json:"items"`
	}
	if json.Unmarshal(data, &nodes) != nil {
		return s, errors.New("invalid node readiness inventory")
	}
	ready := map[string]bool{}
	for _, node := range nodes.Items {
		if node.Metadata.DeletionTimestamp != nil {
			continue
		}
		for _, condition := range node.Status.Conditions {
			if condition.Type == "Ready" && condition.Status == "True" {
				ready[node.Metadata.Name] = true
			}
		}
	}
	for i := range s.Assignments {
		a := &s.Assignments[i]
		if len(a.GatewayEgressIPs) == 0 {
			continue
		}
		names := []string{}
		for node := range a.GatewayEgressIPs {
			if ready[node] {
				names = append(names, node)
			}
		}
		sort.Strings(names)
		if len(names) == 0 {
			a.GatewayLabels = map[string]string{"egress.brimble.io/unavailable": a.ID}
			continue
		}
		a.EgressIP = a.GatewayEgressIPs[names[0]]
		a.GatewayLabels = map[string]string{"kubernetes.io/hostname": names[0]}
	}
	return s, nil
}

// WithdrawPolicies is invoked only after a new snapshot retires assignments.
// Explicit deny -> readback -> delete labeled pod instances -> remove policy.
// Pod deletion is UID-fenced using API preconditions, not a selector-wide delete.
func WithdrawPolicies(ctx context.Context, k Kubectl, previous, current Snapshot) error {
	for _, a := range previous.Assignments {
		if current.Find(a.ID) != nil {
			continue
		}
		if _, err := k.Run(ctx, WithRevision(a.BlockPolicy(), current.Revision), "apply", "--server-side", "--field-manager=brimble-egress", "-f", "-"); err != nil {
			return err
		}
		if _, err := k.Run(ctx, nil, "-n", a.Namespace, "get", "ciliumnetworkpolicy", "brimble-app-"+a.ID+"-withdraw", "-o", "json"); err != nil {
			return err
		}
		data, err := k.Run(ctx, nil, "-n", a.Namespace, "get", "pods", "-l", AssignmentLabel+"="+a.ID, "-o", "json")
		if err != nil {
			return err
		}
		var pods struct {
			Items []struct {
				Metadata struct {
					Name, UID       string
					OwnerReferences []struct{ Controller *bool } `json:"ownerReferences"`
				} `json:"metadata"`
				Status struct{ Phase string } `json:"status"`
			} `json:"items"`
		}
		if json.Unmarshal(data, &pods) != nil {
			return errors.New("invalid protected pod inventory")
		}
		for _, pod := range pods.Items {
			if pod.Status.Phase == "Succeeded" || pod.Status.Phase == "Failed" {
				continue
			}
			owned := false
			for _, owner := range pod.Metadata.OwnerReferences {
				if owner.Controller != nil && *owner.Controller {
					owned = true
				}
			}
			if !owned {
				return ErrStandalonePods
			}
			if pod.Metadata.Name == "" || pod.Metadata.UID == "" {
				return errors.New("pod retirement requires immutable UID")
			}
			path := "/api/v1/namespaces/" + url.PathEscape(a.Namespace) + "/pods/" + url.PathEscape(pod.Metadata.Name)
			options, _ := json.Marshal(
				map[string]any{
					"apiVersion":         "v1",
					"kind":               "DeleteOptions",
					"gracePeriodSeconds": 30,
					"preconditions":      map[string]string{"uid": pod.Metadata.UID},
				},
			)
			if _, err := k.Run(ctx, options, "delete", "--raw", path, "-f", "-"); err != nil {
				return err
			}
			for {
				data, err := k.Run(ctx, nil, "-n", a.Namespace, "get", "pod", pod.Metadata.Name, "--ignore-not-found=true", "-o", "json")
				if err != nil {
					return err
				}
				if len(bytes.TrimSpace(data)) == 0 {
					break
				}
				var currentPod struct {
					Metadata struct{ UID string } `json:"metadata"`
				}
				if json.Unmarshal(data, &currentPod) != nil {
					return errors.New("invalid retiring pod readback")
				}
				if currentPod.Metadata.UID != pod.Metadata.UID {
					break
				}
				timer := time.NewTimer(time.Second)
				select {
				case <-ctx.Done():
					timer.Stop()
					return ctx.Err()
				case <-timer.C:
				}
			}
		}
		for _, resource := range []struct{ Kind, Name string }{{"ciliumegressgatewaypolicy", "brimble-app-" + a.ID}, {"ciliumnetworkpolicy", "brimble-app-" + a.ID + "-withdraw"}, {"ciliumnetworkpolicy", "brimble-app-" + a.ID + "-ipv6"}} {
			args := []string{"delete", resource.Kind, resource.Name, "--ignore-not-found=true", "--wait=true", "--timeout=15s"}
			if resource.Kind == "ciliumnetworkpolicy" {
				args = append([]string{"-n", a.Namespace}, args...)
			}
			if _, err := k.Run(ctx, nil, args...); err != nil {
				return err
			}
		}
	}
	return nil
}
