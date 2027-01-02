package client

import (
	"context"
	"net/http"
	"net/url"
)

const (
	LoadBalancerAwaitingPayment = "awaiting-payment"
	LoadBalancerCreating        = "creating"
	LoadBalancerReady           = "ready"
	LoadBalancerDeleting        = "deleting"
	LoadBalancerDeleted         = "deleted"
	LoadBalancerRejected        = "rejected"

	PaymentActionRequired = "action_required"

	ServiceReady         = "ready"
	ServiceFailed        = "failed"
	ServiceWithoutFreeIP = "NoAddressAvailable"
)

type ClusterSize struct {
	ID              string  `json:"id"`
	Name            string  `json:"name"`
	MonthlyPriceUSD float64 `json:"monthlyPriceUsd"`
}

type ClusterSizeGroup struct {
	ID          string        `json:"id"`
	Label       string        `json:"label"`
	Recommended string        `json:"recommended"`
	Sizes       []ClusterSize `json:"sizes"`
}

type ClusterPrice struct {
	MonthlyPriceCents int `json:"monthlyPriceCents"`
}

type LoadBalancerPayment struct {
	Status            string `json:"status"`
	MonthlyPriceCents int    `json:"monthlyPriceCents"`
	Message           string `json:"message,omitempty"`
}

type LoadBalancer struct {
	ID        string              `json:"id"`
	Size      string              `json:"size"`
	State     string              `json:"state"`
	Address   string              `json:"address"`
	Error     string              `json:"error,omitempty"`
	Payment   LoadBalancerPayment `json:"payment"`
	CreatedAt string              `json:"createdAt"`
}

type LoadBalancerOrder struct {
	Size    string       `json:"size"`
	Payment ClusterPrice `json:"payment"`
}

type LoadBalancerService struct {
	ServiceUID string `json:"serviceUid"`
	Namespace  string `json:"namespace"`
	Name       string `json:"name"`
	Address    string `json:"address"`
	State      string `json:"state"`
	Reason     string `json:"reason"`
	Message    string `json:"message"`
}

func (c *Core) ReadCluster(ctx context.Context, clusterID, teamID string) (Cluster, error) {
	var data Cluster
	_, err := c.http.DoJSON(ctx, Request{Method: http.MethodGet, Path: clusterPath(clusterID, ""), TeamID: teamID}, &data)
	return data, err
}

func (c *Core) ClusterSizes(ctx context.Context, region, teamID string) ([]ClusterSizeGroup, error) {
	var data struct {
		Groups []ClusterSizeGroup `json:"groups"`
	}
	_, err := c.http.DoJSON(ctx, Request{Method: http.MethodGet, Path: "/v1/clusters/sizes", Query: url.Values{"region": {region}}, TeamID: teamID}, &data)
	return data.Groups, err
}

func (c *Core) ClusterMachinePrice(ctx context.Context, clusterID, size, teamID string) (ClusterPrice, error) {
	var data ClusterPrice
	_, err := c.http.DoJSON(
		ctx,
		Request{Method: http.MethodGet, Path: clusterPath(clusterID, "/machine-price"), Query: url.Values{"size": {size}}, TeamID: teamID},
		&data,
	)
	return data, err
}

func (c *Core) ListLoadBalancers(ctx context.Context, clusterID, teamID string) ([]LoadBalancer, error) {
	var data []LoadBalancer
	_, err := c.http.DoJSON(ctx, Request{Method: http.MethodGet, Path: clusterPath(clusterID, "/dedicated-load-balancers"), TeamID: teamID}, &data)
	return data, err
}

func (c *Core) ReadLoadBalancer(ctx context.Context, clusterID, loadBalancerID, teamID string) (LoadBalancer, error) {
	var data LoadBalancer
	_, err := c.http.DoJSON(ctx, Request{Method: http.MethodGet, Path: loadBalancerPath(clusterID, loadBalancerID), TeamID: teamID}, &data)
	return data, err
}

func (c *Core) AddLoadBalancer(ctx context.Context, clusterID string, order LoadBalancerOrder, idempotencyKey, teamID string) (LoadBalancer, error) {
	var data LoadBalancer
	_, err := c.http.DoJSON(
		ctx,
		Request{
			Method:  http.MethodPost,
			Path:    clusterPath(clusterID, "/dedicated-load-balancers"),
			Body:    order,
			Headers: map[string]string{"Idempotency-Key": idempotencyKey},
			TeamID:  teamID,
		},
		&data,
	)
	return data, err
}

func (c *Core) DeleteLoadBalancer(ctx context.Context, clusterID string, confirmed LoadBalancer, teamID string) (LoadBalancer, error) {
	var data LoadBalancer
	_, err := c.http.DoJSON(
		ctx,
		Request{Method: http.MethodDelete, Path: loadBalancerPath(clusterID, confirmed.ID), Query: url.Values{"state": {confirmed.State}}, TeamID: teamID},
		&data,
	)
	return data, err
}

func (c *Core) LoadBalancerServices(ctx context.Context, clusterID, teamID string) ([]LoadBalancerService, error) {
	var data []LoadBalancerService
	_, err := c.http.DoJSON(ctx, Request{Method: http.MethodGet, Path: clusterPath(clusterID, "/load-balancers"), TeamID: teamID}, &data)
	return data, err
}

func loadBalancerPath(clusterID, loadBalancerID string) string {
	return clusterPath(clusterID, "/dedicated-load-balancers/"+url.PathEscape(loadBalancerID))
}
