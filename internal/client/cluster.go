package client

import (
	"context"
	"encoding/json"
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

// ClusterChange is one change to a cluster and how it is doing: pending, done, failed or replaced.
type ClusterChange struct {
	ID         string     `json:"id"`
	Kind       string     `json:"kind"`
	Subject    string     `json:"subject"`
	State      string     `json:"state"`
	Reason     string     `json:"reason"`
	Message    string     `json:"message"`
	Detail     string     `json:"detail"`
	StartedAt  time.Time  `json:"startedAt"`
	FinishedAt *time.Time `json:"finishedAt"`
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

// ClusterChanges lists the cluster's latest changes, newest first.
func (c *Core) ClusterChanges(ctx context.Context, clusterID, teamID string) ([]ClusterChange, error) {
	var data []ClusterChange
	_, err := c.http.DoJSON(ctx, Request{Method: http.MethodGet, Path: clusterPath(clusterID, "/changes"), TeamID: teamID}, &data)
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

// KubeconfigDownload is the kubeconfig once ready. Until then Reason may say what it waits for.
type KubeconfigDownload struct {
	Ready  bool
	Data   []byte
	Reason string
}

// DownloadKubeconfig returns the kubeconfig, or that the cluster is still preparing it.
func (c *Core) DownloadKubeconfig(ctx context.Context, clusterID, requestID, teamID string) (KubeconfigDownload, error) {
	body, status, err := c.http.DoBytes(
		ctx,
		Request{Method: http.MethodGet, Path: clusterPath(clusterID, "/kubeconfig"), Query: url.Values{"requestId": {requestID}}, TeamID: teamID},
	)
	if err != nil {
		return KubeconfigDownload{}, err
	}
	if status == http.StatusAccepted {
		var waiting struct {
			Data struct {
				Reason string `json:"reason"`
			} `json:"data"`
		}
		// The reason only explains the wait, so an answer without one is still "not ready".
		_ = json.Unmarshal(body, &waiting)
		return KubeconfigDownload{Reason: waiting.Data.Reason}, nil
	}
	if status != http.StatusOK {
		return KubeconfigDownload{}, parseAPIError(status, body)
	}
	return KubeconfigDownload{Ready: true, Data: body}, nil
}
