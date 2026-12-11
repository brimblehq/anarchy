package nodeinstall

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/brimblehq/anarchy/internal/nodepb"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// swapRegistrar answers each Register call in turn.
type swapRegistrar struct {
	replies  []*nodepb.RegisterResponse
	errs     []error
	requests []*nodepb.RegisterRequest
}

func (r *swapRegistrar) Register(_ context.Context, p *nodepb.RegisterRequest, _ ...grpc.CallOption) (*nodepb.RegisterResponse, error) {
	i := len(r.requests)
	r.requests = append(r.requests, p)
	if i < len(r.errs) && r.errs[i] != nil {
		return nil, r.errs[i]
	}
	return r.replies[i], nil
}

var newToken = strings.Repeat("b", 64)

func TestRegisterSavesTheReplacementTokenBeforeReturning(t *testing.T) {
	r := &swapRegistrar{replies: []*nodepb.RegisterResponse{{MachineToken: newToken}}}
	var saved []string
	if _, err := Register(context.Background(), r, healthyProbe(), checkOptions(), "test", func(token string) error { saved = append(saved, token); return nil }); err != nil {
		t.Fatal(err)
	}
	if !r.requests[0].RotateToken || len(saved) != 1 || saved[0] != newToken {
		t.Fatalf("rotate=%v saved=%v", r.requests[0].RotateToken, saved)
	}
}

func TestRegisterSavesEvenWhenPreflightFailed(t *testing.T) {
	host := healthyProbe()
	host.arch = "riscv64"
	r := &swapRegistrar{replies: []*nodepb.RegisterResponse{{MachineToken: newToken}}}
	saved := ""
	_, err := Register(context.Background(), r, host, checkOptions(), "test", func(token string) error { saved = token; return nil })
	if err == nil || saved != newToken {
		t.Fatalf("a swapped token must be kept even when the machine can't join: %q %v", saved, err)
	}
}

func TestRegisterFailsWhenTheTokenCantBeSaved(t *testing.T) {
	r := &swapRegistrar{replies: []*nodepb.RegisterResponse{{MachineToken: newToken}}}
	_, err := Register(context.Background(), r, healthyProbe(), checkOptions(), "test", func(string) error { return errors.New("disk full") })
	if err == nil || !strings.Contains(err.Error(), "disk full") {
		t.Fatalf("an unsaved token must stop the install: %v", err)
	}
}

// Only a successful reply can change the token: errors are retried and never touch it.
func TestRegisterErrorsNeverChangeTheToken(t *testing.T) {
	r := &swapRegistrar{
		errs:    []error{status.Error(codes.Unauthenticated, "unknown"), status.Error(codes.Unavailable, "down"), nil},
		replies: []*nodepb.RegisterResponse{nil, nil, {}},
	}
	calls := 0
	if _, err := Register(context.Background(), r, healthyProbe(), checkOptions(), "test", func(string) error { calls++; return nil }); err != nil {
		t.Fatal(err)
	}
	if calls != 0 || len(r.requests) != 3 {
		t.Fatalf("saves=%d attempts=%d", calls, len(r.requests))
	}
}

func TestRegisterWithoutReplacementKeepsOldBehaviour(t *testing.T) {
	r := &swapRegistrar{replies: []*nodepb.RegisterResponse{{}, {MachineToken: newToken}}}
	if _, err := Register(context.Background(), r, healthyProbe(), checkOptions(), "test", nil); err != nil || r.requests[0].RotateToken {
		t.Fatalf("%v rotate=%v", err, r.requests[0].RotateToken)
	}
	if _, err := Register(context.Background(), r, healthyProbe(), checkOptions(), "test", nil); err == nil {
		t.Fatal("a token nobody asked for was accepted")
	}
}
