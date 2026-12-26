package clusteregress

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"os"
	"sync"
	"time"

	"github.com/brimblehq/anarchy/internal/ciliumegress"
	"github.com/brimblehq/anarchy/internal/egressnet"
	"github.com/brimblehq/anarchy/internal/nodecomponents"
	"github.com/brimblehq/anarchy/internal/nodeinstall"
)

type appRuntime struct {
	admin         nodecomponents.Kubectl
	client        ciliumegress.Kubectl
	cache         *ciliumegress.Cache
	server        *http.Server
	mu            sync.RWMutex
	certificate   *tls.Certificate
	listenErr     error
	ready         bool
	last          *ciliumegress.Snapshot
	credentialsAt time.Time
	logf          func(string, ...any)
}

func newAppRuntime(k nodecomponents.Kubectl, logf func(string, ...any)) *appRuntime {
	return &appRuntime{admin: k, cache: &ciliumegress.Cache{}, logf: logf}
}
func (a *appRuntime) Close() {
	a.mu.Lock()
	server := a.server
	a.server = nil
	a.ready = false
	a.mu.Unlock()
	if server != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = server.Shutdown(ctx)
	}
}

func objectList(items ...any) []byte {
	data, _ := json.Marshal(map[string]any{"apiVersion": "v1", "kind": "List", "items": items})
	return data
}
func (a *appRuntime) credentials(ctx context.Context) error {
	if a.client != nil && time.Since(a.credentialsAt) < 30*time.Minute {
		return nil
	}
	if a.admin == nil {
		return errors.New("control-plane Kubernetes client is required")
	}
	name := "brimble-egress-controller"
	resources := objectList(
		map[string]any{"apiVersion": "v1", "kind": "Namespace", "metadata": map[string]string{"name": ciliumegress.Namespace}},
		map[string]any{
			"apiVersion":                   "v1",
			"kind":                         "ServiceAccount",
			"metadata":                     map[string]string{"name": "egress-controller", "namespace": ciliumegress.Namespace},
			"automountServiceAccountToken": false,
		},
		map[string]any{"apiVersion": "rbac.authorization.k8s.io/v1", "kind": "ClusterRole", "metadata": map[string]string{"name": name}, "rules": []any{
			map[string]any{
				"apiGroups":     []string{""},
				"resources":     []string{"secrets"},
				"resourceNames": []string{"brimble-egress-state"},
				"verbs":         []string{"get", "update"},
			},
			map[string]any{
				"apiGroups": []string{"cilium.io"},
				"resources": []string{"ciliumegressgatewaypolicies", "ciliumnetworkpolicies"},
				"verbs":     []string{"get", "list", "watch", "create", "patch", "update", "delete"},
			},
			map[string]any{"apiGroups": []string{""}, "resources": []string{"nodes"}, "verbs": []string{"get", "list", "watch"}},
			map[string]any{"apiGroups": []string{""}, "resources": []string{"pods"}, "verbs": []string{"get", "list", "delete"}},
			map[string]any{
				"apiGroups":     []string{"admissionregistration.k8s.io"},
				"resources":     []string{"mutatingwebhookconfigurations", "validatingwebhookconfigurations"},
				"resourceNames": []string{"brimble-egress"},
				"verbs":         []string{"get", "patch", "update", "delete"},
			},
			// Kubernetes RBAC cannot constrain CREATE by resourceNames; admission
			// configuration ownership is additionally enforced by the local service.
			map[string]any{
				"apiGroups": []string{"admissionregistration.k8s.io"},
				"resources": []string{"mutatingwebhookconfigurations", "validatingwebhookconfigurations"},
				"verbs":     []string{"create"},
			},
		}},
		map[string]any{
			"apiVersion": "rbac.authorization.k8s.io/v1",
			"kind":       "ClusterRoleBinding",
			"metadata":   map[string]string{"name": name},
			"roleRef":    map[string]string{"apiGroup": "rbac.authorization.k8s.io", "kind": "ClusterRole", "name": name},
			"subjects":   []any{map[string]string{"kind": "ServiceAccount", "name": "egress-controller", "namespace": ciliumegress.Namespace}},
		},
	)
	if _, err := a.admin.Run(ctx, resources, "apply", "--server-side", "--field-manager=brimble-egress-bootstrap", "-f", "-"); err != nil {
		return err
	}
	// Bootstrap an empty named secret once; CREATE is never granted to the
	// policy controller. Existing authoritative state is not overwritten.
	if data, err := a.admin.Run(ctx, nil, "-n", ciliumegress.Namespace, "get", "secret", appStateName, "--ignore-not-found=true", "-o", "name"); err != nil {
		return err
	} else if len(bytes.TrimSpace(data)) == 0 {
		secret, _ := json.Marshal(map[string]any{"apiVersion": "v1", "kind": "Secret", "metadata": map[string]string{"name": appStateName, "namespace": ciliumegress.Namespace}, "type": "Opaque"})
		// A concurrent bootstrap may win. Read-back below, not CREATE success,
		// determines whether the state exists.
		_, _ = a.admin.Run(ctx, secret, "create", "-f", "-")
	}
	token, err := a.admin.Run(ctx, nil, "-n", ciliumegress.Namespace, "create", "token", "egress-controller", "--duration=1h")
	if err != nil {
		return err
	}
	if len(bytes.TrimSpace(token)) < 32 {
		return errors.New("Kubernetes returned an invalid controller credential")
	}
	if err = egressnet.WritePrivateFile(StateDir+"/app-controller.token", bytes.TrimSpace(token)); err != nil {
		return err
	}
	data, err := a.admin.Run(ctx, nil, "config", "view", "--raw", "-o", "json")
	if err != nil {
		return err
	}
	var kubeconfig map[string]any
	if json.Unmarshal(data, &kubeconfig) != nil {
		return errors.New("invalid local Kubernetes connection configuration")
	}
	// Keep only connection/CA/context information, never the root user's private
	// client certificate/key. Subsequent policy writes use the restricted identity.
	kubeconfig["users"] = []any{map[string]any{"name": "egress-controller", "user": map[string]string{"tokenFile": StateDir + "/app-controller.token"}}}
	contexts, ok := kubeconfig["contexts"].([]any)
	if !ok {
		return errors.New("local Kubernetes context missing")
	}
	for _, v := range contexts {
		entry, ok := v.(map[string]any)
		if !ok {
			return errors.New("invalid context")
		}
		context, ok := entry["context"].(map[string]any)
		if !ok {
			return errors.New("invalid context")
		}
		context["user"] = "egress-controller"
	}
	data, err = json.Marshal(kubeconfig)
	if err != nil {
		return err
	}
	if err = egressnet.WritePrivateFile(StateDir+"/app-controller.kubeconfig", data); err != nil {
		return err
	}
	a.mu.Lock()
	a.client = nodecomponents.LocalKubectl{K3s: nodeinstall.BinaryPath, Kubeconfig: StateDir + "/app-controller.kubeconfig"}
	a.mu.Unlock()
	a.credentialsAt = time.Now()
	return nil
}

func (a *appRuntime) ensureCilium(ctx context.Context, snapshot ciliumegress.Snapshot, apps bool) error {
	data, err := a.admin.Run(ctx, nil, "-n", "kube-system", "get", "helmchart", "brimble-cilium", "-o", "json")
	if err != nil {
		return err
	}
	var chart struct {
		Spec struct {
			Version       string `json:"version"`
			ValuesContent string `json:"valuesContent"`
		} `json:"spec"`
	}
	if json.Unmarshal(data, &chart) != nil || chart.Spec.Version != "1.20.5" {
		return errors.New("application egress requires the qualified Cilium 1.20.5 chart")
	}
	var values map[string]any
	if json.Unmarshal([]byte(chart.Spec.ValuesContent), &values) != nil {
		return errors.New("invalid installed Cilium values")
	}
	if cni, ok := values["cni"].(map[string]any); ok && cni["configMap"] == "brimble-egress-cni" {
		return errors.New("legacy CNI installation requires explicit migration before Cilium egress")
	}
	before, _ := json.Marshal(values)
	type setting struct {
		Key, Field string
		Value      any
	}
	settings := []setting{{"bpf", "hostLegacyRouting", true}}
	if apps {
		settings = append(
			settings,
			setting{"egressGateway", "enabled", true},
			setting{"bpf", "masquerade", true},
			setting{"ciliumEndpointSlice", "enabled", false},
		)
		values["kubeProxyReplacement"] = true
		values["identityAllocationMode"] = "crd"
	}
	for _, item := range settings {
		m, ok := values[item.Key].(map[string]any)
		if !ok {
			m = map[string]any{}
			values[item.Key] = m
		}
		m[item.Field] = item.Value
	}
	after, _ := json.Marshal(values)
	if err = egressnet.WritePrivateFile(nodeinstall.EgressHostRoutingMarker, []byte("enabled\n")); err != nil {
		return err
	}
	if apps {
		if err = egressnet.WritePrivateFile(nodeinstall.AppEgressMarker, []byte("enabled\n")); err != nil {
			return err
		}
	}
	if err = persistCiliumValues("/var/lib/rancher/k3s/server/manifests/brimble-cilium.json", string(after)); err != nil {
		return err
	}
	if !bytes.Equal(before, after) {
		patch, _ := json.Marshal(map[string]any{"spec": map[string]string{"valuesContent": string(after)}})
		if _, err = a.admin.Run(ctx, nil, "-n", "kube-system", "patch", "helmchart", "brimble-cilium", "--type=merge", "-p", string(patch)); err != nil {
			return err
		}
	}
	configRevision, err := waitCiliumConfig(ctx, a.admin, apps)
	if err != nil {
		return err
	}
	// Bind the Cilium egress source device explicitly while retaining this
	// worker's real WAN and the existing wg0 overlay. Interface names come from
	// authenticated node inventory, not provider-specific assumptions.
	for node, device := range snapshot.NodeDevices {
		manifest, _ := json.Marshal(
			map[string]any{
				"apiVersion": "cilium.io/v2",
				"kind":       "CiliumNodeConfig",
				"metadata":   map[string]any{"name": "brimble-egress-" + fingerprint([]byte(node))[:24], "namespace": "kube-system"},
				"spec": map[string]any{
					"nodeSelector": map[string]any{"matchLabels": map[string]string{"kubernetes.io/hostname": node}},
					"defaults":     map[string]string{"devices": device + ",wg0," + Interface},
				},
			},
		)
		if _, err = a.admin.Run(ctx, manifest, "apply", "--server-side", "--field-manager=brimble-egress-bootstrap", "-f", "-"); err != nil {
			return err
		}
	}
	{
		configuration, _ := json.Marshal(map[string]any{"devices": snapshot.NodeDevices, "values": values, "configRevision": configRevision})
		annotation := fingerprint(configuration)
		patch, _ := json.Marshal(
			map[string]any{
				"spec": map[string]any{
					"template": map[string]any{"metadata": map[string]any{"annotations": map[string]string{"egress.brimble.io/configuration": annotation}}},
				},
			},
		)
		// Identical annotations are idempotent across CP replicas/restarts.
		for _, resource := range []string{"daemonset/cilium", "deployment/cilium-operator"} {
			if _, err = a.admin.Run(ctx, nil, "-n", "kube-system", "patch", resource, "--type=merge", "-p", string(patch)); err != nil {
				return err
			}
			if _, err = a.admin.Run(ctx, nil, "-n", "kube-system", "rollout", "status", resource, "--timeout=20s"); err != nil {
				return err
			}
		}
	}
	if !apps {
		return nil
	}
	if _, err = a.admin.Run(ctx, nil, "wait", "--for=condition=Established", "crd/ciliumegressgatewaypolicies.cilium.io", "--timeout=20s"); err != nil {
		return err
	}
	return nil
}

func (a *appRuntime) listen() error {
	a.mu.RLock()
	running := a.server != nil
	err := a.listenErr
	a.mu.RUnlock()
	if running {
		return err
	}
	listener, err := net.Listen("tcp", "127.0.0.1:9443")
	if err != nil {
		return err
	}
	admission := ciliumegress.Admission{
		Cache:                 a.cache,
		ControllerUsername:    "system:serviceaccount:" + ciliumegress.Namespace + ":egress-controller",
		AuthoritativeSnapshot: a.authoritativeSnapshot,
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/mutate", admission.Handler(true))
	mux.HandleFunc("/validate", admission.Handler(false))
	server := &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 3 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      10 * time.Second,
		IdleTimeout:       30 * time.Second,
		MaxHeaderBytes:    16 << 10,
		TLSConfig: &tls.Config{MinVersion: tls.VersionTLS12, GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
			a.mu.RLock()
			defer a.mu.RUnlock()
			if a.certificate == nil {
				return nil, errors.New("webhook certificate unavailable")
			}
			return a.certificate, nil
		}},
	}
	a.mu.Lock()
	a.server = server
	a.ready = true
	a.mu.Unlock()
	go func() {
		err := server.ServeTLS(listener, "", "")
		a.mu.Lock()
		if a.server == server {
			a.ready = false
			if !errors.Is(err, http.ErrServerClosed) {
				a.listenErr = err
			}
		}
		a.mu.Unlock()
	}()
	return nil
}

// Every control plane serves the loopback webhook, so the K3s API server can
// contact it without new public firewall ports or a provider load balancer.
// Heracle only permits registration after every enrolled CP reports listening.
func (a *appRuntime) serveConfig(c Config) error {
	pair, err := tls.X509KeyPair([]byte(c.WebhookCert), []byte(c.WebhookKey))
	if err != nil {
		return errors.New("invalid webhook TLS material")
	}
	data, err := json.Marshal(c.Apps)
	if err != nil {
		return err
	}
	if err = a.cache.Update(data); err != nil {
		return err
	}
	if err = egressnet.WritePrivateFile(StateDir+"/app-assignments.json", data); err != nil {
		return err
	}
	a.mu.Lock()
	a.certificate = &pair
	a.mu.Unlock()
	return a.listen()
}

func (a *appRuntime) Apply(ctx context.Context, c Config) (bool, error) {
	if c.Apps == nil {
		if c.HostRouting {
			if a.admin == nil {
				return false, errors.New("control-plane Kubernetes client required for egress host routing")
			}
			return false, a.ensureCilium(ctx, ciliumegress.Snapshot{}, false)
		}
		return false, nil
	}
	// On restart restore admission before making any Kubernetes/Heracle call.
	if _, err := a.cache.Get(); err != nil {
		if err = a.serveConfig(c); err != nil {
			return false, err
		}
	}
	if err := a.credentials(ctx); err != nil {
		return true, err
	}
	issuedRevision := c.Apps.Revision
	var err error
	c, err = a.syncState(ctx, c)
	if err != nil {
		return true, err
	}
	if err = a.serveConfig(c); err != nil {
		return true, err
	}
	data, _ := json.Marshal(c.Apps)
	if err = a.ensureCilium(ctx, *c.Apps, true); err != nil {
		return true, err
	}
	if a.last == nil {
		if old, readErr := egressnet.ReadPrivateFile(StateDir + "/app-installed.json"); readErr == nil {
			var s ciliumegress.Snapshot
			if json.Unmarshal(old, &s) != nil || s.Validate() != nil {
				return true, errors.New("invalid installed application snapshot")
			}
			a.last = &s
		} else if !errors.Is(readErr, os.ErrNotExist) {
			return true, readErr
		}
	}
	snapshot, err := a.cache.Get()
	if err != nil {
		return true, err
	}
	if a.last != nil {
		if err = ciliumegress.WithdrawPolicies(ctx, a.client, *a.last, snapshot); err != nil {
			return true, err
		}
	}
	selected, err := ciliumegress.SelectReadyGateways(ctx, a.client, snapshot)
	if err != nil {
		return true, err
	}
	if err = ciliumegress.Reconcile(ctx, a.client, selected); err != nil {
		return true, err
	}
	for _, assignment := range snapshot.Assignments {
		if assignment.State == "draining" {
			old := snapshot
			old.Assignments = []ciliumegress.Assignment{assignment}
			empty := snapshot
			empty.Assignments = []ciliumegress.Assignment{}
			if err = ciliumegress.WithdrawPolicies(ctx, a.client, old, empty); err != nil {
				return true, err
			}
		}
	}
	if c.PublishAdmission {
		registration, err := snapshot.AdmissionConfigurations("unused-loopback", ciliumegress.Namespace, []byte(c.WebhookCA))
		if err != nil {
			return true, err
		}
		var list map[string]any
		if json.Unmarshal(registration, &list) != nil {
			return true, errors.New("invalid admission registration")
		}
		for _, object := range list["items"].([]any) {
			item := object.(map[string]any)
			for _, entry := range item["webhooks"].([]any) {
				webhook := entry.(map[string]any)
				client := webhook["clientConfig"].(map[string]any)
				service := client["service"].(map[string]any)
				client["url"] = "https://127.0.0.1:9443" + service["path"].(string)
				delete(client, "service")
			}
		}
		registration, _ = json.Marshal(list)
		if _, err = a.client.Run(ctx, registration, "apply", "--server-side", "--field-manager=brimble-egress", "-f", "-"); err != nil {
			return true, err
		}
		if err = ciliumegress.RestartUnboundPods(ctx, a.client, snapshot); err != nil {
			return true, err
		}
	} else if len(snapshot.Assignments) > 0 {
		return true, errors.New("waiting for scoped admission on every control plane before restarting application pods")
	}
	if err = egressnet.WritePrivateFile(StateDir+"/app-installed.json", data); err != nil {
		return true, err
	}
	a.last = &snapshot
	a.mu.RLock()
	ready := a.ready
	err = a.listenErr
	a.mu.RUnlock()
	if err == nil && c.Apps.Revision > issuedRevision {
		err = errors.New("local application state is newer than the controller response; retained newer state")
	}
	return ready, err
}

func (a *appRuntime) Withdraw(ctx context.Context) error {
	if a.last == nil {
		return nil
	}
	if err := a.credentials(ctx); err != nil {
		return err
	}
	empty := *a.last
	empty.Revision++
	empty.Assignments = []ciliumegress.Assignment{}
	if err := ciliumegress.WithdrawPolicies(ctx, a.client, *a.last, empty); err != nil {
		return err
	}
	for _, resource := range []string{"mutatingwebhookconfiguration", "validatingwebhookconfiguration"} {
		if _, err := a.client.Run(ctx, nil, "delete", resource, "brimble-egress", "--ignore-not-found=true", "--wait=true", "--timeout=15s"); err != nil {
			return err
		}
	}
	a.Close()
	a.last = nil
	return nil
}
