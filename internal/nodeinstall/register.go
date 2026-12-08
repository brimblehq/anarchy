package nodeinstall

import (
	"context"
	"fmt"
	"github.com/brimblehq/anarchy/internal/nodeagent"
	"strings"
	"time"

	"github.com/brimblehq/anarchy/internal/nodebackoff"
	"github.com/brimblehq/anarchy/internal/nodepb"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type Registrar interface {
	Register(context.Context, *nodepb.RegisterRequest, ...grpc.CallOption) (*nodepb.RegisterResponse, error)
}

// Register checks before changing anything and delivers failures too, including unsupported architectures/names.
func Register(ctx context.Context, client Registrar, host Probe, options Options, cliVersion string) ([]string, error) {
	result, err := Preflight(ctx, host, options)
	if err != nil {
		return nil, err
	}
	_, arch, _, _ := host.Platform()
	name, _ := host.Run(ctx, "hostname")
	name = strings.ToLower(strings.TrimSpace(name))
	request := &nodepb.RegisterRequest{PoolManagementSupported: true, NodeName: name, Arch: arch, CliVersion: cliVersion, Preflight: &nodepb.Preflight{Passed: result.Passed(), Failures: result.Failures()}, WireguardPublicKey: options.WireGuardPublicKey, WireguardEndpoint: options.WireGuardEndpoint}
	var retry nodebackoff.Policy
	for {
		callCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		response, err := client.Register(callCtx, request)
		cancel()
		if err == nil {
			if !result.Passed() {
				return nil, fmt.Errorf("preflight failed and was reported; nothing was changed: %s", strings.Join(result.Failures(), "; "))
			}
			return response.GetWarnings(), nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		switch status.Code(err) {
		case codes.Unauthenticated, codes.Unavailable, codes.DeadlineExceeded, codes.ResourceExhausted:
		default:
			if status.Code(err) == codes.PermissionDenied {
				return nil, &nodeagent.ExitError{Code: 78, Message: "node credential revoked; operator intervention required"}
			}
			return nil, fmt.Errorf("node registration failed: %w", err)
		}
		if err := nodebackoff.Wait(ctx, retry.Next()); err != nil {
			return nil, err
		}
	}
}
