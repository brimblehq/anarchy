package nodeaddons

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/brimblehq/anarchy/internal/nodeaccess"
	"github.com/brimblehq/anarchy/internal/nodegate"
	"github.com/brimblehq/anarchy/internal/nodepb"
)

const openRole = "brimble-headlamp-open"

var chartAddonName = regexp.MustCompile(`^[a-z][a-z0-9-]{0,38}[a-z0-9]$`)
var chartName = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)

// chartRelease never starts with brimble-, which the releases of the built-in add-ons do.
func chartRelease(addon string) string { return "addon-" + addon }

func chartAddon(plan *nodepb.InstallPlan, name string) *nodepb.ChartAddon {
	for _, addon := range plan.GetChartAddons() {
		if addon.GetName() == name {
			return addon
		}
	}
	return nil
}

func chartComponents(addon *nodepb.ChartAddon) []string {
	names := []string{addon.GetComponent()}
	for _, deployment := range addon.GetDeployments() {
		if !slices.Contains(names, deployment.GetComponent()) {
			names = append(names, deployment.GetComponent())
		}
	}
	return names
}

// validateCharts keeps the plan's own add-ons apart from each other and from the ones with their own installer. No other
// add-on may start with headlamp-, because members may open every Pod named like that.
func validateCharts(plan *nodepb.InstallPlan) error {
	addons, components := map[string]bool{}, map[string]bool{}
	for _, addon := range plan.GetChartAddons() {
		name := addon.GetName()
		if !chartAddonName.MatchString(name) || Groups[name] != nil || addons[name] || strings.HasPrefix(name, nodegate.Headlamp+"-") {
			return fmt.Errorf("invalid or duplicate chart add-on %q", name)
		}
		addons[name] = true
		if !chartName.MatchString(addon.GetChartName()) || len(addon.GetDeployments()) == 0 {
			return fmt.Errorf("add-on %s requires a chart and its deployments", name)
		}
		var values object
		if err := json.Unmarshal([]byte(addon.GetValues()), &values); err != nil {
			return fmt.Errorf("add-on %s has invalid chart values", name)
		}
		for _, component := range chartComponents(addon) {
			if component == "" || groupOf[component] != "" || components[component] {
				return fmt.Errorf("add-on %s has an invalid or shared component", name)
			}
			components[component] = true
		}
		for _, deployment := range addon.GetDeployments() {
			if deployment.GetName() == "" || deployment.GetComponent() == addon.GetComponent() {
				return fmt.Errorf("add-on %s has an invalid deployment", name)
			}
		}
	}
	return nil
}

// chartBase renders the namespace, and for Headlamp the one thing members may do in it: open it with kubectl port-forward.
// The namespace is Brimble's because add-ons may hold logins. In a customer namespace, a member with the deploy role could
// swap Headlamp's image and collect an admin's login.
func chartBase(cluster, addon string) ([]byte, error) {
	items := []object{{"apiVersion": "v1", "kind": "Namespace", "metadata": object{"name": nodegate.AddonsNamespace, "labels": map[string]string{
		"app.kubernetes.io/managed-by": "brimble", "brimble.app/cluster": cluster,
	}}}}
	if addon == nodegate.Headlamp {
		rule := func(verbs []string, resources ...string) object {
			return object{"apiGroups": []string{""}, "resources": resources, "verbs": verbs}
		}
		metadata := object{"name": openRole, "namespace": nodegate.AddonsNamespace, "labels": ownership(cluster, addon)}
		items = append(items,
			object{"apiVersion": "rbac.authorization.k8s.io/v1", "kind": "Role", "metadata": metadata, "rules": []object{
				rule([]string{"get", "list", "watch"}, "pods", "services"),
				rule([]string{"get", "create"}, "pods/portforward"),
			}},
			object{"apiVersion": "rbac.authorization.k8s.io/v1", "kind": "RoleBinding", "metadata": metadata,
				"roleRef":  object{"apiGroup": "rbac.authorization.k8s.io", "kind": "Role", "name": openRole},
				"subjects": []object{{"apiGroup": "rbac.authorization.k8s.io", "kind": "Group", "name": "system:serviceaccounts:" + nodeaccess.Namespace}},
			},
		)
	}
	return json.Marshal(object{"apiVersion": "v1", "kind": "List", "items": items})
}

func renderChart(cluster string, addon *nodepb.ChartAddon, c *nodepb.Component, data []byte) ([]byte, error) {
	var values object
	if err := json.Unmarshal([]byte(addon.GetValues()), &values); err != nil {
		return nil, fmt.Errorf("add-on %s has invalid chart values", addon.GetName())
	}
	return helmChart(cluster, addon.GetName(), chartRelease(addon.GetName()), addon.GetChartName(), nodegate.AddonsNamespace, c, data, values)
}

func (m Manager) installChart(ctx context.Context, cluster string, s selection, addon *nodepb.ChartAddon, data []byte) error {
	if m.Protected == nil || !m.Protected() {
		return fmt.Errorf("add-on %s needs this control plane's access gate, which is not in force", addon.GetName())
	}
	base, err := chartBase(cluster, addon.GetName())
	if err != nil {
		return err
	}
	chart, err := renderChart(cluster, addon, s.components[addon.GetComponent()], data)
	if err != nil {
		return err
	}
	if err := m.apply(ctx, base); err != nil {
		return err
	}
	return m.apply(ctx, chart)
}

// observeChart reports the chart as ready once all its Deployments are, and each image once the Deployments that use it are.
// Nothing is ready while the chart runs an image the release doesn't pin.
func (m Manager) observeChart(ctx context.Context, s selection, addon *nodepb.ChartAddon) (map[string]bool, error) {
	byName, pods, err := m.namespaceState(ctx, nodegate.AddonsNamespace)
	if err != nil {
		return nil, err
	}
	nodes, err := m.readyNodes(ctx)
	if err != nil {
		return nil, err
	}
	label := chartLabel(addon.GetChartName(), s.components[addon.GetComponent()].GetVersion())
	ready := map[string]bool{}
	var pinned []string
	for _, name := range chartComponents(addon) {
		ready[name] = true
		pinned = append(pinned, s.components[name].GetImage())
	}
	for _, p := range pods {
		if p.Metadata.Labels["app.kubernetes.io/instance"] != chartRelease(addon.GetName()) {
			continue
		}
		for _, container := range slices.Concat(p.Spec.InitContainers, p.Spec.Containers) {
			if !slices.Contains(pinned, container.Image) {
				return nil, fmt.Errorf("add-on %s runs image %s, which its release does not pin", addon.GetName(), container.Image)
			}
		}
	}
	for _, deployment := range addon.GetDeployments() {
		w, found := byName[deployment.GetName()]
		labels := w.Spec.Selector.MatchLabels
		if len(labels) == 0 || !workloadReady(w, found, label, s.components[deployment.GetComponent()].GetImage(), labels, pods, nodes) {
			ready[deployment.GetComponent()], ready[addon.GetComponent()] = false, false
		}
	}
	return ready, nil
}

// removeChart leaves the shared namespace, which other add-ons may use.
func (m Manager) removeChart(ctx context.Context, cluster, addon string) error {
	if err := m.deleteChart(ctx, cluster, addon, chartRelease(addon)); err != nil {
		return err
	}
	if addon != nodegate.Headlamp {
		return nil
	}
	if _, err := m.Kubectl.Run(ctx, nil, "delete", "rolebindings,roles", "-n", nodegate.AddonsNamespace, "-l", ownerSelector(cluster, addon), "--ignore-not-found", "--wait=true", "--timeout=60s"); err != nil {
		return fmt.Errorf("headlamp access removal is pending")
	}
	return nil
}

// chartLeftovers covers every kind a published chart may create. Heracle checks that each object has the instance label.
func chartLeftovers(cluster, addon string) [][]string {
	return [][]string{
		{"get", "configmaps,deployments,horizontalpodautoscalers,networkpolicies,poddisruptionbudgets,pods,secrets,serviceaccounts,services", "-n", nodegate.AddonsNamespace, "-l", "app.kubernetes.io/instance=" + chartRelease(addon), "-o", "json"},
		{"get", "rolebindings,roles", "-n", nodegate.AddonsNamespace, "-l", ownerSelector(cluster, addon), "-o", "json"},
	}
}
