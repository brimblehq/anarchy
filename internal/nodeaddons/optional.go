package nodeaddons

import (
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/brimblehq/anarchy/internal/nodepb"
)

// Adapted from k3s v1.36.6+k3s1 manifests/metrics-server and local-storage.yaml
// (Apache-2.0). Brimble names isolate these resources from k3s packaged add-ons.
// Images are supplied by the release catalogue, never fetched from a moving tag.
//
//go:embed metrics-server.json
var metricsTemplate string

//go:embed local-path.json
var localTemplate string

func optional(name string) bool { return name == Local || name == Metrics || name == Relay }

func optionalManifest(p *nodepb.InstallPlan, s selection, addon string, enabled bool) ([]byte, error) {
	var items []object
	switch addon {
	case Relay:
		// The base HelmChart stays owned by the installer across upgrades. A false
		// override also triggers reconciliation on controllers that ignore deletions.
		relay := object{"enabled": enabled}
		if enabled {
			c := s.components[Relay]
			if strings.TrimPrefix(c.GetVersion(), "v") != strings.TrimPrefix(p.GetCiliumVersion(), "v") {
				return nil, fmt.Errorf("relay and Cilium versions must match")
			}
			relay["image"] = object{"override": c.GetImage()}
		}
		values, err := json.Marshal(object{"hubble": object{"relay": relay}})
		if err != nil {
			return nil, err
		}
		items = []object{
			{
				"apiVersion": "helm.cattle.io/v1",
				"kind":       "HelmChartConfig",
				"metadata":   object{"name": "brimble-cilium", "namespace": helmNamespace},
				"spec":       object{"valuesContent": string(values)},
			},
		}
	case Local, Metrics:
		template, image := metricsTemplate, s.components[Metrics].GetImage()
		if addon == Local {
			template, image = localTemplate, s.components[Provisioner].GetImage()
			template = strings.ReplaceAll(template, "HELPER_IMAGE", s.components[Helper].GetImage())
		}
		if err := json.Unmarshal([]byte(strings.ReplaceAll(template, "IMAGE", image)), &items); err != nil {
			return nil, err
		}
	default:
		return nil, fmt.Errorf("unrecognized add-on")
	}
	for _, item := range items {
		meta := item["metadata"].(object)
		labels, _ := meta["labels"].(object)
		if labels == nil {
			labels = object{}
			meta["labels"] = labels
		}
		for key, value := range ownership(p.GetClusterId(), addon) {
			labels[key] = value
		}
		if item["kind"] == "StorageClass" && p.GetManagedStorage() {
			meta["annotations"].(object)["storageclass.kubernetes.io/is-default-class"] = "false"
		}
	}
	if addon == Relay {
		return json.Marshal(items[0])
	}
	return json.Marshal(object{"apiVersion": "v1", "kind": "List", "items": items})
}

type resourceState struct {
	Kind     string
	Metadata struct {
		Name   string
		Labels map[string]string
	}
	Status struct {
		Conditions []struct{ Type, Status string }
	}
	Data  map[string]string
	Spec  struct{ ValuesContent string }
	Items []resourceState
}

// Look up the exact manifest names, including cluster-scoped resources such as
// the metrics APIService. Never take ownership of an existing customer object.
func (m Manager) inspectOptional(ctx context.Context, manifest []byte, cluster, addon string) ([]resourceState, error) {
	data, err := m.Kubectl.Run(ctx, manifest, "get", "-f", "-", "--ignore-not-found", "-o", "json")
	if err != nil {
		return nil, fmt.Errorf("could not inspect %s resources", addon)
	}
	if len(strings.TrimSpace(string(data))) == 0 {
		return nil, nil
	}
	var state resourceState
	if json.Unmarshal(data, &state) != nil || state.Kind == "" {
		return nil, fmt.Errorf("invalid %s resource observation", addon)
	}
	found := state.Items
	if state.Kind != "List" {
		found = []resourceState{state}
	}
	for _, v := range found {
		for k, want := range ownership(cluster, addon) {
			if v.Metadata.Labels[k] != want {
				return nil, fmt.Errorf("%s conflicts with an existing %s outside this cluster's add-on manager", addon, v.Kind)
			}
		}
	}
	return found, nil
}

func (m Manager) installOptional(ctx context.Context, p *nodepb.InstallPlan, s selection, addon string) error {
	manifest, err := optionalManifest(p, s, addon, true)
	if err != nil {
		return err
	}
	if _, err = m.inspectOptional(ctx, manifest, p.GetClusterId(), addon); err != nil {
		return err
	}
	return m.apply(ctx, manifest)
}

func (m Manager) optionalReady(ctx context.Context, p *nodepb.InstallPlan, s selection, addon string) (bool, error) {
	manifest, err := optionalManifest(p, s, addon, true)
	if err != nil {
		return false, err
	}
	found, err := m.inspectOptional(ctx, manifest, p.GetClusterId(), addon)
	if err != nil {
		return false, err
	}
	var wanted resourceState
	if err = json.Unmarshal(manifest, &wanted); err != nil {
		return false, err
	}
	if len(found) != max(1, len(wanted.Items)) {
		return false, nil
	}
	name, image := "brimble-metrics-server", s.components[Metrics].GetImage()
	switch addon {
	case Relay:
		name, image = "hubble-relay", s.components[Relay].GetImage()
		if found[0].Spec.ValuesContent != wanted.Spec.ValuesContent {
			return false, nil
		}
	case Local:
		name, image = "brimble-local-path-provisioner", s.components[Provisioner].GetImage()
	}
	for _, v := range found {
		if v.Kind == "APIService" {
			available := false
			for _, condition := range v.Status.Conditions {
				if condition.Type == "Available" && condition.Status == "True" {
					available = true
				}
			}
			if !available {
				return false, nil
			}
		}
		if v.Kind == "ConfigMap" && !strings.Contains(v.Data["helperPod.yaml"], s.components[Helper].GetImage()) {
			return false, nil
		}
	}
	var w workload
	data, err := m.Kubectl.Run(ctx, nil, "get", "deployment", name, "-n", helmNamespace, "--ignore-not-found", "-o", "json")
	if err != nil {
		return false, fmt.Errorf("cannot check %s rollout", addon)
	}
	if len(data) == 0 {
		return false, nil
	}
	if err = json.Unmarshal(data, &w); err != nil {
		return false, err
	}
	return w.Metadata.Name == name && w.rolledOut() && w.image() == image, nil
}

// PVCs, PVs and namespaces are deliberately absent from both deletion lists.
func resourceGroups(addon string) [][]string {
	if addon == Local {
		return [][]string{{"storageclasses,clusterroles,clusterrolebindings"}, {"deployments,serviceaccounts,configmaps", "-n", helmNamespace}}
	}
	return [][]string{{"apiservices,clusterroles,clusterrolebindings"}, {"deployments,serviceaccounts,services,rolebindings", "-n", helmNamespace}}
}

var relayResources = []string{"get", "deployments,services,pods", "-n", helmNamespace, "-l", "k8s-app=hubble-relay", "-o", "json"}

func (m Manager) removeOptional(ctx context.Context, p *nodepb.InstallPlan, addon string) error {
	if addon == Relay {
		manifest, err := optionalManifest(p, selection{}, addon, false)
		if err != nil {
			return err
		}
		found, err := m.inspectOptional(ctx, manifest, p.GetClusterId(), addon)
		if err != nil {
			return err
		}
		if len(found) == 0 {
			return nil
		}
		if err = m.apply(ctx, manifest); err != nil {
			return err
		}
		return m.wait(ctx, func() (bool, error) {
			remaining, err := m.resourcesRemain(ctx, relayResources...)
			return !remaining && err == nil, err
		})
	}
	for _, group := range resourceGroups(addon) {
		args := append([]string{"delete"}, group...)
		args = append(args, "-l", ownerSelector(p.GetClusterId(), addon), "--ignore-not-found", "--wait=true", "--timeout=60s")
		if _, err := m.Kubectl.Run(ctx, nil, args...); err != nil {
			return fmt.Errorf("%s removal pending", addon)
		}
	}
	return nil
}
func (m Manager) optionalGone(ctx context.Context, cluster, addon string) error {
	if addon == Relay {
		return m.requireEmpty(ctx, relayResources...)
	}
	for _, group := range resourceGroups(addon) {
		args := append([]string{"get"}, group...)
		args = append(args, "-l", ownerSelector(cluster, addon), "-o", "json")
		if err := m.requireEmpty(ctx, args...); err != nil {
			return err
		}
	}
	return nil
}
