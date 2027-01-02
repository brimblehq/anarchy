package nodeloadbalancer

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/brimblehq/anarchy/internal/nodepb"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	pollInterval          = 30 * time.Second
	unimplementedInterval = 10 * time.Minute
	maxServices           = 256
	maxPages              = 128
)

type serviceReader interface {
	Run(context.Context, []byte, ...string) ([]byte, error)
}

type serviceReporter interface {
	ReportLoadBalancerServices(context.Context, *nodepb.LoadBalancerServiceSnapshot, ...grpc.CallOption) (*nodepb.LoadBalancerServiceReceipt, error)
}

type Reporter struct {
	Kubectl serviceReader
	Agent   serviceReporter
	Logf    func(string, ...any)
}

func (r Reporter) Run(ctx context.Context) {
	r.run(ctx, waitForPoll)
}

func (r Reporter) run(ctx context.Context, wait func(context.Context, time.Duration) bool) {
	var acknowledged string
	delay := pollInterval
	for {
		if ctx.Err() != nil {
			return
		}
		pollCtx, cancel := context.WithTimeout(ctx, 25*time.Second)
		revision, err := r.report(pollCtx, acknowledged)
		cancel()
		if status.Code(err) == codes.Unimplemented {
			// A newer or reconfigured Heracle can enable reporting without a node restart.
			delay = unimplementedInterval
		}
		if err == nil {
			acknowledged = revision
			delay = pollInterval
		} else if ctx.Err() == nil && r.Logf != nil {
			r.Logf("report load balancer services: %v", err)
		}
		if !wait(ctx, delay) {
			return
		}
	}
}

func waitForPoll(ctx context.Context, delay time.Duration) bool {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func (r Reporter) report(ctx context.Context, acknowledged string) (string, error) {
	snapshot, err := readSnapshot(ctx, r.Kubectl)
	if err != nil {
		return "", err
	}
	if snapshot.GetResourceVersion() == acknowledged {
		return acknowledged, nil
	}
	reply, err := r.Agent.ReportLoadBalancerServices(ctx, snapshot)
	if err != nil {
		return "", fmt.Errorf("send Kubernetes service snapshot: %w", err)
	}
	if reply.GetResourceVersion() != snapshot.GetResourceVersion() {
		return "", fmt.Errorf("submitted service list version was not acknowledged")
	}
	return reply.GetResourceVersion(), nil
}

type servicePage struct {
	Metadata struct {
		ResourceVersion string `json:"resourceVersion"`
		Continue        string `json:"continue"`
	} `json:"metadata"`
	Items []service `json:"items"`
}

type service struct {
	Metadata struct {
		Namespace         string            `json:"namespace"`
		Name              string            `json:"name"`
		UID               string            `json:"uid"`
		Generation        int64             `json:"generation"`
		CreationTimestamp string            `json:"creationTimestamp"`
		DeletionTimestamp *string           `json:"deletionTimestamp"`
		Annotations       map[string]string `json:"annotations"`
		ManagedFields     []struct {
			Manager string `json:"manager"`
			Fields  struct {
				Status struct {
					LoadBalancer map[string]json.RawMessage `json:"f:loadBalancer"`
				} `json:"f:status"`
			} `json:"fieldsV1"`
		} `json:"managedFields"`
	} `json:"metadata"`
	Spec struct {
		Type                     string   `json:"type"`
		LoadBalancerClass        string   `json:"loadBalancerClass"`
		LoadBalancerSourceRanges []string `json:"loadBalancerSourceRanges"`
		ExternalTrafficPolicy    string   `json:"externalTrafficPolicy"`
		Ports                    []struct {
			Name     string `json:"name"`
			Protocol string `json:"protocol"`
			Port     int32  `json:"port"`
			NodePort int32  `json:"nodePort"`
		} `json:"ports"`
	} `json:"spec"`
	Status struct {
		LoadBalancer struct {
			Ingress []struct {
				IP       string `json:"ip"`
				Hostname string `json:"hostname"`
			} `json:"ingress"`
		} `json:"loadBalancer"`
		Conditions []condition `json:"conditions"`
	} `json:"status"`
}

func readSnapshot(ctx context.Context, kubectl serviceReader) (*nodepb.LoadBalancerServiceSnapshot, error) {
	list, err := listLoadBalancers(ctx, kubectl)
	if err != nil {
		return nil, err
	}
	snapshot := &nodepb.LoadBalancerServiceSnapshot{ResourceVersion: list.revision}
	for _, item := range list.services {
		snapshot.Services = append(snapshot.Services, item.loadBalancer())
	}
	return snapshot, nil
}

type serviceList struct {
	revision string
	// services are the LoadBalancer Services Brimble serves: no other class, not being deleted.
	services []service
	// former are no longer served by Brimble but still show its condition.
	former []service
}

func listLoadBalancers(ctx context.Context, kubectl serviceReader) (serviceList, error) {
	var list serviceList
	params := url.Values{"limit": {"250"}}
	for range maxPages {
		out, err := kubectl.Run(ctx, nil, "get", "--raw", "/api/v1/services?"+params.Encode())
		if err != nil {
			return serviceList{}, fmt.Errorf("list Kubernetes services: %w", err)
		}
		var page servicePage
		if err := json.Unmarshal(out, &page); err != nil {
			return serviceList{}, fmt.Errorf("decode Kubernetes service list: %w", err)
		}
		if page.Metadata.ResourceVersion == "" || (list.revision != "" && list.revision != page.Metadata.ResourceVersion) {
			return serviceList{}, fmt.Errorf("inconsistent service list version from Kubernetes")
		}
		list.revision = page.Metadata.ResourceVersion
		for _, item := range page.Items {
			if item.Metadata.DeletionTimestamp != nil {
				continue
			}
			if item.Spec.Type != "LoadBalancer" || item.Spec.LoadBalancerClass != "" {
				if item.condition() != nil {
					list.former = append(list.former, item)
				}
				continue
			}
			if len(list.services) == maxServices {
				return serviceList{}, fmt.Errorf("service snapshot exceeds %d load balancers", maxServices)
			}
			list.services = append(list.services, item)
		}
		if page.Metadata.Continue == "" {
			return list, nil
		}
		params.Set("continue", page.Metadata.Continue)
	}
	return serviceList{}, fmt.Errorf("service list exceeds %d pages", maxPages)
}

// sourceRangesAnnotation is the older way to write spec.loadBalancerSourceRanges. Kubernetes reads it only when the
// field is empty.
const sourceRangesAnnotation = "service.beta.kubernetes.io/load-balancer-source-ranges"

// sourceRanges are the client addresses the customer lets in; none lets everyone in. They are sent as written: the
// cluster service gives a Service with a range it can't read no route, so a typo never opens it to everyone.
func (s service) sourceRanges() []string {
	written := s.Spec.LoadBalancerSourceRanges
	if value := strings.TrimSpace(s.Metadata.Annotations[sourceRangesAnnotation]); len(written) == 0 && value != "" {
		written = strings.Split(value, ",")
	}
	var ranges []string
	for _, item := range written {
		ranges = append(ranges, strings.TrimSpace(item))
	}
	return ranges
}

func (s service) loadBalancer() *nodepb.LoadBalancerService {
	report := &nodepb.LoadBalancerService{
		Namespace: s.Metadata.Namespace, Name: s.Metadata.Name, Uid: s.Metadata.UID,
		Generation: s.Metadata.Generation, ExternalTrafficPolicy: s.Spec.ExternalTrafficPolicy, SourceRanges: s.sourceRanges(),
	}
	// Kubernetes always sets it; an unreadable one is sent as unknown rather than failing the whole report.
	if created, err := time.Parse(time.RFC3339, s.Metadata.CreationTimestamp); err == nil && created.Unix() > 0 {
		report.CreatedUnix = created.Unix()
	}
	for _, port := range s.Spec.Ports {
		report.Ports = append(report.Ports, &nodepb.LoadBalancerServicePort{
			Name: port.Name, Protocol: port.Protocol, Port: port.Port, NodePort: port.NodePort,
		})
	}
	report.SpecHash = specHash(report)
	return report
}

// specHash identifies the settings the load balancer applies. Kubernetes gives Services no generation, so this is how
// the publisher knows whether a state is about the settings the Service has now.
func specHash(report *nodepb.LoadBalancerService) string {
	hash := sha256.New()
	_, _ = fmt.Fprintf(hash, "%s|%s", report.GetExternalTrafficPolicy(), strings.Join(report.GetSourceRanges(), ","))
	for _, port := range report.GetPorts() {
		_, _ = fmt.Fprintf(hash, "|%s/%d/%d", port.GetProtocol(), port.GetPort(), port.GetNodePort())
	}
	return hex.EncodeToString(hash.Sum(nil)[:16])
}
