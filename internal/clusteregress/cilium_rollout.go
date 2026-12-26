package clusteregress

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/brimblehq/anarchy/internal/nodecomponents"
)

func ciliumConfigRevision(data []byte, apps bool) (string, error) {
	var config struct {
		Metadata struct {
			ResourceVersion string `json:"resourceVersion"`
		} `json:"metadata"`
		Data map[string]string `json:"data"`
	}
	if json.Unmarshal(data, &config) != nil || config.Metadata.ResourceVersion == "" {
		return "", errors.New("invalid installed Cilium ConfigMap")
	}
	if config.Data["enable-host-legacy-routing"] != "true" {
		return "", nil
	}
	if apps &&
		(config.Data["enable-egress-gateway"] != "true" || config.Data["enable-bpf-masquerade"] != "true" || config.Data["enable-cilium-endpoint-slice"] == "true") {
		return "", nil
	}
	return config.Metadata.ResourceVersion, nil
}

// HelmChart updates are asynchronous. Do not restart Cilium against its old
// ConfigMap and mistake Ready old pods for the newly requested configuration.
func waitCiliumConfig(ctx context.Context, k nodecomponents.Kubectl, apps bool) (string, error) {
	for {
		data, err := k.Run(ctx, nil, "-n", "kube-system", "get", "configmap", "cilium-config", "-o", "json")
		if err != nil {
			return "", err
		}
		revision, err := ciliumConfigRevision(data, apps)
		if err != nil || revision != "" {
			return revision, err
		}
		timer := time.NewTimer(time.Second)
		select {
		case <-ctx.Done():
			timer.Stop()
			return "", ctx.Err()
		case <-timer.C:
		}
	}
}
