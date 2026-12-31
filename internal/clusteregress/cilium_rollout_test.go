package clusteregress

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/brimblehq/anarchy/internal/ciliumegress"
)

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

type testPod struct {
	name, node, configuration string
	notReady, terminating     bool
	phase                     string
}

// rolloutCluster is a cluster with the given nodes (true is Ready) and Cilium pods. It never restarts a pod.
type rolloutCluster struct {
	nodes            map[string]bool
	agents, operator []testPod
	fail             string
	policies         []string
}

func podList(pods []testPod) []byte {
	items := []any{}
	for _, pod := range pods {
		metadata := map[string]any{"name": pod.name, "annotations": map[string]string{ciliumConfigurationAnnotation: pod.configuration}}
		if pod.terminating {
			metadata["deletionTimestamp"] = "2026-01-01T00:00:00Z"
		}
		status, phase := "True", pod.phase
		if pod.notReady {
			status = "False"
		}
		if phase == "" {
			phase = "Running"
		}
		items = append(items, map[string]any{
			"metadata": metadata,
			"spec":     map[string]any{"nodeName": pod.node},
			"status":   map[string]any{"phase": phase, "conditions": []any{map[string]string{"type": "Ready", "status": status}}},
		})
	}
	data, _ := json.Marshal(map[string]any{"items": items})
	return data
}

func (c *rolloutCluster) Run(_ context.Context, input []byte, args ...string) ([]byte, error) {
	call := strings.Join(args, " ")
	switch {
	case c.fail != "" && strings.Contains(call, c.fail):
		return nil, errors.New("API unavailable")
	case strings.Contains(call, "patch daemonset/cilium "):
		return []byte(`{"kind":"DaemonSet","spec":{"selector":{"matchLabels":{"k8s-app":"cilium"}},"template":{"spec":{"nodeSelector":{"kubernetes.io/os":"linux"}}}}}`), nil
	case strings.Contains(call, "patch deployment/cilium-operator "):
		return []byte(`{"kind":"Deployment","spec":{"selector":{"matchLabels":{"name":"cilium-operator","io.cilium/app":"operator"}}}}`), nil
	case call == "get nodes -o json":
		items := []any{}
		for name, ready := range c.nodes {
			status := "Unknown"
			if ready {
				status = "True"
			}
			items = append(items, map[string]any{
				"metadata": map[string]any{"name": name, "labels": map[string]string{"kubernetes.io/os": "linux"}},
				"status":   map[string]any{"conditions": []any{map[string]string{"type": "MemoryPressure", "status": "False"}, map[string]string{"type": "Ready", "status": status}}},
			})
		}
		return json.Marshal(map[string]any{"items": items})
	case strings.Contains(call, "get pods -l k8s-app=cilium "):
		return podList(c.agents), nil
	case strings.Contains(call, "get pods -l io.cilium/app=operator,name=cilium-operator "):
		return podList(c.operator), nil
	case strings.HasPrefix(call, "apply "):
		c.policies = append(c.policies, string(input))
		return nil, nil
	}
	return nil, errors.New("unexpected call " + call)
}

func TestOnlyNodesThatAreReadyHoldUpTheCiliumRollout(t *testing.T) {
	nodes := map[string]bool{"worker-a": false, "worker-b": true}
	dead := testPod{name: "agent-a", node: "worker-a", configuration: "old", notReady: true}
	running := testPod{name: "agent-b", node: "worker-b", configuration: "new"}
	operator := []testPod{{name: "operator-b", node: "worker-b", configuration: "new"}}
	for name, test := range map[string]struct {
		nodes            map[string]bool
		agents, operator []testPod
		waiting          string
	}{
		"dead worker, nothing changed": {
			agents: []testPod{{name: "agent-a", node: "worker-a", configuration: "new", notReady: true}, running},
		},
		"dead worker, new configuration": {agents: []testPod{dead, running}},
		"the only operator was on the dead worker": {
			agents: []testPod{dead, running}, operator: []testPod{{name: "operator-a", node: "worker-a", configuration: "new", notReady: true}},
		},
		"the dead worker is back with its old agent": {
			nodes: map[string]bool{"worker-a": true, "worker-b": true}, agents: []testPod{dead, running}, waiting: "agent-a",
		},
		// The annotation was patched and then the node agent stopped: the pods still show the old configuration.
		"interrupted change": {agents: []testPod{dead, {name: "agent-b", node: "worker-b", configuration: "old"}}, waiting: "agent-b"},
		"agent is starting":  {agents: []testPod{dead, {name: "agent-b", node: "worker-b", configuration: "new", notReady: true}}, waiting: "agent-b"},
		"agent is stopping":  {agents: []testPod{dead, {name: "agent-b", node: "worker-b", configuration: "new", terminating: true}}, waiting: "agent-b"},
		"agent between pods": {agents: []testPod{dead}, waiting: "node worker-b"},
		"no node is ready":   {nodes: map[string]bool{"worker-a": false}, agents: []testPod{dead}, waiting: "first pod"},
		"old operator": {
			agents: []testPod{running}, operator: []testPod{{name: "operator-b", node: "worker-b", configuration: "old"}}, waiting: "operator-b",
		},
		"the new operator never started": {
			agents:   []testPod{running},
			operator: []testPod{{name: "operator-a", node: "worker-a", configuration: "old"}, {name: "operator-c", configuration: "new", notReady: true, phase: "Pending"}},
			waiting:  "first pod",
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := &rolloutCluster{nodes: nodes, agents: test.agents, operator: operator}
			if test.nodes != nil {
				c.nodes = test.nodes
			}
			if test.operator != nil {
				c.operator = test.operator
			}
			err := rollOutCilium(context.Background(), c, "new", 0)
			if test.waiting == "" && err != nil || test.waiting != "" && (err == nil || !strings.Contains(err.Error(), test.waiting)) {
				t.Fatalf("got %v, want to wait for %q", err, test.waiting)
			}
		})
	}
	for _, call := range []string{"patch daemonset", "patch deployment", "get nodes", "get pods"} {
		c := &rolloutCluster{nodes: nodes, agents: []testPod{running}, operator: operator, fail: call}
		if err := rollOutCilium(context.Background(), c, "new", 0); err == nil {
			t.Fatalf("a failed %q passed as a finished rollout", call)
		}
	}
}

func TestOutgoingIPMovesWhenItsWorkerDies(t *testing.T) {
	c := &rolloutCluster{
		nodes:    map[string]bool{"worker-a": false, "worker-b": true},
		agents:   []testPod{{name: "agent-a", node: "worker-a", configuration: "same", notReady: true}, {name: "agent-b", node: "worker-b", configuration: "same"}},
		operator: []testPod{{name: "operator-a", node: "worker-a", configuration: "same", notReady: true}},
	}
	snapshot := ciliumegress.Snapshot{
		ClusterID:   "a",
		Revision:    1,
		GuardImage:  "registry/guard@sha256:" + strings.Repeat("a", 64),
		ObserverURL: "https://observer.example/egress/source",
		Assignments: []ciliumegress.Assignment{{
			ID:               "payments",
			Namespace:        "apps",
			MatchLabels:      map[string]string{"app": "payments"},
			PublicIP:         "203.0.113.10",
			EgressIP:         "10.90.0.1",
			GatewayLabels:    map[string]string{"kubernetes.io/hostname": "worker-a"},
			GatewayEgressIPs: map[string]string{"worker-a": "10.90.0.1", "worker-b": "10.90.0.2"},
			State:            "active",
		}},
	}
	ctx := context.Background()
	if err := rollOutCilium(ctx, c, "same", 0); err != nil {
		t.Fatal("the dead worker kept the outgoing IP:", err)
	}
	selected, err := ciliumegress.SelectReadyGateways(ctx, c, snapshot)
	if err != nil {
		t.Fatal(err)
	}
	if err = ciliumegress.Reconcile(ctx, c, selected); err != nil {
		t.Fatal(err)
	}
	if len(c.policies) == 0 || !strings.Contains(c.policies[0], `"kubernetes.io/hostname":"worker-b"`) || !strings.Contains(c.policies[0], `"egressIP":"10.90.0.2"`) {
		t.Fatalf("policies %v", c.policies)
	}
}
