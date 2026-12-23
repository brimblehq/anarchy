package clusteregress

import (
	"errors"
	"testing"
)

func TestJudgeGatewayProbe(t *testing.T) {
	const assigned = "203.0.113.10"
	tests := []struct {
		name         string
		observed     string
		probeErr     error
		wantHealth   string
		wantObserved string
		wantFallBack bool
	}{
		{name: "answer from the assigned IP", observed: assigned, wantHealth: "healthy", wantObserved: assigned},
		{name: "answer from another IP falls back", observed: "198.51.100.7", wantHealth: "degraded", wantObserved: "198.51.100.7", wantFallBack: true},
		// A fresh handshake with no answer is the one-way tunnel case: degraded, but routing stays.
		{name: "no answer is degraded without fallback", probeErr: errors.New("context deadline exceeded"), wantHealth: "degraded"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			report := Report{Health: "healthy"}
			fallBack := judgeGatewayProbe(&report, assigned, test.observed, test.probeErr)
			if report.Health != test.wantHealth || report.ObservedIP != test.wantObserved || fallBack != test.wantFallBack {
				t.Fatalf(
					"got health %q observed %q fallBack %v, want %q %q %v",
					report.Health,
					report.ObservedIP,
					fallBack,
					test.wantHealth,
					test.wantObserved,
					test.wantFallBack,
				)
			}
			if test.wantHealth == "degraded" && report.Detail == "" {
				t.Fatal("degraded report has no detail")
			}
		})
	}
}
