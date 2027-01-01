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
// With replaceToken set it also asks Heracle to replace the first-boot token, and saves the new one before anything
// else uses the connection. Only this reply can change the token file: no error from Heracle ever does.
func Register(ctx context.Context, client Registrar, host Probe, options Options, cliVersion string, replaceToken func(string) error) ([]string, error) {
	result, err := Preflight(ctx, host, options)
	if err != nil {
		return nil, err
	}
	_, arch, _, _ := host.Platform()
	name, _ := host.Run(ctx, "hostname")
	name = strings.ToLower(strings.TrimSpace(name))
	request := &nodepb.RegisterRequest{
		PoolManagementSupported: true,
		ByoDetachSupported:      true,
		NodeName:                name,
		Arch:                    arch,
		CliVersion:              cliVersion,
		Preflight:               &nodepb.Preflight{Passed: result.Passed(), Failures: result.Failures()},
		WireguardPublicKey:      options.WireGuardPublicKey,
		WireguardEndpoint:       options.WireGuardEndpoint,
		RotateToken:             replaceToken != nil,
	}
	var retry nodebackoff.Policy
	for {
		callCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		response, err := client.Register(callCtx, request)
		cancel()
		if err == nil {
			// Saved even after a failed preflight: Heracle already swapped, and the first-boot token now only opens
			// Register. If saving fails the old token still does, so the next run asks for another.
			if token := response.GetMachineToken(); token != "" {
				if replaceToken == nil {
					return nil, fmt.Errorf("the node API sent a replacement token that was not asked for")
				}
				if err := replaceToken(token); err != nil {
					return nil, fmt.Errorf("save the replacement node token: %w", err)
				}
			}
			if !result.Passed() {
				return nil, fmt.Errorf("preflight failed and was reported; nothing was changed: %s", strings.Join(result.Failures(), "; "))
			}
			return append(response.GetWarnings(), result.Warnings()...), nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		switch status.Code(err) {
		case codes.Unauthenticated, codes.Unavailable, codes.DeadlineExceeded, codes.ResourceExhausted:
		default:
			if status.Code(err) == codes.PermissionDenied {
				return nil, &nodeagent.ExitError{Code: 78, Message: "node credential revoked; operator intervention required", Err: err}
			}
			return nil, fmt.Errorf("node registration failed: %w", err)
		}
		if err := nodebackoff.Wait(ctx, retry.Next()); err != nil {
			return nil, err
		}
	}
}
