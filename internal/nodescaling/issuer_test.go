package nodescaling

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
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
}

func (k *rotationKubectl) Run(_ context.Context, _ []byte, args ...string) ([]byte, error) {
	if args[0] == "get" {
		return k.deployment, nil
	}
	k.writes = append(k.writes, args[0])
	return nil, nil
}

func TestAgentRotatesIssuedCredentials(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	signer := &policySigner{plan: scalingPlan()}
	issuer := &Issuer{Agent: signer}
	k := &kubeFake{}
	installed := func() (key, checksum any) {
		secret := k.resources["Secret/"+Namespace+"/"+credentialsName]
		template := objectMap(objectMap(k.resources["Deployment/"+Namespace+"/"+controllerName]["spec"])["template"])
		return objectMap(secret["data"])["client.key"], objectMap(objectMap(template["metadata"])["annotations"])["brimble.app/scaling-config"]
	}
	for range 2 {
		if err := issuer.reconcile(ctx, k); err != nil || signer.issued != 1 {
			t.Fatal("a valid certificate must be reused", signer.issued, err)
		}
	}
	oldKey, oldChecksum := installed()
	if oldKey == nil || oldChecksum == nil {
		t.Fatal("credentials were not installed")
	}

	issuer.renewAt = time.Now().Add(-time.Minute)
	k.failApply = true
	if err := issuer.reconcile(ctx, k); err == nil || strings.Contains(err.Error(), "PRIVATE KEY") {
		t.Fatal("the failed write must be reported without credentials", err)
	}
	if key, checksum := installed(); key != oldKey || checksum != oldChecksum {
		t.Fatal("a failed write changed the installed credentials")
	}

	k.failApply = false
	if err := issuer.reconcile(ctx, k); err != nil || signer.issued != 2 {
		t.Fatal("the retry must install the certificate issued before the failure", signer.issued, err)
	}
	key, checksum := installed()
	if key == oldKey || checksum == oldChecksum || checksum != issuer.cached.managed.Checksum {
		t.Fatal("the retry must update the Secret and the deployment together")
	}
	if _, err := issuer.config(ctx, "foreign"); err == nil {
		t.Fatal("foreign certificate accepted")
	}
}

type policySigner struct {
	testSigner
	plan    *nodepb.InstallPlan
	err     error
	request *nodepb.AutoscalerPlanRequest
}

func (s *policySigner) GetAutoscalerPlan(_ context.Context, request *nodepb.AutoscalerPlanRequest, _ ...grpc.CallOption) (*nodepb.InstallPlan, error) {
	s.request = request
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
