package nodeloadbalancer

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/brimblehq/anarchy/internal/nodepb"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	proxyUser = "brimble-lb-envoy"
	proxyUnit = "brimble-lb-envoy.service"
	// ProxyBinary is Envoy, under a name that can't clash with one the machine's owner installed.
	ProxyBinary = "/usr/local/bin/brimble-envoy"
	// The file names and secret names are part of the routes Heracle sends: see lbroute in the cluster service.
	secretsDir  = "/etc/brimble/load-balancer"
	leafFile    = "leaf.sds.json"
	leafSecret  = "brimble-lb-leaf"
	trustFile   = "trust.sds.json"
	trustSecret = "brimble-lb-trust"
	configFile  = "envoy.json"
	unitDir     = "/etc/systemd/system"
	runtimeDir  = "/run/brimble-lb"
	routesFile  = "routes.sock"
	issueLimit  = 20 * time.Second
	envoyLimit  = 150 << 20
)

// envoyRelease is the Envoy this agent was written for. The routes need 1.37.0 or newer.
var envoyRelease = map[string]*nodepb.Artifact{
	"amd64": {
		Url:    "https://github.com/envoyproxy/envoy/releases/download/v1.37.0/envoy-1.37.0-linux-x86_64",
		Sha256: "0a5729ee4e980d346ebcee80f18e7efe5232b91141bb4c776ec3adcca786e60c",
	},
}

var identityPart = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,128}$`)

type certificateIssuer interface {
	IssueNodeLoadBalancerCertificate(context.Context, *nodepb.NodeLoadBalancerCertificateRequest, ...grpc.CallOption) (*nodepb.LoadBalancerCertificate, error)
}

type commandRunner interface {
	Run(ctx context.Context, input []byte, name string, args ...string) ([]byte, error)
}

// Proxy runs the node's load balancer listener: an Envoy on TCP 10443 that takes mutual TLS from Brimble's edges and
// passes each connection to its Service's NodePort on this node. It is installed when the cluster gets its first
// load balancer address.
type Proxy struct {
	Agent    certificateIssuer
	Commands commandRunner
	// Fetch downloads a pinned file to a path, or does nothing when the right file is already there.
	Fetch func(ctx context.Context, artifact *nodepb.Artifact, dest string, limit int64) error
	// Wanted says whether an edge may reach this node.
	Wanted func() (bool, error)
	// Routes is the connection to the cluster service that Envoy's route stream is passed to.
	Routes *grpc.ClientConn
	Arch   string
	Now    func() time.Time
	Logf   func(string, ...any)
	// Root is put before every path; tests set it.
	Root string

	clusterID string
	renewAt   time.Time
	installed bool
	relay     *grpc.Server
}

// Run keeps the listener running until ctx ends. Envoy is a separate unit and goes on without the agent.
func (p *Proxy) Run(ctx context.Context) {
	defer p.stopRelay()
	var lastProblem string
	for {
		delay, problem := pollInterval, ""
		if err := p.step(ctx); err != nil {
			problem = err.Error()
			if status.Code(err) == codes.Unimplemented {
				delay = unimplementedInterval
			}
		}
		// A node that isn't Ready yet is refused every time: say so once.
		if problem != "" && problem != lastProblem && ctx.Err() == nil {
			p.Logf("load balancer listener: %s", problem)
		}
		lastProblem = problem
		if !waitForPoll(ctx, delay) {
			return
		}
	}
}

func (p *Proxy) step(ctx context.Context) error {
	wanted, err := p.Wanted()
	if err != nil {
		return err
	}
	if !wanted {
		if p.relay == nil {
			return nil
		}
		// The firewall already keeps everyone out; this only gives the memory back.
		if err := p.run(ctx, "systemctl", "stop", proxyUnit); err != nil {
			return err
		}
		p.stopRelay()
		return nil
	}
	if err := p.install(ctx); err != nil {
		return err
	}
	if err := p.renew(ctx); err != nil {
		// The certificate in place is good for two hours after its renewal time.
		if p.clusterID == "" {
			return err
		}
		return errors.Join(err, p.start(ctx))
	}
	return p.start(ctx)
}

// install puts Envoy and its user on the machine, once per run of the agent.
func (p *Proxy) install(ctx context.Context) error {
	if p.installed {
		return nil
	}
	artifact := envoyRelease[p.Arch]
	if artifact == nil {
		return fmt.Errorf("this node can't serve load balancers: no Envoy build is pinned for %s", p.Arch)
	}
	if err := p.Fetch(ctx, artifact, p.path(ProxyBinary), envoyLimit); err != nil {
		return fmt.Errorf("download Envoy: %w", err)
	}
	if err := os.Chmod(p.path(ProxyBinary), 0o755); err != nil {
		return err
	}
	if err := p.run(ctx, "id", "-u", proxyUser); err != nil {
		if err := p.run(ctx, "useradd", "--system", "--user-group", "--no-create-home", "--home-dir", "/nonexistent", "--shell", "/usr/sbin/nologin", proxyUser); err != nil {
			return fmt.Errorf("create Envoy's user: %w", err)
		}
	}
	p.installed = true
	return nil
}

// renew gets a certificate when there is none from this run, or when it is time for the next one. The key is made
// here and never leaves the node; Heracle decides the identity from the node's token.
func (p *Proxy) renew(ctx context.Context) error {
	if p.clusterID != "" && p.Now().Before(p.renewAt) {
		return nil
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return err
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return err
	}
	csr, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{}, key)
	if err != nil {
		return err
	}
	callCtx, cancel := context.WithTimeout(ctx, issueLimit)
	defer cancel()
	issued, err := p.Agent.IssueNodeLoadBalancerCertificate(callCtx, &nodepb.NodeLoadBalancerCertificateRequest{
		CsrPem: string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: csr})),
	})
	if err != nil {
		return fmt.Errorf("get a certificate: %w", err)
	}
	keyPEM := string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
	pair, err := tls.X509KeyPair([]byte(issued.GetCertificatePem()), []byte(keyPEM))
	if err != nil {
		return fmt.Errorf("the issued certificate doesn't fit its key: %w", err)
	}
	if !x509.NewCertPool().AppendCertsFromPEM([]byte(issued.GetAuthorityPem())) {
		return errors.New("the issued certificate came without a trust bundle")
	}
	clusterID, machineID, err := nodeIdentity(pair.Leaf)
	if err != nil {
		return err
	}
	dir := path.Join(secretsDir, clusterID)
	if err := p.ownDir(ctx, dir); err != nil {
		return err
	}
	// Trust goes first: an edge may already use the next issuer.
	if err := p.writeSecret(path.Join(dir, trustFile), map[string]any{
		"name": trustSecret, "validation_context": map[string]any{"trusted_ca": inline(issued.GetAuthorityPem())},
	}); err != nil {
		return err
	}
	if err := p.writeSecret(path.Join(dir, leafFile), map[string]any{
		"name": leafSecret, "tls_certificate": map[string]any{"certificate_chain": inline(issued.GetCertificatePem()), "private_key": inline(keyPEM)},
	}); err != nil {
		return err
	}
	if err := p.configure(ctx, clusterID, machineID); err != nil {
		return err
	}
	now := p.Now()
	p.renewAt = time.Unix(issued.GetRenewAtUnix(), 0)
	if !p.renewAt.After(now) || !p.renewAt.Before(pair.Leaf.NotAfter) {
		p.renewAt = now.Add(pair.Leaf.NotAfter.Sub(now) * 2 / 3)
	}
	p.clusterID = clusterID
	return nil
}

// nodeIdentity reads the cluster and machine Heracle issued the certificate to.
func nodeIdentity(leaf *x509.Certificate) (clusterID, machineID string, err error) {
	if len(leaf.URIs) == 1 && leaf.URIs[0].Scheme == "spiffe" && leaf.URIs[0].Host == "load-balancer.brimble" {
		parts := strings.Split(leaf.URIs[0].Path, "/")
		if len(parts) == 4 && parts[0] == "" && parts[2] == "node" && identityPart.MatchString(parts[1]) && identityPart.MatchString(parts[3]) {
			return parts[1], parts[3], nil
		}
	}
	return "", "", errors.New("the issued certificate has no node identity")
}

// configure writes Envoy's bootstrap and unit, and restarts it when either changed.
func (p *Proxy) configure(ctx context.Context, clusterID, machineID string) error {
	config, err := json.MarshalIndent(bootstrap(clusterID, machineID), "", "  ")
	if err != nil {
		return err
	}
	configChanged, err := p.replace(path.Join(secretsDir, clusterID, configFile), config, 0o640)
	if err != nil {
		return err
	}
	unitChanged, err := p.replace(path.Join(unitDir, proxyUnit), []byte(unit(clusterID)), 0o644)
	if err != nil {
		return err
	}
	if !configChanged && !unitChanged {
		return nil
	}
	if err := p.run(ctx, "systemctl", "daemon-reload"); err != nil {
		return err
	}
	// Stops the old one, if any; start brings the new one up.
	return p.run(ctx, "systemctl", "stop", proxyUnit)
}

func (p *Proxy) start(ctx context.Context) error {
	if p.relay == nil {
		if err := p.ownDir(ctx, runtimeDir); err != nil {
			return err
		}
		relay, err := serveRoutes(p.path(path.Join(runtimeDir, routesFile)), p.Routes)
		if err != nil {
			return err
		}
		p.relay = relay
	}
	return p.run(ctx, "systemctl", "start", proxyUnit)
}

func (p *Proxy) stopRelay() {
	if p.relay != nil {
		p.relay.Stop()
		p.relay = nil
	}
}

// ownDir makes a directory only root writes and only Envoy also reads. The setgid bit gives new files Envoy's group.
func (p *Proxy) ownDir(ctx context.Context, dir string) error {
	return p.run(ctx, "install", "-d", "-o", "root", "-g", proxyUser, "-m", "2750", p.path(dir))
}

// bootstrap points Envoy at the agent's route socket. It holds no credential: the agent adds the node's token.
func bootstrap(clusterID, machineID string) map[string]any {
	ads := map[string]any{"ads": map[string]any{}, "resource_api_version": "V3"}
	const routes = "brimble-routes"
	return map[string]any{
		"node": map[string]any{"id": "node/" + clusterID + "/" + machineID, "cluster": "brimble-load-balancer"},
		"dynamic_resources": map[string]any{
			"cds_config": ads, "lds_config": ads,
			"ads_config": map[string]any{
				"api_type": "GRPC", "transport_api_version": "V3",
				"grpc_services": []any{map[string]any{"envoy_grpc": map[string]any{"cluster_name": routes}}},
			},
		},
		"static_resources": map[string]any{"clusters": []any{map[string]any{
			"name": routes, "type": "STATIC", "connect_timeout": "5s",
			"load_assignment": map[string]any{"cluster_name": routes, "endpoints": []any{map[string]any{"lb_endpoints": []any{map[string]any{
				"endpoint": map[string]any{"address": map[string]any{"pipe": map[string]any{"path": path.Join(runtimeDir, routesFile)}}},
			}}}}},
			"typed_extension_protocol_options": map[string]any{"envoy.extensions.upstreams.http.v3.HttpProtocolOptions": map[string]any{
				"@type":                "type.googleapis.com/envoy.extensions.upstreams.http.v3.HttpProtocolOptions",
				"explicit_http_config": map[string]any{"http2_protocol_options": map[string]any{}},
			}},
		}}},
	}
}

// unit runs Envoy without root or any capability, and without sight of the machine's tokens and keys in /etc/brimble.
// The agent starts it, so it isn't enabled at boot: without the agent it would have no routes.
func unit(clusterID string) string {
	dir := path.Join(secretsDir, clusterID)
	return strings.Join([]string{
		"[Unit]",
		"Description=Brimble load balancer listener",
		"After=network-online.target",
		"StartLimitIntervalSec=0",
		"[Service]",
		"Type=exec",
		"User=" + proxyUser,
		"Group=" + proxyUser,
		"ExecStart=" + ProxyBinary + " --config-path " + path.Join(dir, configFile) + " --disable-hot-restart --concurrency 2 --log-level warning",
		"Restart=always",
		"RestartSec=2",
		"LimitNOFILE=65536",
		"MemoryHigh=384M",
		"MemoryMax=512M",
		"TemporaryFileSystem=/etc/brimble:ro",
		"BindReadOnlyPaths=" + dir,
		"CapabilityBoundingSet=",
		"NoNewPrivileges=true",
		"PrivateTmp=true",
		"PrivateDevices=true",
		"ProtectHome=true",
		"ProtectSystem=strict",
		"ProtectKernelTunables=true",
		"ProtectKernelModules=true",
		"ProtectControlGroups=true",
		"RestrictAddressFamilies=AF_UNIX AF_INET AF_INET6 AF_NETLINK",
		"RestrictNamespaces=true",
		"LockPersonality=true",
		"",
	}, "\n")
}

func inline(text string) map[string]any { return map[string]any{"inline_string": text} }

func (p *Proxy) writeSecret(file string, secret map[string]any) error {
	secret["@type"] = "type.googleapis.com/envoy.extensions.transport_sockets.tls.v3.Secret"
	data, err := json.Marshal(map[string]any{"resources": []any{secret}})
	if err != nil {
		return err
	}
	_, err = p.replace(file, data, 0o640)
	return err
}

// replace writes a file in one step and reports whether its content changed. Envoy reloads a certificate when a new
// file is moved into place.
func (p *Proxy) replace(file string, data []byte, mode os.FileMode) (bool, error) {
	file = p.path(file)
	if current, err := os.ReadFile(file); err == nil && string(current) == string(data) {
		return false, nil
	}
	temp, err := os.CreateTemp(filepath.Dir(file), ".new-*") // made with mode 0600
	if err != nil {
		return false, err
	}
	defer func() { _ = os.Remove(temp.Name()) }()
	_, err = temp.Write(data)
	if err == nil {
		err = temp.Sync()
	}
	if closeErr := temp.Close(); err == nil {
		err = closeErr
	}
	if err == nil {
		err = os.Chmod(temp.Name(), mode)
	}
	if err == nil {
		err = os.Rename(temp.Name(), file)
	}
	return err == nil, err
}

func (p *Proxy) run(ctx context.Context, name string, args ...string) error {
	_, err := p.Commands.Run(ctx, nil, name, args...)
	return err
}

func (p *Proxy) path(file string) string { return p.Root + file }
