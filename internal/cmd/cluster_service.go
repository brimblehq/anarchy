package cmd

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"time"

	"github.com/brimblehq/anarchy/internal/ui"
)

const (
	exposeAttempts         = 3
	maxSourceRanges        = 256
	sourceRangesAnnotation = "service.beta.kubernetes.io/load-balancer-source-ranges"
)

type clusterKubeconfig struct {
	Clusters []struct {
		Cluster struct {
			Server   string `json:"server"`
			CA       []byte `json:"certificate-authority-data"`
			ProxyURL string `json:"proxy-url"`
		} `json:"cluster"`
	} `json:"clusters"`
	Users []struct {
		User struct {
			Token string `json:"token"`
		} `json:"user"`
	} `json:"users"`
}

type serviceMetadata struct {
	Namespace         string            `json:"namespace"`
	Name              string            `json:"name"`
	UID               string            `json:"uid"`
	ResourceVersion   string            `json:"resourceVersion"`
	CreationTimestamp string            `json:"creationTimestamp"`
	Annotations       map[string]string `json:"annotations"`
}

type kubernetesService struct {
	Metadata serviceMetadata `json:"metadata"`
	Spec     struct {
		Type                          string   `json:"type"`
		ClusterIP                     string   `json:"clusterIP"`
		ExternalTrafficPolicy         string   `json:"externalTrafficPolicy"`
		LoadBalancerClass             string   `json:"loadBalancerClass"`
		AllocateLoadBalancerNodePorts *bool    `json:"allocateLoadBalancerNodePorts"`
		LoadBalancerSourceRanges      []string `json:"loadBalancerSourceRanges"`
		Ports                         []struct {
			Port     int    `json:"port"`
			NodePort int    `json:"nodePort"`
			Protocol string `json:"protocol"`
		} `json:"ports"`
	} `json:"spec"`
}

type servicePatch struct {
	Metadata struct {
		ResourceVersion string `json:"resourceVersion,omitempty"`
	} `json:"metadata"`
	Spec struct {
		Type string `json:"type"`
	} `json:"spec"`
}

type clusterRefusedError struct {
	status  int
	message string
}

func (e clusterRefusedError) Error() string {
	return fmt.Sprintf("your cluster refused the request (%d): %s", e.status, e.message)
}

type clusterServices struct {
	server    string
	token     string
	expiresAt time.Time
	http      *http.Client
}

func openClusterServices(ctx context.Context, clusterID string) (clusterServices, error) {
	file, err := downloadKubeconfig(ctx, clusterID, "")
	if err != nil {
		return clusterServices{}, err
	}
	var kubeconfig clusterKubeconfig
	if err := json.Unmarshal(file.data, &kubeconfig); err != nil {
		return clusterServices{}, fmt.Errorf("read the kubeconfig: %w", err)
	}
	if len(kubeconfig.Clusters) != 1 || len(kubeconfig.Users) != 1 {
		return clusterServices{}, errors.New("the kubeconfig doesn't name one cluster and one user")
	}
	target := kubeconfig.Clusters[0].Cluster
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(target.CA) {
		return clusterServices{}, errors.New("the kubeconfig has no valid certificate")
	}
	transport := &http.Transport{Proxy: http.ProxyFromEnvironment, TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}}
	if target.ProxyURL != "" {
		address, err := serveClusterTunnel(ctx, clusterID)
		if err != nil {
			return clusterServices{}, err
		}
		transport.Proxy = http.ProxyURL(address)
	}
	return clusterServices{
		server:    strings.TrimRight(target.Server, "/"),
		token:     kubeconfig.Users[0].User.Token,
		expiresAt: file.expiresAt,
		http: &http.Client{
			Transport:     transport,
			Timeout:       30 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}, nil
}

func serveClusterTunnel(ctx context.Context, clusterID string) (*url.URL, error) {
	listener, err := listenProxy(0)
	if err != nil {
		return nil, err
	}
	proxy, err := startProxy(ctx, clusterID)
	if err != nil {
		_ = listener.Close()
		return nil, err
	}
	go func() {
		if err := proxy.Serve(ctx, listener); err != nil && ctx.Err() == nil {
			ui.Warn("The tunnel to your cluster stopped: %v", err)
		}
	}()
	return &url.URL{Scheme: "http", Host: listener.Addr().String()}, nil
}

func (s clusterServices) list(ctx context.Context) ([]kubernetesService, error) {
	var page struct {
		Items []kubernetesService `json:"items"`
	}
	err := s.send(ctx, http.MethodGet, "/api/v1/services", nil, &page)
	return page.Items, err
}

func (s clusterServices) check(ctx context.Context, namespace, name string) (kubernetesService, error) {
	service, err := s.patch(ctx, serviceMetadata{Namespace: namespace, Name: name}, true)
	var refused clusterRefusedError
	if errors.As(err, &refused) && refused.status == http.StatusNotFound {
		return service, fmt.Errorf("there is no Service called %q in the %q namespace — pass its namespace with --namespace", name, namespace)
	}
	if err != nil {
		return service, err
	}
	return service, service.checkLoadBalancerSupport()
}

func (s clusterServices) expose(ctx context.Context, checked kubernetesService) error {
	for range exposeAttempts {
		current, err := s.check(ctx, checked.Metadata.Namespace, checked.Metadata.Name)
		if err != nil {
			return err
		}
		if current.Metadata.UID != checked.Metadata.UID {
			return fmt.Errorf("%s was replaced after we checked it, so the new one wasn't connected", checked.label())
		}
		_, err = s.patch(ctx, current.Metadata, false)
		var refused clusterRefusedError
		if !errors.As(err, &refused) || refused.status != http.StatusConflict {
			return err
		}
	}
	return fmt.Errorf("%s keeps changing, so it wasn't connected. Try again once it stops", checked.label())
}

func (s clusterServices) patch(ctx context.Context, target serviceMetadata, dryRun bool) (kubernetesService, error) {
	path := "/api/v1/namespaces/" + url.PathEscape(target.Namespace) + "/services/" + url.PathEscape(target.Name)
	if dryRun {
		path += "?dryRun=All"
	}
	var patch servicePatch
	patch.Metadata.ResourceVersion = target.ResourceVersion
	patch.Spec.Type = "LoadBalancer"
	body, err := json.Marshal(patch)
	if err != nil {
		return kubernetesService{}, err
	}
	var service kubernetesService
	err = s.send(ctx, http.MethodPatch, path, body, &service)
	return service, err
}

func (s clusterServices) send(ctx context.Context, method, path string, body []byte, out any) error {
	request, err := http.NewRequestWithContext(ctx, method, s.server+path, bytes.NewReader(body))
	if err != nil {
		return err
	}
	request.Header.Set("Authorization", "Bearer "+s.token)
	request.Header.Set("Accept", "application/json")
	if method == http.MethodPatch {
		request.Header.Set("Content-Type", "application/merge-patch+json")
	}
	response, err := s.http.Do(request)
	if err != nil {
		if clean := sanitizeNetworkError(err); clean != nil {
			err = clean
		}
		return fmt.Errorf("reach your cluster: %w", err)
	}
	defer func() { _ = response.Body.Close() }()
	data, err := io.ReadAll(response.Body)
	if err != nil {
		return fmt.Errorf("read your cluster's answer: %w", err)
	}
	if response.StatusCode != http.StatusOK {
		var failure struct {
			Message string `json:"message"`
		}
		_ = json.Unmarshal(data, &failure)
		return clusterRefusedError{status: response.StatusCode, message: failure.Message}
	}
	return json.Unmarshal(data, out)
}

func (s kubernetesService) label() string {
	return s.Metadata.Namespace + "/" + s.Metadata.Name
}

func (s kubernetesService) checkLoadBalancerSupport() error {
	if s.Spec.LoadBalancerClass != "" {
		return fmt.Errorf("%s has loadBalancerClass: %s, so another controller serves it. Remove that line to use a Brimble load balancer", s.label(), s.Spec.LoadBalancerClass)
	}
	if s.Spec.ExternalTrafficPolicy == "Local" {
		return fmt.Errorf("%s uses externalTrafficPolicy: Local, which load balancers don't support. Set it to Cluster", s.label())
	}
	skipsNodePorts := s.Spec.AllocateLoadBalancerNodePorts != nil && !*s.Spec.AllocateLoadBalancerNodePorts
	for _, port := range s.Spec.Ports {
		if skipsNodePorts && port.NodePort == 0 {
			return fmt.Errorf("%s has no node port for port %d. Remove allocateLoadBalancerNodePorts: false", s.label(), port.Port)
		}
		if port.Protocol != "TCP" {
			return fmt.Errorf("%s uses %s on port %d. Load balancers support TCP only", s.label(), port.Protocol, port.Port)
		}
		if port.Port == 22 {
			return fmt.Errorf("%s uses port 22, which is reserved on load balancers. Use another port", s.label())
		}
	}
	return s.checkSourceRanges()
}

func (s kubernetesService) checkSourceRanges() error {
	ranges := s.Spec.LoadBalancerSourceRanges
	if value := strings.TrimSpace(s.Metadata.Annotations[sourceRangesAnnotation]); len(ranges) == 0 && value != "" {
		ranges = strings.Split(value, ",")
	}
	if len(ranges) > maxSourceRanges {
		return fmt.Errorf("%s has %d loadBalancerSourceRanges. Load balancers support at most %d", s.label(), len(ranges), maxSourceRanges)
	}
	for _, item := range ranges {
		if _, err := netip.ParsePrefix(strings.TrimSpace(item)); err != nil {
			return fmt.Errorf("%s has a source range we can't read: %q. Write it like 203.0.113.0/24", s.label(), item)
		}
	}
	return nil
}
