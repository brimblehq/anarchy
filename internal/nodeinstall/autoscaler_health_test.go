package nodeinstall

import (
	"fmt"
	"testing"
	"time"
)

func TestAutoscalerRolloutAndActivity(t *testing.T) {
	for _, tc := range []struct {
		total int
		want  string
	}{{2, "pending"}, {1, "ready"}} {
		raw := fmt.Sprintf(
			`{"metadata":{"generation":2,"labels":{"app.kubernetes.io/managed-by":"brimble","app.kubernetes.io/part-of":"brimble-scaling"}},"spec":{"replicas":1},"status":{"observedGeneration":2,"updatedReplicas":1,"availableReplicas":1,"replicas":%d}}`,
			tc.total,
		)
		if got := autoscalerStatus([]byte(raw)); got != tc.want {
			t.Fatal(got)
		}
	}
	now := time.Now().UTC()
	for _, age := range []time.Duration{0, 3 * time.Minute, -time.Hour} {
		raw := fmt.Sprintf(`{"metadata":{"annotations":{"cluster-autoscaler.kubernetes.io/last-updated":%q}}}`, now.Add(-age).String())
		if recentAutoscalerStatus([]byte(raw), now) != (age == 0) {
			t.Fatal(age)
		}
	}
}
