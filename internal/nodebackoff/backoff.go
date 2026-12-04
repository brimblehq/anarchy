// Package nodebackoff bounds retry pressure from node agents without synchronizing the fleet.
package nodebackoff

import (
	"context"
	"math/rand/v2"
	"time"
)

type Policy struct{ delay time.Duration }

func (p *Policy) Reset() { p.delay = 0 }

func (p *Policy) Next() time.Duration {
	if p.delay == 0 {
		p.delay = time.Second
	} else {
		p.delay = min(30*time.Second, p.delay*2)
	}
	// Equal jitter avoids immediate hot-loop retries while keeping the maximum at thirty seconds.
	return p.delay/2 + time.Duration(rand.Int64N(int64(p.delay/2)+1))
}

func Wait(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
