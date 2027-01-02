package nodeaddons

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/brimblehq/anarchy/internal/nodepb"
)

func sortedAddons(addons map[string]bool) []string {
	names := make([]string, 0, len(addons))
	for addon := range addons {
		names = append(names, addon)
	}
	sort.Strings(names)
	return names
}

// Remove turns add-ons off. It never deletes customer data: CRDs stay (so IngressRoutes, Certificates and Issuers
// survive), and so does the cert-manager namespace with its ACME account keys.
func (m Manager) Remove(ctx context.Context, plan *nodepb.InstallPlan, names []string) ([]*nodepb.ComponentStatus, error) {
	addons, err := ValidateRemoval(plan, names)
	if err != nil {
		return nil, err
	}
	if m.Kubectl == nil {
		return nil, fmt.Errorf("add-on removal requires kubectl")
	}
	cluster := plan.GetClusterId()
	for _, addon := range sortedAddons(addons) {
		if optional(addon) {
			if err := m.removeOptional(ctx, plan, addon); err != nil {
				return nil, err
			}
			continue
		}
		switch addon {
		case Ingress:
			if err := m.keepCRDs(ctx, ingressCRDRelease); err != nil {
				return nil, err
			}
			for _, release := range []string{ingressRelease, ingressCRDRelease} {
				if err := m.deleteChart(ctx, cluster, addon, release); err != nil {
					return nil, err
				}
			}
		case CertManager:
			present, err := m.crdPresent(ctx, "clusterissuers.cert-manager.io")
			if err != nil {
				return nil, err
			}
			if present {
				if _, err := m.Kubectl.Run(ctx, nil, "delete", "clusterissuers.cert-manager.io", "-l", ownerSelector(cluster, CertManager), "--ignore-not-found", "--wait=true", "--timeout=60s"); err != nil {
					return nil, fmt.Errorf("cert-manager issuer removal is pending")
				}
			}
			if err := m.deleteChart(ctx, cluster, addon, certManagerRelease); err != nil {
				return nil, err
			}
		default:
			if err := m.removeChart(ctx, cluster, addon); err != nil {
				return nil, err
			}
		}
	}
	return m.ObserveRemoved(ctx, plan, names)
}

// deleteChart waits for k3s's Helm controller finalizer, which runs the uninstall.
func (m Manager) deleteChart(ctx context.Context, cluster, addon, release string) error {
	selector := ownerSelector(cluster, addon) + ",brimble.app/addon-release=" + release
	if _, err := m.Kubectl.Run(ctx, nil, "delete", "helmcharts.helm.cattle.io", "-n", helmNamespace, "-l", selector, "--ignore-not-found", "--wait=true", "--timeout=120s"); err != nil {
		return fmt.Errorf("managed %s chart removal is pending", addon)
	}
	return nil
}

// keepCRDs marks the release's CRDs so Helm leaves them, and every custom resource in them, on uninstall.
func (m Manager) keepCRDs(ctx context.Context, release string) error {
	var list struct {
		Items []struct {
			Metadata struct {
				Name        string            `json:"name"`
				Annotations map[string]string `json:"annotations"`
			} `json:"metadata"`
		} `json:"items"`
	}
	if err := m.read(ctx, &list, "get", "customresourcedefinitions", "-o", "json"); err != nil {
		return err
	}
	for _, crd := range list.Items {
		a := crd.Metadata.Annotations
		if a["meta.helm.sh/release-name"] != release || a["meta.helm.sh/release-namespace"] != ingressNamespace || a["helm.sh/resource-policy"] == "keep" {
			continue
		}
		if _, err := m.Kubectl.Run(ctx, nil, "annotate", "customresourcedefinitions", crd.Metadata.Name, "helm.sh/resource-policy=keep", "--overwrite"); err != nil {
			return fmt.Errorf("could not protect CRD %s before removal", crd.Metadata.Name)
		}
	}
	return nil
}

func (m Manager) crdPresent(ctx context.Context, name string) (bool, error) {
	data, err := m.Kubectl.Run(ctx, nil, "get", "customresourcedefinitions", name, "--ignore-not-found", "-o", "name")
	if err != nil {
		return false, fmt.Errorf("could not read CRD %s", name)
	}
	return strings.TrimSpace(string(data)) != "", nil
}

func (m Manager) requireEmpty(ctx context.Context, args ...string) error {
	remaining, err := m.resourcesRemain(ctx, args...)
	if err != nil {
		return err
	}
	if remaining {
		return fmt.Errorf("add-on removal has not completed")
	}
	return nil
}

func (m Manager) resourcesRemain(ctx context.Context, args ...string) (bool, error) {
	data, err := m.Kubectl.Run(ctx, nil, args...)
	if err != nil {
		return false, fmt.Errorf("could not verify add-on removal")
	}
	var list struct {
		Items *[]json.RawMessage `json:"items"`
	}
	if err := json.Unmarshal(data, &list); err != nil || list.Items == nil {
		return false, fmt.Errorf("invalid add-on removal observation")
	}
	return len(*list.Items) != 0, nil
}

// ObserveRemoved confirms the add-on's charts, workloads and webhooks are gone.
func (m Manager) ObserveRemoved(ctx context.Context, plan *nodepb.InstallPlan, names []string) ([]*nodepb.ComponentStatus, error) {
	addons, err := ValidateRemoval(plan, names)
	if err != nil {
		return nil, err
	}
	if m.Kubectl == nil {
		return nil, fmt.Errorf("add-on removal observation requires kubectl")
	}
	cluster := plan.GetClusterId()
	for _, addon := range sortedAddons(addons) {
		if optional(addon) {
			if err := m.optionalGone(ctx, cluster, addon); err != nil {
				return nil, err
			}
			continue
		}
		queries := [][]string{{"get", "helmcharts.helm.cattle.io", "-n", helmNamespace, "-l", ownerSelector(cluster, addon), "-o", "json"}}
		switch addon {
		case Ingress:
			instance := "app.kubernetes.io/instance=" + ingressInstance
			queries = append(queries,
				[]string{"get", "deployments,pods,services", "-n", ingressNamespace, "-l", instance, "-o", "json"},
				[]string{"get", "ingressclasses,clusterroles,clusterrolebindings", "-l", instance, "-o", "json"})
		case CertManager:
			instance := "app.kubernetes.io/instance=" + certManagerRelease
			queries = append(queries,
				[]string{"get", "deployments,pods,services", "-n", CertManagerNS, "-l", instance, "-o", "json"},
				[]string{"get", "validatingwebhookconfigurations,mutatingwebhookconfigurations,clusterroles,clusterrolebindings", "-l", instance, "-o", "json"})
			present, err := m.crdPresent(ctx, "clusterissuers.cert-manager.io")
			if err != nil {
				return nil, err
			}
			if present {
				queries = append(queries, []string{"get", "clusterissuers.cert-manager.io", "-l", ownerSelector(cluster, CertManager), "-o", "json"})
			}
		default:
			queries = append(queries, chartLeftovers(cluster, addon)...)
		}
		for _, args := range queries {
			if err := m.requireEmpty(ctx, args...); err != nil {
				return nil, err
			}
		}
	}
	results := make([]*nodepb.ComponentStatus, 0, len(names))
	for _, name := range names {
		results = append(results, &nodepb.ComponentStatus{Name: name, Removed: true, Detail: "add-on removed; customer resources were kept"})
	}
	return results, nil
}
