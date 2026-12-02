package nodeloadbalancer

import (
	"context"
	"fmt"
	"strings"
	"testing"
)

type servicePages struct {
	pages []string
	calls []string
}

func (p *servicePages) Run(_ context.Context, _ []byte, args ...string) ([]byte, error) {
	p.calls = append(p.calls, args[len(args)-1])
	if len(p.pages) == 0 {
		return nil, fmt.Errorf("unexpected Kubernetes request")
	}
	page := p.pages[0]
	p.pages = p.pages[1:]
	return []byte(page), nil
}

func TestReadSnapshotFiltersAndFollowsContinuation(t *testing.T) {
	pages := &servicePages{pages: []string{
		`{"metadata":{"resourceVersion":"50","continue":"a+/="},"items":[
			{"metadata":{"name":"internal"},"spec":{"type":"ClusterIP"}},
			{"metadata":{"name":"custom"},"spec":{"type":"LoadBalancer","loadBalancerClass":"other"}},
			{"metadata":{"name":"deleting","deletionTimestamp":"2026-12-02T00:00:00Z"},"spec":{"type":"LoadBalancer"}}
		]}`,
		`{"metadata":{"resourceVersion":"50"},"items":[
			{"metadata":{"namespace":"default","name":"gateway","uid":"one","generation":2},
			 "spec":{"type":"LoadBalancer","externalTrafficPolicy":"Local","ports":[{"protocol":"TCP","port":443,"nodePort":30443}]}}
		]}`,
	}}
	snapshot, err := readSnapshot(context.Background(), pages)
	if err != nil || snapshot.GetResourceVersion() != "50" || len(snapshot.GetServices()) != 1 {
		t.Fatalf("snapshot=%v err=%v", snapshot, err)
	}
	service := snapshot.Services[0]
	if service.GetUid() != "one" || service.GetGeneration() != 2 || service.GetExternalTrafficPolicy() != "Local" || service.GetPorts()[0].GetNodePort() != 30443 {
		t.Fatalf("service fields lost: %v", service)
	}
	if len(pages.calls) != 2 || !strings.Contains(pages.calls[1], "continue=a%2B%2F%3D") {
		t.Fatalf("continuation not preserved: %v", pages.calls)
	}
}

func TestReadSnapshotRejectsInconsistentPagination(t *testing.T) {
	pages := &servicePages{pages: []string{
		`{"metadata":{"resourceVersion":"5","continue":"page2"},"items":[]}`,
		`{"metadata":{"resourceVersion":"6"},"items":[]}`,
	}}
	if snapshot, err := readSnapshot(context.Background(), pages); err == nil || snapshot != nil {
		t.Fatalf("returned an inconsistent list: %v, %v", snapshot, err)
	}
}
