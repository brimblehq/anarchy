package nodecomponents

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/brimblehq/anarchy/internal/nodepb"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type heartbeatAgent struct{ reports chan *nodepb.ReportRequest }

type refusedHeartbeatAgent struct {
	heartbeatAgent
	err error
}

func (a refusedHeartbeatAgent) Report(context.Context, *nodepb.ReportRequest, ...grpc.CallOption) (*nodepb.ReportResponse, error) {
	return &nodepb.ReportResponse{Accepted: false}, a.err
}

func TestHeartbeatStopsOnReleaseOrCredentialRefusal(t *testing.T) {
	for _, refusal := range []error{nil, status.Error(codes.Unauthenticated, "revoked"), status.Error(codes.PermissionDenied, "revoked")} {
		ctx, cancel := context.WithCancelCause(context.Background())
		w := Worker{Agent: refusedHeartbeatAgent{err: refusal}}
		w.heartbeat(ctx, cancel)
		if ctx.Err() == nil || context.Cause(ctx) == nil {
			t.Fatal("refusal did not stop the node worker")
		}
		if refusal == nil && context.Cause(ctx) != errNodeReleased {
			t.Fatal("released node was not distinguished from a transport error")
		}
		if refusal != nil && status.Code(context.Cause(ctx)) != status.Code(refusal) {
			t.Fatal("the refusal's cause was lost, so a revoked credential can't be recognised")
		}
		cancel(context.Canceled)
	}
}

func TestWorkerSaysWhenItsMachineWasReleased(t *testing.T) {
	for name, server := range map[string]Agent{
		"heartbeat":  refusedHeartbeatAgent{},
		"assignment": releasedAgent{heartbeatAgent{make(chan *nodepb.ReportRequest, 16)}},
	} {
		released := 0
		w := Worker{Agent: server, Components: &blockedInstaller{}, OnReleased: func() { released++ }}
		if err := w.Run(context.Background()); err != nil || released != 1 {
			t.Fatalf("%s: %v after %d release calls", name, err, released)
		}
	}
}

type releasedAgent struct{ heartbeatAgent }

func (releasedAgent) GetAssignment(context.Context, *nodepb.GetAssignmentRequest, ...grpc.CallOption) (*nodepb.Assignment, error) {
	return &nodepb.Assignment{Action: nodepb.Assignment_RELEASED}, nil
}

func (a heartbeatAgent) GetAssignment(context.Context, *nodepb.GetAssignmentRequest, ...grpc.CallOption) (*nodepb.Assignment, error) {
	return &nodepb.Assignment{Action: nodepb.Assignment_WAIT}, nil
}
func (a heartbeatAgent) Report(ctx context.Context, r *nodepb.ReportRequest, _ ...grpc.CallOption) (*nodepb.ReportResponse, error) {
	select {
	case a.reports <- r:
		return &nodepb.ReportResponse{Accepted: true}, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

type heartbeatInstaller struct {
	first bool
	once  sync.Once
}

func (i *heartbeatInstaller) Install(context.Context, *nodepb.InstallPlan) (*nodepb.Health, error) {
	return nil, nil
}
func (i *heartbeatInstaller) Health(ctx context.Context) (*nodepb.Health, error) {
	send := false
	i.once.Do(func() { send = i.first })
	if send {
		return &nodepb.Health{Ready: true}, nil
	}
	<-ctx.Done()
	return nil, ctx.Err()
}

func TestHeartbeatContinuesWhileProbeIsBlocked(t *testing.T) {
	ctx, cancel := context.WithCancelCause(context.Background())
	reports := make(chan *nodepb.ReportRequest, 16)
	w := Worker{Agent: heartbeatAgent{reports}, NodeInstaller: &heartbeatInstaller{}, Heartbeat: 5 * time.Millisecond}
	done := make(chan struct{})
	go func() { defer close(done); w.heartbeat(ctx, cancel) }()
	defer func() {
		cancel(context.Canceled)
		select {
		case <-done:
		case <-time.After(time.Second):
			t.Error("heartbeat/probe did not stop")
		}
	}()
	for range 3 {
		select {
		case report := <-reports:
			if report.GetHealth() != nil {
				t.Fatal("blocked probe produced a fabricated health sample")
			}
		case <-time.After(time.Second):
			t.Fatal("probe blocked independent liveness")
		}
	}
}

func TestHeartbeatDoesNotReplayOldHealthAsFresh(t *testing.T) {
	ctx, cancel := context.WithCancelCause(context.Background())
	reports := make(chan *nodepb.ReportRequest, 16)
	w := Worker{Agent: heartbeatAgent{reports}, NodeInstaller: &heartbeatInstaller{first: true}, Heartbeat: 5 * time.Millisecond}
	done := make(chan struct{})
	go func() { defer close(done); w.heartbeat(ctx, cancel) }()
	defer func() { cancel(context.Canceled); <-done }()
	deadline := time.After(time.Second)
	found := false
	for !found {
		select {
		case report := <-reports:
			if report.GetHealth() != nil {
				found = true
			}
		case <-deadline:
			t.Fatal("missing initial health sample")
		}
	}
	for range 3 {
		select {
		case report := <-reports:
			if report.GetHealth() != nil {
				t.Fatal("old health sample replayed as fresh")
			}
		case <-time.After(time.Second):
			t.Fatal("missing independent heartbeat")
		}
	}
}
