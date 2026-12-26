package nodeaddons

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/brimblehq/anarchy/internal/nodepb"
)

func optionalPlan(addon string) *nodepb.InstallPlan {
	p := &nodepb.InstallPlan{Phase: "components", ClusterId: "test", CiliumVersion: "1.20.5"}
	for _, name := range Groups[addon] {
		c := &nodepb.Component{Name: name, Version: "v1.0.0", Image: "docker.io/test/" + name + ":v1.0.0", Bundled: true}
		if name == Relay {
			c.Version = "v1.20.5"
			c.Image = "quay.io/cilium/hubble-relay:v1.20.5@sha256:" + strings.Repeat("a", 64)
			c.Bundled = false
		}
		p.Components = append(p.Components, c)
	}
	return p
}

type addonCluster struct {
	applied     []byte
	calls       []string
	name, image string
	conflict    bool
}

func (k *addonCluster) Run(_ context.Context, input []byte, args ...string) ([]byte, error) {
	command := strings.Join(args, " ")
	k.calls = append(k.calls, command)
	switch {
	case args[0] == "apply":
		k.applied = input
		return nil, nil
	case strings.HasPrefix(command, "get -f"):
		if k.conflict {
			return []byte(`{"kind":"StorageClass","metadata":{"name":"local-path"}}`), nil
		}
		if len(k.applied) == 0 {
			return nil, nil
		}
		return []byte(
			strings.ReplaceAll(string(k.applied), `"kind":"APIService"`, `"kind":"APIService","status":{"conditions":[{"type":"Available","status":"True"}]}`),
		), nil
	case strings.HasPrefix(command, "get deployment "):
		return []byte(
			fmt.Sprintf(
				`{"metadata":{"name":%q,"generation":2},"spec":{"template":{"spec":{"containers":[{"image":%q}]}}},"status":{"observedGeneration":2,"replicas":1,"availableReplicas":1,"updatedReplicas":1}}`,
				k.name,
				k.image,
			),
		), nil
	case args[0] == "delete":
		k.applied = nil
		return nil, nil
	case args[0] == "get":
		return []byte(`{"kind":"List","items":[]}`), nil
	}
	return nil, fmt.Errorf("unexpected command %s", command)
}

func TestOptionalLifecycle(t *testing.T) {
	for addon, name := range map[string]string{Metrics: "brimble-metrics-server", Local: "brimble-local-path-provisioner", Relay: "hubble-relay"} {
		t.Run(addon, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			p := optionalPlan(addon)
			k := &addonCluster{name: name, image: p.Components[0].Image}
			m := Manager{Kubectl: k, Poll: time.Millisecond}
			results, err := m.Apply(ctx, p)
			if err != nil || len(results) != len(p.Components) {
				t.Fatalf("apply %v %v", results, err)
			}
			for _, r := range results {
				if !r.Ready || r.Image == "" {
					t.Fatal(r)
				}
			}
			if strings.Contains(string(k.applied), "IMAGE") || strings.Contains(string(k.applied), "%{") {
				t.Fatal("unresolved placeholders")
			}
			if addon == Relay && strings.Contains(string(k.applied), "metrics") {
				t.Fatal("changed Hubble metrics")
			}
			k.image = "wrong"
			results, err = m.Observe(ctx, p)
			if err != nil || results[0].Ready {
				t.Fatal("stale deployment accepted", err)
			}
			p.Components = nil
			results, err = m.Remove(ctx, p, Groups[addon])
			if err != nil || !results[0].Removed {
				t.Fatal("removal failed", err)
			}
			for _, call := range k.calls {
				if strings.HasPrefix(call, "delete") && (!strings.Contains(call, ownerSelector("test", addon)) || strings.Contains(call, "persistentvolume")) {
					t.Fatal(call)
				}
			}
			if addon == Relay && !strings.Contains(string(k.applied), `enabled\":false`) {
				t.Fatal("relay not disabled")
			}
		})
	}
}
func TestLocalPathSafety(t *testing.T) {
	p := optionalPlan(Local)
	p.ManagedStorage = true
	s, err := validate(p)
	if err != nil {
		t.Fatal(err)
	}
	data, err := optionalManifest(p, s, Local, true)
	if err != nil || !json.Valid(data) || !strings.Contains(string(data), `"storageclass.kubernetes.io/is-default-class":"false"`) {
		t.Fatal("unexpected default class", err)
	}
	k := &addonCluster{conflict: true}
	if (Manager{Kubectl: k}).installOptional(context.Background(), p, s, Local) == nil || k.applied != nil {
		t.Fatal("adopted customer storage class")
	}
	p.BringYourOwn = true
	if _, err := validate(p); err == nil {
		t.Fatal("managed installation on BYO")
	}
}
