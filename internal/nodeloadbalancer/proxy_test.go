package nodeloadbalancer

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"math/big"
	"net"
	"net/url"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/brimblehq/anarchy/internal/nodepb"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

// node is a machine whose commands are recorded; "install -d" really makes the directory.
type node struct {
	commands []string
	hasUser  bool
}

func (n *node) Run(_ context.Context, _ []byte, name string, args ...string) ([]byte, error) {
	n.commands = append(n.commands, name+" "+strings.Join(args, " "))
	switch name {
	case "id":
		if !n.hasUser {
			return nil, errors.New("no such user")
		}
	case "useradd":
		n.hasUser = true
	case "install":
		return nil, os.MkdirAll(args[len(args)-1], 0o750)
	}
	return nil, nil
}

func (n *node) ran(command string) int {
	count := 0
	for _, c := range n.commands {
		if strings.HasPrefix(c, command) {
			count++
		}
	}
	return count
}

// authority signs like the cluster service, for one node identity.
type authority struct {
	t        *testing.T
	identity string
	now      func() time.Time
	err      error
	issued   int
	csr      string
}

func (a *authority) IssueNodeLoadBalancerCertificate(
	_ context.Context,
	request *nodepb.NodeLoadBalancerCertificateRequest,
	_ ...grpc.CallOption,
) (*nodepb.LoadBalancerCertificate, error) {
	if a.err != nil {
		return nil, a.err
	}
	a.issued++
	a.csr = request.GetCsrPem()
	block, _ := pem.Decode([]byte(a.csr))
	csr, err := x509.ParseCertificateRequest(block.Bytes)
	if err != nil {
		a.t.Fatal(err)
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		a.t.Fatal(err)
	}
	now := a.now()
	ca := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "test"},
		IsCA:                  true,
		BasicConstraintsValid: true,
		NotBefore:             now.Add(-time.Minute),
		NotAfter:              now.Add(24 * time.Hour),
	}
	root, err := x509.CreateCertificate(rand.Reader, ca, ca, &key.PublicKey, key)
	if err != nil {
		a.t.Fatal(err)
	}
	uri, _ := url.Parse(a.identity)
	leaf, err := x509.CreateCertificate(
		rand.Reader,
		&x509.Certificate{SerialNumber: big.NewInt(2), URIs: []*url.URL{uri}, NotBefore: now.Add(-time.Minute), NotAfter: now.Add(6 * time.Hour)},
		ca,
		csr.PublicKey,
		key,
	)
	if err != nil {
		a.t.Fatal(err)
	}
	encode := func(der []byte) string {
		return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
	}
	return &nodepb.LoadBalancerCertificate{
		CertificatePem: encode(leaf),
		AuthorityPem:   encode(root),
		RenewAtUnix:    now.Add(4 * time.Hour).Unix(),
		ExpiresAtUnix:  now.Add(6 * time.Hour).Unix(),
	}, nil
}

type proxyTest struct {
	*Proxy
	machine *node
	issuer  *authority
	clock   time.Time
	wanted  bool
	fetched int
}

func newProxyTest(t *testing.T, upstream *grpc.ClientConn) *proxyTest {
	t.Helper()
	root, err := os.MkdirTemp("", "lb") // short: a socket path has little room
	if err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{"/usr/local/bin", unitDir} {
		if err := os.MkdirAll(root+dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	test := &proxyTest{machine: &node{}, clock: time.Now(), wanted: true}
	test.issuer = &authority{t: t, identity: "spiffe://load-balancer.brimble/cluster-a/node/worker-1", now: func() time.Time { return test.clock }}
	test.Proxy = &Proxy{
		Agent: test.issuer, Commands: test.machine, Routes: upstream, Arch: "amd64", Root: root, Logf: t.Logf,
		Now:    func() time.Time { return test.clock },
		Wanted: func() (bool, error) { return test.wanted, nil },
		Fetch: func(_ context.Context, _ *nodepb.Artifact, dest string, _ int64) error {
			test.fetched++
			return os.WriteFile(dest, []byte("envoy"), 0o600)
		},
	}
	t.Cleanup(func() { test.stopRelay(); _ = os.RemoveAll(root) })
	return test
}

func (p *proxyTest) read(t *testing.T, file string) string {
	t.Helper()
	data, err := os.ReadFile(p.path(file))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestNothingIsInstalledUntilAnEdgeServesTheCluster(t *testing.T) {
	p := newProxyTest(t, nil)
	p.wanted = false
	if err := p.step(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(p.machine.commands) != 0 || p.fetched != 0 || p.issuer.issued != 0 {
		t.Fatalf("a cluster without load balancers got %v", p.machine.commands)
	}
}

func TestListenerIsInstalledOnceAndCertificatesRotateWithoutARestart(t *testing.T) {
	p := newProxyTest(t, nil)
	for range 3 {
		if err := p.step(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if p.fetched != 1 || p.issuer.issued != 1 || p.machine.ran("useradd") != 1 || p.machine.ran("systemctl daemon-reload") != 1 {
		t.Fatalf("fetched %d, issued %d, ran %v", p.fetched, p.issuer.issued, p.machine.commands)
	}
	config, leaf := p.read(t, secretsDir+"/cluster-a/"+configFile), p.read(t, secretsDir+"/cluster-a/"+leafFile)
	if !strings.Contains(config, `"id": "node/cluster-a/worker-1"`) || strings.Contains(strings.ToLower(config), "authorization") {
		t.Fatalf("bootstrap %s", config)
	}
	if strings.Contains(p.issuer.csr, "PRIVATE KEY") || !strings.Contains(leaf, "PRIVATE KEY") {
		t.Fatal("the key must stay in Envoy's file")
	}
	unit := p.read(t, unitDir+"/"+proxyUnit)
	for _, line := range []string{"User=brimble-lb-envoy", "TemporaryFileSystem=/etc/brimble:ro", "BindReadOnlyPaths=/etc/brimble/load-balancer/cluster-a"} {
		if !strings.Contains(unit, line+"\n") {
			t.Errorf("the unit lacks %s", line)
		}
	}

	stops := p.machine.ran("systemctl stop")
	p.clock = p.clock.Add(4*time.Hour + time.Minute)
	if err := p.step(context.Background()); err != nil {
		t.Fatal(err)
	}
	if p.issuer.issued != 2 || p.read(t, secretsDir+"/cluster-a/"+leafFile) == leaf {
		t.Fatal("the certificate was not renewed")
	}
	if p.machine.ran("systemctl stop") != stops {
		t.Fatal("a renewal stopped Envoy")
	}
}

func TestARefusedRenewalKeepsTheListenerRunning(t *testing.T) {
	p := newProxyTest(t, nil)
	p.issuer.err = status.Error(codes.PermissionDenied, "not ready")
	if err := p.step(context.Background()); err == nil || p.machine.ran("systemctl start") != 0 {
		t.Fatalf("err %v: Envoy must not start without a certificate", err)
	}
	p.issuer.err = nil
	if err := p.step(context.Background()); err != nil {
		t.Fatal(err)
	}
	p.issuer.err = status.Error(codes.Unavailable, "down")
	p.clock = p.clock.Add(5 * time.Hour)
	starts := p.machine.ran("systemctl start")
	if err := p.step(context.Background()); status.Code(err) != codes.Unavailable {
		t.Fatalf("err %v", err)
	}
	if p.machine.ran("systemctl start") != starts+1 {
		t.Fatal("a failed renewal gave up on the running listener")
	}
}

func TestTheListenerStopsWhenNoEdgeServesTheCluster(t *testing.T) {
	p := newProxyTest(t, nil)
	if err := p.step(context.Background()); err != nil {
		t.Fatal(err)
	}
	p.wanted = false
	if err := p.step(context.Background()); err != nil {
		t.Fatal(err)
	}
	if last := p.machine.commands[len(p.machine.commands)-1]; last != "systemctl stop "+proxyUnit {
		t.Fatalf("last command %q", last)
	}
}

func TestUnsupportedMachinesAndForeignIdentitiesAreRefused(t *testing.T) {
	p := newProxyTest(t, nil)
	p.Arch = "arm64"
	if err := p.step(context.Background()); err == nil || !strings.Contains(err.Error(), "arm64") {
		t.Fatalf("err %v", err)
	}
	for _, identity := range []string{"spiffe://load-balancer.brimble/cluster-a/edge/worker-1", "spiffe://elsewhere/cluster-a/node/worker-1", "spiffe://load-balancer.brimble/..%2f/node/worker-1"} {
		p := newProxyTest(t, nil)
		p.issuer.identity = identity
		if err := p.step(context.Background()); err == nil || p.machine.ran("systemctl start") != 0 {
			t.Fatalf("%s was accepted (err %v)", identity, err)
		}
	}
}

// Envoy's stream reaches the cluster service with the node's token, which Envoy itself never sees.
func TestRoutesArePassedOnWithTheNodesToken(t *testing.T) {
	tokens := make(chan []string, 1)
	service := grpc.NewServer(grpc.ForceServerCodec(rawCodec{}), grpc.UnknownServiceHandler(func(_ any, stream grpc.ServerStream) error {
		tokens <- metadata.ValueFromIncomingContext(stream.Context(), "authorization")
		var request message
		if err := stream.RecvMsg(&request); err != nil {
			return err
		}
		if err := stream.SendMsg(&message{data: append([]byte("routes for "), request.data...)}); err != nil {
			return err
		}
		return status.Error(codes.PermissionDenied, "revoked")
	}))
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = service.Serve(listener) }()
	t.Cleanup(service.Stop)
	upstream, err := grpc.NewClient(
		listener.Addr().String(),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithPerRPCCredentials(nodeToken("machine-token")),
	)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = upstream.Close() })
	p := newProxyTest(t, upstream)
	if err := p.step(context.Background()); err != nil {
		t.Fatal(err)
	}
	envoy, err := grpc.NewClient(
		"unix:"+strings.ReplaceAll(p.path(runtimeDir+"/"+routesFile), `\`, "/"),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = envoy.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	open := func(method string) grpc.ClientStream {
		stream, err := envoy.NewStream(ctx, &grpc.StreamDesc{ServerStreams: true, ClientStreams: true}, method, grpc.ForceCodec(rawCodec{}))
		if err != nil {
			t.Fatal(err)
		}
		_ = stream.SendMsg(&message{data: []byte("worker-1")})
		return stream
	}
	stream := open(routesMethod)
	var response message
	if err := stream.RecvMsg(&response); err != nil || string(response.data) != "routes for worker-1" {
		t.Fatalf("got %q err %v", response.data, err)
	}
	if token := <-tokens; !slices.Equal(token, []string{"Bearer machine-token"}) {
		t.Fatalf("the cluster service saw %v", token)
	}
	if err := stream.RecvMsg(&response); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("the cluster service's refusal became %v", err)
	}
	if err := open("/clusternode.NodeAgent/Report").RecvMsg(&response); status.Code(err) != codes.Unimplemented {
		t.Fatalf("Envoy reached another call with the node's token: %v", err)
	}
}

type nodeToken string

func (n nodeToken) GetRequestMetadata(context.Context, ...string) (map[string]string, error) {
	return map[string]string{"authorization": "Bearer " + string(n)}, nil
}
func (nodeToken) RequireTransportSecurity() bool { return false }

func TestEnvoyFilesAreJSON(t *testing.T) {
	p := newProxyTest(t, nil)
	if err := p.step(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{configFile, leafFile, trustFile} {
		if raw := p.read(t, secretsDir+"/cluster-a/"+name); !json.Valid([]byte(raw)) {
			t.Fatalf("%s is not JSON: %s", name, raw)
		}
	}
}
