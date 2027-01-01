package nodestorage

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/brimblehq/anarchy/internal/nodepb"
)

type Kubernetes interface {
	Run(context.Context, []byte, ...string) ([]byte, error)
}
type Manager struct {
	Kubectl Kubernetes
	Poll    time.Duration
}

// Stage publishes the same validated manifests while recovery keeps workload
// agents stopped. Readiness is checked after their controlled restart.
func (m Manager) Stage(ctx context.Context, plan *nodepb.InstallPlan) error {
	if m.Kubectl == nil {
		return fmt.Errorf("storage kubectl is required")
	}
	chart, err := chartResource(plan)
	if err != nil {
		return err
	}
	if err := m.checkDefault(ctx, plan); err != nil {
		return err
	}
	if plan.GetStorage().GetSnapshotsEnabled() {
		if err := m.installSnapshotDefinitions(ctx); err != nil {
			return err
		}
		if err := m.checkSnapshotDefault(ctx, plan); err != nil {
			return err
		}
	}
	base, err := baseResources(plan)
	if err != nil {
		return fmt.Errorf("encode private storage resources")
	}
	// Apply credentials separately so chart values and Helm release records never contain the key.
	for _, manifest := range [][]byte{base, chart} {
		if _, err := m.Kubectl.Run(ctx, manifest, "apply", "--server-side", "--field-manager=brimble-storage", "-f", "-"); err != nil {
			return fmt.Errorf("could not apply managed storage resources")
		}
	}
	return nil
}

func (m Manager) Apply(ctx context.Context, plan *nodepb.InstallPlan) ([]*nodepb.ComponentStatus, error) {
	if err := m.Stage(ctx, plan); err != nil {
		return nil, err
	}
	poll := m.Poll
	if poll <= 0 {
		poll = 2 * time.Second
	}
	for {
		results, err := m.Observe(ctx, plan)
		if err != nil {
			return results, err
		}
		ready := true
		for _, result := range results {
			ready = ready && result.GetReady()
		}
		if ready {
			return results, nil
		}
		timer := time.NewTimer(poll)
		select {
		case <-ctx.Done():
			timer.Stop()
			return results, ctx.Err()
		case <-timer.C:
		}
	}
}

func (m Manager) checkDefault(ctx context.Context, plan *nodepb.InstallPlan) error {
	var list struct {
		Items []struct {
			Metadata struct {
				Name        string
				Labels      map[string]string
				Annotations map[string]string
			}
		}
	}
	if err := m.read(ctx, &list, "get", "storageclasses", "-o", "json"); err != nil {
		return err
	}
	for _, class := range list.Items {
		if class.Metadata.Name == plan.GetStorage().GetStorageClass() && class.Metadata.Labels["brimble.app/cluster"] != plan.GetClusterId() {
			return fmt.Errorf("the requested StorageClass is not owned by this cluster")
		}
		if class.Metadata.Name != plan.GetStorage().GetStorageClass() &&
			(class.Metadata.Annotations["storageclass.kubernetes.io/is-default-class"] == "true" || class.Metadata.Annotations["storageclass.beta.kubernetes.io/is-default-class"] == "true") {
			// k3s local-path must be disabled by the managed installer before storage is enabled.
			return fmt.Errorf("another default StorageClass exists; reconcile it before enabling managed storage")
		}
	}
	return nil
}

func (m Manager) read(ctx context.Context, result any, args ...string) error {
	data, err := m.Kubectl.Run(ctx, nil, args...)
	if err != nil {
		return fmt.Errorf("could not read managed storage state")
	}
	if err := json.Unmarshal(data, result); err != nil {
		return fmt.Errorf("invalid managed storage observation: %w", err)
	}
	return nil
}
