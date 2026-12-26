package nodeaddons

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/brimblehq/anarchy/internal/nodeaccess"
	"github.com/brimblehq/anarchy/internal/nodepb"
)

func certManagerSelection() selection {
	const version = "v1.21.3"
	s := selection{addons: map[string]bool{CertManager: true}, components: map[string]*nodepb.Component{
		CertManagerChart: {Name: CertManagerChart, Version: version},
	}}
	for _, name := range Groups[CertManager][1:] {
		s.components[name] = &nodepb.Component{
			Name:    name,
			Version: version,
			Image:   "quay.io/jetstack/" + name + ":" + version + "@sha256:" + strings.Repeat("a", 64),
		}
	}
	return s
}

// In a customer's namespace, members get the admin role, which lets them run pods as cert-manager and read every
// Secret. Its service accounts would also count as customers, so the policies would refuse the CA it adds to its webhooks.
func TestCertManagerRunsWhereCustomersHaveNoAccess(t *testing.T) {
	var chart struct {
		Spec struct{ TargetNamespace string }
	}
	manifest, err := renderCertManager("cluster-1", certManagerSelection(), []byte("chart"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(manifest, &chart); err != nil {
		t.Fatal(err)
	}
	var namespace struct{ Metadata struct{ Name string } }
	base, err := certManagerBase("cluster-1")
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(base, &namespace); err != nil {
		t.Fatal(err)
	}
	if chart.Spec.TargetNamespace != namespace.Metadata.Name || !nodeaccess.Protected(chart.Spec.TargetNamespace) {
		t.Fatalf(
			"cert-manager is installed in %q, created namespace %q; both must be one protected namespace",
			chart.Spec.TargetNamespace,
			namespace.Metadata.Name,
		)
	}
}
