package nodeinstall

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/brimblehq/anarchy/internal/nodenetguard"
)

// guardCluster simulates a cluster with the rules installed. mode switches one behaviour off to prove the check fails.
type guardCluster struct {
	mode      string
	namespace string
	created   bool
	denyAll   bool
	podNodes  map[string]string
	hostNet   map[string]bool
	calls     []string
}

func (k *guardCluster) Run(_ context.Context, input []byte, args ...string) ([]byte, error) {
	k.calls = append(k.calls, strings.Join(args, " "))
	switch {
	case strings.Join(args, " ") == "get nodes -o json":
		return []byte(`{"items":[
{"metadata":{"name":"cp-1","labels":{"node-role.kubernetes.io/control-plane":"true"}},"status":{"conditions":[{"type":"Ready","status":"True"}],"addresses":[{"type":"InternalIP","address":"100.96.0.1"}]}},
{"metadata":{"name":"worker-1","labels":{}},"status":{"conditions":[{"type":"Ready","status":"True"}],"addresses":[{"type":"InternalIP","address":"100.96.0.2"}]}}]}`), nil
	case args[0] == "create":
		var obj struct {
			Kind     string
			Metadata struct{ Name string }
			Items    []struct {
				Metadata struct{ Name string }
				Spec     struct {
					NodeName    string
					HostNetwork bool
				}
			}
		}
		if err := json.Unmarshal(input, &obj); err != nil {
			return nil, err
		}
		switch obj.Kind {
		case "Namespace":
			k.namespace, k.created = obj.Metadata.Name, true
		case "NetworkPolicy":
			k.denyAll = true
		case "List":
			k.podNodes, k.hostNet = map[string]string{}, map[string]bool{}
			for _, p := range obj.Items {
				k.podNodes[p.Metadata.Name] = p.Spec.NodeName
				k.hostNet[p.Metadata.Name] = p.Spec.HostNetwork
			}
		}
		return nil, nil
	case args[0] == "exec":
		from, script, rest := args[3], args[7], args[9:]
		if k.mode == "exec-error" {
			return nil, errors.New("transport interrupted")
		}
		switch script {
		case tcpProbe:
			if k.mode == "no-nc" {
				return []byte("missing-nc"), nil
			}
			return []byte(k.tcp(from, rest[0], rest[1])), nil
		case dnsProbe:
			if k.denyAll && k.mode == "dns-blocked" {
				return []byte("failed"), nil
			}
			return []byte("resolved"), nil
		default:
			return []byte("10.43.0.1:443"), nil
		}
	}
	return nil, nil
}

func (k *guardCluster) tcp(from, host, port string) string {
	reach := map[bool]string{true: "connected", false: "unreachable"}
	if k.hostNet[from] {
		switch {
		case host == "169.254.169.254":
			return reach[k.mode != "no-metadata"]
		case port == "2379":
			return reach[k.mode != "etcd-down"]
		default:
			return "unreachable" // no load-balancer listener in this cluster
		}
	}
	switch {
	case host == "169.254.169.254":
		return reach[k.mode == "rule-missing"]
	case port == "2379", port == "10443":
		return "unreachable"
	case host == "10.43.0.1":
		return reach[!k.denyAll && k.mode != "default-deny"]
	}
	return "unreachable"
}

const guardImage = "busybox:1.37@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

func TestGuardrailVerificationProvesEachRuleAgainstTheNode(t *testing.T) {
	for _, mode := range []string{"success", "no-metadata", "rule-missing", "etcd-down", "dns-blocked", "default-deny", "no-nc", "exec-error"} {
		t.Run(mode, func(t *testing.T) {
			k := &guardCluster{mode: mode}
			ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
			defer cancel()
			result, err := VerifyGuardrails(ctx, k, guardImage, time.Millisecond)
			wantOK := mode == "success" || mode == "no-metadata"
			if (err == nil) != wantOK {
				t.Fatalf("got %+v %v", result, err)
			}
			if !k.created || !strings.HasPrefix(k.namespace, guardrailNamespacePrefix) {
				t.Fatal("check must run in its own new namespace")
			}
			if !slices.Contains(k.calls, "delete namespace "+k.namespace+" --wait=false") {
				t.Fatal("namespace not cleaned up")
			}
			if !wantOK {
				return
			}
			if k.podNodes["node"] != "cp-1" || !k.hostNet["node"] || k.podNodes["client"] != "worker-1" || k.hostNet["client"] {
				t.Fatalf("pods misplaced: %+v %+v", k.podNodes, k.hostNet)
			}
			joined := strings.Join(result.Proven, "|")
			if !strings.Contains(joined, "etcd") || !strings.Contains(joined, "DNS survives") || !strings.Contains(joined, "Kubernetes API") {
				t.Fatalf("proven %v", result.Proven)
			}
			metadataProven := strings.Contains(joined, "metadata")
			if metadataProven == (mode == "no-metadata") {
				t.Fatalf("metadata proven=%v in mode %s; skipped %v", metadataProven, mode, result.Skipped)
			}
			if !strings.Contains(strings.Join(result.Skipped, "|"), "load-balancer listener") {
				t.Fatal("a target the node can't reach must be reported as skipped, not proven")
			}
		})
	}
}

func TestGuardrailCheckNamespaceIsACustomerNamespace(t *testing.T) {
	for _, exempt := range nodenetguard.ExemptNamespaces {
		if strings.HasPrefix(exempt, guardrailNamespacePrefix) {
			t.Fatal("the check would be exempt from the rules it checks")
		}
	}
}
