package clusteregress

import "testing"

func TestCiliumRestartWaitsForHelmConfigurationGeneration(t *testing.T) {
	for _, data := range []string{
		`{"metadata":{"resourceVersion":"old"},"data":{"enable-host-legacy-routing":"false"}}`,
		`{"metadata":{"resourceVersion":"old"},"data":{"enable-host-legacy-routing":"true","enable-egress-gateway":"false","enable-bpf-masquerade":"true"}}`,
		`{"metadata":{"resourceVersion":"old"},"data":{"enable-host-legacy-routing":"true","enable-egress-gateway":"true","enable-bpf-masquerade":"true","enable-cilium-endpoint-slice":"true"}}`,
	} {
		if revision, err := ciliumConfigRevision([]byte(data), true); err != nil || revision != "" {
			t.Fatal("old config qualified", revision, err)
		}
	}
	data := `{"metadata":{"resourceVersion":"new"},"data":{"enable-host-legacy-routing":"true","enable-egress-gateway":"true","enable-bpf-masquerade":"true"}}`
	if revision, err := ciliumConfigRevision([]byte(data), true); err != nil || revision != "new" {
		t.Fatal("new app config did not qualify", revision, err)
	}
	if revision, err := ciliumConfigRevision([]byte(`{"metadata":{"resourceVersion":"shared"},"data":{"enable-host-legacy-routing":"true"}}`), false); err != nil ||
		revision != "shared" {
		t.Fatal("shared path required app chart flags", revision, err)
	}
}
