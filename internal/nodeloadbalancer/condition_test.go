package nodeloadbalancer

import (
	"testing"

	"github.com/brimblehq/anarchy/internal/nodepb"
)

func TestConditionIsNeverAboutOlderSettings(t *testing.T) {
	var item service
	item.Spec.Type = "LoadBalancer"
	current := item.loadBalancer().GetSpecHash()
	if current == "" {
		t.Fatal("a load balancer needs a settings hash")
	}
	old := conditionFor(item, &nodepb.LoadBalancerServiceState{SpecHash: "older", State: "ready", Reason: "Ready"})
	if old.Status != statusPending || old.Reason != "SettingsChanged" {
		t.Fatalf("an answer about older settings showed as %+v", old)
	}
	for state, want := range map[string]string{"ready": statusReady, "failed": statusFailed, "pending": statusPending} {
		got := conditionFor(item, &nodepb.LoadBalancerServiceState{SpecHash: current, State: state, Reason: "Why", Message: "what"})
		if got.Status != want || got.Reason != "Why" || got.Message != "what" {
			t.Errorf("%s: got %+v", state, got)
		}
	}
}
