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
	"math/big"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/brimblehq/anarchy/internal/nodepb"
	"google.golang.org/grpc"
)

type testSigner struct {
	nodepb.NodeAgentClient
	issued int
}

func (s *testSigner) IssueAutoscalerCertificate(_ context.Context, q *nodepb.AutoscalerCSR, _ ...grpc.CallOption) (*nodepb.AutoscalerCertificate, error) {
	csr, err := x509.ParseCertificateRequest(q.CsrDer)
	if err != nil || csr.CheckSignature() != nil {
		return nil, fmt.Errorf("invalid CSR")
	}
	s.issued++
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	now := time.Now()
	ca := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		NotBefore:             now.Add(-time.Minute),
		NotAfter:              now.Add(48 * time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign,
	}
	raw, err := x509.CreateCertificate(rand.Reader, ca, ca, &key.PublicKey, key)
	if err != nil {
		return nil, err
	}
	leaf := &x509.Certificate{
		SerialNumber: big.NewInt(int64(s.issued)),
		NotBefore:    ca.NotBefore,
		NotAfter:     now.Add(24 * time.Hour),
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
		URIs:         []*url.URL{{Scheme: "spiffe", Host: "autoscaler.brimble.app", Path: "/cluster-1/one"}},
	}
	signed, err := x509.CreateCertificate(rand.Reader, leaf, ca, csr.PublicKey, key)
	if err != nil {
		return nil, err
	}
	encode := func(der []byte) []byte { return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}) }
	return &nodepb.AutoscalerCertificate{ClusterId: "cluster-1", Address: "autoscaler.example:443", CaPem: encode(raw), CertificatePem: encode(signed)}, nil
}

type rotationKubectl struct {
	deployment []byte
	writes     []string
	fail       bool
}

func (k *rotationKubectl) Run(_ context.Context, data []byte, args ...string) ([]byte, error) {
	if args[0] == "get" {
		return k.deployment, nil
	}
	k.writes = append(k.writes, args[0])
	if k.fail {
		return nil, fmt.Errorf("private values from admission")
	}
	if args[0] == "apply" && !strings.Contains(string(data), "client.key") {
		return nil, fmt.Errorf("missing key")
	}
	if args[0] == "patch" && strings.Contains(string(data), "client.key") {
		return nil, fmt.Errorf("credential in deployment")
	}
	return nil, nil
}
func TestAgentIssuedCredentials(t *testing.T) {
	ctx := context.Background()
	signer := &testSigner{}
	issuer := &Issuer{Agent: signer}
	k := &rotationKubectl{}
	m := Manager{Issuer: issuer, Kubectl: k}
	if err := issuer.renew(ctx, k); err != nil || signer.issued != 0 {
		t.Fatal("inactive deployment requested credentials")
	}
	r, err := m.render(ctx, scalingPlan())
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range r.Items {
		if item["kind"] == "Deployment" && objectMap(item["metadata"])["name"] == controllerName {
			k.deployment, _ = json.Marshal(item)
		}
	}
	if k.deployment == nil {
		t.Fatal("controller absent")
	}
	if err = issuer.renew(ctx, k); err != nil || len(k.writes) != 0 || signer.issued != 1 {
		t.Fatal("unexpected rotation", err)
	}
	issuer.renewAt = time.Now().Add(-time.Minute)
	k.fail = true
	if err = issuer.renew(ctx, k); err == nil || strings.Contains(err.Error(), "private values") {
		t.Fatal("secret failure not redacted")
	}
	k.fail = false
	if err = issuer.renew(ctx, k); err != nil || signer.issued != 2 || strings.Join(k.writes, ",") != "apply,apply,patch" {
		t.Fatal("renewal retry must reuse the same key and update the Secret first", k.writes, err)
	}
	if _, err = issuer.config(ctx, "foreign"); err == nil {
		t.Fatal("foreign certificate accepted")
	}
}

type policySigner struct {
	testSigner
	plan *nodepb.InstallPlan
	err  error
}

func (s *policySigner) GetAutoscalerPlan(context.Context, *nodepb.AutoscalerPlanRequest, ...grpc.CallOption) (*nodepb.InstallPlan, error) {
	return s.plan, s.err
}

func TestPolicyDisablesOnlyOwnedController(t *testing.T) {
	ctx := context.Background()
	signer := &policySigner{plan: &nodepb.InstallPlan{ClusterId: "cluster-1", Phase: "components"}}
	issuer := &Issuer{Agent: signer}
	k := &rotationKubectl{}
	signer.err = fmt.Errorf("temporarily unavailable")
	if err := issuer.reconcile(ctx, k); err == nil || len(k.writes) != 0 {
		t.Fatal("failed read must preserve installed resources")
	}
	signer.err = nil
	k.deployment = []byte(
		`{"metadata":{"labels":{"app.kubernetes.io/managed-by":"other","app.kubernetes.io/part-of":"brimble-scaling"},"annotations":{"brimble.app/cluster":"cluster-1"}}}`,
	)
	if err := issuer.reconcile(ctx, k); err == nil || len(k.writes) != 0 {
		t.Fatal("foreign deployment was affected")
	}
	k.deployment = []byte(
		`{"metadata":{"labels":{"app.kubernetes.io/managed-by":"brimble","app.kubernetes.io/part-of":"brimble-scaling"},"annotations":{"brimble.app/cluster":"cluster-1"}}}`,
	)
	if err := issuer.reconcile(ctx, k); err != nil || strings.Join(k.writes, ",") != "delete,delete" {
		t.Fatal(err, k.writes)
	}
}
