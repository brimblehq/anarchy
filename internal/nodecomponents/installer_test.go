package nodecomponents

import (
	"context"
	"github.com/brimblehq/anarchy/internal/nodepb"
	"testing"
)

type nodeInstallerRecorder struct {
	calls  int
	health *nodepb.Health
}

func (r *nodeInstallerRecorder) Install(context.Context, *nodepb.InstallPlan) (*nodepb.Health, error) {
	r.calls++
	return r.health, nil
}
func (r *nodeInstallerRecorder) Health(context.Context) (*nodepb.Health, error) { return r.health, nil }
func TestWorkerExecutesInstallAndReportsHealth(t *testing.T) {
	p := &nodepb.InstallPlan{Phase: "install", AssignmentId: "install-1", K3SVersion: "v1.36.1+k3s1"}
	server := &agentSimulator{assignment: &nodepb.Assignment{Action: nodepb.Assignment_RUN, Plan: p}}
	installer := &nodeInstallerRecorder{health: &nodepb.Health{Ready: true, K3SVersion: p.K3SVersion}}
	w := Worker{Agent: rpcClient(t, server), Components: Manager{Kubectl: newKubernetesSimulator(t)}, NodeInstaller: installer, Once: true}
	if err := w.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	server.mu.Lock()
	defer server.mu.Unlock()
	last := server.reports[len(server.reports)-1]
	if installer.calls != 1 || last.Status != "succeeded" || !last.GetHealth().GetReady() {
		t.Fatalf("install not reported: %+v", last)
	}
}
