package client

import (
	"context"
	"net/http"
	"net/url"
	"time"
)

// APISessionHub is one access hub a session may connect to.
type APISessionHub struct {
	Endpoint  string `json:"endpoint"`
	PublicKey string `json:"publicKey"`
}

// APISession lets one WireGuard key reach one private cluster's Kubernetes API through the region's access hubs.
type APISession struct {
	SessionID string          `json:"sessionId"`
	ClusterID string          `json:"clusterId"`
	APIHost   string          `json:"apiHost"`
	Address   string          `json:"address"`
	Door      string          `json:"door"`
	Hubs      []APISessionHub `json:"hubs"`
	ExpiresAt time.Time       `json:"expiresAt"`
}

// KubeconfigRequest is a pending member kubeconfig.
type KubeconfigRequest struct {
	RequestID string `json:"requestId"`
	State     string `json:"state"`
}

func clusterPath(clusterID, rest string) string {
	return "/v1/clusters/" + url.PathEscape(clusterID) + rest
}

// OpenAPISession approves publicKey for the cluster's private API. Needs cluster.kubeconfig.
func (c *Core) OpenAPISession(ctx context.Context, clusterID, publicKey, teamID string) (APISession, error) {
	var data APISession
	_, err := c.http.DoJSON(
		ctx,
		Request{Method: http.MethodPost, Path: clusterPath(clusterID, "/api-sessions"), Body: map[string]string{"publicKey": publicKey}, TeamID: teamID},
		&data,
	)
	return data, err
}

// RequestKubeconfig starts a member kubeconfig request.
func (c *Core) RequestKubeconfig(ctx context.Context, clusterID, idempotencyKey, teamID string) (KubeconfigRequest, error) {
	var data KubeconfigRequest
	_, err := c.http.DoJSON(
		ctx,
		Request{
			Method:  http.MethodPost,
			Path:    clusterPath(clusterID, "/kubeconfig"),
			Headers: map[string]string{"Idempotency-Key": idempotencyKey},
			TeamID:  teamID,
		},
		&data,
	)
	return data, err
}

// DownloadKubeconfig returns the kubeconfig once ready; ready is false while the cluster is still preparing it.
func (c *Core) DownloadKubeconfig(ctx context.Context, clusterID, requestID, teamID string) ([]byte, bool, error) {
	body, status, err := c.http.DoBytes(
		ctx,
		Request{Method: http.MethodGet, Path: clusterPath(clusterID, "/kubeconfig"), Query: url.Values{"requestId": {requestID}}, TeamID: teamID},
	)
	if err != nil {
		return nil, false, err
	}
	if status == http.StatusAccepted {
		return nil, false, nil
	}
	if status != http.StatusOK {
		return nil, false, parseAPIError(status, body)
	}
	return body, true, nil
}
