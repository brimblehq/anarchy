package nodetelemetry

import (
	"context"
	"github.com/brimblehq/anarchy/internal/nodepb"
	"strings"
	"testing"
)

type removalMachine struct {
	commands         [][]string
	remains, invalid bool
}

func (m *removalMachine) Run(_ context.Context, _ []byte, args ...string) ([]byte, error) {
	m.commands = append(m.commands, append([]string(nil), args...))
	if args[0] == "get" {
		if m.invalid {
			return []byte(`{}`), nil
		}
		if m.remains {
			return []byte(`{"items":[{"metadata":{"name":"still-running"}}]}`), nil
		}
		return []byte(`{"items":[]}`), nil
	}
	return nil, nil
}
func removalPlan() *nodepb.InstallPlan {
	return &nodepb.InstallPlan{
		ClusterId:        "cluster-a",
		Phase:            "components",
		RemoveComponents: []string{"otel-collector", "otel-collector-chart", "kube-state-metrics-chart", "node-exporter-chart"},
		Components:       []*nodepb.Component{{Name: "dns-autoscaler"}},
	}
}

func TestRemovalUsesOwnedSelectorsAndRequiresObservedAbsence(t *testing.T) {
	k := &removalMachine{}
	m := Manager{Kubectl: k}
	results, err := m.Remove(context.Background(), removalPlan())
	if err != nil || len(results) != 4 {
		t.Fatalf("removal: %v", err)
	}
	for _, r := range results {
		if !r.Removed || r.Ready {
			t.Fatal("removal not explicit")
		}
	}
	deletes := 0
	for _, args := range k.commands {
		if args[0] == "get" && strings.Contains(strings.Join(args, " "), "managed-by=Helm") {
			t.Fatal("observation would miss pods that inherit only the release label")
		}
		if args[0] == "delete" {
			deletes++
			command := strings.Join(args, " ")
			if !strings.Contains(command, "brimble.app/cluster=cluster-a") || !strings.Contains(command, "brimble.app/component=telemetry") ||
				strings.Contains(command, "delete namespace") {
				t.Fatal("unsafe deletion")
			}
		}
	}
	if deletes != 5 {
		t.Fatal("did not remove four charts and the credential secret")
	}
	k.remains = true
	if _, err := m.ObserveRemoved(context.Background(), removalPlan()); err == nil {
		t.Fatal("running collectors counted as removed")
	}
	k.remains = false
	k.invalid = true
	if _, err := m.ObserveRemoved(context.Background(), removalPlan()); err == nil {
		t.Fatal("malformed response counted as removal")
	}
}

func TestRemovalRefusesDNSAndPartialOrConflictingRequests(t *testing.T) {
	for _, names := range [][]string{{"dns-autoscaler"}, {"otel-collector"}, {"otel-collector", "otel-collector", "node-exporter-chart", "kube-state-metrics-chart"}} {
		p := removalPlan()
		p.RemoveComponents = names
		k := &removalMachine{}
		if _, err := (Manager{Kubectl: k}).Remove(context.Background(), p); err == nil || len(k.commands) != 0 {
			t.Fatal("unsafe removal ran a command")
		}
	}
	p := removalPlan()
	p.Components = append(p.Components, &nodepb.Component{Name: "otel-collector"})
	if err := ValidateRemoval(p); err == nil {
		t.Fatal("install/removal overlap accepted")
	}
}

func TestPlanCredentialsRotateWithoutLocalFiles(t *testing.T) {
	p := &nodepb.InstallPlan{
		ClusterId: "cluster-a",
		Telemetry: &nodepb.TelemetryConfig{
			Tenant:          "user-a",
			MetricsEndpoint: "https://telemetry.example.com/metrics",
			LogsEndpoint:    "https://telemetry.example.com/otlp",
			MetricsToken:    strings.Repeat("a", 43),
			LogsToken:       strings.Repeat("b", 43),
		},
	}
	c, err := ConfigFromPlan(p)
	if err != nil {
		t.Fatal(err)
	}
	first, err := configChecksum(c)
	if err != nil {
		t.Fatal(err)
	}
	if c.MetricsTokenFile != "" || c.LogsTokenFile != "" {
		t.Fatal("credentials need local files")
	}
	p.Telemetry.LogsToken = strings.Repeat("c", 43)
	c, err = ConfigFromPlan(p)
	if err != nil {
		t.Fatal(err)
	}
	second, _ := configChecksum(c)
	if first == second {
		t.Fatal("rotation did not change rollout checksum")
	}
	p.Telemetry.LogsToken = p.Telemetry.MetricsToken
	if _, err := ConfigFromPlan(p); err == nil {
		t.Fatal("identical signal tokens accepted")
	}
	p.Telemetry.LogsToken = strings.Repeat("b", 43)
	p.Telemetry.MetricsEndpoint = "http://insecure.example.com"
	if _, err := ConfigFromPlan(p); err == nil {
		t.Fatal("insecure endpoint accepted")
	}
}
