package nodeinstall

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/brimblehq/anarchy/internal/nodenetguard"
	"github.com/brimblehq/anarchy/internal/nodepb"
	"google.golang.org/grpc"
)

func archiveBytes(t *testing.T, entries map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gzipWriter := gzip.NewWriter(&buf)
	writer := tar.NewWriter(gzipWriter)
	for name, data := range entries {
		if err := writer.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(data)), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		if _, err := writer.Write([]byte(data)); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gzipWriter.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

type runnerSimulator struct {
	calls                                   []string
	notReady, unhealthy, learner, oldCilium bool
}

func (r *runnerSimulator) Run(_ context.Context, _ []byte, name string, args ...string) ([]byte, error) {
	key := filepath.Base(name) + " " + strings.Join(args, " ")
	r.calls = append(r.calls, key)
	ready := "True"
	if r.notReady {
		ready = "False"
	}
	node := fmt.Sprintf(
		`{"metadata":{"name":"node-1"},"status":{"conditions":[{"type":"Ready","status":%q}],"addresses":[{"type":"InternalIP","address":"10.0.0.1"}]}}`,
		ready,
	)
	switch {
	case strings.Contains(key, "--version"):
		return []byte("k3s version v1.36.1+k3s1"), nil
	case strings.Contains(key, "get node node-1"):
		return []byte(node), nil
	case strings.Contains(key, "get nodes"):
		return []byte(`{"items":[` + node + `]}`), nil
	case strings.Contains(key, "member list"):
		return fmt.Appendf(
			nil,
			`{"members":[{"ID":18446744073709551610,"name":"node-1-random-suffix","clientURLs":["https://10.0.0.1:2379"],"isLearner":%t}]}`,
			r.learner,
		), nil
	case strings.Contains(key, "endpoint health"):
		data := fmt.Appendf(nil, `[{"endpoint":"https://10.0.0.1:2379","health":%t}]`, !r.unhealthy)
		if r.unhealthy {
			return data, errors.New("endpoint unhealthy")
		}
		return data, nil
	case strings.Contains(key, "get daemonsets"):
		generation := 1
		if r.oldCilium {
			generation = 0
		}
		return fmt.Appendf(
			nil,
			`{"items":[{"metadata":{"generation":1,"labels":{"helm.sh/chart":"cilium-1.20.5"}},"status":{"observedGeneration":%d,"desiredNumberScheduled":1,"updatedNumberScheduled":1,"numberReady":1}}]}`,
			generation,
		), nil
	case strings.Contains(key, "get deployments"):
		return []byte(
			`{"items":[{"metadata":{"generation":1,"labels":{"helm.sh/chart":"cilium-1.20.5"}},"status":{"observedGeneration":1,"availableReplicas":1}}]}`,
		), nil
	case strings.HasPrefix(key, "systemctl "), strings.HasPrefix(key, "ps "):
		return nil, nil
	}
	return nil, fmt.Errorf("unexpected command %s", key)
}
func installerFixture(t *testing.T) (Installer, *nodepb.InstallPlan, *runnerSimulator, *probeSimulator) {
	t.Helper()
	data := map[string][]byte{
		"/binary": []byte("test binary"),
		"/images": []byte("test images"),
		"/etcd":   archiveBytes(t, map[string]string{"etcd/etcdctl": "ctl", "etcd/etcdutl": "utl"}),
		"/cilium": archiveBytes(t, map[string]string{"cilium/Chart.yaml": "name: cilium\nversion: 1.20.5\n"}),
	}
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		value, ok := data[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(value)
	}))
	t.Cleanup(server.Close)
	artifact := func(path string) *nodepb.Artifact {
		return &nodepb.Artifact{Url: server.URL + path, Sha256: fmt.Sprintf("%x", sha256.Sum256(data[path]))}
	}
	plan := &nodepb.InstallPlan{
		Phase:                 "install",
		AssignmentId:          "a-1",
		ClusterId:             "c-1",
		NodeName:              "node-1",
		NodeIp:                "10.0.0.1",
		Role:                  "server-init",
		K3SVersion:            "v1.36.1+k3s1",
		KubernetesVersion:     "1.36.1",
		JoinToken:             strings.Repeat("a", 64),
		Labels:                map[string]string{"brimble.app/role": "server", "brimble.app/cluster": "c-1"},
		K3SBinary:             artifact("/binary"),
		K3SAirgapImages:       artifact("/images"),
		EtcdArchive:           artifact("/etcd"),
		CiliumChart:           artifact("/cilium"),
		CiliumVersion:         "1.20.5",
		ControlPlanes:         3,
		ProviderId:            "test://machine-1",
		DedicatedControlPlane: true,
	}
	runner := &runnerSimulator{}
	host := healthyProbe()
	installer := Installer{
		Files:    Files{Root: t.TempDir()},
		Probe:    host,
		Commands: runner,
		Fetcher:  Fetcher{Client: server.Client(), RetryDelay: time.Millisecond},
		Options:  checkOptions(),
		Poll:     time.Millisecond,
		// There is no real gate behind the simulated systemctl.
		GateServing: func(context.Context, []byte) error { return nil },
	}
	if _, err := installer.Files.Write("/var/lib/rancher/k3s/server/tls/server-ca.crt", []byte("CA fixture"), 0o600); err != nil {
		t.Fatal(err)
	}
	return installer, plan, runner, host
}

func TestInstallerRerunUsesCacheAndDoesNotRestart(t *testing.T) {
	i, p, r, host := installerFixture(t)
	health, err := i.Install(context.Background(), p)
	if err != nil || !health.GetReady() {
		t.Fatalf("install: %+v %v", health, err)
	}
	for _, path := range []string{IntentPath, "/etc/systemd/system/k3s.service", BinaryPath} {
		data, err := os.ReadFile(i.Files.Path(path))
		if err != nil {
			t.Fatal(err)
		}
		host.files[path] = string(data)
	}
	r.calls = nil
	i.Fetcher.Client = &http.Client{Transport: rejectTransport{}}
	if _, err := i.Install(context.Background(), p); err != nil {
		t.Fatal(err)
	}
	for _, call := range r.calls {
		if strings.Contains(call, "restart") {
			t.Fatalf("unchanged rerun restarted k3s: %v", r.calls)
		}
	}
	p.NodeIp = "10.0.0.2"
	r.calls = nil
	if _, err := i.Install(context.Background(), p); err == nil || !strings.Contains(err.Error(), "UNIMPLEMENTED") {
		t.Fatalf("identity change: %v", err)
	}
	if len(r.calls) > 0 {
		t.Fatal("changed configuration reached system commands")
	}
}

type rejectTransport struct{}

func (rejectTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, errors.New("network forbidden")
}

func TestInstallerChecksBeforeMutationAndRejectsBadArtifact(t *testing.T) {
	for _, failure := range []string{"preflight", "hash", "role"} {
		t.Run(failure, func(t *testing.T) {
			i, p, r, host := installerFixture(t)
			switch failure {
			case "preflight":
				host.uid = 1000
			case "hash":
				p.K3SBinary.Sha256 = strings.Repeat("0", 64)
			case "role":
				p.Role = "agent"
			}
			if _, err := i.Install(context.Background(), p); err == nil {
				t.Fatal("invalid installation accepted")
			}
			if _, err := os.Stat(i.Files.Path(BinaryPath)); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("binary was written")
			}
			if len(r.calls) != 0 {
				t.Fatal("system commands before verification")
			}
			if failure != "hash" {
				if _, err := os.Stat(i.Files.Path(IntentPath)); !errors.Is(err, os.ErrNotExist) {
					t.Fatal("failed preflight wrote intent")
				}
			}
		})
	}
}

func TestEveryServerWritesNetworkGuardrails(t *testing.T) {
	for _, role := range []string{"server-init", "server-join"} {
		t.Run(role, func(t *testing.T) {
			i, p, _, _ := installerFixture(t)
			p.Role = role
			if role == "server-join" {
				p.JoinUrl = "https://10.0.0.2:6443"
				p.CiliumChart = nil
			}
			if _, err := i.Install(context.Background(), p); err != nil {
				t.Fatal(err)
			}
			got, err := os.ReadFile(i.Files.Path(nodenetguard.ManifestPath))
			if err != nil {
				t.Fatalf("%s did not write the network rules: %v", role, err)
			}
			want, _ := nodenetguard.Manifest()
			if !bytes.Equal(got, want) {
				t.Fatal("network rules file differs from the rendered rules")
			}
		})
	}
}

func TestInstallerWorkerOmitsServerFiles(t *testing.T) {
	i, p, _, _ := installerFixture(t)
	p.Role = "agent"
	p.Labels["brimble.app/role"] = "worker"
	p.JoinUrl = "https://10.0.0.2:6443"
	p.EtcdArchive = nil
	p.CiliumChart = nil
	i.Options.Role = Worker
	if _, err := i.Install(context.Background(), p); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/usr/local/bin/brimble-etcdctl", "/etc/systemd/system/k3s.service", "/var/lib/rancher/k3s/server/audit-policy.yaml", nodenetguard.ManifestPath} {
		if _, err := os.Stat(i.Files.Path(path)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("worker installed %s", path)
		}
	}
	data, err := os.ReadFile(i.Files.Path(ConfigPath))
	if err != nil {
		t.Fatal(err)
	}
	var config map[string]any
	if err = json.Unmarshal(data, &config); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"cluster-init", "secrets-encryption", "disable", "node-taint"} {
		if _, exists := config[key]; exists {
			t.Fatalf("worker has server setting %s", key)
		}
	}
}

func TestHealthMapsEtcdNamesWithoutLosingLargeMemberIDs(t *testing.T) {
	i, p, r, _ := installerFixture(t)
	if _, err := i.Install(context.Background(), p); err != nil {
		t.Fatal(err)
	}
	health, err := i.Health(context.Background())
	if err != nil || len(health.GetEtcdMembers()) != 1 || health.EtcdMembers[0].Name != "node-1" || !health.EtcdMembers[0].Healthy {
		t.Fatalf("health: %+v %v", health, err)
	}
	r.unhealthy = true
	health, err = i.Health(context.Background())
	if err != nil || health.EtcdMembers[0].Healthy {
		t.Fatal("unhealthy member accepted")
	}
	r.notReady = true
	health, _ = i.Health(context.Background())
	if health.GetReady() {
		t.Fatal("NotReady node accepted")
	}
}

type peerReport struct {
	peers    []*nodepb.WireGuardPeerStatus
	err      error
	drops    []*nodepb.PeerRuleDrops
	dropsErr error
}

func (p peerReport) PeerRuleDrops(context.Context) ([]*nodepb.PeerRuleDrops, error) {
	return p.drops, p.dropsErr
}

func (p peerReport) PeerStatus(context.Context) ([]*nodepb.WireGuardPeerStatus, error) {
	return p.peers, p.err
}

// A node that can't read WireGuard says so, which is different from having no peers, and the rest still goes out.
func TestHealthReportsUnreadableWireGuardAsUnknown(t *testing.T) {
	i, p, _, _ := installerFixture(t)
	if _, err := i.Install(context.Background(), p); err != nil {
		t.Fatal(err)
	}
	seen := []*nodepb.WireGuardPeerStatus{{PublicKey: "peer", LatestHandshake: 1764676800, Endpoint: "198.51.100.7:40001"}}
	i.Peers = peerReport{peers: seen}
	health, err := i.Health(context.Background())
	if err != nil || health.GetWireguardPeersUnknown() || len(health.GetWireguardPeers()) != 1 || health.GetWireguardPeers()[0].GetEndpoint() != "198.51.100.7:40001" {
		t.Fatalf("health: %+v %v", health.GetWireguardPeers(), err)
	}
	i.Peers = peerReport{}
	health, err = i.Health(context.Background())
	if err != nil || health.GetWireguardPeersUnknown() {
		t.Fatalf("a node without peers was reported as unreadable: %v", err)
	}
	i.Peers = peerReport{err: errors.New("Unable to access interface: No such device")}
	health, err = i.Health(context.Background())
	if err != nil || !health.GetWireguardPeersUnknown() || len(health.GetWireguardPeers()) != 0 || len(health.GetEtcdMembers()) != 1 {
		t.Fatalf("an unreadable WireGuard spoiled the rest of the report: %+v %v", health, err)
	}
}

// Unreadable drop counters are reported as unknown, not as a quiet node, and don't spoil the rest of the report.
func TestHealthReportsUnreadableDropCountersAsUnknown(t *testing.T) {
	i, p, _, _ := installerFixture(t)
	if _, err := i.Install(context.Background(), p); err != nil {
		t.Fatal(err)
	}
	i.Peers = peerReport{drops: []*nodepb.PeerRuleDrops{{Source: "100.96.255.240", Packets: 3}}}
	health, err := i.Health(context.Background())
	if err != nil || health.GetPeerRuleDropsUnknown() || len(health.GetPeerRuleDrops()) != 1 {
		t.Fatalf("readable counters: unknown %v, drops %v, %v", health.GetPeerRuleDropsUnknown(), health.GetPeerRuleDrops(), err)
	}
	i.Peers = peerReport{dropsErr: errors.New("iptables-save: not found")}
	health, err = i.Health(context.Background())
	if err != nil || !health.GetPeerRuleDropsUnknown() || len(health.GetPeerRuleDrops()) != 0 || len(health.GetEtcdMembers()) != 1 {
		t.Fatalf("unreadable counters: unknown %v, drops %v, %v", health.GetPeerRuleDropsUnknown(), health.GetPeerRuleDrops(), err)
	}
}

func TestInstallerWaitsForVoterAndCurrentCilium(t *testing.T) {
	for _, mode := range []string{"learner", "cilium"} {
		t.Run(mode, func(t *testing.T) {
			i, p, r, _ := installerFixture(t)
			if mode == "learner" {
				r.learner = true
			} else {
				r.oldCilium = true
			}
			ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
			defer cancel()
			if _, err := i.Install(ctx, p); !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("unready installation completed: %v", err)
			}
		})
	}
}

type registrationRecorder struct {
	request  *nodepb.RegisterRequest
	warnings []string
}

func (r *registrationRecorder) Register(_ context.Context, p *nodepb.RegisterRequest, _ ...grpc.CallOption) (*nodepb.RegisterResponse, error) {
	r.request = p
	return &nodepb.RegisterResponse{Warnings: r.warnings}, nil
}
func TestRegisterReportsFailedPreflight(t *testing.T) {
	host := healthyProbe()
	host.arch = "riscv64"
	host.commands["hostname"] = "invalid_name"
	r := &registrationRecorder{}
	_, err := Register(context.Background(), r, host, checkOptions(), "test", nil)
	if err == nil || r.request == nil || r.request.Preflight.Passed || r.request.Arch != "riscv64" || len(r.request.Preflight.Failures) < 2 {
		t.Fatalf("failed preflight not reported: %+v %v", r.request, err)
	}
}

func TestRegisterSendsTheWireGuardPublicKeyAndEndpoint(t *testing.T) {
	r := &registrationRecorder{}
	options := checkOptions()
	options.WireGuardPublicKey, options.WireGuardEndpoint = "cHVibGljLWtleS1ub3Qtc2VjcmV0LTMyLWJ5dGVzISE=", "203.0.113.7:51820"
	r.warnings = []string{"the endpoint is private"}
	warnings, err := Register(context.Background(), r, healthyProbe(), options, "test", nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(warnings) != 1 || warnings[0] != "the endpoint is private" {
		t.Fatalf("the cluster service's warnings were lost: %q", warnings)
	}
	if r.request.GetWireguardPublicKey() != options.WireGuardPublicKey || r.request.GetWireguardEndpoint() != options.WireGuardEndpoint {
		t.Fatalf("registration sent %q %q", r.request.GetWireguardPublicKey(), r.request.GetWireguardEndpoint())
	}
}

func TestManagedRegisterLeavesEndpointForCoreToSupply(t *testing.T) {
	r := &registrationRecorder{}
	options := checkOptions()
	options.WireGuardPublicKey = "cHVibGljLWtleS1ub3Qtc2VjcmV0LTMyLWJ5dGVzISE="
	if _, err := Register(context.Background(), r, healthyProbe(), options, "test", nil); err != nil {
		t.Fatal(err)
	}
	if r.request.GetWireguardPublicKey() != options.WireGuardPublicKey || r.request.GetWireguardEndpoint() != "" {
		t.Fatalf("managed registration sent %q %q", r.request.GetWireguardPublicKey(), r.request.GetWireguardEndpoint())
	}
}

func TestChartRejectsWrongVersion(t *testing.T) {
	data := archiveBytes(t, map[string]string{"cilium/Chart.yaml": "name: cilium\nversion: 99\n"})
	if err := checkChart(data, "cilium", "1.20.5"); err == nil {
		t.Fatal("wrong chart version accepted")
	}
}

// Heracle also detaches a worker whose install failed before it wrote the k3s service.
func TestDetachWorkerThatWasNeverInstalled(t *testing.T) {
	const show = "systemctl show k3s-agent.service --property=LoadState --property=ActiveState"
	const absent = "LoadState=not-found\nActiveState=inactive\n"
	for _, tc := range []struct {
		name   string
		change func(*probeSimulator)
		want   bool
	}{
		{"nothing installed", func(*probeSimulator) {}, true},
		{"wrong hostname", func(p *probeSimulator) { p.commands["hostname"] = "renamed" }, true},
		{"service from another directory", func(p *probeSimulator) { p.commands[show] = "LoadState=loaded\nActiveState=inactive\n" }, false},
		{"still running without its file", func(p *probeSimulator) { p.commands[show] = "LoadState=not-found\nActiveState=active\n" }, false},
		{"systemd does not answer", func(p *probeSimulator) { delete(p.commands, show) }, false},
		{"service without an install record", func(p *probeSimulator) { p.files[unitPath(Worker)] = string(Unit(Worker)) }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, probe := &runnerSimulator{}, healthyProbe()
			probe.commands[show] = absent
			tc.change(probe)
			i := Installer{Options: Options{Role: Worker}, Probe: probe, Commands: r}
			plan := &nodepb.InstallPlan{ClusterId: "c", NodeName: "node-1", Phase: PhaseDetachWorker, Role: "agent", BringYourOwn: true}
			if err := i.DetachWorker(context.Background(), plan); (err == nil) != tc.want || len(r.calls) != 0 {
				t.Fatal(err, r.calls)
			}
		})
	}
}

func TestDetachWorkerOnlyDisablesK3sAgent(t *testing.T) {
	r := &runnerSimulator{}
	probe := healthyProbe()
	data, _ := json.Marshal(InstallRecord{Owner: "brimble-node-installer-v1", Role: Worker, ClusterID: "c", NodeName: "node-1"})
	probe.files[IntentPath] = string(data)
	probe.files[unitPath(Worker)] = string(Unit(Worker))
	i := Installer{Options: Options{Role: Worker}, Probe: probe, Commands: r}
	p := &nodepb.InstallPlan{ClusterId: "c", NodeName: "node-1", Phase: PhaseDetachWorker, Role: "agent", BringYourOwn: true}
	// Twice: the cluster service repeats a detach whose result it never received.
	for range 2 {
		if err := i.DetachWorker(context.Background(), p); err != nil {
			t.Fatal(err)
		}
	}
	p.ClusterId = "different"
	if i.DetachWorker(context.Background(), p) == nil {
		t.Fatal("other cluster accepted")
	}
	p.ClusterId = "c"
	p.BringYourOwn = false
	if i.DetachWorker(context.Background(), p) == nil {
		t.Fatal("managed machine accepted")
	}
	p.BringYourOwn = true
	i.Options.Role = Server
	if i.DetachWorker(context.Background(), p) == nil {
		t.Fatal("server accepted")
	}
	// Stopping k3s leaves its containers running, so they are ended too.
	const stop, list = "systemctl disable --now k3s-agent", "ps -e -o pid=,ppid=,args="
	if !slices.Equal(r.calls, []string{stop, list, stop, list}) {
		t.Fatalf("unexpected commands: %v", r.calls)
	}
}
