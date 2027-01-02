package client

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strconv"
	"time"
)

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

// ClusterBackupSettings says where a cluster's backups go and whether they work.
type ClusterBackupSettings struct {
	Schedule               *string           `json:"schedule"`
	Timezone               string            `json:"timezone"`
	NextRunAt              *string           `json:"next_run_at"`
	DefaultIntervalSeconds *int64            `json:"default_interval_seconds"`
	RetentionDays          *int              `json:"retention_days"`
	EffectiveRetentionDays *int              `json:"effective_retention_days"`
	MaxRetentionDays       int               `json:"max_retention_days"`
	RetentionCustomizable  bool              `json:"retention_customizable"`
	CustomDestination      bool              `json:"custom_destination_enabled"`
	Destination            BackupDestination `json:"destination"`
	Availability           *string           `json:"availability"`
	AvailabilityCheckedAt  *string           `json:"availability_checked_at"`
	LastAvailableAt        *string           `json:"last_available_at"`
	LastBackupAt           *string           `json:"last_backup_at"`
	LastFailedAt           *string           `json:"last_failed_at"`
	BackupProblem          *string           `json:"backup_problem"`
}

type UpdateClusterBackupSettingsRequest struct {
	Schedule json.RawMessage `json:"schedule,omitempty"`
	Timezone string          `json:"timezone,omitempty"`
	// RetentionDays is a number, or null for the default; empty leaves it unchanged.
	RetentionDays json.RawMessage    `json:"retention_days,omitempty"`
	Destination   *BackupDestination `json:"destination,omitempty"`
}

type KubeconfigRequest struct {
	RequestID string `json:"requestId"`
	State     string `json:"state"`
	ExpiresAt int64  `json:"expiresAt"`
}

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

type Cluster struct {
	ID                string `json:"id"`
	Name              string `json:"name"`
	Type              string `json:"type"`
	Region            string `json:"region"`
	KubernetesVersion string `json:"kubernetesVersion"`
	ControlPlanes     int    `json:"controlPlanes"`
	Status            string `json:"status"`
	CreatedAt         string `json:"createdAt"`
}

type clusterPage struct {
	Items []Cluster `json:"items"`
	Total int       `json:"total"`
}

// Core refuses larger pages.
const clusterPageSize = 100

// ListClusters returns every cluster in the workspace, newest first. Needs cluster.read.
func (c *Core) ListClusters(ctx context.Context, teamID string) ([]Cluster, error) {
	var clusters []Cluster
	for page := 1; ; page++ {
		var data clusterPage
		query := url.Values{"page": {strconv.Itoa(page)}, "limit": {strconv.Itoa(clusterPageSize)}}
		if _, err := c.http.DoJSON(ctx, Request{Method: http.MethodGet, Path: "/v1/clusters", Query: query, TeamID: teamID}, &data); err != nil {
			return nil, err
		}
		clusters = append(clusters, data.Items...)
		if len(data.Items) == 0 || len(clusters) >= data.Total {
			return clusters, nil
		}
	}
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

func (c *Core) ClusterBackupSettings(ctx context.Context, clusterID, teamID string) (ClusterBackupSettings, error) {
	var data ClusterBackupSettings
	_, err := c.http.DoJSON(ctx, Request{Method: http.MethodGet, Path: clusterPath(clusterID, "/backup-settings"), TeamID: teamID}, &data)
	return data, err
}

func (c *Core) UpdateClusterBackupSettings(ctx context.Context, clusterID string, req UpdateClusterBackupSettingsRequest, teamID string) (ClusterBackupSettings, error) {
	var data ClusterBackupSettings
	_, err := c.http.DoJSON(ctx, Request{Method: http.MethodPatch, Path: clusterPath(clusterID, "/backup-settings"), Body: req, TeamID: teamID}, &data)
	return data, err
}

func (c *Core) RequestKubeconfig(ctx context.Context, clusterID, idempotencyKey, expiresIn, teamID string) (KubeconfigRequest, error) {
	var data KubeconfigRequest
	body := struct {
		ExpiresIn string `json:"expiresIn,omitempty"`
	}{expiresIn}
	_, err := c.http.DoJSON(
		ctx,
		Request{
			Method:  http.MethodPost,
			Path:    clusterPath(clusterID, "/kubeconfig"),
			Headers: map[string]string{"Idempotency-Key": idempotencyKey},
			Body:    body,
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
