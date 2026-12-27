package client

import (
	"context"
	"net/http"
	"net/url"
)

type VolumeRegion struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type Volume struct {
	ID                string        `json:"id"`
	Name              string        `json:"name"`
	Type              string        `json:"type"`
	Size              int           `json:"size"`
	Region            *VolumeRegion `json:"region"`
	AttachedProjectID string        `json:"attached_project_id"`
	AttachedSandboxID string        `json:"attached_sandbox_id"`
	CreatedAt         string        `json:"created_at"`
}

type VolumeList struct {
	Data []Volume `json:"data"`
}

type VolumeSnapshot struct {
	ID                string `json:"id"`
	Name              string `json:"name"`
	Status            string `json:"status"`
	Source            string `json:"source"`
	VolumeSizeGB      int    `json:"volume_size_gb"`
	Billable          bool   `json:"billable"`
	BillableSizeBytes *int64 `json:"billable_size_bytes"`
	FailureReason     string `json:"failure_reason"`
	ExpiresAt         string `json:"expires_at"`
	CreatedAt         string `json:"created_at"`
}

type VolumeSnapshotSchedule struct {
	Enabled       bool   `json:"enabled"`
	HourUTC       int    `json:"hour_utc"`
	RetentionDays int    `json:"retention_days"`
	NextRunAt     string `json:"next_run_at"`
	LastRunAt     string `json:"last_run_at"`
	LastError     string `json:"last_error"`
	Failing       bool   `json:"failing"`
}

type VolumeSnapshotList struct {
	Data              []VolumeSnapshot       `json:"data"`
	Limit             int                    `json:"limit"`
	BillableSizeBytes int64                  `json:"billable_size_bytes"`
	Schedule          VolumeSnapshotSchedule `json:"schedule"`
}

type VolumeSnapshotScheduleInput struct {
	Enabled       bool `json:"enabled"`
	HourUTC       *int `json:"hour_utc,omitempty"`
	RetentionDays *int `json:"retention_days,omitempty"`
}

const volumeListLimit = "100"

func volumeSnapshotsPath(volumeID string) string {
	return "/v1/volumes/" + url.PathEscape(volumeID) + "/snapshots"
}

func volumeSnapshotPath(volumeID, snapshotID string) string {
	return volumeSnapshotsPath(volumeID) + "/" + url.PathEscape(snapshotID)
}

func volumeSchedulePath(volumeID string) string {
	return "/v1/volumes/" + url.PathEscape(volumeID) + "/snapshot-schedule"
}

func (c *Core) ListVolumes(ctx context.Context, teamID string) ([]Volume, error) {
	var list VolumeList
	q := teamQuery(teamID)
	if q == nil {
		q = url.Values{}
	}
	q.Set("limit", volumeListLimit)
	_, err := c.http.DoJSON(ctx, Request{Method: http.MethodGet, Path: "/v1/volumes", Query: q, TeamID: teamID}, &list)
	return list.Data, err
}

func (c *Core) ListVolumeSnapshots(ctx context.Context, volumeID, teamID string) (VolumeSnapshotList, error) {
	var list VolumeSnapshotList
	_, err := c.http.DoJSON(ctx, Request{Method: http.MethodGet, Path: volumeSnapshotsPath(volumeID), TeamID: teamID}, &list)
	return list, err
}

func (c *Core) CreateVolumeSnapshot(ctx context.Context, volumeID, name, teamID string) (VolumeSnapshot, error) {
	var snapshot VolumeSnapshot
	_, err := c.http.DoJSON(ctx, Request{
		Method: http.MethodPost,
		Path:   volumeSnapshotsPath(volumeID),
		Body: struct {
			Name string `json:"name"`
		}{Name: name},
		TeamID: teamID,
	}, &snapshot)
	return snapshot, err
}

func (c *Core) DeleteVolumeSnapshot(ctx context.Context, volumeID, snapshotID, teamID string) error {
	_, err := c.http.DoJSON(ctx, Request{Method: http.MethodDelete, Path: volumeSnapshotPath(volumeID, snapshotID), TeamID: teamID}, nil)
	return err
}

// SetVolumeSnapshotExpiry sends null when expiresAt is nil, which keeps the snapshot until it is deleted by hand.
func (c *Core) SetVolumeSnapshotExpiry(ctx context.Context, volumeID, snapshotID string, expiresAt *string, teamID string) (VolumeSnapshot, error) {
	var snapshot VolumeSnapshot
	_, err := c.http.DoJSON(ctx, Request{
		Method: http.MethodPatch,
		Path:   volumeSnapshotPath(volumeID, snapshotID),
		Body: struct {
			ExpiresAt *string `json:"expires_at"`
		}{ExpiresAt: expiresAt},
		TeamID: teamID,
	}, &snapshot)
	return snapshot, err
}

func (c *Core) SetVolumeSnapshotSchedule(ctx context.Context, volumeID string, input VolumeSnapshotScheduleInput, teamID string) (VolumeSnapshotSchedule, error) {
	var schedule VolumeSnapshotSchedule
	_, err := c.http.DoJSON(ctx, Request{Method: http.MethodPatch, Path: volumeSchedulePath(volumeID), Body: input, TeamID: teamID}, &schedule)
	return schedule, err
}
