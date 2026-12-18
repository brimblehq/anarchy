package recoveryedge

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"time"
)

// Observe reads only local interface addresses and Envoy's active admin state.
// Expected addresses/listeners are never substituted for the actual observation.
func Observe(ctx context.Context, c Challenge, admin string) (Observation, error) {
	var out Observation
	u, err := url.Parse(admin)
	if err != nil || u.Scheme != "http" || u.Hostname() != "127.0.0.1" || u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
		return out, errors.New("Envoy admin must be an explicit IPv4 loopback HTTP origin")
	}
	interfaces, err := net.Interfaces()
	if err != nil {
		return out, err
	}
	var addresses []string
	for _, iface := range interfaces {
		if iface.Flags&net.FlagUp == 0 {
			continue
		}
		entries, err := iface.Addrs()
		if err != nil {
			return out, err
		}
		for _, entry := range entries {
			prefix, err := netip.ParsePrefix(entry.String())
			if err == nil {
				addresses = append(addresses, prefix.Addr().Unmap().String())
			}
		}
	}
	transport := &http.Transport{Proxy: nil}
	defer transport.CloseIdleConnections()
	client := &http.Client{Timeout: 5 * time.Second, Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return errors.New("Envoy admin redirects are forbidden") }}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, admin+"/config_dump", nil)
	if err != nil {
		return out, err
	}
	response, err := client.Do(request)
	if err != nil {
		return out, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return out, errors.New("Envoy active config is unavailable")
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, (8<<20)+1))
	if err != nil || len(data) > 8<<20 {
		return out, errors.New("Envoy admin response exceeds its bound")
	}
	return ParseObservation(c, addresses, data, time.Now())
}

func ParseObservation(c Challenge, addresses []string, data []byte, now time.Time) (Observation, error) {
	out := Observation{Challenge: c, ObservedAt: now, Addresses: append([]string(nil), addresses...)}
	var dump struct {
		Configs []json.RawMessage `json:"configs"`
	}
	if json.Unmarshal(data, &dump) != nil || dump.Configs == nil || len(dump.Configs) > 30 {
		return out, errors.New("invalid Envoy config dump")
	}
	seenLDS, seenCDS := false, false
	for _, raw := range dump.Configs {
		var item struct {
			Type      string `json:"@type"`
			Version   string `json:"version_info"`
			Listeners []struct {
				Name   string `json:"name"`
				Active *struct {
					Version  string `json:"version_info"`
					Listener struct {
						Name    string `json:"name"`
						Address struct {
							Socket struct {
								Address string `json:"address"`
								Port    uint32 `json:"port_value"`
							} `json:"socket_address"`
						} `json:"address"`
					} `json:"listener"`
				} `json:"active_state"`
				Error    json.RawMessage `json:"error_state"`
				Warming  json.RawMessage `json:"warming_state"`
				Draining json.RawMessage `json:"draining_state"`
			} `json:"dynamic_listeners"`
			Clusters []struct {
				Version string `json:"version_info"`
				Cluster struct {
					Name string `json:"name"`
				} `json:"cluster"`
			} `json:"dynamic_active_clusters"`
		}
		if json.Unmarshal(raw, &item) != nil {
			return out, errors.New("invalid Envoy component")
		}
		switch item.Type {
		case "type.googleapis.com/envoy.admin.v3.ListenersConfigDump":
			if seenLDS {
				return out, errors.New("duplicate Envoy listener manager")
			}
			seenLDS = true
			out.LDS = item.Version
			for _, listener := range item.Listeners {
				expected := slices.ContainsFunc(c.Listeners, func(want Listener) bool { return want.Name == listener.Name })
				if !expected {
					continue
				}
				if listener.Active == nil || len(listener.Error) > 0 || len(listener.Warming) > 0 || len(listener.Draining) > 0 || listener.Active.Version != c.LDS {
					return out, errors.New("recovery listener is warming, draining, rejected or stale")
				}
				socket := listener.Active.Listener.Address.Socket
				out.Listeners = append(out.Listeners, Listener{Name: listener.Active.Listener.Name, Address: socket.Address, Port: socket.Port})
			}
		case "type.googleapis.com/envoy.admin.v3.ClustersConfigDump":
			if seenCDS {
				return out, errors.New("duplicate Envoy cluster manager")
			}
			seenCDS = true
			out.CDS = item.Version
			for _, cluster := range item.Clusters {
				if slices.Contains(c.Clusters, cluster.Cluster.Name) {
					if cluster.Version != c.CDS {
						return out, errors.New("recovery upstream is stale")
					}
					out.Clusters = append(out.Clusters, cluster.Cluster.Name)
				}
			}
		}
	}
	if err := Validate(c, out, now); err != nil {
		return out, err
	}
	return out, nil
}

func Validate(c Challenge, o Observation, now time.Time) error {
	if c.ID == "" || c.Nonce == "" || c.Plan == "" || c.LDS == "" || c.CDS == "" || !now.Before(c.Expires) || o.Challenge.ID != c.ID || o.Challenge.Nonce != c.Nonce || o.Challenge.Cluster != c.Cluster || o.Challenge.Operation != c.Operation || o.Challenge.Generation != c.Generation || o.Challenge.Plan != c.Plan || o.Challenge.Edge != c.Edge || o.LDS != c.LDS || o.CDS != c.CDS || o.ObservedAt.After(now.Add(5*time.Second)) || now.Sub(o.ObservedAt) > 30*time.Second || len(c.Listeners) == 0 || len(c.Listeners) != len(o.Listeners) || len(c.Clusters) != len(o.Clusters) {
		return errors.New("fresh operation-bound edge proof required")
	}
	seen := map[string]bool{}
	for _, want := range c.Listeners {
		if seen[want.Name] || !slices.Contains(o.Listeners, want) {
			return errors.New("active listener differs from the approved route")
		}
		seen[want.Name] = true
	}
	seen = map[string]bool{}
	for _, want := range c.Clusters {
		if seen[want] || !slices.Contains(o.Clusters, want) {
			return errors.New("recovery upstream is absent or ambiguous")
		}
		seen[want] = true
	}
	return nil
}
