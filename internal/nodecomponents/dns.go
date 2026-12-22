// Package nodecomponents installs and observes pinned components on an existing k3s server.
package nodecomponents

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"strings"

	"github.com/brimblehq/anarchy/internal/nodepb"
)

const DNS = "dns-autoscaler"
const controller = "brimble-dns-autoscaler"

//go:embed dns.json
var dnsTemplate string

var pinnedImage = regexp.MustCompile(`^[a-zA-Z0-9./:_-]+:v?([0-9]+\.[0-9]+\.[0-9]+)@sha256:[0-9a-f]{64}$`)

// RenderDNS never specifies CoreDNS replicas: that field belongs to the proportional autoscaler.
func RenderDNS(component *nodepb.Component) ([]byte, error) {
	if component == nil || component.GetName() != DNS || component.GetChart() != nil || component.GetBundled() {
		return nil, fmt.Errorf("DNS needs a pinned image component")
	}
	match := pinnedImage.FindStringSubmatch(component.GetImage())
	if len(match) != 2 || match[1] != component.GetVersion() {
		return nil, fmt.Errorf("DNS image must have the requested version tag and a sha256 digest")
	}
	image, _ := json.Marshal(component.GetImage())
	version, _ := json.Marshal(component.GetVersion())
	return []byte(strings.NewReplacer("{{IMAGE}}", string(image), "{{VERSION}}", string(version)).Replace(dnsTemplate)), nil
}

// DesiredDNS mirrors the pinned controller's linear policy; it is a readiness check, never a second scaler.
func DesiredDNS(nodes int, cores float64) int {
	replicas := max(1, int(math.Ceil(float64(nodes)/8)), int(math.Ceil(cores/64)))
	if nodes > 1 {
		replicas = max(2, replicas)
	}
	return replicas
}
