package cmd

import (
	"net"
	"strings"
	"testing"
)

func TestBusyProxyPortKeepsItsExplanation(t *testing.T) {
	busy, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer busy.Close()
	_, err = listenProxy(busy.Addr().(*net.TCPAddr).Port)
	if err == nil {
		t.Fatal("opened a port that is in use")
	}
	if got := friendlyError(err).Error(); !strings.Contains(got, "already running") {
		t.Fatalf("lost the explanation: %s", got)
	}
}
