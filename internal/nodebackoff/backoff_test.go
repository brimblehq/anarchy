package nodebackoff

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestRetryWaitHonorsCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := Wait(ctx, 30*time.Second); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled retry did not stop: %v", err)
	}
}

func TestRetryPressureIsBoundedAndResettable(t *testing.T) {
	var policy Policy
	for attempt := 0; attempt < 20; attempt++ {
		delay := policy.Next()
		if delay < 500*time.Millisecond || delay > 30*time.Second {
			t.Fatalf("unbounded retry delay: %s", delay)
		}
	}
	policy.Reset()
	if delay := policy.Next(); delay < 500*time.Millisecond || delay > time.Second {
		t.Fatalf("retry did not reset: %s", delay)
	}
}
