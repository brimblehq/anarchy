package nodeinstall

import (
	"encoding/json"
	"errors"
	"os"

	"github.com/brimblehq/anarchy/internal/nodepb"
)

// RegistriesPath tells k3s's containerd where else to look for images. k3s reads it only when it starts.
const RegistriesPath = "/etc/rancher/k3s/registries.yaml"

// mirroredRegistries hold the images Brimble pins, and must match the list of Heracle's release-catalog mirror. Docker
// Hub is left out: most customer images come from there, and each of their pulls would ask the mirror first.
var mirroredRegistries = []string{"registry.k8s.io", "quay.io", "ghcr.io"}

type registryMirror struct {
	Endpoint []string `json:"endpoint"`
}

type registriesConfig struct {
	Mirrors map[string]registryMirror `json:"mirrors"`
}

// writeRegistries points containerd at the region's copy of the images and reports whether the file changed. An image
// that isn't there is pulled from its own registry. On bring-your-own servers the file belongs to the customer.
func (i Installer) writeRegistries(plan *nodepb.InstallPlan) (bool, error) {
	if plan.GetBringYourOwn() {
		return false, nil
	}
	if plan.GetDownloadMirror() == "" {
		err := os.Remove(i.Files.Path(RegistriesPath))
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return err == nil, err
	}
	config := registriesConfig{Mirrors: map[string]registryMirror{}}
	for _, registry := range mirroredRegistries {
		config.Mirrors[registry] = registryMirror{Endpoint: []string{plan.GetDownloadMirror() + "/v2"}}
	}
	// JSON is valid YAML.
	encoded, err := json.MarshalIndent(config, "", "  ")
	if err != nil {
		return false, err
	}
	return i.Files.Write(RegistriesPath, encoded, 0o600)
}
