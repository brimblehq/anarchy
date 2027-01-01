package egressnet

import (
	"context"
	"errors"
	"time"

	"github.com/brimblehq/anarchy/internal/egresspb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// RestoreDurable replays the latest persisted intent, including an interrupted
// withdrawal. Never replay an older successful profile over a newer pending one.
// Provider fencing remains required: disk state cannot establish public-IP ownership.
func (m *Manager) RestoreDurable(ctx context.Context) error {
	if m.Store == nil {
		return errors.New("durable gateway store is required")
	}
	s, err := m.Store.Load()
	if err != nil || s == nil {
		return err
	}
	p := s.Desired
	if p == nil || p.Version != 2 || p.Epoch != s.Epoch || p.Revision != s.Revision || p.Digest() != s.Digest {
		return errors.New("durable policy missing or inconsistent with high-water state; operator reconciliation required")
	}
	return m.Apply(ctx, *p)
}

// RunDurableControl retains the last validated policy on control/store transport
// outages and process exit. Traffic is removed only by a newer explicit inactive
// profile or by a failed in-progress datapath mutation. No traffic lease exists.
func (m *Manager) RunDurableControl(ctx context.Context, client GatewayControl, gateway string, logf func(string, ...any)) error {
	if client == nil || !identifier.MatchString(gateway) {
		return errors.New("gateway identity and control connection are required")
	}
	if err := m.RestoreDurable(ctx); err != nil {
		return err
	}
	for {
		call, cancel := context.WithTimeout(ctx, 25*time.Second)
		snapshot, err := client.GetConfiguration(call, &egresspb.EgressGatewayRequest{GatewayId: gateway})
		if err == nil && !snapshot.GetPending() {
			var p Profile
			if err = decode(snapshot.GetProfileJson(), &p); err == nil {
				if p.Version != 2 || p.GatewayID != gateway || len(snapshot.GetProfileJson()) > 8<<20 || p.Digest() != snapshot.GetDigest() {
					err = errors.New("invalid durable gateway control document")
				} else if err = m.Apply(call, p); err == nil {
					_, err = client.ReportApplied(call, &egresspb.EgressGatewayApplied{GatewayId: gateway, Digest: p.Digest()})
				}
			}
		}
		cancel()
		if err != nil {
			if logf != nil {
				logf("gateway reconciliation unavailable; retaining last valid durable configuration: %v", err)
			}
			if status.Code(err) == codes.Unauthenticated || status.Code(err) == codes.PermissionDenied {
				return errors.New("gateway credential rejected; forwarding retained, operator intervention required")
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

func (m *Manager) RunDurable(ctx context.Context, path string, onApplied func(Profile)) error {
	if err := m.RestoreDurable(ctx); err != nil {
		return err
	}
	for {
		p, err := ReadProfile(path)
		if err != nil {
			return err
		}
		if p.Version != 2 {
			return errors.New("this gateway requires version-2 durable profiles")
		}
		if err = m.Apply(ctx, p); err != nil {
			return err
		}
		if onApplied != nil {
			onApplied(p)
		}
		timer := time.NewTimer(5 * time.Second)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}
