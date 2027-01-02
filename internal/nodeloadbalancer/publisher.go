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

const fieldManager = "brimble-load-balancer"

type addressReader interface {
	GetLoadBalancerAddresses(context.Context, *nodepb.LoadBalancerAddressRequest, ...grpc.CallOption) (*nodepb.LoadBalancerAddressList, error)
}

// Publisher writes the public address reserved for each Service to its status.loadBalancer, so the Service shows
// an EXTERNAL-IP and anything waiting for one can carry on. It also writes a condition that says whether the load
// balancer uses the Service's current settings, and why not. Run it only where k3s's servicelb is off: servicelb
// writes the same field.
type Publisher struct {
	Kubectl serviceReader
	Agent   addressReader
	Logf    func(string, ...any)
	Now     func() time.Time
}

func (p Publisher) Run(ctx context.Context) {
	p.run(ctx, waitForPoll)
}

func (p Publisher) run(ctx context.Context, wait func(context.Context, time.Duration) bool) {
	var unreserved map[string]bool
	for {
		if ctx.Err() != nil {
			return
		}
		pollCtx, cancel := context.WithTimeout(ctx, 25*time.Second)
		var err error
		unreserved, err = p.publish(pollCtx, unreserved)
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

// publish patches every Service whose status does not already show exactly its reserved address, and takes the
// address off a Service whose reservation is gone, so the customer's DNS or automation never keeps pointing at an IP
// Brimble released (and may give to someone else). One failed patch does not stop the others.
//
// The cluster service answers with an error whenever it can't read the reservations, so a successful answer, even an
// empty one, is the current list. Clearing still waits for a second answer in a row without the Service:
// previouslyUnreserved is what the last poll found, and publish returns what this one found. A failed poll returns
// previouslyUnreserved unchanged, so it neither counts towards clearing nor resets it.
func (p Publisher) publish(ctx context.Context, previouslyUnreserved map[string]bool) (map[string]bool, error) {
	list, err := p.Agent.GetLoadBalancerAddresses(ctx, &nodepb.LoadBalancerAddressRequest{})
	if err != nil {
		return previouslyUnreserved, err
	}
	addresses := make(map[string]string, len(list.GetAddresses()))
	for _, item := range list.GetAddresses() {
		address, err := netip.ParseAddr(item.GetIp())
		if err != nil || address.Zone() != "" || address.Is4In6() {
			return previouslyUnreserved, fmt.Errorf("the cluster service sent an invalid address for Service %q", item.GetUid())
		}
		addresses[item.GetUid()] = address.String()
	}
	services, err := listLoadBalancers(ctx, p.Kubectl)
	if err != nil {
		return previouslyUnreserved, err
	}
	unreserved := map[string]bool{}
	var failed []error
	for _, item := range services.services {
		address, ok := addresses[item.Metadata.UID]
		if !ok {
			if !item.showsOneAddress() || !item.addressIsOurs() {
				continue
			}
			unreserved[item.Metadata.UID] = true
			if previouslyUnreserved[item.Metadata.UID] {
				if err := p.clear(ctx, item); err != nil {
					failed = append(failed, err)
				}
			}
			continue
		}
		if item.shows(address) {
			continue
		}
		if err := p.patch(ctx, item, address); err != nil {
			failed = append(failed, err)
		}
	}
	failed = append(failed, p.publishStates(ctx, services, list.GetStates())...)
	return unreserved, errors.Join(failed...)
}

func (s service) shows(address string) bool {
	return s.showsOneAddress() && s.Status.LoadBalancer.Ingress[0].IP == address
}

// showsOneAddress reports whether the status holds what the publisher writes: one IP and no hostname. Anything else
// was not written by Brimble and is left alone.
func (s service) showsOneAddress() bool {
	ingress := s.Status.LoadBalancer.Ingress
	return len(ingress) == 1 && ingress[0].IP != "" && ingress[0].Hostname == ""
}

func (s service) addressIsOurs() bool {
	for _, field := range s.Metadata.ManagedFields {
		if _, owned := field.Fields.Status.LoadBalancer["f:ingress"]; owned && field.Manager == fieldManager {
			return true
		}
	}
	return false
}

// clear removes the address from the status. Like patch, the UID guard stops it touching a Service recreated under the
// same name since the list.
func (p Publisher) clear(ctx context.Context, item service) error {
	body, err := json.Marshal(map[string]any{
		"metadata": map[string]any{"uid": item.Metadata.UID},
		"status":   map[string]any{"loadBalancer": map[string]any{"ingress": nil}},
	})
	if err != nil {
		return err
	}
	if _, err := p.Kubectl.Run(ctx, nil, "patch", "service", "--namespace", item.Metadata.Namespace, item.Metadata.Name,
		"--subresource=status", "--field-manager="+fieldManager, "--type=merge", "--patch", string(body)); err != nil {
		return fmt.Errorf("clear the withdrawn address of Service %s/%s: %w", item.Metadata.Namespace, item.Metadata.Name, err)
	}
	return nil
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
		"--subresource=status", "--field-manager="+fieldManager, "--type=merge", "--patch", string(body)); err != nil {
		return fmt.Errorf("set the address of Service %s/%s: %w", item.Metadata.Namespace, item.Metadata.Name, err)
	}
	return nil
}
