package clusterproxy

import (
	"bufio"
	"context"
	"net"
	"net/http"
	"testing"

	"github.com/brimblehq/anarchy/internal/client"
)

func TestHandshakeDone(t *testing.T) {
	cases := map[string]bool{
		"public_key=ab\nlast_handshake_time_sec=0\nlast_handshake_time_nsec=0\n": false,
		"public_key=ab\nlast_handshake_time_sec=1765000000\n":                    true,
		"public_key=ab\nendpoint=203.0.113.20:443\n":                             false,
		"public_key=ab\nlast_handshake_time_sec=\n":                              false,
	}
	for status, want := range cases {
		if got := handshakeDone(status); got != want {
			t.Fatalf("handshakeDone(%q) = %v, want %v", status, got, want)
		}
	}
}

// Only CONNECT to the session's own API host is accepted; nothing is dialed for anything else.
func TestHandleRefusesOtherHostsAndMethods(t *testing.T) {
	p := &Proxy{current: &tunnel{session: client.APISession{APIHost: "c1.k8s.example.test"}}}
	for request, want := range map[string]int{
		"CONNECT other.example.test:6443 HTTP/1.1\r\nHost: other.example.test:6443\r\n\r\n":       http.StatusForbidden,
		"GET http://c1.k8s.example.test:6443/ HTTP/1.1\r\nHost: c1.k8s.example.test:6443\r\n\r\n": http.StatusMethodNotAllowed,
	} {
		local, remote := net.Pipe()
		go p.handle(context.Background(), remote)
		go func() { _, _ = local.Write([]byte(request)) }()
		resp, err := http.ReadResponse(bufio.NewReader(local), nil)
		if err != nil {
			t.Fatal(err)
		}
		if resp.StatusCode != want {
			t.Fatalf("%q: got %d, want %d", request, resp.StatusCode, want)
		}
		local.Close()
	}
}
