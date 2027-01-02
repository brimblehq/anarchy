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
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/brimblehq/anarchy/internal/client"
	"github.com/brimblehq/anarchy/internal/ui"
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

type kubernetesService struct {
	Metadata struct {
		Namespace string `json:"namespace"`
		Name      string `json:"name"`
	} `json:"metadata"`
	Spec struct {
		Type                  string `json:"type"`
		ClusterIP             string `json:"clusterIP"`
		ExternalTrafficPolicy string `json:"externalTrafficPolicy"`
		Ports                 []struct {
			Port     int    `json:"port"`
			Protocol string `json:"protocol"`
		} `json:"ports"`
	} `json:"spec"`
}

type clusterServices struct {
	server string
	token  string
	http   *http.Client
}

func openClusterServices(ctx context.Context, clusterID string) (clusterServices, error) {
	data, err := downloadKubeconfig(ctx, clusterID)
	if err != nil {
		return clusterServices{}, err
	}
	var kubeconfig clusterKubeconfig
	if err := json.Unmarshal(data, &kubeconfig); err != nil {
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
		server: strings.TrimRight(target.Server, "/"),
		token:  kubeconfig.Users[0].User.Token,
		http:   &http.Client{Transport: transport, Timeout: 30 * time.Second},
	}, nil
}

func serveClusterTunnel(ctx context.Context, clusterID string) (*url.URL, error) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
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

func (s clusterServices) expose(ctx context.Context, namespace, name string, dryRun bool) (kubernetesService, error) {
	path := "/api/v1/namespaces/" + url.PathEscape(namespace) + "/services/" + url.PathEscape(name)
	if dryRun {
		path += "?dryRun=All"
	}
	var service kubernetesService
	err := s.send(ctx, http.MethodPatch, path, []byte(`{"spec":{"type":"LoadBalancer"}}`), &service)
	var apiErr *client.APIError
	if errors.As(err, &apiErr) && apiErr.Status == http.StatusNotFound {
		return service, fmt.Errorf("there is no Service called %q in the %q namespace — pass its namespace with --namespace", name, namespace)
	}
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
		return &client.APIError{Status: response.StatusCode, Message: failure.Message, Body: string(data)}
	}
	return json.Unmarshal(data, out)
}

func (s kubernetesService) label() string {
	return s.Metadata.Namespace + "/" + s.Metadata.Name
}

func (s kubernetesService) checkLoadBalancerSupport() error {
	if s.Spec.ExternalTrafficPolicy == "Local" {
		return fmt.Errorf("%s uses externalTrafficPolicy: Local, which load balancers don't support. Set it to Cluster", s.label())
	}
	for _, port := range s.Spec.Ports {
		if port.Protocol != "TCP" {
			return fmt.Errorf("%s uses %s on port %d. Load balancers support TCP only", s.label(), port.Protocol, port.Port)
		}
		if port.Port == 22 {
			return fmt.Errorf("%s uses port 22, which is reserved on load balancers. Use another port", s.label())
		}
	}
	return nil
}
