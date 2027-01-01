package clusteregress

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"regexp"
	"time"

	"github.com/brimblehq/anarchy/internal/ciliumegress"
	"github.com/brimblehq/anarchy/internal/egressnet"
	"github.com/brimblehq/anarchy/internal/egresspb"
	"github.com/brimblehq/anarchy/internal/nodecomponents"
	"google.golang.org/grpc"
)

type NodeControl interface {
	ReconcileWorker(context.Context, *egresspb.EgressWorkerInventory, ...grpc.CallOption) (*egresspb.EgressRuntimeSnapshot, error)
	ReportWorkerApplied(context.Context, *egresspb.EgressWorkerApplied, ...grpc.CallOption) (*egresspb.EgressAppliedResponse, error)
}

func observe(ctx context.Context, url, source string, post []byte) (string, error) {
	dialer := &net.Dialer{Timeout: 3 * time.Second}
	if source != "" {
		dialer.LocalAddr = &net.TCPAddr{IP: net.ParseIP(source)}
	}
	transport := &http.Transport{Proxy: nil, DialContext: dialer.DialContext, TLSHandshakeTimeout: 3 * time.Second, DisableKeepAlives: true}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, Timeout: 5 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error {
		return errors.New("source observer redirects are forbidden")
	}}
	method := http.MethodGet
	if post != nil {
		method = http.MethodPost
	}
	req, err := http.NewRequestWithContext(ctx, method, url, bytes.NewReader(post))
	if err != nil {
		return "", err
	}
	if post != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer res.Body.Close()
	body, err := io.ReadAll(io.LimitReader(res.Body, 4097))
	if err != nil || len(body) > 4096 {
		return "", errors.New("invalid source response")
	}
	if post != nil && res.StatusCode == http.StatusNoContent {
		return "", nil
	}
	if res.StatusCode != http.StatusOK {
		return "", fmt.Errorf("source observer returned HTTP %d", res.StatusCode)
	}
	if post != nil {
		return "", nil
	}
	var result struct {
		IP string `json:"ip"`
	}
	if json.Unmarshal(body, &result) != nil || net.ParseIP(result.IP) == nil {
		return "", errors.New("invalid observed source IP")
	}
	return result.IP, nil
}

// RunControl is asynchronous to node installation. Controller outages preserve
// the durable local configuration; they neither stop k3s nor block unrelated pods.
func RunControl(ctx context.Context, client NodeControl, nodeName string, k nodecomponents.Kubectl, logf func(string, ...any)) error {
	if _, err := os.Lstat(StateDir + "/state.json"); errors.Is(err, os.ErrNotExist) {
		call, cancel := context.WithTimeout(ctx, 10*time.Second)
		discovery, err := client.ReconcileWorker(call, &egresspb.EgressWorkerInventory{Sequence: 1})
		cancel()
		if err != nil {
			return err
		}
		if discovery.GetDisabled() {
			return nil
		}
	}
	files := egressnet.FileStore{Dir: StateDir}
	unlock, err := files.Lock()
	if err != nil {
		return err
	}
	defer unlock()
	private, public, err := files.Key()
	if err != nil {
		return err
	}
	m := Manager{Commands: egressnet.LocalCommands{}, PrivateKey: private}
	device, err := externalDevice(ctx, m.Commands)
	if err != nil {
		return err
	}
	var current *Config
	var sequence uint64
	if previous, err := m.load(); err != nil {
		return err
	} else if previous != nil {
		// A change that was interrupted continues from here.
		latest, _ := previous.latest()
		sequence = latest.Sequence
		if !previous.Disabled {
			current = &latest
			if err = m.Apply(ctx, *current, false); err != nil {
				return err
			}
		}
	}
	apps := newAppRuntime(k, logf)
	defer apps.Close()
	// Restore the local webhook before waiting for Heracle. Its cache/TLS state
	// survives a node-agent restart during a control-plane outage.
	if current != nil && current.Apps != nil {
		restore, cancel := context.WithTimeout(ctx, 30*time.Second)
		_, err := apps.Apply(restore, *current)
		cancel()
		if err != nil && logf != nil {
			logf("local egress component recovery pending: %v", err)
		}
	}
	for {
		sequence++
		call, cancel := context.WithTimeout(ctx, 25*time.Second)
		snapshot, err := client.ReconcileWorker(call, &egresspb.EgressWorkerInventory{PublicKey: public, Sequence: sequence, ExternalDevice: device})
		cancel()
		if err == nil && snapshot.GetDisabled() {
			if current != nil {
				if err = m.Clear(ctx); err == nil {
					if err = apps.Withdraw(ctx); err == nil {
						current = nil
					}
				}
			}
		} else if err == nil && !snapshot.GetPending() {
			var config Config
			if len(snapshot.GetProfileJson()) > 8<<20 || json.Unmarshal(snapshot.GetProfileJson(), &config) != nil || config.Node != nodeName || config.Sequence != sequence || config.Digest() != snapshot.GetDigest() {
				err = errors.New("invalid scoped worker configuration")
			} else if err = config.Validate(); err == nil {
				current = &config
			}
		}
		if err != nil && logf != nil {
			logf("egress control unavailable; retaining last valid configuration: %v", err)
		}
		if current != nil {
			config := *current
			fresh, handshakeErr := m.HandshakeFresh(ctx, time.Now())
			report := Report{Version: 2, Epoch: config.Epoch, Revision: config.Revision, Sequence: config.Sequence, Digest: config.Digest(), Health: "healthy"}
			if config.Default != nil && !fresh {
				report.Health = "degraded"
				report.Detail = "gateway tunnel unavailable; cluster traffic uses worker IP"
			}
			if handshakeErr != nil && (config.Default != nil || len(config.Aliases) > 0) && logf != nil {
				logf("egress tunnel inspection: %v", handshakeErr)
			}
			applyCtx, stop := context.WithTimeout(ctx, 45*time.Second)
			applyErr := m.Apply(applyCtx, config, fresh)
			if applyErr == nil {
				report.WebhookListening, applyErr = apps.Apply(applyCtx, config)
			}
			if applyErr == nil && (config.HostRouting || config.Default != nil || len(config.Aliases) > 0) {
				applyErr = inspectCiliumRuntime(
					applyCtx,
					len(config.Aliases) > 0 || config.Apps != nil && len(config.Apps.Assignments) > 0,
					len(config.Aliases) > 0,
				)
			}
			stop()
			if applyErr != nil {
				report.Health = "degraded"
				report.Detail = "worker routing or cluster-local component application failed"
				if errors.Is(applyErr, ciliumegress.ErrStandalonePods) {
					report.Detail = "Matching standalone application pods need manual replacement: remove them, then recreate them after the IP transition."
				}
				if logf != nil {
					logf("egress configuration failed: %v", applyErr)
				}
			} else {
				report.Applied = true
			}
			if report.Applied {
				monitor, cancelMonitor := context.WithTimeout(ctx, 12*time.Second)
				consumed, monitorErr := probePods(monitor, m.Commands, config, logf)
				cancelMonitor()
				if monitorErr != nil && logf != nil {
					logf("pod source monitoring unavailable: %v", monitorErr)
				}
				for _, probe := range config.Probes {
					if consumed[probe.AssignmentID] {
						continue
					}
					data, _ := json.Marshal(map[string]string{"token": probe.Token})
					probeCtx, done := context.WithTimeout(ctx, 5*time.Second)
					_, probeErr := observe(probeCtx, probe.URL, probe.IP, data)
					done()
					if probeErr != nil && logf != nil {
						logf("egress source-alias probe failed assignment=%s: %v", probe.AssignmentID, probeErr)
					}
				}
				if config.Default != nil && fresh {
					probeCtx, done := context.WithTimeout(ctx, 5*time.Second)
					source, probeErr := observe(probeCtx, config.ObserverURL, config.NodeAlias, nil)
					done()
					if judgeGatewayProbe(&report, config.Default.PublicIP, source, probeErr) {
						_ = m.Apply(ctx, config, false)
					}
					if probeErr != nil && logf != nil {
						logf("egress gateway probe failed: %v", probeErr)
					}
				}
			}
			data, _ := json.Marshal(report)
			reportCtx, done := context.WithTimeout(ctx, 10*time.Second)
			_, reportErr := client.ReportWorkerApplied(reportCtx, &egresspb.EgressWorkerApplied{Receipt: "v2:" + string(data)})
			done()
			if reportErr != nil && logf != nil {
				logf("egress report unavailable; forwarding retained: %v", reportErr)
			}
		}
		timer := time.NewTimer(15 * time.Second)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

// judgeGatewayProbe records what the observer saw of traffic sent out through the gateway tunnel, and says whether to
// fall back to the worker IP. A fresh handshake only shows the tunnel handshakes: it can keep doing that while
// packets get through one way only (Fly.io saw this on Linux 5.15). So a probe that fails marks the worker degraded.
// It does not change routing: the observer itself may be down, and that must not move every node off its static IP.
// A probe that comes back from the wrong address still falls back, as before.
func judgeGatewayProbe(report *Report, assigned, observed string, probeErr error) (fallBack bool) {
	if probeErr != nil {
		report.Health = "degraded"
		report.Detail = "gateway tunnel is up but test traffic through it got no answer"
		return false
	}
	report.ObservedIP = observed
	if observed != assigned {
		report.Health = "degraded"
		report.Detail = "outside source differs from assigned cluster IP"
		return true
	}
	return false
}

func externalDevice(ctx context.Context, commands egressnet.Commands) (string, error) {
	data, err := commands.Run(ctx, nil, "ip", "-4", "-j", "route", "show", "table", "main", "default")
	if err != nil {
		return "", err
	}
	var routes []struct {
		Dev    string `json:"dev"`
		Metric int    `json:"metric"`
	}
	if json.Unmarshal(data, &routes) != nil {
		return "", errors.New("invalid default-route inventory")
	}
	device := ""
	metric := int(^uint(0) >> 1)
	valid := regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,14}$`)
	for _, route := range routes {
		if valid.MatchString(route.Dev) && route.Dev != Interface && route.Metric < metric {
			metric = route.Metric
			device = route.Dev
		}
	}
	if device == "" {
		return "", errors.New("no unambiguous IPv4 internet interface is available")
	}
	return device, nil
}

// Clear is explicit withdrawal, not a timer or transport-error response. Retain
// the high-water mark, and persist the disabled state before removing routes.
func (m Manager) Clear(ctx context.Context) error {
	previous, err := m.load()
	if err != nil || previous == nil {
		return err
	}
	previous.Disabled = true
	if err = m.save(*previous); err != nil {
		return err
	}
	exists, err := m.ownedTable(ctx)
	if err != nil {
		return err
	}
	if exists {
		rules := fmt.Sprintf("delete table inet %s\n", Table)
		if err = m.run(ctx, []byte(rules), "nft", "-f", "-"); err != nil {
			return err
		}
	}
	empty := previous.Config
	empty.Default = nil
	empty.Aliases = nil
	if err = m.sourceRules(ctx, empty, previous); err != nil {
		return err
	}
	data, err := m.Commands.Run(ctx, nil, "ip", "-d", "-j", "link", "show")
	if err != nil {
		return err
	}
	var links []struct {
		IfName   string `json:"ifname"`
		IfAlias  string `json:"ifalias"`
		LinkInfo struct {
			Kind string `json:"info_kind"`
		} `json:"linkinfo"`
	}
	if json.Unmarshal(data, &links) != nil {
		return errors.New("invalid withdrawal interface inventory")
	}
	for _, link := range links {
		if link.IfName != Interface {
			continue
		}
		if link.IfAlias != Owner || link.LinkInfo.Kind != "wireguard" {
			return errors.New("refusing to delete an unowned worker tunnel")
		}
		if err = m.run(ctx, nil, "ip", "link", "del", "dev", Interface); err != nil {
			return err
		}
	}
	return nil
}
