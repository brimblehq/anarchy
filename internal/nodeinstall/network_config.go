package nodeinstall

import (
	"fmt"
	"net/netip"

	"github.com/brimblehq/anarchy/internal/nodepb"
)

// Network options are optional so existing installations retain the same rendered configuration.
func validateNetworkConfig(plan *nodepb.InstallPlan) error {
	pod, service := plan.GetPodCidr(), plan.GetServiceCidr()
	if pod == "" {
		pod = "10.42.0.0/16"
	}
	if service == "" {
		service = "10.43.0.0/16"
	}
	pods, err := parseNetworkPrefix(pod, 24)
	if err != nil {
		return fmt.Errorf("pod CIDR: %w", err)
	}
	services, err := parseNetworkPrefix(service, 28)
	if err != nil {
		return fmt.Errorf("service CIDR: %w", err)
	}
	if pods.Overlaps(services) {
		return fmt.Errorf("pod and service CIDRs must not overlap")
	}
	if ip, err := netip.ParseAddr(plan.GetNodeIp()); err == nil && (pods.Contains(ip) || services.Contains(ip)) {
		return fmt.Errorf("node IP overlaps the pod or service CIDR")
	}
	if mtu := plan.GetCiliumMtu(); mtu != 0 && (mtu < 1280 || mtu > 9000) {
		return fmt.Errorf("cilium MTU must be zero for automatic detection or 1280..9000")
	}
	return nil
}

func parseNetworkPrefix(value string, maxBits int) (netip.Prefix, error) {
	prefix, err := netip.ParsePrefix(value)
	if err != nil || !prefix.Addr().Is4() || !prefix.Addr().IsGlobalUnicast() || prefix.Bits() < 8 || prefix.Bits() > maxBits || prefix.Masked() != prefix {
		return netip.Prefix{}, fmt.Errorf("expected a canonical unicast IPv4 CIDR with prefix length 8..%d", maxBits)
	}
	return prefix, nil
}

func serviceDNS(cidr string) (string, error) {
	prefix, err := parseNetworkPrefix(cidr, 28)
	if err != nil {
		return "", err
	}
	address := prefix.Addr()
	for i := 0; i < 10; i++ {
		address = address.Next()
	}
	return address.String(), nil
}
