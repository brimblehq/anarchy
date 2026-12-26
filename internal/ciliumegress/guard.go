package ciliumegress

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"time"
)

type Observation struct {
	IP   string `json:"ip"`
	Port uint16 `json:"port"`
}

// SourceObserver uses the TCP peer, never forwarded headers. Terminate TLS on
// this listener itself; a proxy's peer address is not application egress proof.
func SourceObserver(w http.ResponseWriter, r *http.Request) {
	if r.Method != "GET" {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	host, port, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		http.Error(w, "invalid peer", 400)
		return
	}
	address, err := netip.ParseAddrPort(net.JoinHostPort(host, port))
	if err != nil {
		http.Error(w, "invalid peer", 400)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(Observation{IP: address.Addr().Unmap().String(), Port: address.Port()})
}

func WaitForIP(ctx context.Context, observer, expected string, logf func(string, ...any)) error {
	u, e := url.Parse(observer)
	ip, ie := netip.ParseAddr(expected)
	if e != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.Fragment != "" || u.RawQuery != "" || ie != nil || !ip.Is4() ||
		!ip.IsGlobalUnicast() {
		return errors.New("a direct HTTPS observer and expected unicast IPv4 are required")
	}
	// Do not honor HTTP(S)_PROXY: a proxy would prove its source instead of the
	// pod's. Disable connection reuse so every attempt exercises a fresh flow.
	transport := &http.Transport{
		Proxy:               nil,
		DisableKeepAlives:   true,
		DialContext:         (&net.Dialer{Timeout: 5 * time.Second}).DialContext,
		TLSHandshakeTimeout: 5 * time.Second,
	}
	defer transport.CloseIdleConnections()
	client := &http.Client{
		Transport:     transport,
		Timeout:       10 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return errors.New("observer redirects are not permitted") },
	}
	for {
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, observer, nil)
		if err != nil {
			return err
		}
		response, err := client.Do(request)
		if err == nil {
			var observation Observation
			data, readErr := io.ReadAll(io.LimitReader(response.Body, 4097))
			_ = response.Body.Close()
			if response.StatusCode == 200 && readErr == nil && len(data) <= 4096 && json.Unmarshal(data, &observation) == nil && observation.Port != 0 &&
				observation.IP == expected {
				if logf != nil {
					logf("egress startup check passed: source=%s port=%d", observation.IP, observation.Port)
				}
				return nil
			}
		}
		if logf != nil {
			logf("waiting for assigned outgoing IP %s; no matching source observation yet", expected)
		}
		timer := time.NewTimer(time.Second)
		select {
		case <-ctx.Done():
			timer.Stop()
			return fmt.Errorf("assigned outgoing IP was not observed before startup deadline: %w", ctx.Err())
		case <-timer.C:
		}
	}
}
