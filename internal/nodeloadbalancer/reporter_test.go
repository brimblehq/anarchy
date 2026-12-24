package nodeloadbalancer

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/brimblehq/anarchy/internal/nodepb"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type reporterResponses []codes.Code

func (a *reporterResponses) ReportLoadBalancerServices(
	_ context.Context,
	snapshot *nodepb.LoadBalancerServiceSnapshot,
	_ ...grpc.CallOption,
) (*nodepb.LoadBalancerServiceReceipt, error) {
	if len(*a) == 0 {
		return nil, fmt.Errorf("unexpected inventory report")
	}
	code := (*a)[0]
	*a = (*a)[1:]
	if code != codes.OK {
		return nil, status.Error(code, "test report response")
	}
	return &nodepb.LoadBalancerServiceReceipt{ResourceVersion: snapshot.GetResourceVersion()}, nil
}

func TestReporterBacksOffUntilHeracleAcceptsReports(t *testing.T) {
	const page = `{"metadata":{"resourceVersion":"50"},"items":[]}`
	pages := &servicePages{pages: []string{page, page, page, page}}
	responses := reporterResponses{codes.Unimplemented, codes.Unimplemented, codes.Unavailable, codes.OK}
	reporter := Reporter{Kubectl: pages, Agent: &responses}
	var delays []time.Duration
	reporter.run(context.Background(), func(_ context.Context, delay time.Duration) bool {
		delays = append(delays, delay)
		return len(delays) < 4
	})
	want := []time.Duration{10 * time.Minute, 10 * time.Minute, 10 * time.Minute, 30 * time.Second}
	if !slices.Equal(delays, want) || len(responses) != 0 {
		t.Fatalf("delays = %v, outstanding responses = %v, want delays %v", delays, responses, want)
	}
}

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
			{"metadata":{"namespace":"default","name":"gateway","uid":"one","generation":2,"creationTimestamp":"2026-12-01T10:00:00Z"},
			 "spec":{"type":"LoadBalancer","externalTrafficPolicy":"Local","ports":[{"protocol":"TCP","port":443,"nodePort":30443}]}}
		]}`,
	}}
	snapshot, err := readSnapshot(context.Background(), pages)
	if err != nil || snapshot.GetResourceVersion() != "50" || len(snapshot.GetServices()) != 1 {
		t.Fatalf("snapshot=%v err=%v", snapshot, err)
	}
	service := snapshot.Services[0]
	if service.GetUid() != "one" || service.GetGeneration() != 2 || service.GetExternalTrafficPolicy() != "Local" ||
		service.GetPorts()[0].GetNodePort() != 30443 {
		t.Fatalf("service fields lost: %v", service)
	}
	if service.GetCreatedUnix() != 1796119200 {
		t.Fatalf("created = %d, want the Service's creation time", service.GetCreatedUnix())
	}
	if len(pages.calls) != 2 || !strings.Contains(pages.calls[1], "continue=a%2B%2F%3D") {
		t.Fatalf("continuation not preserved: %v", pages.calls)
	}
}

// The customer's allowed client addresses must reach the edge: dropping them silently opens the app to everyone.
func TestReadSnapshotReportsSourceRanges(t *testing.T) {
	const annotation = `"annotations":{"service.beta.kubernetes.io/load-balancer-source-ranges":"10.0.0.0/8, 192.0.2.0/24"}`
	for _, test := range []struct{ name, metadata, spec, want string }{
		{"field", ``, `,"loadBalancerSourceRanges":["198.51.100.7/32"," 203.0.113.0/24"]`, "198.51.100.7/32 203.0.113.0/24"},
		{"annotation", `,` + annotation, ``, "10.0.0.0/8 192.0.2.0/24"},
		{"the field wins", `,` + annotation, `,"loadBalancerSourceRanges":["198.51.100.7/32"]`, "198.51.100.7/32"},
		{"a typo is still sent", ``, `,"loadBalancerSourceRanges":["office"]`, "office"},
		{"none", ``, ``, ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			pages := &servicePages{pages: []string{`{"metadata":{"resourceVersion":"50"},"items":[{"metadata":{"uid":"one"` + test.metadata +
				`},"spec":{"type":"LoadBalancer"` + test.spec + `}}]}`}}
			snapshot, err := readSnapshot(context.Background(), pages)
			if err != nil {
				t.Fatal(err)
			}
			if got := strings.Join(snapshot.GetServices()[0].GetSourceRanges(), " "); got != test.want {
				t.Fatalf("source ranges = %q, want %q", got, test.want)
			}
		})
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
