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

func (a addressList) GetLoadBalancerAddresses(
	context.Context,
	*nodepb.LoadBalancerAddressRequest,
	...grpc.CallOption,
) (*nodepb.LoadBalancerAddressList, error) {
	return a.list, a.err
}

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
	if _, err := publisher.publish(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	want := []string{
		`patch service --namespace web new --subresource=status --field-manager=brimble-load-balancer --type=merge --patch {"metadata":{"uid":"one"},"status":{"loadBalancer":{"ingress":[{"ip":"1.1.1.1"}]}}}`,
		`patch service --namespace web moved --subresource=status --field-manager=brimble-load-balancer --type=merge --patch {"metadata":{"uid":"three"},"status":{"loadBalancer":{"ingress":[{"ip":"2606:4700::1111"}]}}}`,
	}
	if !slices.Equal(kube.patches, want) {
		t.Fatalf("patches =\n%s\nwant\n%s", strings.Join(kube.patches, "\n"), strings.Join(want, "\n"))
	}
}

func TestPublishKeepsGoingPastAFailedPatch(t *testing.T) {
	kube := &cluster{list: services, fail: "new"}
	_, err := Publisher{Kubectl: kube, Agent: reserved("one", "1.1.1.1", "three", "8.8.8.8")}.publish(context.Background(), nil)
	if err == nil || len(kube.patches) != 2 {
		t.Fatalf("error = %v, patches = %v: want the failure reported and the other Service still patched", err, kube.patches)
	}
}

func TestPublishRefusesBadAddresses(t *testing.T) {
	kube := &cluster{list: services}
	for _, address := range []string{"not-an-ip", "fe80::1%eth0", "::ffff:1.1.1.1"} {
		if _, err := (Publisher{Kubectl: kube, Agent: reserved("one", address)}).publish(context.Background(), nil); err == nil {
			t.Fatalf("address %q was accepted", address)
		}
	}
	if len(kube.patches) != 0 {
		t.Fatalf("patches = %v after refused answers", kube.patches)
	}
}

const withdrawn = `{"metadata":{"resourceVersion":"9"},"items":[
	{"metadata":{"namespace":"web","name":"someone-elses","uid":"s","managedFields":[{"manager":"controller","fieldsV1":{"f:status":{"f:loadBalancer":{"f:ingress":{}}}}}]},"spec":{"type":"LoadBalancer"},
	 "status":{"loadBalancer":{"ingress":[{"ip":"10.0.0.240"}]}}},
	{"metadata":{"namespace":"web","name":"kept","uid":"k","managedFields":[{"manager":"brimble-load-balancer","fieldsV1":{"f:status":{"f:loadBalancer":{"f:ingress":{}}}}}]},"spec":{"type":"LoadBalancer"},
	 "status":{"loadBalancer":{"ingress":[{"ip":"8.8.4.4"}]}}},
	{"metadata":{"namespace":"web","name":"gone","uid":"g","managedFields":[{"manager":"brimble-load-balancer","fieldsV1":{"f:status":{"f:loadBalancer":{"f:ingress":{}}}}}]},"spec":{"type":"LoadBalancer"},
	 "status":{"loadBalancer":{"ingress":[{"ip":"9.9.9.9"}]}}},
	{"metadata":{"namespace":"shop","name":"also-gone","uid":"a","managedFields":[{"manager":"brimble-load-balancer","fieldsV1":{"f:status":{"f:loadBalancer":{"f:ingress":{}}}}}]},"spec":{"type":"LoadBalancer"},
	 "status":{"loadBalancer":{"ingress":[{"ip":"1.0.0.1"}]}}},
	{"metadata":{"namespace":"web","name":"hostname","uid":"h","managedFields":[{"manager":"brimble-load-balancer","fieldsV1":{"f:status":{"f:loadBalancer":{"f:ingress":{}}}}}]},"spec":{"type":"LoadBalancer"},
	 "status":{"loadBalancer":{"ingress":[{"hostname":"lb.example.com"}]}}},
	{"metadata":{"namespace":"web","name":"two-ips","uid":"t","managedFields":[{"manager":"brimble-load-balancer","fieldsV1":{"f:status":{"f:loadBalancer":{"f:ingress":{}}}}}]},"spec":{"type":"LoadBalancer"},
	 "status":{"loadBalancer":{"ingress":[{"ip":"1.1.1.1"},{"ip":"1.0.0.2"}]}}},
	{"metadata":{"namespace":"web","name":"classed","uid":"c","managedFields":[{"manager":"brimble-load-balancer","fieldsV1":{"f:status":{"f:loadBalancer":{"f:ingress":{}}}}}]},"spec":{"type":"LoadBalancer","loadBalancerClass":"x"},
	 "status":{"loadBalancer":{"ingress":[{"ip":"1.1.1.2"}]}}},
	{"metadata":{"namespace":"web","name":"pending","uid":"p","managedFields":[{"manager":"brimble-load-balancer","fieldsV1":{"f:status":{"f:loadBalancer":{"f:ingress":{}}}}}]},"spec":{"type":"LoadBalancer"}}
]}`

func clearPatch(namespace, name, uid string) string {
	return `patch service --namespace ` + namespace + ` ` + name + ` --subresource=status --field-manager=brimble-load-balancer --type=merge --patch {"metadata":{"uid":"` + uid + `"},"status":{"loadBalancer":{"ingress":null}}}`
}

// A withdrawn address comes off the Service on the second answer in a row without its reservation, and only where
// the status is what Brimble writes.
func TestPublishClearsAWithdrawnAddressOnTheSecondAnswer(t *testing.T) {
	kube := &cluster{list: withdrawn}
	publisher := Publisher{Kubectl: kube, Agent: reserved("k", "8.8.4.4")}
	unreserved, err := publisher.publish(context.Background(), nil)
	if err != nil || len(kube.patches) != 0 {
		t.Fatalf("first answer: error %v, patches %v; want nothing cleared yet", err, kube.patches)
	}
	if len(unreserved) != 2 || !unreserved["g"] || !unreserved["a"] {
		t.Fatalf("unreserved = %v, want only the two Services showing a Brimble address", unreserved)
	}
	if _, err := publisher.publish(context.Background(), unreserved); err != nil {
		t.Fatal(err)
	}
	want := []string{clearPatch("web", "gone", "g"), clearPatch("shop", "also-gone", "a")}
	if !slices.Equal(kube.patches, want) {
		t.Fatalf("patches =\n%s\nwant\n%s", strings.Join(kube.patches, "\n"), strings.Join(want, "\n"))
	}
}

// An empty list is a real answer: a cluster whose last reservation was released has its address cleared too.
func TestPublishClearsAfterTheLastReservationIsGone(t *testing.T) {
	kube := &cluster{list: withdrawn}
	publisher := Publisher{Kubectl: kube, Agent: reserved()}
	unreserved, _ := publisher.publish(context.Background(), nil)
	if _, err := publisher.publish(context.Background(), unreserved); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(kube.patches, clearPatch("web", "kept", "k")) || len(kube.patches) != 3 {
		t.Fatalf("patches = %v, want the three Brimble addresses cleared", kube.patches)
	}
}

// A failed answer neither clears nor forgets: only two successful answers without the reservation clear, and an
// answer that lists it again starts over.
func TestPublishClearsOnlyOnSuccessfulAnswers(t *testing.T) {
	kube := &cluster{list: withdrawn}
	ok := Publisher{Kubectl: kube, Agent: reserved("k", "8.8.4.4", "a", "1.0.0.1")}
	failing := Publisher{Kubectl: kube, Agent: addressList{err: status.Error(codes.Unavailable, "down")}}
	relisted := Publisher{Kubectl: kube, Agent: reserved("k", "8.8.4.4", "a", "1.0.0.1", "g", "9.9.9.9")}

	unreserved, _ := ok.publish(context.Background(), nil)
	unreserved, err := failing.publish(context.Background(), unreserved)
	if err == nil || len(kube.patches) != 0 || !unreserved["g"] {
		t.Fatalf("failed answer: error %v, patches %v, unreserved %v", err, kube.patches, unreserved)
	}
	unreserved, _ = relisted.publish(context.Background(), unreserved)
	if _, err := ok.publish(context.Background(), unreserved); err != nil || len(kube.patches) != 0 {
		t.Fatalf("an address listed again in between was cleared: %v %v", err, kube.patches)
	}
}

func TestPublisherRunCarriesTheUnreservedServicesBetweenPolls(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	kube := &cluster{list: withdrawn}
	polls := 0
	Publisher{Kubectl: kube, Agent: reserved("k", "8.8.4.4", "a", "1.0.0.1")}.run(ctx, func(context.Context, time.Duration) bool {
		polls++
		return polls < 2
	})
	if !slices.Equal(kube.patches, []string{clearPatch("web", "gone", "g")}) {
		t.Fatalf("patches after two polls = %v, want the withdrawn address cleared once", kube.patches)
	}
}

func TestPublisherBacksOffWhileTheServiceIsOff(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var delays []time.Duration
	Publisher{
		Kubectl: &cluster{list: services},
		Agent:   addressList{err: status.Error(codes.Unimplemented, "off")},
	}.run(
		ctx,
		func(_ context.Context, delay time.Duration) bool {
			delays = append(delays, delay)
			return len(delays) < 2
		},
	)
	if !slices.Equal(delays, []time.Duration{unimplementedInterval, unimplementedInterval}) {
		t.Fatalf("delays = %v", delays)
	}
}
