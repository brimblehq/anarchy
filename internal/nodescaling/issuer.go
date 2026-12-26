package nodescaling

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/brimblehq/anarchy/internal/nodepb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Issuer keeps the key in memory and in the existing Kubernetes Secret only.
// Heracle authenticates this agent and chooses the cluster and client identity.
type Issuer struct {
	Agent   nodepb.NodeAgentClient
	mu      sync.Mutex
	cached  *Config
	renewAt time.Time
}

func (i *Issuer) config(ctx context.Context, id string) (*Config, error) {
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.cached != nil && i.cached.ClusterID == id && time.Now().Before(i.renewAt) {
		return i.cached, nil
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	csr, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{}, key)
	if err != nil {
		return nil, err
	}
	reply, err := i.Agent.IssueAutoscalerCertificate(ctx, &nodepb.AutoscalerCSR{CsrDer: csr})
	if err != nil {
		return nil, err
	}
	invalid := fmt.Errorf("invalid autoscaler certificate response")
	if id == "" || id != reply.GetClusterId() {
		return nil, invalid
	}
	block, _ := pem.Decode(reply.GetCertificatePem())
	if block == nil {
		return nil, invalid
	}
	leaf, err := x509.ParseCertificate(block.Bytes)
	if err != nil || leaf.IsCA || len(leaf.URIs) != 1 || time.Until(leaf.NotAfter) < time.Hour {
		return nil, invalid
	}
	u := leaf.URIs[0]
	parts := strings.Split(u.Path, "/")
	if u.Scheme != "spiffe" || u.Host != "autoscaler.brimble.app" || len(parts) != 3 || parts[1] != id || parts[2] == "" {
		return nil, invalid
	}
	raw, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return nil, err
	}
	snap, err := credentials(
		reply.GetAddress(),
		reply.GetCaPem(),
		reply.GetCertificatePem(),
		pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: raw}),
	)
	if err != nil {
		return nil, err
	}
	i.cached = &Config{ClusterID: id, ProviderAddress: reply.GetAddress(), managed: &snap}
	i.renewAt = leaf.NotAfter.Add(-6 * time.Hour)
	return i.cached, nil
}

func (m Manager) render(ctx context.Context, plan *nodepb.InstallPlan) (rendered, error) {
	if err := validate(plan); err != nil {
		return rendered{}, err
	}
	cfg := m.Config
	if cfg == nil && m.Issuer != nil {
		for _, component := range plan.GetComponents() {
			if component.GetName() == Autoscaler {
				var err error
				cfg, err = m.Issuer.config(ctx, plan.GetClusterId())
				if err != nil {
					return rendered{}, err
				}
			}
		}
	}
	return render(plan, cfg)
}

// Reconcile only an installed Brimble deployment. A new pod is needed because
// the externalgrpc client loads its key pair when it opens its connection.
func (i *Issuer) renew(ctx context.Context, k Kubernetes) error {
	data, err := k.Run(ctx, nil, "get", "deployment", controllerName, "-n", Namespace, "--ignore-not-found", "-o", "json")
	if err != nil || len(strings.TrimSpace(string(data))) == 0 {
		return err
	}
	var dep map[string]any
	if err = json.Unmarshal(data, &dep); err != nil {
		return err
	}
	meta := objectMap(dep["metadata"])
	labels := objectMap(meta["labels"])
	if labels["app.kubernetes.io/managed-by"] != "brimble" || labels["app.kubernetes.io/part-of"] != "brimble-scaling" {
		return nil
	}
	id, _ := objectMap(meta["annotations"])["brimble.app/cluster"].(string)
	if id == "" {
		return nil
	}
	cfg, err := i.config(ctx, id)
	if err != nil {
		return err
	}
	template := objectMap(objectMap(dep["spec"])["template"])
	annotations := objectMap(objectMap(template["metadata"])["annotations"])
	if annotations["brimble.app/scaling-config"] == cfg.managed.Checksum {
		return nil
	}
	secret, err := json.Marshal(credentialSecret(*cfg.managed))
	if err != nil {
		return err
	}
	if _, err = k.Run(ctx, secret, "apply", "--server-side", "--field-manager=brimble-scaling", "--force-conflicts", "-f", "-"); err != nil {
		return fmt.Errorf("autoscaler secret update failed")
	}
	patch, _ := json.Marshal([]map[string]any{
		{"op": "test", "path": "/metadata/uid", "value": meta["uid"]},
		{"op": "test", "path": "/metadata/resourceVersion", "value": meta["resourceVersion"]},
		{"op": "add", "path": "/spec/template/metadata/annotations/brimble.app~1scaling-config", "value": cfg.managed.Checksum},
	})
	_, err = k.Run(ctx, patch, "patch", "deployment", controllerName, "-n", Namespace, "--type=json", "--patch-file=/dev/stdin")
	return err
}

func (i *Issuer) Run(ctx context.Context, k Kubernetes, logf func(string, ...any)) {
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for {
		attempt, cancel := context.WithTimeout(ctx, time.Minute)
		err := i.reconcile(attempt, k)
		cancel()
		if err != nil && status.Code(err) != codes.PermissionDenied && status.Code(err) != codes.Unimplemented && ctx.Err() == nil {
			logf("autoscaler credential check failed, retrying")
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// Reconcile the authoritative policy after each completed cluster operation.
// A transient read error leaves the installed controller alone.
func (i *Issuer) reconcile(ctx context.Context, k Kubernetes) error {
	plan, err := i.Agent.GetAutoscalerPlan(ctx, &nodepb.AutoscalerPlanRequest{})
	if err != nil {
		return err
	}
	if plan.GetClusterId() == "" || plan.GetPhase() != "components" {
		return fmt.Errorf("invalid autoscaler plan")
	}
	if len(plan.GetComponents()) == 0 {
		return removeController(ctx, k, plan.GetClusterId())
	}
	manager := Manager{Issuer: i, Kubectl: k}
	_, err = manager.Apply(ctx, plan)
	return err
}

func removeController(ctx context.Context, k Kubernetes, clusterID string) error {
	data, err := k.Run(ctx, nil, "get", "deployment", controllerName, "-n", Namespace, "--ignore-not-found", "-o", "json")
	if err != nil {
		return err
	}
	if len(strings.TrimSpace(string(data))) > 0 {
		var dep map[string]any
		if err = json.Unmarshal(data, &dep); err != nil {
			return err
		}
		meta := objectMap(dep["metadata"])
		labels := objectMap(meta["labels"])
		if labels["app.kubernetes.io/managed-by"] != "brimble" || labels["app.kubernetes.io/part-of"] != "brimble-scaling" ||
			objectMap(meta["annotations"])["brimble.app/cluster"] != clusterID {
			return fmt.Errorf("autoscaler deployment ownership mismatch")
		}
		if _, err = k.Run(ctx, nil, "delete", "deployment", controllerName, "-n", Namespace, "--ignore-not-found"); err != nil {
			return err
		}
	}
	// Keep the namespace and shared RBAC. Remove the owned client credentials.
	_, err = k.Run(
		ctx,
		nil,
		"delete",
		"secret",
		"-n",
		Namespace,
		"-l",
		"app.kubernetes.io/name="+credentialsName+",app.kubernetes.io/managed-by=brimble,app.kubernetes.io/part-of=brimble-scaling",
		"--ignore-not-found",
	)
	return err
}
