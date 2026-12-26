package noderecovery

import (
	"context"
	"github.com/brimblehq/anarchy/internal/nodestorage"
	pb "github.com/brimblehq/anarchy/internal/recoveryagentpb"
)

type recoveryKubectl struct{ host LocalHost }

func (k recoveryKubectl) Run(ctx context.Context, input []byte, args ...string) ([]byte, error) {
	return k.host.Commands.Run(ctx, input, "/usr/local/bin/k3s", append([]string{"kubectl", "--kubeconfig=/etc/rancher/k3s/k3s.yaml"}, args...)...)
}
func (h LocalHost) RefreshStorage(ctx context.Context, in *pb.RecoveryInput) (Facts, error) {
	facts, err := h.Inspect(ctx, in, true)
	if err != nil {
		return facts, err
	}
	plan := in.GetStoragePlan()
	if in.GetInstall().GetRole() == "agent" || plan == nil || plan.GetPhase() != "components" || plan.GetClusterId() != in.GetInstall().GetClusterId() ||
		plan.GetStorage() == nil ||
		!plan.GetManagedStorage() {
		return facts, ErrUnsafe
	}
	if err = (nodestorage.Manager{Kubectl: recoveryKubectl{host: h}}).Stage(ctx, plan); err != nil {
		return facts, err
	}
	facts.StorageStaged = true
	return facts, nil
}
