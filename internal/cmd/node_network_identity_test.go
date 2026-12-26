package cmd

import (
	"context"
	"testing"

	"github.com/brimblehq/anarchy/internal/nodenetwork"
	"github.com/brimblehq/anarchy/internal/nodepb"
	"google.golang.org/grpc"
)

func TestNetworkIdentityForManagedAndOwnMachines(t *testing.T) {
	network := nodenetwork.Manager{Dir: t.TempDir()}
	managed, err := networkIdentity(network, false, "")
	if err != nil || managed.PublicKey == "" || managed.Endpoint != "" {
		t.Fatalf("managed identity = %+v, %v", managed, err)
	}
	retry, err := networkIdentity(network, false, "")
	if err != nil || retry != managed {
		t.Fatalf("managed retry changed identity: %+v, %v", retry, err)
	}
	if _, err := networkIdentity(network, false, "203.0.113.1:51820"); err == nil {
		t.Fatal("a managed machine could override Core's endpoint")
	}
	own, err := networkIdentity(network, true, "customer.example.com:443")
	if err != nil || own.PublicKey != managed.PublicKey || own.Endpoint != "customer.example.com:443" {
		t.Fatalf("own identity = %+v, %v", own, err)
	}
}

type emptyNetwork struct{}

func (emptyNetwork) GetNetwork(context.Context, *nodepb.GetNetworkRequest, ...grpc.CallOption) (*nodepb.NetworkConfig, error) {
	return &nodepb.NetworkConfig{}, nil
}

func TestJoinNetworkStopsOnANetworkItCannotApply(t *testing.T) {
	// No Commands are supplied: a network that fails its checks must stop the install before touching the host.
	if err := joinNetwork(context.Background(), nodenetwork.Manager{Agent: emptyNetwork{}, Dir: t.TempDir()}); err == nil {
		t.Fatal("an empty network was accepted")
	}
}
