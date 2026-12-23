package ciliumegress

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"sort"
	"strings"
	"time"
)

var ErrStandalonePods = errors.New(
	"application IP transition requires manual replacement of matching standalone pods; remove them and recreate them after the transition",
)

// RestartUnboundPods runs only after scoped admission is published. Existing
// pods cannot receive an init container, so controller-owned instances are
// retired by UID and their replacements pass through admission normally.
func RestartUnboundPods(ctx context.Context, k Kubectl, s Snapshot) error {
	for _, a := range s.Assignments {
		if a.State == "draining" {
			continue
		}
		selector := make([]string, 0, len(a.MatchLabels))
		for key, value := range a.MatchLabels {
			selector = append(selector, key+"="+value)
		}
		sort.Strings(selector)
		data, err := k.Run(ctx, nil, "-n", a.Namespace, "get", "pods", "-l", strings.Join(selector, ","), "-o", "json")
		if err != nil {
			return err
		}
		var pods struct {
			Items []struct {
				Metadata struct {
					Name, UID       string
					Labels          map[string]string
					OwnerReferences []struct{ Controller *bool } `json:"ownerReferences"`
				} `json:"metadata"`
				Status struct{ Phase string } `json:"status"`
			} `json:"items"`
		}
		if json.Unmarshal(data, &pods) != nil {
			return errors.New("invalid application transition pod inventory")
		}
		for _, pod := range pods.Items {
			if pod.Status.Phase == "Succeeded" || pod.Status.Phase == "Failed" || pod.Metadata.Labels[AssignmentLabel] == a.ID {
				continue
			}
			if pod.Metadata.Labels[AssignmentLabel] != "" {
				return errors.New("application transition overlaps a previously bound pod")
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
				return errors.New("application restart requires immutable pod identity")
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
			if _, err = k.Run(ctx, options, "delete", "--raw", path, "-f", "-"); err != nil {
				return err
			}
			for {
				data, err = k.Run(ctx, nil, "-n", a.Namespace, "get", "pod", pod.Metadata.Name, "--ignore-not-found=true", "-o", "json")
				if err != nil {
					return err
				}
				if len(bytes.TrimSpace(data)) == 0 {
					break
				}
				var remaining struct {
					Metadata struct{ UID string } `json:"metadata"`
				}
				if json.Unmarshal(data, &remaining) != nil {
					return errors.New("invalid restarted pod readback")
				}
				if remaining.Metadata.UID != pod.Metadata.UID {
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
	}
	return nil
}
