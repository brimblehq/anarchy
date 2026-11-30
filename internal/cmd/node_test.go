package cmd

import (
	"bytes"
	"strings"
	"testing"
)

func TestNodeComponentsDoesNotRequireInteractiveLogin(t *testing.T) {
	root := NewRoot()
	root.SetArgs([]string{"node", "components"})
	root.SetOut(&bytes.Buffer{})
	root.SetErr(&bytes.Buffer{})
	err := root.Execute()
	if err == nil || !strings.Contains(err.Error(), "--token-file") || strings.Contains(err.Error(), "not logged in") {
		t.Fatalf("node command took interactive auth path: %v", err)
	}
}

func TestNodeDrainGuardRequiresNodeName(t *testing.T) {
	root := NewRoot()
	root.SetArgs([]string{"node", "components", "check-drain"})
	root.SetOut(&bytes.Buffer{})
	root.SetErr(&bytes.Buffer{})
	if err := root.Execute(); err == nil || !strings.Contains(err.Error(), "node name is required") {
		t.Fatalf("drain guard bypassed validation: %v", err)
	}
}
