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
	Agent            nodepb.NodeAgentClient
	mu               sync.Mutex
	cached           *Config
	renewAt          time.Time
	protectedRemoval string
	protectedNodes   []string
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
	if m.Kubectl == nil {
		return rendered{}, fmt.Errorf("scaling kubectl is required")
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

func (i *Issuer) Run(ctx context.Context, k Kubernetes, logf func(string, ...any)) {
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for {
		attempt, cancel := context.WithTimeout(ctx, time.Minute)
		err := i.reconcile(attempt, k)
		cancel()
		if err != nil && status.Code(err) != codes.PermissionDenied && status.Code(err) != codes.Unimplemented && ctx.Err() == nil {
			logf("autoscaler reconciliation failed, retrying")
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
	request := &nodepb.AutoscalerPlanRequest{ProtectedRemovalRequestId: i.protectedRemoval, ProtectedNodes: i.protectedNodes}
	plan, err := i.Agent.GetAutoscalerPlan(ctx, request)
	if err != nil {
		return err
	}
	if plan.GetClusterId() == "" || plan.GetPhase() != "components" {
		return fmt.Errorf("invalid autoscaler plan")
	}
	i.protectedRemoval, i.protectedNodes = "", nil
	protection := plan.GetScaleDownProtection()
	if len(plan.GetComponents()) == 0 {
		if err := removeController(ctx, k, plan.GetClusterId()); err != nil {
			return err
		}
		return protectWorkers(ctx, k, plan.GetClusterId(), protection)
	}
	manager := Manager{Issuer: i, Kubectl: k}
	desired, err := manager.render(ctx, plan)
	if err != nil {
		return err
	}
	if err := protectWorkers(ctx, k, plan.GetClusterId(), protection); err != nil {
		return err
	}
	if _, err := manager.apply(ctx, plan, desired); err != nil {
		return err
	}
	if protection.GetRemovalRequestId() == "" {
		return nil
	}
	protected, err := protectedNodes(ctx, k)
	if err != nil {
		return err
	}
	i.protectedRemoval, i.protectedNodes = protection.GetRemovalRequestId(), protected
	return nil
}

func removeController(ctx context.Context, k Kubernetes, clusterID string) error {
	data, err := k.Run(ctx, nil, "get", "deployment", controllerName, "-n", Namespace, "--ignore-not-found", "-o", "json")
	if err != nil {
		return err
	}
	if len(strings.TrimSpace(string(data))) > 0 {
		var dep struct {
			Metadata struct {
				Labels      map[string]string `json:"labels"`
				Annotations map[string]string `json:"annotations"`
			} `json:"metadata"`
		}
		if err = json.Unmarshal(data, &dep); err != nil {
			return err
		}
		labels := dep.Metadata.Labels
		if labels["app.kubernetes.io/managed-by"] != "brimble" || labels["app.kubernetes.io/part-of"] != "brimble-scaling" ||
			dep.Metadata.Annotations["brimble.app/cluster"] != clusterID {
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
