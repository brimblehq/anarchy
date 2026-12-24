package cmd

import (
	"strings"
	"testing"

	"github.com/brimblehq/anarchy/internal/client"
)

func TestChangeRowsSayWhyAChangeWaitsOrFailed(t *testing.T) {
	rows := changeRows([]client.ClusterChange{
		{Kind: "node-pool", Subject: "workers", State: changePending, Reason: "late", Detail: "Waiting for all your servers to be healthy.", Message: "slow"},
		{Kind: "upgrade", State: changeFailed, Message: "Kubernetes upgrade failed."},
		{Kind: "addons", State: changeDone, Message: "Add-on change is done."},
	})
	if !strings.Contains(rows[0][0], "pending (slow)") || rows[0][4] != "Waiting for all your servers to be healthy." {
		t.Errorf("late change: %q", rows[0])
	}
	if rows[1][4] != "Kubernetes upgrade failed." {
		t.Errorf("a failure without a detail must show its message: %q", rows[1])
	}
	if rows[2][4] != "" {
		t.Errorf("a finished change needs no details: %q", rows[2])
	}
}
