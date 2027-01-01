package clusteregress

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"slices"
	"time"
)

const ciliumSocket = "/var/run/cilium/cilium.sock"

type ciliumHTTPDoer interface {
	Do(*http.Request) (*http.Response, error)
}

// Read immutable startup options from the running pinned agent, not a desired
// HelmChart/ConfigMap or mutable realized.options. In v1.20.5 the host-routing
// option is nested: daemon/restapi/config.go reflects DaemonConfig fields and
// pkg/option/config.go places it in UnsafeDaemonConfigOption.
// https://github.com/cilium/cilium/blob/v1.20.5/daemon/restapi/config.go
func inspectCiliumRuntime(ctx context.Context, apps, requireTunnel bool) error {
	transport := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{Timeout: 2 * time.Second}).DialContext(ctx, "unix", ciliumSocket)
	}}
	defer transport.CloseIdleConnections()
	client := &http.Client{
		Transport:     transport,
		Timeout:       3 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return errors.New("local Cilium API redirect refused") },
	}
	return checkCiliumRuntime(ctx, client, apps, requireTunnel)
}

func checkCiliumRuntime(ctx context.Context, client ciliumHTTPDoer, apps, requireTunnel bool) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://cilium/v1/config", nil)
	if err != nil {
		return err
	}
	res, err := client.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("reading the Cilium configuration returned HTTP %d", res.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(res.Body, (1<<20)+1))
	if err != nil {
		return err
	}
	if len(data) > 1<<20 {
		return errors.New("the Cilium configuration exceeds 1 MiB")
	}
	var config struct {
		Status struct {
			DatapathMode string                     `json:"datapathMode"`
			Options      map[string]json.RawMessage `json:"daemonConfigurationMap"`
		} `json:"status"`
	}
	if json.Unmarshal(data, &config) != nil {
		return errors.New("invalid running Cilium configuration")
	}
	var unsafe struct {
		HostLegacy *bool `json:"EnableHostLegacyRouting"`
	}
	if json.Unmarshal(config.Status.Options["UnsafeDaemonConfigOption"], &unsafe) != nil || unsafe.HostLegacy == nil || !*unsafe.HostLegacy {
		return errors.New("running Cilium must enable host legacy routing for the egress host-stack path")
	}
	if config.Status.DatapathMode != "veth" {
		return errors.New("egress qualification currently requires the veth datapath")
	}
	expected := map[string]bool{"EnableIPv4": true, "EnableIPv6": false}
	if apps {
		expected["EnableEgressGateway"] = true
		expected["EnableBPFMasquerade"] = true
		expected["EnableCiliumEndpointSlice"] = false
	}
	for option, want := range expected {
		var value *bool
		if json.Unmarshal(config.Status.Options[option], &value) != nil || value == nil || *value != want {
			return fmt.Errorf("running Cilium requires %s=%t", option, want)
		}
	}
	if apps {
		var mode string
		var devices []string
		if json.Unmarshal(config.Status.Options["IdentityAllocationMode"], &mode) != nil || mode != "crd" {
			return errors.New("running Cilium requires CRD identity allocation")
		}
		if requireTunnel && (json.Unmarshal(config.Status.Options["Devices"], &devices) != nil || !slices.Contains(devices, Interface)) {
			return errors.New("running Cilium has not selected the application tunnel device")
		}
	}
	return nil
}
