package clusteregress

import (
	"crypto/x509"
	"encoding/pem"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/brimblehq/anarchy/internal/ciliumegress"
)

func TestManifestPersistencePreservesPinnedChartAndRejectsUnownedFiles(t *testing.T) {
	path := filepath.Join(t.TempDir(), "chart.json")
	if err := persistCiliumValues(path, `{"egressGateway":{"enabled":true}}`); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("joining server created a competing chart")
	}
	if err := os.WriteFile(path, []byte(`{"kind":"HelmChart","metadata":{"name":"brimble-cilium"},"spec":{"version":"1.20.5","chartContent":"pinned-archive","valuesContent":"{}"}}`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := persistCiliumValues(path, `{"egressGateway":{"enabled":true}}`); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(path)
	if !strings.Contains(string(data), `"chartContent":"pinned-archive"`) || !strings.Contains(string(data), `\"enabled\":true`) {
		t.Fatal("pinned chart lost", string(data))
	}
	if err := os.WriteFile(path, []byte(`{"kind":"ConfigMap"}`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := persistCiliumValues(path, `{}`); err == nil {
		t.Fatal("unrecognized manifest overwritten")
	}
}

func TestAppStateRejectsUnpinnedGuardAndForeignInterfaces(t *testing.T) {
	s := ciliumegress.Snapshot{
		ClusterID:   "a",
		Revision:    1,
		GuardImage:  "registry/guard@sha256:" + strings.Repeat("a", 64),
		ObserverURL: "https://observer.example/egress/source",
		Assignments: []ciliumegress.Assignment{},
	}
	if err := s.Validate(); err != nil {
		t.Fatal(err)
	}
	s.NodeDevices = map[string]string{"worker-a": "eth0,wg0"}
	if err := s.Validate(); err == nil {
		t.Fatal("interface list injection accepted")
	}
	s.NodeDevices = nil
	s.GuardImage = "registry/guard:latest"
	if _, err := selectAppState(appState{}, appState{Snapshot: s}); err == nil {
		t.Fatal("mutable image accepted")
	}
}

func TestInClusterStateNeverMovesBackwardsAndPublicationIsMonotonic(t *testing.T) {
	server := httptest.NewTLSServer(nil)
	server.Close()
	pair := server.TLS.Certificates[0]
	key, err := x509.MarshalPKCS8PrivateKey(pair.PrivateKey)
	if err != nil {
		t.Fatal(err)
	}
	s := appState{
		Snapshot: ciliumegress.Snapshot{
			ClusterID:   "alice",
			Revision:    2,
			GuardImage:  "registry/guard@sha256:" + strings.Repeat("a", 64),
			ObserverURL: "https://observer.example/egress/source",
			Assignments: []ciliumegress.Assignment{},
		},
		Cert:    string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: pair.Certificate[0]})),
		Key:     string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: key})),
		Publish: true,
	}
	older := s
	older.Snapshot.Revision = 1
	selected, err := selectAppState(s, older)
	if err != nil || selected.Snapshot.Revision != 2 {
		t.Fatal("stale replica rolled back durable state", err)
	}
	unchanged := s
	unchanged.Publish = false
	selected, err = selectAppState(s, unchanged)
	if err != nil || !selected.Publish {
		t.Fatal("restarted replica unpublished admission", err)
	}
	conflict := s
	conflict.Snapshot.ObserverURL = "https://other.example/egress/source"
	if _, err = selectAppState(s, conflict); err == nil {
		t.Fatal("same-revision state changed")
	}
}
