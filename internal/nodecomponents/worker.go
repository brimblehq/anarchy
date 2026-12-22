package nodecomponents

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/brimblehq/anarchy/internal/nodepb"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type Agent interface {
	GetAssignment(context.Context, *nodepb.GetAssignmentRequest, ...grpc.CallOption) (*nodepb.Assignment, error)
	Report(context.Context, *nodepb.ReportRequest, ...grpc.CallOption) (*nodepb.ReportResponse, error)
}

type Components interface {
	Apply(context.Context, *nodepb.InstallPlan) ([]*nodepb.ComponentStatus, error)
	Observe(context.Context, *nodepb.InstallPlan) ([]*nodepb.ComponentStatus, error)
}

type Worker struct {
	Agent                           Agent
	Components                      Components
	Poll, InstallTimeout, Heartbeat time.Duration
	Once                            bool
	OnStatus                        func([]*nodepb.ComponentStatus)
}

func (w Worker) report(ctx context.Context, report *nodepb.ReportRequest) (bool, error) {
	callCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	response, err := w.Agent.Report(callCtx, report)
	return response.GetAccepted(), err
}

func (w Worker) Run(ctx context.Context) error {
	if w.Agent == nil || w.Components == nil {
		return fmt.Errorf("agent and component installer are required")
	}
	poll := w.Poll
	if poll <= 0 {
		poll = 15 * time.Second
	}
	for {
		callCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		assignment, err := w.Agent.GetAssignment(callCtx, &nodepb.GetAssignmentRequest{})
		cancel()
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			switch status.Code(err) {
			case codes.Unavailable, codes.DeadlineExceeded, codes.Unauthenticated:
				if err := sleep(ctx, poll); err != nil {
					return err
				}
				continue
			default:
				return fmt.Errorf("get component assignment (the node must already be registered): %w", err)
			}
		}
		if assignment.GetAction() == nodepb.Assignment_RELEASED {
			return nil
		}
		plan := assignment.GetPlan()
		if assignment.GetAction() != nodepb.Assignment_RUN && assignment.GetAction() != nodepb.Assignment_WAIT {
			return fmt.Errorf("unknown assignment action")
		}
		if plan != nil {
			if plan.GetPhase() != "components" {
				return fmt.Errorf("UNIMPLEMENTED: node components cannot execute %q; the node installer must finish first", plan.GetPhase())
			}
			if plan.GetAssignmentId() == "" {
				return fmt.Errorf("component assignment has no id")
			}
			var observed []*nodepb.ComponentStatus
			var workErr error
			if assignment.GetAction() == nodepb.Assignment_RUN {
				accepted, err := w.report(ctx, &nodepb.ReportRequest{AssignmentId: plan.GetAssignmentId(), Status: "running"})
				if err != nil {
					if err := sleep(ctx, poll); err != nil {
						return err
					}
					continue
				}
				if !accepted {
					continue
				}
				observed, workErr = w.apply(ctx, plan)
			} else {
				observed, workErr = w.Components.Observe(ctx, plan)
			}
			state, detail := "succeeded", "every requested component is ready"
			if workErr != nil {
				state, detail = "failed", "component installation or observation failed"
			}
			if !allReady(plan, observed) {
				state, detail = "failed", "a managed component is missing, unpinned or not ready"
			}
			accepted, err := w.report(ctx, &nodepb.ReportRequest{AssignmentId: plan.GetAssignmentId(), Status: state, Detail: detail, Components: observed})
			if w.OnStatus != nil {
				w.OnStatus(observed)
			}
			if w.Once {
				if err != nil {
					return err
				}
				if !accepted {
					return fmt.Errorf("assignment changed before its result was accepted")
				}
				if workErr != nil {
					return workErr
				}
				if state != "succeeded" {
					return errors.New(detail)
				}
				return nil
			}
		}
		if err := sleep(ctx, poll); err != nil {
			return err
		}
	}
}

func allReady(plan *nodepb.InstallPlan, observed []*nodepb.ComponentStatus) bool {
	if len(plan.GetComponents()) == 0 || len(observed) != len(plan.GetComponents()) {
		return false
	}
	seen := map[string]bool{}
	for _, desired := range plan.GetComponents() {
		found := false
		if seen[desired.GetName()] {
			return false
		}
		seen[desired.GetName()] = true
		for _, actual := range observed {
			if actual.GetName() == desired.GetName() && actual.GetVersion() == desired.GetVersion() && actual.GetImage() == desired.GetImage() && actual.GetReady() {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

// apply keeps checking assignment ownership while kubectl is running. A stale assignment cancels its subprocess.
func (w Worker) apply(ctx context.Context, plan *nodepb.InstallPlan) ([]*nodepb.ComponentStatus, error) {
	timeout := w.InstallTimeout
	if timeout <= 0 {
		timeout = 5 * time.Minute
	}
	workCtx, cancel := context.WithTimeout(ctx, timeout)
	interval := w.Heartbeat
	if interval <= 0 {
		interval = 15 * time.Second
	}
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-workCtx.Done():
				return
			case <-ticker.C:
				accepted, err := w.report(workCtx, &nodepb.ReportRequest{AssignmentId: plan.GetAssignmentId(), Status: "running"})
				if err == nil && !accepted {
					cancel()
					return
				}
			}
		}
	}()
	observed, err := w.Components.Apply(workCtx, plan)
	cancel()
	wg.Wait()
	return observed, err
}

func sleep(ctx context.Context, duration time.Duration) error {
	timer := time.NewTimer(duration)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
