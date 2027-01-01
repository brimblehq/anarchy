package ciliumegress

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"time"
)

const RevisionAnnotation = "egress.brimble.io/revision"

func WithRevision(data []byte, revision uint64) []byte {
	var object map[string]any
	if json.Unmarshal(data, &object) != nil {
		return nil
	}
	metadata, _ := object["metadata"].(map[string]any)
	if metadata == nil {
		return nil
	}
	annotations, _ := metadata["annotations"].(map[string]any)
	if annotations == nil {
		annotations = map[string]any{}
		metadata["annotations"] = annotations
	}
	annotations[RevisionAnnotation] = strconv.FormatUint(revision, 10)
	result, _ := json.Marshal(object)
	return result
}

type Kubectl interface {
	Run(context.Context, []byte, ...string) ([]byte, error)
}

// Reconcile restores desired policies using only cluster-local state. Draining
// policies are retained until explicit withdrawal; absence is not permission to
// delete an unknown policy or release its public IP.
func Reconcile(ctx context.Context, k Kubectl, s Snapshot) error {
	if err := s.Validate(); err != nil {
		return err
	}
	if k == nil {
		return fmt.Errorf("a Kubernetes client is required")
	}
	for _, a := range s.Assignments {
		data, err := a.Policy()
		if err != nil {
			return err
		}
		if _, err = k.Run(ctx, WithRevision(data, s.Revision), "apply", "--server-side", "--field-manager=brimble-egress", "-f", "-"); err != nil {
			return fmt.Errorf("restore application policy %s: %w", a.ID, err)
		}
		if _, err = k.Run(ctx, WithRevision(a.IPv6DenyPolicy(), s.Revision), "apply", "--server-side", "--field-manager=brimble-egress", "-f", "-"); err != nil {
			return err
		}
		if a.State == "draining" {
			if _, err = k.Run(ctx, WithRevision(a.BlockPolicy(), s.Revision), "apply", "--server-side", "--field-manager=brimble-egress", "-f", "-"); err != nil {
				return err
			}
		}
	}
	return nil
}

// RunLocal reloads a ConfigMap-projected file. Broken/missing updates leave the
// last valid snapshot available; a cold start without state refuses to run.
func RunLocal(ctx context.Context, filename string, cache *Cache, k Kubectl, logf func(string, ...any)) error {
	if cache == nil {
		return fmt.Errorf("assignment cache is required")
	}
	if err := cache.ReadFile(filename); err != nil {
		return err
	}
	for {
		if err := cache.ReadFile(filename); err != nil && logf != nil {
			logf("assignment reload rejected; retaining last valid snapshot: %v", err)
		}
		s, err := cache.Get()
		if err != nil {
			return err
		}
		if k != nil {
			call, cancel := context.WithTimeout(ctx, 30*time.Second)
			err = Reconcile(call, k, s)
			cancel()
			if err != nil && logf != nil {
				logf("application policy repair failed: %v", err)
			}
		}
		timer := time.NewTimer(2 * time.Second)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}
