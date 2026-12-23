package clusteregress

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
)

type configDoer func(*http.Request) (*http.Response, error)

func (f configDoer) Do(r *http.Request) (*http.Response, error) { return f(r) }
func runtimeOptions() map[string]any {
	return map[string]any{
		"UnsafeDaemonConfigOption":  map[string]bool{"EnableHostLegacyRouting": true},
		"EnableIPv4":                true,
		"EnableIPv6":                false,
		"EnableEgressGateway":       true,
		"EnableBPFMasquerade":       true,
		"EnableCiliumEndpointSlice": false,
		"IdentityAllocationMode":    "crd",
		"Devices":                   []string{"eth0", "wg0", Interface},
	}
}
func inspectOptions(t *testing.T, options map[string]any, apps bool, checkDevice ...bool) error {
	t.Helper()
	data, _ := json.Marshal(
		map[string]any{
			"status": map[string]any{
				"datapathMode":           "veth",
				"daemonConfigurationMap": options,
				"realized":               map[string]any{"options": map[string]bool{"EnableHostLegacyRouting": true}},
			},
		},
	)
	requireDevice := apps
	if len(checkDevice) > 0 {
		requireDevice = checkDevice[0]
	}
	return checkCiliumRuntime(context.Background(), configDoer(func(r *http.Request) (*http.Response, error) {
		if r.Method != "GET" || r.URL.Path != "/v1/config" {
			t.Fatal("runtime check mutated configuration")
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(string(data)))}, nil
	}), apps, requireDevice)
}
func TestRunningCiliumUsesPinnedNestedStartupOptions(t *testing.T) {
	if err := inspectOptions(t, runtimeOptions(), true); err != nil {
		t.Fatal(err)
	}
	for _, option := range []string{"EnableEgressGateway", "EnableBPFMasquerade", "EnableCiliumEndpointSlice"} {
		options := runtimeOptions()
		delete(options, option)
		if err := inspectOptions(t, options, true); err == nil {
			t.Fatal("omitted startup option qualified", option)
		}
	}
	options := runtimeOptions()
	options["EnableHostLegacyRouting"] = true
	delete(options, "UnsafeDaemonConfigOption")
	if err := inspectOptions(t, options, true); err == nil {
		t.Fatal("legacy flat or mutable evidence replaced pinned startup evidence")
	}
	options = runtimeOptions()
	options["Devices"] = []string{"eth0", "wg0"}
	if err := inspectOptions(t, options, true); err == nil {
		t.Fatal("app path qualified without a selected tunnel device")
	}
	if err := inspectOptions(t, options, true, false); err != nil {
		t.Fatal("control-plane agent incorrectly required a worker tunnel device", err)
	}
}
func TestSharedCiliumCheckDoesNotRequireAppFeatures(t *testing.T) {
	options := runtimeOptions()
	delete(options, "EnableEgressGateway")
	delete(options, "EnableBPFMasquerade")
	delete(options, "Devices")
	if err := inspectOptions(t, options, false); err != nil {
		t.Fatal("shared route unexpectedly depended on per-app feature", err)
	}
	options["UnsafeDaemonConfigOption"] = map[string]bool{"EnableHostLegacyRouting": false}
	if err := inspectOptions(t, options, false); err == nil {
		t.Fatal("BPF host bypass qualified for netfilter routing")
	}
}
