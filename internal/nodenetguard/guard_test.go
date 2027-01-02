package nodenetguard

import (
	"bytes"
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

func decode(t *testing.T) []map[string]any {
	t.Helper()
	data, err := Manifest()
	if err != nil {
		t.Fatal(err)
	}
	var out []map[string]any
	for _, doc := range bytes.Split(data, []byte("---\n")) {
		var p map[string]any
		if err := json.Unmarshal(doc, &p); err != nil {
			t.Fatalf("document is not JSON: %v", err)
		}
		out = append(out, p)
	}
	return out
}

func TestPoliciesNeverSwitchPodsToDefaultDeny(t *testing.T) {
	policies := decode(t)
	var names []string
	for _, p := range policies {
		meta := p["metadata"].(map[string]any)
		names = append(names, meta["name"].(string))
		if p["apiVersion"] != "cilium.io/v2" || p["kind"] != "CiliumClusterwideNetworkPolicy" {
			t.Fatalf("%s: wrong type", meta["name"])
		}
		spec := p["spec"].(map[string]any)
		dd, ok := spec["enableDefaultDeny"].(map[string]any)
		if !ok || dd["egress"] != false || dd["ingress"] != false {
			t.Fatalf("%s: without enableDefaultDeny false every customer pod would lose all other traffic", meta["name"])
		}
		if _, ok := spec["ingress"]; ok {
			t.Fatalf("%s: no ingress rules expected", meta["name"])
		}
		expr := spec["endpointSelector"].(map[string]any)["matchExpressions"].([]any)[0].(map[string]any)
		if expr["key"] != "io.kubernetes.pod.namespace" || expr["operator"] != "NotIn" {
			t.Fatalf("%s: must select customer namespaces only", meta["name"])
		}
		var values []string
		for _, v := range expr["values"].([]any) {
			values = append(values, v.(string))
		}
		if !slices.Equal(values, ExemptNamespaces) {
			t.Fatalf("%s: exempt list %v", meta["name"], values)
		}
		raw, _ := json.Marshal(spec["egressDeny"])
		if strings.Contains(string(raw), "toFQDNs") || strings.Contains(string(raw), "rules") {
			t.Fatalf("%s: Cilium deny rules support neither FQDNs nor L7", meta["name"])
		}
	}
	if !slices.Equal(names, []string{MetadataPolicy, NodePortsPolicy, DNSPolicy}) {
		t.Fatalf("names %v", names)
	}
}

func TestRulesBlockOnlyWhatThePlanSays(t *testing.T) {
	policies := decode(t)
	meta, _ := json.Marshal(policies[0]["spec"].(map[string]any)["egressDeny"])
	if string(meta) != `[{"toCIDR":["169.254.169.254/32"]}]` {
		t.Fatalf("metadata rule %s", meta)
	}
	ports, _ := json.Marshal(policies[1]["spec"].(map[string]any)["egressDeny"])
	want := `[{"toEntities":["host","remote-node"],"toPorts":[{"ports":[{"endPort":2380,"port":"2379","protocol":"TCP"},{"port":"10443","protocol":"TCP"}]}]}]`
	if string(ports) != want {
		t.Fatalf("node port rule %s", ports)
	}
	for _, blocked := range []string{"6443", "10250"} {
		if strings.Contains(string(ports), `"`+blocked+`"`) {
			t.Fatalf("port %s must stay open", blocked)
		}
	}
	dns := policies[2]["spec"].(map[string]any)
	if _, ok := dns["egressDeny"]; ok {
		t.Fatal("DNS rule only allows")
	}
	allow, _ := json.Marshal(dns["egress"])
	if !strings.Contains(string(allow), `"k8s-app":"kube-dns"`) || !strings.Contains(string(allow), `"protocol":"UDP"`) ||
		!strings.Contains(string(allow), `"protocol":"TCP"`) {
		t.Fatalf("dns rule %s", allow)
	}
}

// Chart add-ons are third-party software: protected from customers, but not trusted like Brimble's own components.
func TestChartAddonsFollowTheRulesForCustomerPods(t *testing.T) {
	if !slices.Contains(ProtectedNamespaces, "brimble-addons") || slices.Contains(ExemptNamespaces, "brimble-addons") {
		t.Fatalf("protected %v, exempt %v", ProtectedNamespaces, ExemptNamespaces)
	}
}

// Anarchy's components must never land in a namespace the rules treat as the customer's.
func TestExemptListCoversEveryBrimbleNamespace(t *testing.T) {
	patterns := []*regexp.Regexp{
		regexp.MustCompile(`"(?:namespace|targetNamespace)"\s*:\s*"([a-z0-9-]+)"`),
		regexp.MustCompile(`Namespace\s*=\s*"([a-z0-9-]+)"`),
		regexp.MustCompile(`"-n",\s*"([a-z0-9-]+)"`),
	}
	found := map[string]bool{}
	err := filepath.WalkDir("..", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || strings.HasSuffix(path, "_test.go") {
			return err
		}
		if !strings.HasSuffix(path, ".go") && !strings.HasSuffix(path, ".json") {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		for _, p := range patterns {
			for _, m := range p.FindAllStringSubmatch(string(data), -1) {
				name := m[1]
				if (strings.HasPrefix(name, "brimble-") || strings.HasPrefix(name, "kube-")) && !strings.HasSuffix(name, "-") {
					found[name] = true
				}
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if !found["kube-system"] || !found["brimble-access"] {
		t.Fatalf("scan found too little to trust: %v", found)
	}
	for name := range found {
		if !slices.Contains(ProtectedNamespaces, name) {
			t.Errorf("namespace %s is used by Anarchy but not protected from customer webhooks", name)
		}
	}
}
