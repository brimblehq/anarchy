package nodecomponents

import (
	"context"
	"errors"
	"fmt"

	"github.com/brimblehq/anarchy/internal/nodepb"
	"github.com/brimblehq/anarchy/internal/nodescaling"
	"github.com/brimblehq/anarchy/internal/nodestorage"
	"github.com/brimblehq/anarchy/internal/nodetelemetry"
	"google.golang.org/protobuf/proto"
)

// RuntimeComponents preserves one assignment and one result for every component.
type RuntimeComponents struct {
	DNS       Components
	Telemetry Components
	Scaling   Components
	Storage   Components
}

type componentRemover interface {
	Remove(context.Context, *nodepb.InstallPlan) ([]*nodepb.ComponentStatus, error)
	ObserveRemoved(context.Context, *nodepb.InstallPlan) ([]*nodepb.ComponentStatus, error)
}

func (r RuntimeComponents) Apply(ctx context.Context, p *nodepb.InstallPlan) ([]*nodepb.ComponentStatus, error) {
	return r.run(ctx, p, true)
}
func (r RuntimeComponents) Observe(ctx context.Context, p *nodepb.InstallPlan) ([]*nodepb.ComponentStatus, error) {
	return r.run(ctx, p, false)
}
func (r RuntimeComponents) run(ctx context.Context, p *nodepb.InstallPlan, apply bool) ([]*nodepb.ComponentStatus, error) {
	if p == nil || p.GetPhase() != "components" || len(p.GetComponents()) == 0 {
		return nil, fmt.Errorf("component assignment required")
	}
	groups := [][]*nodepb.Component{nil, nil, nil, nil}
	if len(p.GetRemoveComponents()) > 0 {
		if err := nodetelemetry.ValidateRemoval(p); err != nil {
			return nil, err
		}
	}
	results := map[string]*nodepb.ComponentStatus{}
	var failures []error
	for _, c := range p.GetComponents() {
		if c.GetName() == "" || results[c.GetName()] != nil {
			return nil, fmt.Errorf("invalid or duplicate component")
		}
		results[c.GetName()] = &nodepb.ComponentStatus{Name: c.GetName(), Detail: "component execution did not complete"}
		switch {
		case c.GetName() == DNS:
			groups[0] = append(groups[0], c)
		case nodetelemetry.Supports(c.GetName()):
			groups[1] = append(groups[1], c)
		case nodestorage.Supports(c.GetName()):
			groups[3] = append(groups[3], c)
		case nodescaling.Supports(c.GetName()):
			groups[2] = append(groups[2], c)
		default:
			err := fmt.Errorf("UNIMPLEMENTED: no installer for component %s", c.GetName())
			results[c.GetName()].Detail = err.Error()
			failures = append(failures, err)
		}
	}
	for index, executor := range []Components{r.DNS, r.Telemetry, r.Scaling, r.Storage} {
		if len(groups[index]) == 0 {
			continue
		}
		if executor == nil {
			failures = append(failures, fmt.Errorf("component executor unavailable"))
			continue
		}
		sub := proto.Clone(p).(*nodepb.InstallPlan)
		sub.Components = groups[index]
		var observed []*nodepb.ComponentStatus
		var err error
		if apply {
			observed, err = executor.Apply(ctx, sub)
		} else {
			observed, err = executor.Observe(ctx, sub)
		}
		for _, status := range observed {
			if results[status.GetName()] != nil {
				results[status.GetName()] = status
			}
		}
		if err != nil {
			failures = append(failures, err)
			for _, c := range groups[index] {
				if !results[c.GetName()].GetReady() {
					results[c.GetName()].Detail = err.Error()
				}
			}
		}
	}
	ordered := make([]*nodepb.ComponentStatus, 0, len(p.GetComponents()))
	for _, c := range p.GetComponents() {
		ordered = append(ordered, results[c.GetName()])
	}
	if len(p.GetRemoveComponents()) > 0 {
		remover, ok := r.Telemetry.(componentRemover)
		if !ok {
			return ordered, fmt.Errorf("telemetry removal executor is unavailable")
		}
		var removed []*nodepb.ComponentStatus
		var err error
		if apply {
			removed, err = remover.Remove(ctx, p)
		} else {
			removed, err = remover.ObserveRemoved(ctx, p)
		}
		ordered = append(ordered, removed...)
		if err != nil {
			failures = append(failures, err)
		}
	}
	return ordered, errors.Join(failures...)
}
