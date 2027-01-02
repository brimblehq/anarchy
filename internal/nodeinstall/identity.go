package nodeinstall

import (
	"encoding/json"
	"errors"
	"strings"

	"github.com/brimblehq/anarchy/internal/nodepb"
)

const MachineIdentityPath = "/var/lib/rancher/brimble/machine-identity.json"

func (i Installer) installMachineIdentity(plan *nodepb.InstallPlan) error {
	if !plan.GetStorage().GetProviderIdentity() {
		return nil
	}
	scheme, id, ok := strings.Cut(plan.GetProviderId(), "://")
	if !ok || scheme == "" || id == "" {
		return errors.New("managed storage requires a machine identity")
	}
	data, err := json.Marshal(map[string]any{"v1": map[string]string{"instance_id": id}})
	if err != nil {
		return err
	}
	_, err = i.Files.Write(MachineIdentityPath, data, 0o644)
	return err
}
