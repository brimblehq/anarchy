package nodeinstall

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
)

type networkSimulator struct {
	calls     []string
	podNodes  []string
	namespace string
	probe     int
	mode      string
	created   bool
}

func (k *networkSimulator) Run(_ context.Context, input []byte, args ...string) ([]byte, error) {
	key := strings.Join(args, " ")
	k.calls = append(k.calls, key)
	if args[0] == "create" {
		var obj struct {
			Kind     string
			Metadata struct{ Name string }
			Items    []struct{ Spec struct{ NodeName string } }
		}
		if err := json.Unmarshal(input, &obj); err != nil {
			return nil, err
		}
		if obj.Kind == "Namespace" {
			if k.mode == "namespace-error" {
				return nil, errors.New("already exists")
			}
			k.namespace = obj.Metadata.Name
			k.created = true
		}
		for _, pod := range obj.Items {
			k.podNodes = append(k.podNodes, pod.Spec.NodeName)
		}
		return nil, nil
	}
	if args[0] == "exec" {
		k.probe++
		if k.mode == "exec-error" && k.probe == 2 {
			return nil, errors.New("transport interrupted")
		}
		if k.probe == 2 {
			return []byte("blocked"), nil
		}
		return []byte("allowed"), nil
	}
	if key == "get nodes -o json" {
		if k.mode == "single-node" {
			return []byte(`{"items":[{"metadata":{"name":"worker-1"},"status":{"conditions":[{"type":"Ready","status":"True"}]}}]}`), nil
		}
		return []byte(
			`{"items":[{"metadata":{"name":"worker-1"},"status":{"conditions":[{"type":"Ready","status":"True"}]}},{"metadata":{"name":"cp-1"},"status":{"conditions":[{"type":"Ready","status":"True"}]}}]}`,
		), nil
	}
	if strings.HasPrefix(key, "get pod server") {
		return []byte(`{"status":{"podIP":"fd00::1"}}`), nil
	}
	if strings.HasPrefix(key, "delete namespace") && k.mode == "cleanup-error" {
		return nil, errors.New("delete refused")
	}
	return nil, nil
}

func TestCrossNodeVerificationRequiresTwoNodesBeforeMutation(t *testing.T) {
	k := &networkSimulator{mode: "single-node"}
	err := VerifyCrossNodeNetwork(context.Background(), k, "busybox:1.37@sha256:"+strings.Repeat("a", 64), time.Millisecond)
	if err == nil || !strings.Contains(err.Error(), "two Ready nodes") {
		t.Fatalf("got %v", err)
	}
	if k.created {
		t.Fatal("verification mutated the cluster before checking node count")
	}
}
func TestNetworkVerificationAndCleanup(t *testing.T) {
	for _, mode := range []string{"success", "exec-error", "namespace-error", "cleanup-error"} {
		t.Run(mode, func(t *testing.T) {
			k := &networkSimulator{mode: mode}
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			err := VerifyNetwork(ctx, k, "busybox:1.37@sha256:"+strings.Repeat("a", 64), time.Millisecond)
			if (err == nil) != (mode == "success") {
				t.Fatalf("verification: %v", err)
			}
			cleaned := false
			for _, call := range k.calls {
				if strings.HasPrefix(call, "delete namespace") {
					cleaned = true
					if !strings.Contains(call, k.namespace) {
						t.Fatal("cleanup wrong namespace")
					}
				}
			}
			if cleaned != k.created {
				t.Fatal("cleanup must only delete a successfully created namespace")
			}
			if mode == "success" {
				if k.probe != 3 || len(k.podNodes) != 2 || k.podNodes[0] == k.podNodes[1] {
					t.Fatalf("not an across-node allow/deny/allow check: %+v", k)
				}
			}
		})
	}
}
