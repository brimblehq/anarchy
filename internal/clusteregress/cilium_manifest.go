package clusteregress

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"

	"github.com/brimblehq/anarchy/internal/nodeinstall"
)

// Only the initializing server owns this manifest. Joining servers must not
// create a second HelmChart definition or erase its embedded pinned archive.
func persistCiliumValues(path, values string) error {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var object map[string]any
	if json.Unmarshal(data, &object) != nil {
		return errors.New("invalid managed Cilium manifest")
	}
	metadata, _ := object["metadata"].(map[string]any)
	spec, _ := object["spec"].(map[string]any)
	if object["kind"] != "HelmChart" || metadata["name"] != "brimble-cilium" || spec["version"] != "1.20.5" || spec["chartContent"] == nil {
		return errors.New("refusing to modify an unrecognized Cilium manifest")
	}
	spec["valuesContent"] = values
	data, err = json.Marshal(object)
	if err != nil {
		return err
	}
	_, err = (nodeinstall.Files{Root: filepath.Dir(path)}).Write("/"+filepath.Base(path), data, 0600)
	return err
}
