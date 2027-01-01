package clusterproxy

import (
	"bufio"
	"context"
	"errors"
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

// One dead hub must not delay the tunnel, and a hub that answers too late must not leak its device.
func TestFirstAnswerSkipsADeadHub(t *testing.T) {
	closed := make(chan int, 1)
	release := make(chan struct{})
	got, err := firstAnswer(context.Background(), 3, func(ctx context.Context, i int) (int, error) {
		switch i {
		case 0: // dead: waits until it is canceled
			<-ctx.Done()
			return 0, ctx.Err()
		case 1:
			return 1, nil
		default: // answers after the winner
			<-release
			return 2, nil
		}
	}, func(late int) { closed <- late })
	if err != nil || got != 1 {
		t.Fatalf("got %d, %v", got, err)
	}
	close(release)
	if late := <-closed; late != 2 {
		t.Fatalf("closed %d, want the late one", late)
	}
}

func TestFirstAnswerReportsTheFailure(t *testing.T) {
	down := errors.New("down")
	if _, err := firstAnswer(context.Background(), 2, func(context.Context, int) (int, error) { return 0, down }, func(int) {}); !errors.Is(err, down) {
		t.Fatalf("got %v", err)
	}
}
