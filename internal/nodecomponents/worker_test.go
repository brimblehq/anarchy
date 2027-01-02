package nodecomponents

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/brimblehq/anarchy/internal/nodeaddons"
	"github.com/brimblehq/anarchy/internal/nodepb"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/proto"
)

type agentSimulator struct {
	nodepb.UnimplementedNodeAgentServer
	mu               sync.Mutex
	assignment       *nodepb.Assignment
	reports          []*nodepb.ReportRequest
	rejectAfterClaim bool
}

func (a *agentSimulator) GetAssignment(context.Context, *nodepb.GetAssignmentRequest) (*nodepb.Assignment, error) {
	return a.assignment, nil
}
func (a *agentSimulator) Report(_ context.Context, request *nodepb.ReportRequest) (*nodepb.ReportResponse, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.reports = append(a.reports, proto.Clone(request).(*nodepb.ReportRequest))
	return &nodepb.ReportResponse{Accepted: !a.rejectAfterClaim || len(a.reports) == 1}, nil
}
func rpcClient(t *testing.T, server *agentSimulator) nodepb.NodeAgentClient {
	t.Helper()
	listener := bufconn.Listen(1024 * 1024)
	rpc := grpc.NewServer()
	nodepb.RegisterNodeAgentServer(rpc, server)
	go func() { _ = rpc.Serve(listener) }()
	connection, err := grpc.NewClient(
		"passthrough:///memory",
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) { return listener.Dial() }),
	)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = connection.Close(); rpc.Stop(); _ = listener.Close() })
	return nodepb.NewNodeAgentClient(connection)
}

type emptyCluster struct{}

func (emptyCluster) Run(context.Context, []byte, ...string) ([]byte, error) {
	return []byte(`{"items":[]}`), nil
}

func TestWorkerFinishesAnAddonRemoval(t *testing.T) {
	for name, change := range map[string]func(*nodepb.InstallPlan){
		"chart add-on": func(p *nodepb.InstallPlan) {
			p.RemoveComponents = []string{"headlamp-chart", "headlamp"}
			p.ChartAddons = []*nodepb.ChartAddon{{
				Name: "headlamp", Component: "headlamp-chart", ChartName: "headlamp", Values: "{}",
				Deployments: []*nodepb.AddonDeployment{{Name: "headlamp", Component: "headlamp"}},
			}}
		},
		"built-in add-on": func(p *nodepb.InstallPlan) { p.RemoveComponents = nodeaddons.Groups[nodeaddons.Ingress] },
	} {
		t.Run(name, func(t *testing.T) {
			plan := dnsPlan()
			plan.ClusterId = "test"
			change(plan)
			server := &agentSimulator{assignment: &nodepb.Assignment{Action: nodepb.Assignment_RUN, Plan: plan}}
			worker := Worker{Agent: rpcClient(t, server), Once: true, Components: RuntimeComponents{
				DNS: Manager{Kubectl: newKubernetesSimulator(t)}, Addons: nodeaddons.Manager{Kubectl: emptyCluster{}},
			}}
			if err := worker.Run(context.Background()); err != nil {
				t.Fatal(err)
			}
			server.mu.Lock()
			defer server.mu.Unlock()
			if last := server.reports[len(server.reports)-1]; last.GetStatus() != "succeeded" {
				t.Fatalf("removal never finishes: %+v", last)
			}
		})
	}
}

func TestWorkerReportsResultsOverGRPC(t *testing.T) {
	server := &agentSimulator{assignment: &nodepb.Assignment{Action: nodepb.Assignment_RUN, Plan: dnsPlan()}}
	k := newKubernetesSimulator(t)
	worker := Worker{Agent: rpcClient(t, server), Components: Manager{Kubectl: k}, Once: true}
	if err := worker.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	server.mu.Lock()
	defer server.mu.Unlock()
	last := server.reports[len(server.reports)-1]
	if last.GetAssignmentId() != dnsPlan().AssignmentId || last.GetStatus() != "succeeded" || !allReady(dnsPlan(), last.GetComponents()) {
		t.Fatalf("result lost over gRPC: %+v", last)
	}
}

func TestWorkerReportsPartialBatchAsFailure(t *testing.T) {
	plan := dnsPlan()
	plan.Components = append(plan.Components, &nodepb.Component{Name: "another-component", Version: "2"})
	server := &agentSimulator{assignment: &nodepb.Assignment{Action: nodepb.Assignment_RUN, Plan: plan}}
	worker := Worker{Agent: rpcClient(t, server), Components: Manager{Kubectl: newKubernetesSimulator(t)}, Once: true}
	if err := worker.Run(context.Background()); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("partial batch: %v", err)
	}
	server.mu.Lock()
	defer server.mu.Unlock()
	last := server.reports[len(server.reports)-1]
	if last.GetStatus() != "failed" || !last.GetComponents()[0].GetReady() || last.GetComponents()[1].GetReady() {
		t.Fatalf("partial batch marked done: %+v", last)
	}
}

func TestRestartedObserverReportsDeletionWithoutApplying(t *testing.T) {
	server := &agentSimulator{assignment: &nodepb.Assignment{Action: nodepb.Assignment_WAIT, Plan: dnsPlan()}}
	k := newKubernetesSimulator(t)
	k.resources = k.resources[1:]
	worker := Worker{Agent: rpcClient(t, server), Components: Manager{Kubectl: k}, Once: true}
	if err := worker.Run(context.Background()); err == nil {
		t.Fatal("missing managed resource reported ready")
	}
	server.mu.Lock()
	defer server.mu.Unlock()
	last := server.reports[len(server.reports)-1]
	if last.GetStatus() != "failed" || !strings.Contains(last.GetComponents()[0].GetDetail(), "ServiceAccount") || len(k.applied) > 0 {
		t.Fatalf("deletion not observed: %+v", last)
	}
}

type blockedInstaller struct{ canceled bool }

func (b *blockedInstaller) Apply(ctx context.Context, _ *nodepb.InstallPlan) ([]*nodepb.ComponentStatus, error) {
	<-ctx.Done()
	b.canceled = true
	return nil, ctx.Err()
}
func (*blockedInstaller) Observe(context.Context, *nodepb.InstallPlan) ([]*nodepb.ComponentStatus, error) {
	return nil, nil
}

func TestAssignmentLossCancelsInstaller(t *testing.T) {
	server := &agentSimulator{assignment: &nodepb.Assignment{Action: nodepb.Assignment_RUN, Plan: dnsPlan()}, rejectAfterClaim: true}
	installer := &blockedInstaller{}
	worker := Worker{Agent: rpcClient(t, server), Components: installer, Once: true, Heartbeat: time.Millisecond, InstallTimeout: time.Second}
	if err := worker.Run(context.Background()); err == nil || !installer.canceled {
		t.Fatalf("stale work kept running: %v", err)
	}
}

func TestTokenFileAndTransportValidation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "node-token")
	secret := strings.Repeat("x", 32)
	if err := os.WriteFile(path, []byte(secret+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if token, err := ReadToken(path); err != nil || token != secret {
		t.Fatalf("token read: %v", err)
	}
	if err := os.WriteFile(path, []byte("bad "+secret), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadToken(path); err == nil || strings.Contains(err.Error(), secret) {
		t.Fatal("invalid token accepted or leaked")
	}
	if _, err := Connect("http://insecure", secret, ""); err == nil {
		t.Fatal("invalid TLS endpoint accepted")
	}
}
