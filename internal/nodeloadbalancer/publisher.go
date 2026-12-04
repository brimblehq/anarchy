package nodeloadbalancer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"time"

	"github.com/brimblehq/anarchy/internal/nodepb"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type addressReader interface {
	GetLoadBalancerAddresses(context.Context, *nodepb.LoadBalancerAddressRequest, ...grpc.CallOption) (*nodepb.LoadBalancerAddressList, error)
}

// Publisher writes the public address reserved for each Service to its status.loadBalancer, so the Service shows
// an EXTERNAL-IP and anything waiting for one can carry on. Run it only where k3s's servicelb is off: servicelb
// writes the same field.
type Publisher struct {
	Kubectl serviceReader
	Agent   addressReader
	Logf    func(string, ...any)
}

func (p Publisher) Run(ctx context.Context) {
	p.run(ctx, waitForPoll)
}

func (p Publisher) run(ctx context.Context, wait func(context.Context, time.Duration) bool) {
	for {
		if ctx.Err() != nil {
			return
		}
		pollCtx, cancel := context.WithTimeout(ctx, 25*time.Second)
		err := p.publish(pollCtx)
		cancel()
		delay := pollInterval
		if status.Code(err) == codes.Unimplemented {
			delay = unimplementedInterval
		}
		if err != nil && ctx.Err() == nil && p.Logf != nil {
			p.Logf("publish load balancer addresses: %v", err)
		}
		if !wait(ctx, delay) {
			return
		}
	}
}

// publish patches every Service whose status does not already show exactly its reserved address. One failed
// patch does not stop the others.
func (p Publisher) publish(ctx context.Context) error {
	list, err := p.Agent.GetLoadBalancerAddresses(ctx, &nodepb.LoadBalancerAddressRequest{})
	if err != nil {
		return err
	}
	if len(list.GetAddresses()) == 0 {
		return nil
	}
	addresses := make(map[string]string, len(list.GetAddresses()))
	for _, item := range list.GetAddresses() {
		address, err := netip.ParseAddr(item.GetIp())
		if err != nil || address.Zone() != "" || address.Is4In6() {
			return fmt.Errorf("the cluster service sent an invalid address for Service %q", item.GetUid())
		}
		addresses[item.GetUid()] = address.String()
	}
	_, services, err := listLoadBalancers(ctx, p.Kubectl)
	if err != nil {
		return err
	}
	var failed []error
	for _, item := range services {
		address, ok := addresses[item.Metadata.UID]
		if !ok || item.shows(address) {
			continue
		}
		if err := p.patch(ctx, item, address); err != nil {
			failed = append(failed, err)
		}
	}
	return errors.Join(failed...)
}

func (s service) shows(address string) bool {
	ingress := s.Status.LoadBalancer.Ingress
	return len(ingress) == 1 && ingress[0].IP == address && ingress[0].Hostname == ""
}

// patch sets the status by name. The UID in the patch is immutable, so if the Service was deleted and recreated
// under the same name since the list, Kubernetes refuses the patch instead of giving the new one this address.
func (p Publisher) patch(ctx context.Context, item service, address string) error {
	body, err := json.Marshal(map[string]any{
		"metadata": map[string]any{"uid": item.Metadata.UID},
		"status":   map[string]any{"loadBalancer": map[string]any{"ingress": []map[string]string{{"ip": address}}}},
	})
	if err != nil {
		return err
	}
	if _, err := p.Kubectl.Run(ctx, nil, "patch", "service", "--namespace", item.Metadata.Namespace, item.Metadata.Name,
		"--subresource=status", "--type=merge", "--patch", string(body)); err != nil {
		return fmt.Errorf("set the address of Service %s/%s: %w", item.Metadata.Namespace, item.Metadata.Name, err)
	}
	return nil
}
