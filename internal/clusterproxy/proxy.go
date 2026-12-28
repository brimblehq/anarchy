// Package clusterproxy reaches a private cluster's Kubernetes API through Brimble's access hubs. It runs WireGuard
// inside this process (wireguard-go with the gVisor network stack): no VPN, driver or admin rights. kubectl talks to a
// local HTTP CONNECT proxy; each connection is carried through the tunnel to the hub's API door, which forwards it to
// the cluster's control planes. Kubernetes TLS stays end to end.
package clusterproxy

import (
	"bufio"
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"time"

	"github.com/brimblehq/anarchy/internal/client"

	"golang.zx2c4.com/wireguard/conn"
	"golang.zx2c4.com/wireguard/device"
	"golang.zx2c4.com/wireguard/tun/netstack"
)

const (
	// DefaultPort matches the proxy-url Brimble puts in private clusters' kubeconfigs.
	DefaultPort = 47443
	mtu         = 1420
	keepalive   = 25
	// renewBefore opens the next session this long before the current one expires.
	renewBefore = 2 * time.Minute
	dialTimeout = 10 * time.Second
)

// Sessions opens a session for a freshly made public key (client.Core.OpenAPISession bound to a cluster).
type Sessions func(ctx context.Context, publicKey string) (client.APISession, error)

// Proxy serves one cluster's API on a local port.
type Proxy struct {
	Open Sessions
	Logf func(format string, args ...any)

	mu      sync.Mutex
	current *tunnel
	// lost holds the tunnel whose hub stopped answering, so renew moves to another hub at once.
	lost chan *tunnel
}

type tunnel struct {
	session client.APISession
	door    netip.AddrPort
	device  *device.Device
	stack   *netstack.Net
	hub     int
	private []byte
}

// Start opens the first session and tunnel, so errors such as "cluster is not private" surface before listening.
func (p *Proxy) Start(ctx context.Context) error {
	t, err := p.connect(ctx)
	if err != nil {
		return err
	}
	p.mu.Lock()
	p.current = t
	p.lost = make(chan *tunnel, 1)
	p.mu.Unlock()
	return nil
}

// APIHost is the Kubernetes API host the proxy accepts CONNECT requests for.
func (p *Proxy) APIHost() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.current == nil {
		return ""
	}
	return p.current.session.APIHost
}

// Serve accepts kubectl connections on listener and renews the session before it expires, until ctx ends.
func (p *Proxy) Serve(ctx context.Context, listener net.Listener) error {
	go p.renew(ctx)
	go func() { <-ctx.Done(); listener.Close() }()
	for {
		local, err := listener.Accept()
		if err != nil {
			if ctx.Err() != nil {
				p.close()
				return nil
			}
			return err
		}
		go p.handle(ctx, local)
	}
}

// connect makes a new key, opens a session for it and brings up a tunnel.
func (p *Proxy) connect(ctx context.Context) (*tunnel, error) {
	private, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	publicKey := base64.StdEncoding.EncodeToString(private.PublicKey().Bytes())
	session, err := p.Open(ctx, publicKey)
	if err != nil {
		return nil, err
	}
	return reach(ctx, private.Bytes(), session)
}

// reach brings up a tunnel to the hub that answers first. A session is good for every hub of the region, and all are
// tried at once, so one that is down doesn't delay kubectl.
func reach(ctx context.Context, private []byte, session client.APISession) (*tunnel, error) {
	address, err := netip.ParseAddr(session.Address)
	if err != nil {
		return nil, errors.New("the session has an invalid address")
	}
	door, err := netip.ParseAddrPort(session.Door)
	if err != nil {
		return nil, errors.New("the session has an invalid API door")
	}
	if len(session.Hubs) == 0 {
		return nil, errors.New("the session lists no access hubs")
	}
	t, err := firstAnswer(ctx, len(session.Hubs), func(ctx context.Context, i int) (*tunnel, error) {
		t, err := bringUp(private, address, door, session, i)
		if err != nil {
			return nil, err
		}
		if err := t.probe(ctx); err != nil {
			t.device.Close()
			return nil, fmt.Errorf("hub %s: %w", session.Hubs[i].Endpoint, err)
		}
		return t, nil
	}, func(t *tunnel) { t.device.Close() })
	if err != nil {
		return nil, fmt.Errorf("could not reach an access hub (UDP may be blocked on this network): %w", err)
	}
	return t, nil
}

// firstAnswer runs try for every index at once and returns the first success. The others are canceled, and any that
// succeeds too late is closed. When all fail it returns the last error.
func firstAnswer[T any](ctx context.Context, count int, try func(context.Context, int) (T, error), closeLate func(T)) (T, error) {
	type answer struct {
		value T
		err   error
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	answers := make(chan answer, count)
	for i := range count {
		go func() {
			value, err := try(ctx, i)
			answers <- answer{value, err}
		}()
	}
	var last error
	for left := count - 1; left >= 0; left-- {
		a := <-answers
		if a.err != nil {
			last = a.err
			continue
		}
		go func() {
			for range left {
				if late := <-answers; late.err == nil {
					closeLate(late.value)
				}
			}
		}()
		return a.value, nil
	}
	var none T
	return none, last
}

// bringUp starts a userspace WireGuard device whose only peer is one hub, and whose only reachable address is the door.
func bringUp(private []byte, address netip.Addr, door netip.AddrPort, session client.APISession, hub int) (*tunnel, error) {
	hubKey, err := base64.StdEncoding.DecodeString(session.Hubs[hub].PublicKey)
	if err != nil || len(hubKey) != 32 {
		return nil, errors.New("the session has an invalid hub key")
	}
	if _, _, err := net.SplitHostPort(session.Hubs[hub].Endpoint); err != nil {
		return nil, errors.New("the session has an invalid hub endpoint")
	}
	tun, stack, err := netstack.CreateNetTUN([]netip.Addr{address}, nil, mtu)
	if err != nil {
		return nil, err
	}
	dev := device.NewDevice(tun, conn.NewDefaultBind(), device.NewLogger(device.LogLevelError, "brimble tunnel: "))
	config := fmt.Sprintf("private_key=%s\npublic_key=%s\nendpoint=%s\nallowed_ip=%s\npersistent_keepalive_interval=%d\n",
		hex.EncodeToString(private), hex.EncodeToString(hubKey), session.Hubs[hub].Endpoint, netip.PrefixFrom(door.Addr(), 32), keepalive)
	if err := dev.IpcSet(config); err != nil {
		dev.Close()
		return nil, err
	}
	if err := dev.Up(); err != nil {
		dev.Close()
		return nil, err
	}
	return &tunnel{session: session, door: door, device: dev, stack: stack, hub: hub, private: private}, nil
}

// probe waits for a WireGuard handshake with the hub. A hub only completes one with keys it knows, so this also proves
// the hub has learned the new session (it picks sessions up within a few seconds).
func (t *tunnel) probe(ctx context.Context) error {
	deadline := time.Now().Add(20 * time.Second)
	for {
		status, err := t.device.IpcGet()
		if err == nil && handshakeDone(status) {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if time.Now().After(deadline) {
			return errors.New("no WireGuard handshake with the hub")
		}
		time.Sleep(500 * time.Millisecond)
	}
}

// handshakeDone reads the device status: the single peer has completed a handshake.
func handshakeDone(status string) bool {
	for _, line := range strings.Split(status, "\n") {
		if value, ok := strings.CutPrefix(line, "last_handshake_time_sec="); ok {
			return value != "" && value != "0"
		}
	}
	return false
}

// renew opens the next session shortly before the current one expires. New connections use it; connections on the old
// one end when it expires. When a hub stops answering, it moves the same session to another hub: opening a new one each
// time would use up the member's session limit during an outage.
func (p *Proxy) renew(ctx context.Context) {
	for {
		p.mu.Lock()
		current := p.current
		p.mu.Unlock()
		wait := time.Until(current.session.ExpiresAt.Add(-renewBefore))
		select {
		case <-ctx.Done():
			return
		case <-time.After(max(wait, 5*time.Second)):
		case lost := <-p.lost:
			if lost != current {
				continue // already replaced
			}
			p.logf("the access hub stopped answering, trying the others")
			next, err := reach(ctx, current.private, current.session)
			if err != nil {
				p.logf("%v", err)
				continue
			}
			p.mu.Lock()
			p.current = next
			p.mu.Unlock()
			current.device.Close()
			p.logf("connected to another access hub")
			continue
		}
		next, err := p.connect(ctx)
		if err != nil {
			p.logf("could not renew the API session, retrying: %v", err)
			continue
		}
		p.mu.Lock()
		old := p.current
		p.current = next
		p.mu.Unlock()
		time.AfterFunc(time.Until(old.session.ExpiresAt), old.device.Close)
	}
}

// handle serves one local client: a CONNECT to the cluster's API host, then bytes both ways through the tunnel.
func (p *Proxy) handle(ctx context.Context, local net.Conn) {
	defer local.Close()
	_ = local.SetReadDeadline(time.Now().Add(30 * time.Second))
	reader := bufio.NewReader(local)
	req, err := http.ReadRequest(reader)
	if err != nil {
		return
	}
	p.mu.Lock()
	t := p.current
	p.mu.Unlock()
	host, _, err := net.SplitHostPort(req.Host)
	if req.Method != http.MethodConnect {
		_, _ = io.WriteString(local, "HTTP/1.1 405 Method Not Allowed\r\nContent-Length: 0\r\n\r\n")
		return
	}
	if err != nil || !strings.EqualFold(host, t.session.APIHost) {
		// Only this cluster's API goes through the tunnel; the hub would refuse anything else anyway.
		_, _ = io.WriteString(local, "HTTP/1.1 403 Forbidden\r\nContent-Length: 0\r\n\r\n")
		return
	}
	dialCtx, cancel := context.WithTimeout(ctx, dialTimeout)
	upstream, err := t.stack.DialContextTCPAddrPort(dialCtx, t.door)
	cancel()
	if err != nil {
		p.logf("could not reach the cluster's API through the hub: %v", err)
		// The door is on the hub itself, so the hub is gone, not the cluster.
		if ctx.Err() == nil {
			select {
			case p.lost <- t:
			default: // a reconnect is already waiting
			}
		}
		_, _ = io.WriteString(local, "HTTP/1.1 502 Bad Gateway\r\nContent-Length: 0\r\n\r\n")
		return
	}
	defer upstream.Close()
	_ = local.SetReadDeadline(time.Time{})
	if _, err := io.WriteString(local, "HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
		return
	}
	// The reader may already hold the start of the TLS handshake.
	if buffered := reader.Buffered(); buffered > 0 {
		peek, _ := reader.Peek(buffered)
		if _, err := upstream.Write(peek); err != nil {
			return
		}
	}
	done := make(chan struct{}, 2)
	go func() { _, _ = io.Copy(upstream, local); done <- struct{}{} }()
	go func() { _, _ = io.Copy(local, upstream); done <- struct{}{} }()
	<-done
}

func (p *Proxy) close() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.current != nil {
		p.current.device.Close()
	}
}

func (p *Proxy) logf(format string, args ...any) {
	if p.Logf != nil {
		p.Logf(format, args...)
	}
}
