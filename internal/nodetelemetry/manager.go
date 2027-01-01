package nodetelemetry

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"regexp"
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
	Config  *Config
	Files   nodeinstall.Files
	Fetcher nodeinstall.Fetcher
	Poll    time.Duration
}
type chartSpec struct{ name, release, kind string }

var specs = map[string]chartSpec{
	"node-exporter-chart":      {"prometheus-node-exporter", "brimble-node-exporter", "DaemonSet"},
	"kube-state-metrics-chart": {"kube-state-metrics", "brimble-kube-state-metrics", "Deployment"},
	"otel-collector-chart":     {"opentelemetry-collector", "brimble-otel-agent", "DaemonSet"},
}
var digestImage = regexp.MustCompile(`^[a-zA-Z0-9./:_-]+:[a-zA-Z0-9._-]+@sha256:[a-f0-9]{64}$`)
var hashPin = regexp.MustCompile(`^[a-f0-9]{64}$`)

// required names every telemetry component: the charts and the collector image. They are removed together.
var required = func() map[string]bool {
	names := map[string]bool{"otel-collector": true}
	for name := range specs {
		names[name] = true
	}
	return names
}()

func Supports(name string) bool { return required[name] }

func (m Manager) validate(plan *nodepb.InstallPlan) (*nodepb.Component, error) {
	if m.Kubectl == nil || plan == nil || plan.GetPhase() != "components" || len(plan.GetComponents()) == 0 {
		return nil, fmt.Errorf("telemetry component assignment and kubectl required")
	}
	if err := m.Config.Validate(plan.GetClusterId()); err != nil {
		return nil, err
	}
	if _, err := m.Config.credentials(); err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	var image *nodepb.Component
	for _, c := range plan.GetComponents() {
		if !Supports(c.GetName()) || seen[c.GetName()] {
			return nil, fmt.Errorf("invalid or duplicate telemetry component")
		}
		seen[c.GetName()] = true
		if c.GetName() == "otel-collector" {
			if !digestImage.MatchString(c.GetImage()) || !strings.Contains(c.GetImage(), ":"+c.GetVersion()+"@sha256:") {
				return nil, fmt.Errorf("collector image must have the assigned version and SHA-256 digest")
			}
			image = c
		} else if c.GetVersion() == "" || c.GetChart() == nil || !hashPin.MatchString(c.GetChart().GetSha256()) {
			return nil, fmt.Errorf("telemetry charts require version and SHA-256 pins")
		}
	}
	if seen["otel-collector"] != seen["otel-collector-chart"] {
		return nil, fmt.Errorf("collector chart and image must be assigned together")
	}
	return image, nil
}

func (m Manager) chart(c *nodepb.Component, download bool, ctx context.Context) (Chart, error) {
	spec := specs[c.GetName()]
	path := m.Files.Path("/var/lib/rancher/brimble/cache/" + c.GetChart().GetSha256())
	if download {
		if err := m.Fetcher.Fetch(ctx, c.GetChart(), path, 32<<20); err != nil {
			return Chart{}, err
		}
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return Chart{}, fmt.Errorf("verified telemetry chart is missing from cache")
	}
	hash := sha256.Sum256(data)
	if hex.EncodeToString(hash[:]) != c.GetChart().GetSha256() {
		return Chart{}, fmt.Errorf("cached telemetry chart checksum mismatch")
	}
	metadata, err := nodeinstall.ChartMetadata(data, spec.name, c.GetVersion())
	if err != nil {
		return Chart{}, err
	}
	return Chart{Component: c, ChartName: spec.name, Release: spec.release, Data: data, Metadata: metadata}, nil
}

func (m Manager) Apply(ctx context.Context, plan *nodepb.InstallPlan) ([]*nodepb.ComponentStatus, error) {
	if plan.GetTelemetry() != nil {
		config, err := ConfigFromPlan(plan)
		if err != nil {
			return nil, err
		}
		m.Config = config
	} else if plan.GetTelemetryRevision() > 0 {
		return nil, fmt.Errorf("assigned telemetry credentials are missing")
	}
	image, err := m.validate(plan)
	if err != nil {
		return nil, err
	}
	m.Fetcher = m.Fetcher.WithMirror(plan.GetDownloadMirror())
	// Verify and render every archive before changing the cluster.
	// One credential snapshot keeps the Secret and rollout checksum consistent even during file rotation.
	config := *m.Config
	config.credentialSnapshot, err = m.Config.credentials()
	if err != nil {
		return nil, err
	}
	m.Config = &config
	var manifests [][]byte
	base, err := baseManifest(m.Config)
	if err != nil {
		return nil, err
	}
	manifests = append(manifests, base)
	for _, c := range plan.GetComponents() {
		if c.GetName() == "otel-collector" {
			continue
		}
		chart, err := m.chart(c, true, ctx)
		if err != nil {
			return nil, err
		}
		if c.GetName() == "otel-collector-chart" && chart.Metadata["appVersion"] != image.GetVersion() {
			return nil, fmt.Errorf("collector chart appVersion differs from the assigned image version")
		}
		data, err := RenderChart(chart, m.Config, image, true)
		if err != nil {
			return nil, err
		}
		manifests = append(manifests, data)
		if c.GetName() == "otel-collector-chart" {
			chart.Release = "brimble-otel-cluster"
			data, err = RenderChart(chart, m.Config, image, false)
			if err != nil {
				return nil, err
			}
			manifests = append(manifests, data)
		}
	}
	for _, manifest := range manifests {
		if _, err := m.Kubectl.Run(ctx, manifest, "apply", "--server-side", "--field-manager=brimble-telemetry", "--force-conflicts", "-f", "-"); err != nil {
			// Admission errors can echo Secret fields; never forward those to reports or logs.
			return nil, fmt.Errorf("could not apply managed telemetry resource")
		}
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
		for _, r := range results {
			ready = ready && r.GetReady()
		}
		if ready {
			return results, nil
		}
		select {
		case <-ctx.Done():
			return results, ctx.Err()
		case <-time.After(poll):
		}
	}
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
		Template struct {
			Metadata struct {
				Annotations map[string]string `json:"annotations"`
			} `json:"metadata"`
			Spec struct {
				Containers []struct {
					Image string `json:"image"`
				} `json:"containers"`
			} `json:"spec"`
		} `json:"template"`
	} `json:"spec"`
	Status struct {
		ObservedGeneration int64 `json:"observedGeneration"`
		Desired            int   `json:"desiredNumberScheduled"`
		Updated            int   `json:"updatedNumberScheduled"`
		Ready              int   `json:"numberReady"`
		UpdatedReplicas    int   `json:"updatedReplicas"`
		AvailableReplicas  int   `json:"availableReplicas"`
		Replicas           int   `json:"replicas"`
	} `json:"status"`
}

func (w workload) ready() bool {
	if w.Metadata.Generation < 1 || w.Status.ObservedGeneration < w.Metadata.Generation {
		return false
	}
	if w.Kind == "DaemonSet" {
		return w.Status.Desired > 0 && w.Status.Updated == w.Status.Desired && w.Status.Ready == w.Status.Desired
	}
	desired := 1
	if w.Spec.Replicas != nil {
		desired = *w.Spec.Replicas
	}
	return desired > 0 && w.Status.UpdatedReplicas == desired && w.Status.AvailableReplicas == desired && w.Status.Replicas == desired
}

type pod struct {
	Metadata struct {
		DeletionTimestamp *string           `json:"deletionTimestamp"`
		Labels            map[string]string `json:"labels"`
		Annotations       map[string]string `json:"annotations"`
	} `json:"metadata"`
	Spec struct {
		NodeName   string `json:"nodeName"`
		Containers []struct {
			Image string `json:"image"`
		} `json:"containers"`
	} `json:"spec"`
	Status struct {
		Phase      string                          `json:"phase"`
		Conditions []struct{ Type, Status string } `json:"conditions"`
	} `json:"status"`
}

func (m Manager) Observe(ctx context.Context, plan *nodepb.InstallPlan) ([]*nodepb.ComponentStatus, error) {
	if plan.GetTelemetry() != nil {
		config, err := ConfigFromPlan(plan)
		if err != nil {
			return nil, err
		}
		m.Config = config
	} else if plan.GetTelemetryRevision() > 0 {
		return nil, fmt.Errorf("assigned telemetry credentials are missing")
	}
	image, err := m.validate(plan)
	if err != nil {
		return nil, err
	}
	checksum, err := configChecksum(m.Config)
	if err != nil {
		return nil, err
	}
	var list struct {
		Items []workload `json:"items"`
	}
	data, err := m.Kubectl.Run(ctx, nil, "get", "deployments,daemonsets", "-n", Namespace, "-o", "json")
	if err != nil {
		return nil, err
	}
	if err = json.Unmarshal(data, &list); err != nil {
		return nil, err
	}
	byName := map[string]workload{}
	for _, w := range list.Items {
		byName[w.Metadata.Name] = w
	}
	var pods struct {
		Items []pod `json:"items"`
	}
	data, err = m.Kubectl.Run(ctx, nil, "get", "pods", "-n", Namespace, "-o", "json")
	if err != nil {
		return nil, err
	}
	if err = json.Unmarshal(data, &pods); err != nil {
		return nil, err
	}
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
	data, err = m.Kubectl.Run(ctx, nil, "get", "nodes", "-o", "json")
	if err != nil {
		return nil, err
	}
	if err = json.Unmarshal(data, &nodes); err != nil {
		return nil, err
	}
	readyNodes := map[string]bool{}
	for _, n := range nodes.Items {
		for _, condition := range n.Status.Conditions {
			if condition.Type == "Ready" && condition.Status == "True" {
				readyNodes[n.Metadata.Name] = true
			}
		}
	}
	check := func(spec chartSpec, c *nodepb.Component) bool {
		telemetry := spec.name == "opentelemetry-collector"
		name := spec.release
		if telemetry && spec.kind == "DaemonSet" {
			name += "-agent"
		}
		w, ok := byName[name]
		if !ok || w.Kind != spec.kind || !w.ready() || w.Metadata.Labels["helm.sh/chart"] != strings.ReplaceAll(spec.name+"-"+c.GetVersion(), "+", "_") {
			return false
		}
		if telemetry &&
			(w.Spec.Template.Metadata.Annotations["brimble.app/telemetry-config"] != checksum || len(w.Spec.Template.Spec.Containers) != 1 || w.Spec.Template.Spec.Containers[0].Image != image.GetImage()) {
			return false
		}
		count := 0
		for _, p := range pods.Items {
			if p.Metadata.Labels["app.kubernetes.io/instance"] != spec.release || p.Metadata.DeletionTimestamp != nil {
				continue
			}
			if p.Status.Phase != "Running" || !readyNodes[p.Spec.NodeName] {
				return false
			}
			ready := false
			for _, condition := range p.Status.Conditions {
				if condition.Type == "Ready" && condition.Status == "True" {
					ready = true
				}
			}
			if !ready {
				return false
			}
			if telemetry &&
				(p.Metadata.Annotations["brimble.app/telemetry-config"] != checksum || len(p.Spec.Containers) != 1 || p.Spec.Containers[0].Image != image.GetImage()) {
				return false
			}
			count++
		}
		desired := w.Status.Desired
		if spec.kind == "Deployment" {
			desired = w.Status.Replicas
		}
		return desired > 0 && count == desired
	}
	var results []*nodepb.ComponentStatus
	collectorReady := false
	for _, c := range plan.GetComponents() {
		if c.GetName() == "otel-collector" {
			continue
		}
		r := &nodepb.ComponentStatus{Name: c.GetName(), Detail: "managed telemetry workload missing, stale or not ready"}
		_, chartErr := m.chart(c, false, ctx)
		if chartErr != nil {
			r.Detail = chartErr.Error()
			results = append(results, r)
			continue
		}
		spec := specs[c.GetName()]
		r.Ready = check(spec, c)
		if c.GetName() == "otel-collector-chart" {
			spec.release = "brimble-otel-cluster"
			spec.kind = "Deployment"
			r.Ready = r.Ready && check(spec, c)
			collectorReady = r.Ready
		}
		if r.Ready {
			r.Version = c.GetVersion()
			r.Detail = "pinned chart workloads and pods are ready"
		}
		results = append(results, r)
	}
	if image != nil {
		r := &nodepb.ComponentStatus{Name: image.GetName(), Ready: collectorReady, Detail: "both collector workloads must run the pinned image"}
		if collectorReady {
			r.Version = image.GetVersion()
			r.Image = image.GetImage()
			r.Detail = "pinned collector image is running"
		}
		results = append(results, r)
	}
	return results, nil
}
