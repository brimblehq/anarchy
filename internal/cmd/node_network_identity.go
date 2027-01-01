package cmd

import (
	"fmt"

	"github.com/brimblehq/anarchy/internal/nodenetwork"
)

type wireGuardIdentity struct {
	PublicKey string
	Endpoint  string
}

func networkIdentity(network nodenetwork.Manager, bringYourOwn bool, endpoint string) (wireGuardIdentity, error) {
	if !bringYourOwn && endpoint != "" {
		return wireGuardIdentity{}, fmt.Errorf("--wireguard-endpoint is only for --bring-your-own; Core supplies managed machines' public IPs")
	}
	key, err := network.Key()
	if err != nil {
		return wireGuardIdentity{}, fmt.Errorf("prepare the machine's WireGuard key: %w", err)
	}
	if bringYourOwn && endpoint == "" {
		endpoint, err = nodenetwork.DefaultEndpoint()
		if err != nil {
			return wireGuardIdentity{}, err
		}
	}
	return wireGuardIdentity{PublicKey: key, Endpoint: endpoint}, nil
}
