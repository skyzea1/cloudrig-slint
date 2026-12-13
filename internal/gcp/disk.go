package gcp

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"strings"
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

type gceDiskResp struct {
	Name   string `json:"name"`
	SizeGb string `json:"sizeGb"`
	Status string `json:"status"`
	Type   string `json:"type"`
}

// EnsureGamesDisk creates the persistent secondary games disk if it does not
// already exist in the zone. It survives VM deletion (autoDelete: false).
// If the disk already exists and sizeGB is larger than its current size, it is
// automatically resized upward before being attached.
func (c *Client) EnsureGamesDisk(ctx context.Context, instanceName string, sizeGB int, diskType string) (string, error) {
	diskName := GamesDiskName(instanceName)
	getURL := fmt.Sprintf("%s/projects/%s/zones/%s/disks/%s", computeBaseURL, c.Project, c.Zone, diskName)
	var existing gceDiskResp
	code, err := c.doJSON(ctx, http.MethodGet, getURL, nil, &existing)
	if err != nil {
		return "", err
	}
	if code == http.StatusOK {
		curGB, _ := strconv.Atoi(strings.TrimSpace(existing.SizeGb))
		if sizeGB > curGB && curGB > 0 {
			if err := c.ResizeDisk(ctx, diskName, sizeGB); err != nil {
				return "", fmt.Errorf("auto-resize existing games disk %s (%d -> %d GB): %w", diskName, curGB, sizeGB, err)
			}
		}
		return fmt.Sprintf("zones/%s/disks/%s", c.Zone, diskName), nil
	}

	if strings.TrimSpace(diskType) == "" {
		diskType = "pd-balanced"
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

// ResizeDisk increases the size of a GCP persistent disk in the client's zone.
// Works both online (while attached to a running VM) and offline. GCP disks can
// only be grown, never shrunk.
func (c *Client) ResizeDisk(ctx context.Context, diskName string, newSizeGB int) error {
	if newSizeGB <= 0 {
		return fmt.Errorf("new disk size must be positive (got %d GB)", newSizeGB)
	}
	zone, found, err := c.resolveDiskZone(ctx, diskName)
	if err != nil {
		return err
	}
	if !found {
		return fmt.Errorf("disk %q not found in project %q", diskName, c.Project)
	}
	getURL := fmt.Sprintf("%s/projects/%s/zones/%s/disks/%s", computeBaseURL, c.Project, zone, diskName)
	var existing gceDiskResp
	code, err := c.doJSON(ctx, http.MethodGet, getURL, nil, &existing)
	if err != nil {
		return err
	}
	if code == http.StatusNotFound {
		return fmt.Errorf("disk %q not found in zone %s", diskName, zone)
	}
	curGB, _ := strconv.Atoi(strings.TrimSpace(existing.SizeGb))
	if curGB > 0 && newSizeGB <= curGB {
		return fmt.Errorf("disk %q is already %d GB; GCP persistent disks can only be increased in size (requested %d GB)", diskName, curGB, newSizeGB)
	}

	resizeURL := fmt.Sprintf("%s/projects/%s/zones/%s/disks/%s/resize", computeBaseURL, c.Project, zone, diskName)
	payload := map[string]any{
		"sizeGb": strconv.Itoa(newSizeGB),
	}
	var op gceOperation
	code, err = c.doJSON(ctx, http.MethodPost, resizeURL, payload, &op)
	if err != nil {
		return err
	}
	if code == http.StatusNotFound {
		return fmt.Errorf("disk %q not found in zone %s", diskName, zone)
	}
	return c.waitOp(ctx, op.Name)
}

// RestoreGamesDiskFromSnapshot creates the persistent games disk in the client's
// current zone from a global GCP snapshot (enabling cross-zone / cross-region VM
// transitions and optional size upgrades during restore).
func (c *Client) RestoreGamesDiskFromSnapshot(ctx context.Context, instanceName, snapName string, sizeGB int, diskType string) (string, error) {
	diskName := GamesDiskName(instanceName)
	snapName = strings.TrimSpace(snapName)
	if snapName == "" {
		return "", fmt.Errorf("snapshot name is required")
	}
	zone := c.normalizedZone()
	if zone == "" {
		resolved, found, err := c.resolveInstanceZone(ctx, instanceName)
		if err != nil {
			return "", err
		}
		if found {
			zone = resolved
		} else {
			resolved, err = c.ResolveZoneForMachine(ctx, "", "")
			if err != nil {
				return "", err
			}
			zone = resolved
		}
	} else {
		c.Zone = zone
	}
	if strings.TrimSpace(diskType) == "" {
		diskType = "pd-balanced"
	}
	payload := map[string]any{
		"name":           diskName,
		"sourceSnapshot": fmt.Sprintf("global/snapshots/%s", snapName),
		"type":           fmt.Sprintf("zones/%s/diskTypes/%s", zone, diskType),
		"labels": map[string]string{
			"managed-by": managedByLabelValue,
			"role":       "games-library",
		},
	}
	if sizeGB > 0 {
		payload["sizeGb"] = strconv.Itoa(sizeGB)
	}
	createURL := fmt.Sprintf("%s/projects/%s/zones/%s/disks", computeBaseURL, c.Project, zone)
	var op gceOperation
	code, err := c.doJSON(ctx, http.MethodPost, createURL, payload, &op)
	if err != nil {
		return "", err
	}
	if code == http.StatusNotFound {
		return "", fmt.Errorf("snapshot %q or zone %q not found in project %q", snapName, zone, c.Project)
	}
	if err := c.waitOp(ctx, op.Name); err != nil {
		return "", err
	}
	return fmt.Sprintf("zones/%s/disks/%s", zone, diskName), nil
}

// DeleteDisk permanently removes a persistent disk in the client's zone.
// Missing disks (404) are treated as already deleted.
func (c *Client) DeleteDisk(ctx context.Context, diskName string) error {
	zone, found, err := c.resolveDiskZone(ctx, diskName)
	if err != nil {
		return err
	}
	if !found {
		return nil
	}
	url := fmt.Sprintf("%s/projects/%s/zones/%s/disks/%s", computeBaseURL, c.Project, zone, diskName)
	var op gceOperation
	code, err := c.doJSON(ctx, http.MethodDelete, url, nil, &op)
	if err != nil {
		return err
	}
	if code == http.StatusNotFound {
		return nil
	}
	return c.waitOp(ctx, op.Name)
}

// CreateGamesSnapshot creates a compressed GCP snapshot of the persistent games
// disk so you can delete the disk when taking a long break (~$0.026/GB/mo).
func (c *Client) CreateGamesSnapshot(ctx context.Context, instanceName string) (string, error) {
	diskName := GamesDiskName(instanceName)
	zone, found, err := c.resolveDiskZone(ctx, diskName)
	if err != nil {
		return "", err
	}
	if !found {
		return "", fmt.Errorf("games disk %q not found in project %q", diskName, c.Project)
	}
	snapName := fmt.Sprintf("%s-%s", diskName, time.Now().UTC().Format("20060102-150405"))
	url := fmt.Sprintf("%s/projects/%s/zones/%s/disks/%s/createSnapshot", computeBaseURL, c.Project, zone, diskName)
	payload := map[string]any{
		"name":        snapName,
		"description": "CloudRig games library snapshot",
		"labels": map[string]string{
			"managed-by": managedByLabelValue,
		},
	}
	var op gceOperation
	code, err := c.doJSON(ctx, http.MethodPost, url, payload, &op)
	if err != nil {
		return "", err
	}
	if code == http.StatusNotFound {
		return "", fmt.Errorf("games disk %q not found in zone %s", diskName, zone)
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
