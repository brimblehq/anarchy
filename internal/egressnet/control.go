package egressnet

import (
	"context"
	"errors"
	"time"

	"github.com/brimblehq/anarchy/internal/egresspb"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type GatewayControl interface {
	GetConfiguration(context.Context, *egresspb.EgressGatewayRequest, ...grpc.CallOption) (*egresspb.EgressRuntimeSnapshot, error)
	ReportApplied(context.Context, *egresspb.EgressGatewayApplied, ...grpc.CallOption) (*egresspb.EgressAppliedResponse, error)
}

// RunControl obtains leased policy over the authenticated TLS connection and
// reports only after the production executor has committed its durable state.
func (m *Manager) RunControl(ctx context.Context, client GatewayControl, gateway string, logf func(string, ...any)) (resultErr error) {
	if client == nil || !identifier.MatchString(gateway) {
		return errors.New("gateway identity and authenticated control connection are required")
	}
	defer func() {
		c, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		resultErr = errors.Join(resultErr, m.Close(c))
	}()
	for {
		call, cancel := context.WithTimeout(ctx, 25*time.Second)
		snapshot, err := client.GetConfiguration(call, &egresspb.EgressGatewayRequest{GatewayId: gateway})
		if err == nil {
			if snapshot.GetPending() {
				err = m.Close(call)
			} else {
				var p Profile
				if err = decode(snapshot.GetProfileJson(), &p); err == nil {
					if p.GatewayID != gateway || len(snapshot.GetProfileJson()) > 8<<20 || p.Digest() != snapshot.GetDigest() {
						err = errors.New("control response belongs to another gateway or has a mismatched configuration digest")
					} else {
						if err = m.Apply(call, p); err == nil {
							_, err = client.ReportApplied(call, &egresspb.EgressGatewayApplied{GatewayId: gateway, Digest: snapshot.GetDigest(), LeaseUntilUnix: p.ExpiresAt.Unix()})
						}
					}
				}
			}
		}
		cancel()
		if err != nil {
			closeCtx, closeCancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			closeErr := m.Close(closeCtx)
			closeCancel()
			if closeErr != nil {
				return errors.Join(err, closeErr)
			}
			if status.Code(err) == codes.Unauthenticated || status.Code(err) == codes.PermissionDenied {
				return errors.New("outgoing gateway credential rejected; operator intervention required")
			}
			if logf != nil {
				logf("outgoing gateway reconciliation failed; permission closed: %v", err)
			}
		}
		timer := time.NewTimer(10 * time.Second)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}
