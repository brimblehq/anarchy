package nodecomponents

import (
	"context"
	"errors"
	"fmt"
	"github.com/brimblehq/anarchy/internal/nodeagent"
	"time"

	"github.com/brimblehq/anarchy/internal/nodebackoff"
	"github.com/brimblehq/anarchy/internal/nodepb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

var errNodeReleased = errors.New("node released")

// heartbeat owns ordinary health reporting. Probes never delay its lightweight liveness RPC.
// A sample is sent at most once; reconnects do not relabel a cached observation as current health.
func (w Worker) heartbeat(ctx context.Context, cancel context.CancelCauseFunc) {
	interval := w.Heartbeat
	if interval <= 0 {
		interval = 15 * time.Second
	}
	type sample struct {
		health *nodepb.Health
		at     time.Time
	}
	updates := make(chan sample, 1)
	probeDone := make(chan struct{})
	go func() {
		defer close(probeDone)
		if w.NodeInstaller == nil {
			return
		}
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			probeCtx, stop := context.WithTimeout(ctx, 10*time.Second)
			health, err := w.NodeInstaller.Health(probeCtx)
			stop()
			if health != nil {
				select {
				case <-updates:
				default:
				}
				select {
				case updates <- sample{health: health, at: time.Now()}:
				default:
				}
			}
			if err != nil && ctx.Err() == nil && w.Logf != nil {
				w.Logf("node health sample incomplete; unavailable fields remain unknown")
			}
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
	defer func() { <-probeDone }()
	var retry nodebackoff.Policy
	for {
		if ctx.Err() != nil {
			return
		}
		var health *nodepb.Health
		select {
		case latest := <-updates:
			// An outage must not make an old pending sample look like a new observation.
			if time.Since(latest.at) <= 30*time.Second {
				health = latest.health
			}
		default:
		}
		callCtx, stop := context.WithTimeout(ctx, 5*time.Second)
		response, err := w.Agent.Report(callCtx, &nodepb.ReportRequest{Health: health})
		stop()
		if ctx.Err() != nil {
			return
		}
		if err == nil {
			if !response.GetAccepted() {
				cancel(errNodeReleased)
				return
			}
			if w.OnHeartbeat != nil {
				w.OnHeartbeat()
			}
			retry.Reset()
			if err := nodebackoff.Wait(ctx, interval); err != nil {
				return
			}
			continue
		}
		switch status.Code(err) {
		case codes.Unavailable, codes.DeadlineExceeded, codes.ResourceExhausted:
			if w.Logf != nil {
				w.Logf("node heartbeat temporarily unavailable; retrying with backoff")
			}
			if err := nodebackoff.Wait(ctx, retry.Next()); err != nil {
				return
			}
		default:
			cancel(
				&nodeagent.ExitError{
					Code:    78,
					Message: fmt.Sprintf("node heartbeat refused (%s); node credentials or configuration require attention", status.Code(err)),
					Err:     err,
				},
			)
			return
		}
	}
}
