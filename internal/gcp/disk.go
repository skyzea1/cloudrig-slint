package gcp

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"time"
)

// SnapshotInfo describes a GCP Compute Engine disk snapshot.
type SnapshotInfo struct {
	Name       string `json:"name"`
	Status     string `json:"status"`
	DiskSizeGB string `json:"disk_size_gb"`
	StorageMB  int64  `json:"storage_mb"`
	CreatedAt  string `json:"created_at"`
	SourceDisk string `json:"source_disk"`
}

// GamesDiskName returns the persistent games disk name for an instance.
func GamesDiskName(instanceName string) string {
	return instanceName + "-games"
}

// EnsureGamesDisk creates the persistent secondary games disk if it does not
// already exist in the zone. It survives VM deletion (autoDelete: false).
func (c *Client) EnsureGamesDisk(ctx context.Context, instanceName string, sizeGB int, diskType string) (string, error) {
	diskName := GamesDiskName(instanceName)
	getURL := fmt.Sprintf("%s/projects/%s/zones/%s/disks/%s", computeBaseURL, c.Project, c.Zone, diskName)
	code, err := c.doJSON(ctx, http.MethodGet, getURL, nil, nil)
	if err != nil {
		return "", err
	}
	if code == http.StatusOK {
		return fmt.Sprintf("zones/%s/disks/%s", c.Zone, diskName), nil
	}

	payload := map[string]any{
		"name":   diskName,
		"sizeGb": strconv.Itoa(sizeGB),
		"type":   fmt.Sprintf("zones/%s/diskTypes/%s", c.Zone, diskType),
		"labels": map[string]string{
			"managed-by": managedByLabelValue,
			"role":       "games-library",
		},
	}
	createURL := fmt.Sprintf("%s/projects/%s/zones/%s/disks", computeBaseURL, c.Project, c.Zone)
	var op gceOperation
	if _, err := c.doJSON(ctx, http.MethodPost, createURL, payload, &op); err != nil {
		return "", err
	}
	if err := c.waitOp(ctx, op.Name); err != nil {
		return "", err
	}
	return fmt.Sprintf("zones/%s/disks/%s", c.Zone, diskName), nil
}

// DeleteDisk permanently removes a persistent disk in the client's zone.
// Missing disks (404) are treated as already deleted.
func (c *Client) DeleteDisk(ctx context.Context, diskName string) error {
	url := fmt.Sprintf("%s/projects/%s/zones/%s/disks/%s", computeBaseURL, c.Project, c.Zone, diskName)
	var op gceOperation
	code, err := c.doJSON(ctx, http.MethodDelete, url, nil, &op)
	if err != nil {
		return err
	}
	if code == http.StatusNotFound || op.Name == "" {
		return nil
	}
	return c.waitOp(ctx, op.Name)
}

// CreateGamesSnapshot creates a compressed GCP snapshot of the persistent games
// disk so you can delete the disk when taking a long break (~$0.026/GB/mo).
func (c *Client) CreateGamesSnapshot(ctx context.Context, instanceName string) (string, error) {
	diskName := GamesDiskName(instanceName)
	snapName := fmt.Sprintf("%s-%s", diskName, time.Now().UTC().Format("20060102-150405"))
	url := fmt.Sprintf("%s/projects/%s/zones/%s/disks/%s/createSnapshot", computeBaseURL, c.Project, c.Zone, diskName)
	payload := map[string]any{
		"name":        snapName,
		"description": "CloudRig games library snapshot",
		"labels": map[string]string{
			"managed-by": managedByLabelValue,
		},
	}
	var op gceOperation
	if _, err := c.doJSON(ctx, http.MethodPost, url, payload, &op); err != nil {
		return "", err
	}
	if err := c.waitOp(ctx, op.Name); err != nil {
		return "", err
	}
	return snapName, nil
}

// ListSnapshots returns all CloudRig-managed disk snapshots in the project.
func (c *Client) ListSnapshots(ctx context.Context) ([]SnapshotInfo, error) {
	url := fmt.Sprintf("%s/projects/%s/global/snapshots?filter=labels.managed-by=%s", computeBaseURL, c.Project, managedByLabelValue)
	var resp struct {
		Items []struct {
			Name              string `json:"name"`
			Status            string `json:"status"`
			DiskSizeGb        string `json:"diskSizeGb"`
			StorageBytes      string `json:"storageBytes"`
			CreationTimestamp string `json:"creationTimestamp"`
			SourceDisk        string `json:"sourceDisk"`
		} `json:"items"`
	}
	if _, err := c.doJSON(ctx, http.MethodGet, url, nil, &resp); err != nil {
		return nil, err
	}
	out := make([]SnapshotInfo, 0, len(resp.Items))
	for _, it := range resp.Items {
		sb, _ := strconv.ParseInt(it.StorageBytes, 10, 64)
		out = append(out, SnapshotInfo{
			Name:       it.Name,
			Status:     it.Status,
			DiskSizeGB: it.DiskSizeGb,
			StorageMB:  sb / (1024 * 1024),
			CreatedAt:  it.CreationTimestamp,
			SourceDisk: shortName(it.SourceDisk),
		})
	}
	return out, nil
}

// DeleteSnapshot deletes a GCP snapshot by name.
func (c *Client) DeleteSnapshot(ctx context.Context, snapName string) error {
	url := fmt.Sprintf("%s/projects/%s/global/snapshots/%s", computeBaseURL, c.Project, snapName)
	var op gceOperation
	code, err := c.doJSON(ctx, http.MethodDelete, url, nil, &op)
	if err != nil {
		return err
	}
	if code == http.StatusNotFound {
		return nil
	}
	// Global operation polling is optional; return nil once accepted.
	return nil
}
