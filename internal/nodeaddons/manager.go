package nodeaddons

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"strings"
	"time"

	"github.com/brimblehq/anarchy/internal/nodeinstall"
	"github.com/brimblehq/anarchy/internal/nodepb"
)

type Kubernetes interface {
	Run(context.Context, []byte, ...string) ([]byte, error)
}

type Manager struct {
	Kubectl Kubernetes
	Files   nodeinstall.Files
	Fetcher nodeinstall.Fetcher
	Poll    time.Duration
	// Protected reports whether the access gate keeps members out of the namespace chart add-ons run in.
	Protected func() bool
}

var chartNames = map[string]string{IngressCRDChart: "traefik-crd", IngressChart: "traefik", CertManagerChart: "cert-manager"}

// chartsOf maps the chart components of a plan to the name in their Chart.yaml.
func chartsOf(plan *nodepb.InstallPlan) map[string]string {
	names := maps.Clone(chartNames)
	for _, addon := range plan.GetChartAddons() {
		names[addon.GetComponent()] = addon.GetChartName()
	}
	return names
}

func (m Manager) chart(ctx context.Context, name string, c *nodepb.Component, download bool) ([]byte, error) {
	path := m.Files.Path("/var/lib/rancher/brimble/cache/" + c.GetChart().GetSha256())
	if download {
		if err := m.Fetcher.Fetch(ctx, c.GetChart(), path, 32<<20); err != nil {
			return nil, err
		}
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("verified add-on chart is missing from cache")
	}
	hash := sha256.Sum256(data)
	if hex.EncodeToString(hash[:]) != c.GetChart().GetSha256() {
		return nil, fmt.Errorf("cached add-on chart checksum mismatch")
	}
	if _, err := nodeinstall.ChartMetadata(data, name, c.GetVersion()); err != nil {
		return nil, err
	}
	return data, nil
}

func (m Manager) apply(ctx context.Context, manifest []byte) error {
	if _, err := m.Kubectl.Run(ctx, manifest, "apply", "--server-side", "--field-manager=brimble-addons", "--force-conflicts", "-f", "-"); err != nil {
		return fmt.Errorf("could not apply managed add-on resources: %w", err)
	}
	return nil
}

func (m Manager) poll() time.Duration {
	if m.Poll > 0 {
		return m.Poll
	}
	return 2 * time.Second
}

func (m Manager) wait(ctx context.Context, done func() (bool, error)) error {
	for {
		ok, err := done()
		if err != nil || ok {
			return err
		}
		timer := time.NewTimer(m.poll())
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

// Apply verifies every chart before changing the cluster, installs CRDs before the workloads that use them,
// and returns once every assigned component is observed ready.
func (m Manager) Apply(ctx context.Context, plan *nodepb.InstallPlan) ([]*nodepb.ComponentStatus, error) {
	if m.Kubectl == nil {
		return nil, fmt.Errorf("add-on kubectl is required")
	}
	s, err := validate(plan)
	if err != nil {
		return nil, err
	}
	m.Fetcher = m.Fetcher.WithMirror(plan.GetDownloadMirror())
	charts := map[string][]byte{}
	for name, chart := range chartsOf(plan) {
		if c := s.components[name]; c != nil {
			if charts[name], err = m.chart(ctx, chart, c, true); err != nil {
				return nil, err
			}
		}
	}
	cluster := plan.GetClusterId()
	if s.has(Ingress) {
		crds, err := renderIngressCRDs(cluster, s.components[IngressCRDChart], charts[IngressCRDChart])
		if err != nil {
			return nil, err
		}
		controller, err := renderIngress(cluster, s.components[IngressChart], charts[IngressChart], s.components[IngressImage])
		if err != nil {
			return nil, err
		}
		if err := m.apply(ctx, crds); err != nil {
			return nil, err
		}
		if err := m.wait(ctx, func() (bool, error) { ok, _, err := m.ingressCRDs(ctx); return ok, err }); err != nil {
			return nil, err
		}
		if err := m.apply(ctx, controller); err != nil {
			return nil, err
		}
	}
	if s.has(CertManager) {
		base, err := certManagerBase(cluster)
		if err != nil {
			return nil, err
		}
		chart, err := renderCertManager(cluster, s, charts[CertManagerChart])
		if err != nil {
			return nil, err
		}
		issuers, err := renderIssuers(cluster)
		if err != nil {
			return nil, err
		}
		for _, manifest := range [][]byte{base, chart} {
			if err := m.apply(ctx, manifest); err != nil {
				return nil, err
			}
		}
		if err := m.wait(ctx, func() (bool, error) {
			state, err := m.certManagerWorkloads(ctx, s)
			return err == nil && state.ready(), err
		}); err != nil {
			return nil, err
		}
		// The webhook validates ClusterIssuers, so it can refuse them for a moment after it reports ready.
		if err := m.wait(ctx, func() (bool, error) { return m.apply(ctx, issuers) == nil, nil }); err != nil {
			return nil, err
		}
	}
	for _, addon := range plan.GetChartAddons() {
		if s.has(addon.GetName()) {
			if err := m.installChart(ctx, cluster, s, addon, charts[addon.GetComponent()]); err != nil {
				return nil, err
			}
		}
	}
	for _, addon := range sortedAddons(s.addons) {
		if optional(addon) {
			if err := m.installOptional(ctx, plan, s, addon); err != nil {
				return nil, err
			}
		}
	}
	var results []*nodepb.ComponentStatus
	err = m.wait(ctx, func() (bool, error) {
		var observeErr error
		results, observeErr = m.Observe(ctx, plan)
		if observeErr != nil {
			return false, observeErr
		}
		for _, result := range results {
			if !result.GetReady() {
				return false, nil
			}
		}
		return true, nil
	})
	return results, err
}

type workload struct {
	Kind     string `json:"kind"`
	Metadata struct {
		Name       string            `json:"name"`
		Generation int64             `json:"generation"`
		Labels     map[string]string `json:"labels"`
	} `json:"metadata"`
	Spec struct {
		Replicas *int `json:"replicas"`
		Selector struct {
			MatchLabels map[string]string `json:"matchLabels"`
		} `json:"selector"`
		Template struct {
			Spec struct {
				Containers []struct {
					Image string   `json:"image"`
					Args  []string `json:"args"`
				} `json:"containers"`
			} `json:"spec"`
		} `json:"template"`
	} `json:"spec"`
	Status struct {
		ObservedGeneration int64 `json:"observedGeneration"`
		UpdatedReplicas    int   `json:"updatedReplicas"`
		AvailableReplicas  int   `json:"availableReplicas"`
		Replicas           int   `json:"replicas"`
	} `json:"status"`
}

func (w workload) rolledOut() bool {
	desired := 1
	if w.Spec.Replicas != nil {
		desired = *w.Spec.Replicas
	}
	return w.Metadata.Generation > 0 && w.Status.ObservedGeneration >= w.Metadata.Generation && desired > 0 &&
		w.Status.UpdatedReplicas == desired && w.Status.AvailableReplicas == desired && w.Status.Replicas == desired
}

func (w workload) image() string {
	if len(w.Spec.Template.Spec.Containers) != 1 {
		return ""
	}
	return w.Spec.Template.Spec.Containers[0].Image
}

type container struct {
	Image string `json:"image"`
}

type pod struct {
	Metadata struct {
		DeletionTimestamp *string           `json:"deletionTimestamp"`
		Labels            map[string]string `json:"labels"`
	} `json:"metadata"`
	Spec struct {
		NodeName       string      `json:"nodeName"`
		InitContainers []container `json:"initContainers"`
		Containers     []container `json:"containers"`
	} `json:"spec"`
	Status struct {
		Phase      string                          `json:"phase"`
		Conditions []struct{ Type, Status string } `json:"conditions"`
	} `json:"status"`
}

func (m Manager) read(ctx context.Context, result any, args ...string) error {
	data, err := m.Kubectl.Run(ctx, nil, args...)
	if err != nil {
		return fmt.Errorf("could not read add-on state: %w", err)
	}
	if err := json.Unmarshal(data, result); err != nil {
		return fmt.Errorf("invalid add-on observation: %w", err)
	}
	return nil
}

func (m Manager) readyNodes(ctx context.Context) (map[string]bool, error) {
	var nodes struct {
		Items []struct {
			Metadata struct {
				Name string `json:"name"`
			} `json:"metadata"`
			Status struct {
				Conditions []struct{ Type, Status string } `json:"conditions"`
			} `json:"status"`
		} `json:"items"`
	}
	if err := m.read(ctx, &nodes, "get", "nodes", "-o", "json"); err != nil {
		return nil, err
	}
	ready := map[string]bool{}
	for _, n := range nodes.Items {
		for _, c := range n.Status.Conditions {
			if c.Type == "Ready" && c.Status == "True" {
				ready[n.Metadata.Name] = true
			}
		}
	}
	return ready, nil
}

func matches(actual, wanted map[string]string) bool {
	for key, value := range wanted {
		if actual[key] != value {
			return false
		}
	}
	return true
}

// workloadReady accepts only the pinned chart and image, fully rolled out, with every pod Ready on a Ready node.
func workloadReady(w workload, found bool, chart, image string, labels map[string]string, pods []pod, nodes map[string]bool) bool {
	if !found || w.Kind != "Deployment" || !w.rolledOut() || w.Metadata.Labels["helm.sh/chart"] != chart || w.image() != image {
		return false
	}
	count := 0
	for _, p := range pods {
		if p.Metadata.DeletionTimestamp != nil || !matches(p.Metadata.Labels, labels) {
			continue
		}
		ready := false
		for _, c := range p.Status.Conditions {
			ready = ready || c.Type == "Ready" && c.Status == "True"
		}
		if !ready || p.Status.Phase != "Running" || !nodes[p.Spec.NodeName] || len(p.Spec.Containers) != 1 || p.Spec.Containers[0].Image != image {
			return false
		}
		count++
	}
	return count == w.Status.Replicas
}

func (m Manager) namespaceState(ctx context.Context, namespace string) (map[string]workload, []pod, error) {
	var deployments struct {
		Items []workload `json:"items"`
	}
	if err := m.read(ctx, &deployments, "get", "deployments", "-n", namespace, "-o", "json"); err != nil {
		return nil, nil, err
	}
	byName := map[string]workload{}
	for _, d := range deployments.Items {
		d.Kind = "Deployment"
		byName[d.Metadata.Name] = d
	}
	var pods struct {
		Items []pod `json:"items"`
	}
	if err := m.read(ctx, &pods, "get", "pods", "-n", namespace, "-o", "json"); err != nil {
		return nil, nil, err
	}
	return byName, pods.Items, nil
}

// ingressCRDs reports whether the Traefik CRD chart's definitions are established and owned by our release.
func (m Manager) ingressCRDs(ctx context.Context) (bool, string, error) {
	var crd struct {
		Metadata struct {
			Annotations map[string]string `json:"annotations"`
		} `json:"metadata"`
		Status struct {
			Conditions []struct{ Type, Status string } `json:"conditions"`
		} `json:"status"`
	}
	data, err := m.Kubectl.Run(ctx, nil, "get", "customresourcedefinitions", "ingressroutes.traefik.io", "--ignore-not-found", "-o", "json")
	if err != nil {
		return false, "", fmt.Errorf("could not read ingress CRDs: %w", err)
	}
	if len(strings.TrimSpace(string(data))) == 0 {
		return false, "ingress CRDs are not installed yet", nil
	}
	if err := json.Unmarshal(data, &crd); err != nil {
		return false, "", fmt.Errorf("invalid ingress CRD observation: %w", err)
	}
	if crd.Metadata.Annotations["meta.helm.sh/release-name"] != ingressCRDRelease ||
		crd.Metadata.Annotations["meta.helm.sh/release-namespace"] != ingressNamespace {
		return false, "Traefik CRDs exist but were installed by something else; remove them or keep your own ingress controller", nil
	}
	for _, c := range crd.Status.Conditions {
		if c.Type == "Established" && c.Status == "True" {
			return true, "ingress CRDs are established", nil
		}
	}
	return false, "ingress CRDs are not established yet", nil
}

func (m Manager) ingressAddress(ctx context.Context) string {
	var service struct {
		Status struct {
			LoadBalancer struct {
				Ingress []struct {
					IP       string `json:"ip"`
					Hostname string `json:"hostname"`
				} `json:"ingress"`
			} `json:"loadBalancer"`
		} `json:"status"`
	}
	if err := m.read(ctx, &service, "get", "services", ingressName, "-n", ingressNamespace, "-o", "json"); err != nil {
		return ""
	}
	for _, address := range service.Status.LoadBalancer.Ingress {
		if address.IP != "" {
			return address.IP
		}
		if address.Hostname != "" {
			return address.Hostname
		}
	}
	return ""
}

type certManagerState struct {
	controller, webhook, cainjector, solver bool
}

func (c certManagerState) ready() bool { return c.controller && c.webhook && c.cainjector && c.solver }

func (m Manager) certManagerWorkloads(ctx context.Context, s selection) (certManagerState, error) {
	byName, pods, err := m.namespaceState(ctx, CertManagerNS)
	if err != nil {
		return certManagerState{}, err
	}
	nodes, err := m.readyNodes(ctx)
	if err != nil {
		return certManagerState{}, err
	}
	chart := chartLabel("cert-manager", s.components[CertManagerChart].GetVersion())
	check := func(deployment, component, pin string) bool {
		w, ok := byName[deployment]
		labels := map[string]string{"app.kubernetes.io/instance": certManagerRelease, "app.kubernetes.io/component": component}
		return workloadReady(w, ok, chart, s.components[pin].GetImage(), labels, pods, nodes)
	}
	state := certManagerState{
		controller: check(certManagerName, "controller", CertManagerController),
		webhook:    check(certManagerName+"-webhook", "webhook", CertManagerWebhook),
		cainjector: check(certManagerName+"-cainjector", "cainjector", CertManagerCAInjector),
	}
	if w, ok := byName[certManagerName]; ok && len(w.Spec.Template.Spec.Containers) == 1 {
		for _, arg := range w.Spec.Template.Spec.Containers[0].Args {
			state.solver = state.solver || arg == "--acme-http01-solver-image="+s.components[CertManagerACMESolver].GetImage()
		}
	}
	state.solver = state.solver && state.controller
	return state, nil
}

func (m Manager) issuersPresent(ctx context.Context, cluster string) (bool, error) {
	var list struct {
		Items []struct {
			Metadata struct {
				Name string `json:"name"`
			} `json:"metadata"`
		} `json:"items"`
	}
	if err := m.read(ctx, &list, "get", "clusterissuers.cert-manager.io", "-l", ownerSelector(cluster, CertManager), "-o", "json"); err != nil {
		return false, err
	}
	found := map[string]bool{}
	for _, item := range list.Items {
		found[item.Metadata.Name] = true
	}
	return found[IssuerProduction] && found[IssuerStaging], nil
}

func status(c *nodepb.Component, ready bool, ok, waiting string) *nodepb.ComponentStatus {
	r := &nodepb.ComponentStatus{Name: c.GetName(), Ready: ready, Detail: waiting}
	if ready {
		r.Version, r.Detail = c.GetVersion(), ok
		if c.GetImage() != "" {
			r.Image = c.GetImage()
		}
	}
	return r
}

// Observe reports one result for every assigned component without changing the cluster.
func (m Manager) Observe(ctx context.Context, plan *nodepb.InstallPlan) ([]*nodepb.ComponentStatus, error) {
	if m.Kubectl == nil {
		return nil, fmt.Errorf("add-on kubectl is required")
	}
	s, err := validate(plan)
	if err != nil {
		return nil, err
	}
	results := map[string]*nodepb.ComponentStatus{}
	for name, chart := range chartsOf(plan) {
		if c := s.components[name]; c != nil {
			if _, err := m.chart(ctx, chart, c, false); err != nil {
				results[name] = &nodepb.ComponentStatus{Name: name, Detail: err.Error()}
			}
		}
	}
	if s.has(Ingress) {
		crdsReady, detail, err := m.ingressCRDs(ctx)
		if err != nil {
			return nil, err
		}
		byName, pods, err := m.namespaceState(ctx, ingressNamespace)
		if err != nil {
			return nil, err
		}
		nodes, err := m.readyNodes(ctx)
		if err != nil {
			return nil, err
		}
		image := s.components[IngressImage]
		w, ok := byName[ingressName]
		controller := crdsReady &&
			workloadReady(
				w,
				ok,
				chartLabel("traefik", s.components[IngressChart].GetVersion()),
				image.GetImage(),
				map[string]string{"app.kubernetes.io/instance": ingressInstance, "app.kubernetes.io/name": ingressName},
				pods,
				nodes,
			)
		running := "Traefik is ready"
		if address := m.ingressAddress(ctx); address != "" {
			running += " at " + address
		} else {
			running += "; its public address is still being assigned"
		}
		if results[IngressCRDChart] == nil {
			results[IngressCRDChart] = status(s.components[IngressCRDChart], crdsReady, detail, detail)
		}
		if results[IngressChart] == nil {
			results[IngressChart] = status(s.components[IngressChart], controller, running, "the Traefik deployment is missing, stale or not ready")
		}
		results[IngressImage] = status(image, controller, "the pinned Traefik image is running", "Traefik is not running the pinned image")
	}
	if s.has(CertManager) {
		state, err := m.certManagerWorkloads(ctx, s)
		if err != nil {
			return nil, err
		}
		issuers, err := m.issuersPresent(ctx, plan.GetClusterId())
		if err != nil {
			issuers = false
		}
		chartReady := state.ready() && issuers
		if results[CertManagerChart] == nil {
			results[CertManagerChart] = status(
				s.components[CertManagerChart],
				chartReady,
				"cert-manager is ready with ClusterIssuers "+IssuerProduction+" and "+IssuerStaging,
				"cert-manager workloads or its ClusterIssuers are missing or not ready",
			)
		}
		results[CertManagerController] = status(
			s.components[CertManagerController],
			state.controller,
			"the pinned controller is running",
			"the cert-manager controller is missing, stale or not ready",
		)
		results[CertManagerWebhook] = status(
			s.components[CertManagerWebhook],
			state.webhook,
			"the pinned webhook is running",
			"the cert-manager webhook is missing, stale or not ready",
		)
		results[CertManagerCAInjector] = status(
			s.components[CertManagerCAInjector],
			state.cainjector,
			"the pinned CA injector is running",
			"the cert-manager CA injector is missing, stale or not ready",
		)
		results[CertManagerACMESolver] = status(
			s.components[CertManagerACMESolver],
			state.solver,
			"the controller uses the pinned HTTP-01 solver image",
			"the controller is not configured with the pinned solver image",
		)
	}
	for _, addon := range plan.GetChartAddons() {
		if !s.has(addon.GetName()) {
			continue
		}
		ready, err := m.observeChart(ctx, s, addon)
		if err != nil {
			return nil, err
		}
		for _, name := range chartComponents(addon) {
			if results[name] == nil {
				results[name] = status(s.components[name], ready[name], name+" is ready", name+" is missing, stale or not ready")
			}
		}
	}
	for _, addon := range sortedAddons(s.addons) {
		if !optional(addon) {
			continue
		}
		ready, err := m.optionalReady(ctx, plan, s, addon)
		if err != nil {
			return nil, err
		}
		for _, name := range Groups[addon] {
			results[name] = status(s.components[name], ready, addon+" is ready", addon+" is waiting for its pinned workload and API resources")
		}
	}
	ordered := make([]*nodepb.ComponentStatus, 0, len(plan.GetComponents()))
	for _, c := range plan.GetComponents() {
		ordered = append(ordered, results[c.GetName()])
	}
	return ordered, nil
}
