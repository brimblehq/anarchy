// Package ciliumegress implements cluster-local application egress admission and
// policy repair. It neither provisions public IPs nor replaces Cilium's datapath.
package ciliumegress

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"regexp"
	"strings"
)

const AssignmentLabel = "egress.brimble.io/assignment"
const GuardName = "brimble-egress-check"
const Namespace = "brimble-system"

var name = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$`)
var digestImage = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9./:_-]*@sha256:[a-f0-9]{64}$`)
var labelPart = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9_.-]{0,61}[A-Za-z0-9])?$`)
var deviceName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,14}$`)
var nodeName = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9.-]{0,251}[a-z0-9])?$`)

// Snapshot is persisted by Brimble inside the cluster, e.g. in a mounted
// ConfigMap. An unavailable/malformed update must never replace a valid snapshot.
// Withdrawal is explicit: draining entries stay here until traffic is blocked
// and policy/connection retirement has been acknowledged.
type Snapshot struct {
	NodeDevices map[string]string `json:"nodeDevices,omitempty"`
	ClusterID   string            `json:"clusterId"`
	Revision    uint64            `json:"revision"`
	GuardImage  string            `json:"guardImage"`
	ObserverURL string            `json:"observerUrl"`
	Assignments []Assignment      `json:"assignments"`
}

type Assignment struct {
	GatewayEgressIPs map[string]string `json:"gatewayEgressIPs,omitempty"`
	ID               string            `json:"id"`
	Namespace        string            `json:"namespace"`
	MatchLabels      map[string]string `json:"matchLabels"`
	PublicIP         string            `json:"publicIp"`
	EgressIP         string            `json:"egressIp"`
	GatewayLabels    map[string]string `json:"gatewayLabels"`
	ExcludedCIDRs    []string          `json:"excludedCidrs"`
	State            string            `json:"state"` // active, configuring, draining
}

func validLabels(labels map[string]string) bool {
	if len(labels) == 0 || len(labels) > 16 {
		return false
	}
	for k, v := range labels {
		if len(v) > 63 || v != "" && !labelPart.MatchString(v) {
			return false
		}
		parts := strings.Split(k, "/")
		if len(parts) > 2 || !labelPart.MatchString(parts[len(parts)-1]) {
			return false
		}
		if len(parts) == 2 {
			if len(parts[0]) > 253 {
				return false
			}
			for _, p := range strings.Split(parts[0], ".") {
				if !name.MatchString(p) {
					return false
				}
			}
		}
	}
	return true
}

func (s Snapshot) Validate() error {
	if s.ClusterID == "" || len(s.ClusterID) > 128 || s.Revision == 0 || len(s.Assignments) > 4096 || !digestImage.MatchString(s.GuardImage) {
		return errors.New("invalid cluster snapshot, revision or pinned guard image")
	}
	if len(s.NodeDevices) > 256 {
		return errors.New("too many worker interfaces")
	}
	for node, device := range s.NodeDevices {
		if !nodeName.MatchString(node) || !deviceName.MatchString(device) {
			return errors.New("invalid worker interface binding")
		}
	}
	u, err := url.Parse(s.ObserverURL)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.Fragment != "" || u.RawQuery != "" {
		return errors.New("observer must be a direct HTTPS URL without credentials, query or fragment")
	}
	ids := map[string]bool{}
	addresses := map[string]bool{}
	public := map[string]bool{}
	for i, a := range s.Assignments {
		if len(a.GatewayEgressIPs) > 256 {
			return errors.New("too many gateway bindings")
		}
		for node, source := range a.GatewayEgressIPs {
			ip, e := netip.ParseAddr(source)
			if !nodeName.MatchString(node) || e != nil || !ip.Is4() || !ip.IsPrivate() || ip.String() != source {
				return errors.New("invalid per-worker application source binding")
			}
		}
		if !name.MatchString(a.ID) || len(a.ID) > 42 || !name.MatchString(a.Namespace) || !validLabels(a.MatchLabels) || !validLabels(a.GatewayLabels) ||
			ids[a.ID] {
			return errors.New("invalid or duplicate assignment identity/selector")
		}
		for k := range a.MatchLabels {
			if strings.HasPrefix(k, "egress.brimble.io/") {
				return errors.New("customer selectors cannot use Brimble egress labels")
			}
		}
		if a.State != "active" && a.State != "configuring" && a.State != "draining" {
			return errors.New("invalid assignment state")
		}
		for _, v := range []string{a.PublicIP, a.EgressIP} {
			ip, e := netip.ParseAddr(v)
			if e != nil || !ip.Is4() || !ip.IsGlobalUnicast() || ip.String() != v {
				return errors.New("assignment requires canonical unicast IPv4 addresses")
			}
		}
		if addresses[a.EgressIP] || public[a.PublicIP] {
			return errors.New("applications require distinct private and public egress addresses")
		}
		ids[a.ID], addresses[a.EgressIP], public[a.PublicIP] = true, true, true
		if len(a.ExcludedCIDRs) > 512 {
			return errors.New("too many excluded networks")
		}
		for _, cidr := range a.ExcludedCIDRs {
			p, e := netip.ParsePrefix(cidr)
			if e != nil || !p.Addr().Is4() || p != p.Masked() || p.Bits() == 0 {
				return errors.New("invalid excluded IPv4 network")
			}
		}
		for _, b := range s.Assignments[:i] {
			if a.overlaps(b) {
				return fmt.Errorf("overlapping application selectors: %s and %s", a.ID, b.ID)
			}
		}
	}
	return nil
}

func (a Assignment) overlaps(b Assignment) bool {
	if a.Namespace != b.Namespace {
		return false
	}
	for k, v := range a.MatchLabels {
		if other, ok := b.MatchLabels[k]; ok && other != v {
			return false
		}
	}
	return true
}

func (s Snapshot) Match(namespace string, labels map[string]string) *Assignment {
	for i := range s.Assignments {
		a := &s.Assignments[i]
		if a.Namespace != namespace {
			continue
		}
		match := true
		for k, v := range a.MatchLabels {
			actual, ok := labels[k]
			if !ok || actual != v {
				match = false
				break
			}
		}
		if match {
			return a
		}
	}
	return nil
}

func (s Snapshot) Find(id string) *Assignment {
	for i := range s.Assignments {
		if s.Assignments[i].ID == id {
			return &s.Assignments[i]
		}
	}
	return nil
}

// Policy does not claim that deletion blocks traffic: Cilium's ordinary routing
// may resume until this object is restored. Startup checks and alerts cover that
// accepted limitation, not per-packet no-fallback enforcement.
func (a Assignment) Policy() ([]byte, error) {
	labels := map[string]string{AssignmentLabel: a.ID, "io.kubernetes.pod.namespace": a.Namespace}
	return json.Marshal(
		map[string]any{
			"apiVersion": "cilium.io/v2",
			"kind":       "CiliumEgressGatewayPolicy",
			"metadata":   map[string]any{"name": "brimble-app-" + a.ID, "labels": map[string]string{"app.kubernetes.io/managed-by": "brimble"}},
			"spec": map[string]any{
				"selectors":        []any{map[string]any{"podSelector": map[string]any{"matchLabels": labels}}},
				"destinationCIDRs": []string{"0.0.0.0/0"},
				"excludedCIDRs":    a.ExcludedCIDRs,
				"egressGateway":    map[string]any{"nodeSelector": map[string]any{"matchLabels": a.GatewayLabels}, "egressIP": a.EgressIP},
			},
		},
	)
}

func (s Snapshot) Guard(a Assignment) map[string]any {
	return map[string]any{
		"name":                     GuardName,
		"image":                    s.GuardImage,
		"imagePullPolicy":          "IfNotPresent",
		"terminationMessagePolicy": "FallbackToLogsOnError",
		"command":                  []string{"/usr/local/bin/brimble", "node", "egress", "app-check"},
		"args":                     []string{"--observer", s.ObserverURL, "--expected-ip", a.PublicIP, "--timeout", "120s"},
		"securityContext": map[string]any{
			"allowPrivilegeEscalation": false,
			"readOnlyRootFilesystem":   true,
			"runAsNonRoot":             true,
			"runAsUser":                65532,
			"capabilities":             map[string]any{"drop": []string{"ALL"}},
			"seccompProfile":           map[string]any{"type": "RuntimeDefault"},
		},
		"resources": map[string]any{
			"requests": map[string]string{"cpu": "10m", "memory": "16Mi"},
			"limits":   map[string]string{"cpu": "100m", "memory": "64Mi"},
		},
	}
}
