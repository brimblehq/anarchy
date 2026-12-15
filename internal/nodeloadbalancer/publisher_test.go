package nodeloadbalancer

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/brimblehq/anarchy/internal/nodepb"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type addressList struct {
	list *nodepb.LoadBalancerAddressList
	err  error
}

func (a addressList) GetLoadBalancerAddresses(context.Context, *nodepb.LoadBalancerAddressRequest, ...grpc.CallOption) (*nodepb.LoadBalancerAddressList, error) {
	return a.list, a.err
}

// cluster answers one service list and records every patch.
type cluster struct {
	list    string
	patches []string
	fail    string
}

func (c *cluster) Run(_ context.Context, _ []byte, args ...string) ([]byte, error) {
	if args[0] == "get" {
		return []byte(c.list), nil
	}
	c.patches = append(c.patches, strings.Join(args, " "))
	if c.fail != "" && slices.Contains(args, c.fail) {
		return nil, errors.New("conflict")
	}
	return nil, nil
}

const services = `{"metadata":{"resourceVersion":"7"},"items":[
	{"metadata":{"namespace":"web","name":"new","uid":"one"},"spec":{"type":"LoadBalancer"}},
	{"metadata":{"namespace":"web","name":"done","uid":"two"},"spec":{"type":"LoadBalancer"},
	 "status":{"loadBalancer":{"ingress":[{"ip":"8.8.4.4"}]}}},
	{"metadata":{"namespace":"web","name":"moved","uid":"three"},"spec":{"type":"LoadBalancer"},
	 "status":{"loadBalancer":{"ingress":[{"ip":"9.9.9.9"}]}}},
	{"metadata":{"namespace":"web","name":"waiting","uid":"four"},"spec":{"type":"LoadBalancer"}},
	{"metadata":{"namespace":"web","name":"other","uid":"five"},"spec":{"type":"LoadBalancer","loadBalancerClass":"x"}}
]}`

func reserved(pairs ...string) addressList {
	list := &nodepb.LoadBalancerAddressList{}
	for i := 0; i < len(pairs); i += 2 {
		list.Addresses = append(list.Addresses, &nodepb.LoadBalancerServiceAddress{Uid: pairs[i], Ip: pairs[i+1]})
	}
	return addressList{list: list}
}

func TestPublishPatchesOnlyServicesShowingTheWrongAddress(t *testing.T) {
	kube := &cluster{list: services}
	publisher := Publisher{Kubectl: kube, Agent: reserved("one", "1.1.1.1", "two", "8.8.4.4", "three", "2606:4700::1111", "five", "8.8.8.8")}
	if err := publisher.publish(context.Background()); err != nil {
		t.Fatal(err)
	}
	want := []string{
		`patch service --namespace web new --subresource=status --type=merge --patch {"metadata":{"uid":"one"},"status":{"loadBalancer":{"ingress":[{"ip":"1.1.1.1"}]}}}`,
		`patch service --namespace web moved --subresource=status --type=merge --patch {"metadata":{"uid":"three"},"status":{"loadBalancer":{"ingress":[{"ip":"2606:4700::1111"}]}}}`,
	}
	if !slices.Equal(kube.patches, want) {
		t.Fatalf("patches =\n%s\nwant\n%s", strings.Join(kube.patches, "\n"), strings.Join(want, "\n"))
	}
}

func TestPublishKeepsGoingPastAFailedPatch(t *testing.T) {
	kube := &cluster{list: services, fail: "new"}
	err := Publisher{Kubectl: kube, Agent: reserved("one", "1.1.1.1", "three", "8.8.8.8")}.publish(context.Background())
	if err == nil || len(kube.patches) != 2 {
		t.Fatalf("error = %v, patches = %v: want the failure reported and the other Service still patched", err, kube.patches)
	}
}

func TestPublishRefusesBadAddressesAndSkipsEmptyLists(t *testing.T) {
	kube := &cluster{list: services}
	for _, address := range []string{"not-an-ip", "fe80::1%eth0", "::ffff:1.1.1.1"} {
		if err := (Publisher{Kubectl: kube, Agent: reserved("one", address)}).publish(context.Background()); err == nil {
			t.Fatalf("address %q was accepted", address)
		}
	}
	if err := (Publisher{Kubectl: kube, Agent: reserved()}).publish(context.Background()); err != nil || len(kube.patches) != 0 {
		t.Fatalf("error = %v, patches = %v", err, kube.patches)
	}
}

func TestPublisherBacksOffWhileTheServiceIsOff(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var delays []time.Duration
	Publisher{Kubectl: &cluster{list: services}, Agent: addressList{err: status.Error(codes.Unimplemented, "off")}}.run(ctx, func(_ context.Context, delay time.Duration) bool {
		delays = append(delays, delay)
		return len(delays) < 2
	})
	if !slices.Equal(delays, []time.Duration{unimplementedInterval, unimplementedInterval}) {
		t.Fatalf("delays = %v", delays)
	}
}
