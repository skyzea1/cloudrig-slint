package gcp

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/skyzea1/cloudrig-slint/internal/cloudutil"
)

// SnapshotInfo describes a GCP Compute Engine disk snapshot.
type SnapshotInfo struct {
	Name          string `json:"name"`
	Status        string `json:"status"`
	DiskSizeGB    string `json:"disk_size_gb"`
	StorageMB     int64  `json:"storage_mb"`
	CreatedAt     string `json:"created_at"`
	SourceDisk    string `json:"source_disk"`
	SourceZone    string `json:"source_zone,omitempty"`
	SourceDiskURL string `json:"source_disk_url,omitempty"`
}

// parseSourceDiskPath extracts the canonical "projects/<project>/zones/<zone>/disks/<disk>"
// path (when present) and the zone segment from a GCP sourceDisk URL or relative path.
func parseSourceDiskPath(raw string) (canonicalPath string, zone string) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", ""
	}
	path := raw
	if u, err := url.Parse(raw); err == nil && u.Path != "" {
		path = u.Path
	}
	path = strings.Trim(path, "/")
	parts := strings.Split(path, "/")
	for i := 0; i+5 < len(parts); i++ {
		if parts[i] == "projects" && parts[i+2] == "zones" && parts[i+4] == "disks" &&
			parts[i+1] != "" && parts[i+3] != "" && parts[i+5] != "" && i+6 == len(parts) {
			return strings.Join(parts[i:i+6], "/"), parts[i+3]
		}
	}
	for i := 0; i+3 < len(parts); i++ {
		if parts[i] == "zones" && parts[i+2] == "disks" &&
			parts[i+1] != "" && parts[i+3] != "" && i+4 == len(parts) {
			return "", parts[i+1]
		}
	}
	return "", ""
}

// MatchesSourceDisk reports whether the snapshot was created from the exact
// zonal disk identified by project, zone, and diskName.
func (s SnapshotInfo) MatchesSourceDisk(project, zone, diskName string) bool {
	project = strings.TrimSpace(project)
	zone = strings.TrimSpace(zone)
	diskName = strings.TrimSpace(diskName)
	if project == "" || zone == "" || diskName == "" {
		return false
	}
	canonical, _ := parseSourceDiskPath(s.SourceDiskURL)
	if canonical == "" {
		return false
	}
	want := fmt.Sprintf("projects/%s/zones/%s/disks/%s", project, zone, diskName)
	return canonical == want
}

type gceDiskResp struct {
	Name   string            `json:"name"`
	SizeGb string            `json:"sizeGb"`
	Status string            `json:"status"`
	Type   string            `json:"type"`
	Users  []string          `json:"users"`
	Labels map[string]string `json:"labels"`
}

type gceSnapshotResp struct {
	Name       string `json:"name"`
	Status     string `json:"status"`
	DiskSizeGb string `json:"diskSizeGb"`
}

// EnsureGamesDisk creates the persistent secondary games disk if it does not
// already exist in the zone. It survives VM deletion (autoDelete: false).
// If the disk already exists and carries a conflicting os-mode label, an error
// is returned without resizing or attaching. Otherwise, if sizeGB is larger
// than its current size, it is automatically resized upward before being attached.
func (c *Client) EnsureGamesDisk(ctx context.Context, instanceName string, sizeGB int, diskType, osMode string) (string, error) {
	ref, _, err := c.ensureGamesDiskWithCreated(ctx, instanceName, sizeGB, diskType, osMode)
	return ref, err
}

func (c *Client) ensureGamesDiskWithCreated(ctx context.Context, instanceName string, sizeGB int, diskType, osMode string) (string, bool, error) {
	diskName := cloudutil.GamesStorageName(instanceName)
	targetOS := strings.ToLower(strings.TrimSpace(osMode))
	getURL, err := c.computeURLWithQuery(url.Values{"fields": {fieldsDiskState}}, "projects", c.Project, "zones", c.Zone, "disks", diskName)
	if err != nil {
		return "", false, err
	}
	var existing gceDiskResp
	if _, err := c.doJSON(ctx, http.MethodGet, getURL, nil, &existing); err == nil {
		status := strings.TrimSpace(existing.Status)
		if !strings.EqualFold(status, "READY") {
			if status == "" {
				status = "UNKNOWN"
			}
			return "", false, fmt.Errorf("games disk %q in zone %s is not READY (status: %s)", diskName, c.Zone, status)
		}
		if len(existing.Users) > 0 {
			attached := make([]string, 0, len(existing.Users))
			for _, u := range existing.Users {
				if userName := shortName(strings.TrimRight(strings.TrimSpace(u), "/")); userName != "" {
					attached = append(attached, userName)
				}
			}
			attachedList := strings.Join(attached, ", ")
			if attachedList == "" {
				attachedList = "unknown instance"
			}
			return "", false, fmt.Errorf("games disk %q in zone %s is already attached to %s", diskName, c.Zone, attachedList)
		}
		existingOS := strings.ToLower(strings.TrimSpace(existing.Labels["os-mode"]))
		if targetOS != "" && existingOS != "" && existingOS != targetOS {
			return "", false, fmt.Errorf(
				"existing persistent games disk %s is labeled os-mode=%s, which conflicts with target VM_OS_MODE=%s; snapshot or delete %s (or switch VM_OS_MODE back to %s) to avoid data loss",
				diskName, existingOS, targetOS, diskName, existingOS,
			)
		}
		curGB, _ := strconv.Atoi(strings.TrimSpace(existing.SizeGb))
		if sizeGB > 0 && curGB > 0 && sizeGB < curGB {
			return "", false, fmt.Errorf("games disk %q in zone %s is already %d GB; GCP persistent disks can only be increased in size (requested %d GB)", diskName, c.Zone, curGB, sizeGB)
		}
		if sizeGB > curGB && curGB > 0 {
			if err := c.ResizeDisk(ctx, diskName, sizeGB); err != nil {
				return "", false, fmt.Errorf("auto-resize existing games disk %s (%d -> %d GB): %w", diskName, curGB, sizeGB, err)
			}
		}
		return fmt.Sprintf("zones/%s/disks/%s", c.Zone, diskName), false, nil
	} else if !IsNotFound(err) {
		return "", false, err
	}

	if strings.TrimSpace(diskType) == "" {
		diskType = "pd-balanced"
	}
	labels := map[string]string{
		"managed-by": managedByLabelValue,
		"role":       "games-library",
	}
	if targetOS != "" {
		labels["os-mode"] = targetOS
	}
	payload := map[string]any{
		"name":   diskName,
		"sizeGb": strconv.Itoa(sizeGB),
		"type":   fmt.Sprintf("zones/%s/diskTypes/%s", c.Zone, diskType),
		"labels": labels,
	}
	createURL, err := c.computeURL("projects", c.Project, "zones", c.Zone, "disks")
	if err != nil {
		return "", false, err
	}
	if err := c.postAndWait(ctx, createURL, payload, c.waitOp); err != nil {
		return "", false, err
	}
	return fmt.Sprintf("zones/%s/disks/%s", c.Zone, diskName), true, nil
}

// AttachGamesDisk ensures the persistent games disk exists in the instance's
// zone and attaches it to the instance as device "cloudrig-games" (READ_WRITE,
// autoDelete: false). If the disk is already attached, it returns nil.
func (c *Client) AttachGamesDisk(ctx context.Context, instanceName string, sizeGB int, diskType string) error {
	if err := validateGCPName("instance", instanceName); err != nil {
		return err
	}
	diskName := cloudutil.GamesStorageName(instanceName)
	if err := validateGCPName("disk", diskName); err != nil {
		return err
	}
	_, found, err := c.resolveInstanceZone(ctx, instanceName)
	if err != nil {
		return err
	}
	if !found {
		return fmt.Errorf("GCP instance %q not found in project %s", instanceName, c.Project)
	}

	disks, err := c.getInstanceDisks(ctx, instanceName)
	if err != nil {
		return err
	}
	for _, d := range disks {
		if d.DeviceName == "cloudrig-games" || shortName(d.Source) == diskName {
			return nil
		}
	}

	var diskSource string
	if sizeGB > 0 {
		diskSource, err = c.EnsureGamesDisk(ctx, instanceName, sizeGB, diskType, "")
		if err != nil {
			return fmt.Errorf("ensure persistent games disk %q in %s: %w", diskName, c.Zone, err)
		}
	} else {
		getURL, err := c.computeURLWithQuery(url.Values{"fields": {fieldsDiskSize}}, "projects", c.Project, "zones", c.Zone, "disks", diskName)
		if err != nil {
			return err
		}
		var existing gceDiskResp
		if _, err := c.doJSON(ctx, http.MethodGet, getURL, nil, &existing); err != nil {
			if IsNotFound(err) {
				return fmt.Errorf("games disk %q not found in zone %s; pass --size <gb> or set GCP_GAMES_DISK_GB to create it", diskName, c.Zone)
			}
			return err
		}
		diskSource = fmt.Sprintf("zones/%s/disks/%s", c.Zone, diskName)
	}

	attachURL, err := c.computeURL("projects", c.Project, "zones", c.Zone, "instances", instanceName, "attachDisk")
	if err != nil {
		return err
	}
	payload := map[string]any{
		"source":     diskSource,
		"deviceName": "cloudrig-games",
		"boot":       false,
		"autoDelete": false,
		"mode":       "READ_WRITE",
	}
	return c.postAndWait(ctx, attachURL, payload, c.waitOp)
}

// ResizeDisk increases the size of a GCP persistent disk in the client's zone.
// Works both online (while attached to a running VM) and offline. GCP disks can
// only be grown, never shrunk.
func (c *Client) ResizeDisk(ctx context.Context, diskName string, newSizeGB int) error {
	if newSizeGB <= 0 {
		return fmt.Errorf("new disk size must be positive (got %d GB)", newSizeGB)
	}
	if err := validateGCPName("disk", diskName); err != nil {
		return err
	}
	var existing gceDiskResp
	if z := strings.TrimSpace(c.Zone); z != "" {
		c.Zone = z
		getURL, err := c.computeURLWithQuery(url.Values{"fields": {fieldsDiskResize}}, "projects", c.Project, "zones", c.Zone, "disks", diskName)
		if err != nil {
			return err
		}
		if _, err := c.doJSON(ctx, http.MethodGet, getURL, nil, &existing); err != nil {
			if IsNotFound(err) {
				return fmt.Errorf("disk %q not found in zone %s", diskName, c.Zone)
			}
			return err
		}
	} else {
		resolved, zone, found, err := c.lookupAggregatedDisk(ctx, diskName, fieldsAggregatedDiskResize)
		if err != nil {
			return err
		}
		if !found {
			return fmt.Errorf("disk %q not found in project %s", diskName, c.Project)
		}
		c.Zone = zone
		existing = resolved
	}
	status := strings.ToUpper(strings.TrimSpace(existing.Status))
	if status != "READY" {
		if status == "" {
			status = "UNKNOWN"
		}
		return fmt.Errorf("disk %q in zone %s is not READY (status=%s); wait until the disk is READY before resizing", diskName, c.Zone, status)
	}
	curGB, _ := strconv.Atoi(strings.TrimSpace(existing.SizeGb))
	if curGB > 0 {
		if newSizeGB == curGB {
			return nil
		}
		if newSizeGB < curGB {
			return fmt.Errorf("disk %q is already %d GB; GCP persistent disks can only be increased in size (requested %d GB)", diskName, curGB, newSizeGB)
		}
	}

	resizeURL, err := c.computeURL("projects", c.Project, "zones", c.Zone, "disks", diskName, "resize")
	if err != nil {
		return err
	}
	payload := map[string]any{
		"sizeGb": strconv.Itoa(newSizeGB),
	}
	return c.postAndWait(ctx, resizeURL, payload, c.waitOp)
}

// RestoreGamesDiskFromSnapshot creates the persistent games disk in the client's
// current zone from a global GCP snapshot (enabling cross-zone / cross-region VM
// transitions and optional size upgrades during restore). It returns the zonal
// disk reference and the effective restored disk size in GB.
func (c *Client) RestoreGamesDiskFromSnapshot(ctx context.Context, instanceName, snapName string, sizeGB int, diskType string) (string, int, error) {
	diskName := cloudutil.GamesStorageName(instanceName)
	if err := validateGCPName("disk", diskName); err != nil {
		return "", 0, err
	}
	snapName = strings.TrimSpace(snapName)
	if snapName == "" {
		return "", 0, fmt.Errorf("snapshot name is required")
	}
	if err := validateGCPName("snapshot", snapName); err != nil {
		return "", 0, err
	}
	if sizeGB < 0 {
		return "", 0, fmt.Errorf("disk size must be positive (got %d GB)", sizeGB)
	}

	snapURL, err := c.computeURLWithQuery(
		url.Values{"fields": {fieldsSnapshot}},
		"projects", c.Project, "global", "snapshots", snapName,
	)
	if err != nil {
		return "", 0, err
	}
	var snap gceSnapshotResp
	if _, err := c.doJSON(ctx, http.MethodGet, snapURL, nil, &snap); err != nil {
		if IsNotFound(err) {
			return "", 0, fmt.Errorf("snapshot %q not found in project %s", snapName, c.Project)
		}
		return "", 0, err
	}
	if status := strings.ToUpper(strings.TrimSpace(snap.Status)); status != "READY" {
		if status == "" {
			status = "UNKNOWN"
		}
		return "", 0, fmt.Errorf("snapshot %q is not READY (status: %s); wait for snapshot creation to finish before restoring", snapName, status)
	}
	snapSizeGB, _ := strconv.Atoi(strings.TrimSpace(snap.DiskSizeGb))
	if sizeGB > 0 && snapSizeGB > 0 && sizeGB < snapSizeGB {
		return "", 0, fmt.Errorf("requested disk size %d GB is smaller than snapshot %q size (%d GB); GCP disks restored from snapshots cannot be shrunk", sizeGB, snapName, snapSizeGB)
	}
	effectiveSizeGB := sizeGB
	if effectiveSizeGB <= 0 {
		effectiveSizeGB = snapSizeGB
	}

	if strings.TrimSpace(c.Zone) == "" {
		if _, err := c.ResolveZoneForMachine(ctx, "", ""); err != nil {
			return "", 0, err
		}
	}

	diskURL, err := c.computeURLWithQuery(
		url.Values{"fields": {fieldsNameOnly}},
		"projects", c.Project, "zones", c.Zone, "disks", diskName,
	)
	if err != nil {
		return "", 0, err
	}
	var existingDisk gceDiskResp
	if _, err := c.doJSON(ctx, http.MethodGet, diskURL, nil, &existingDisk); err == nil {
		return "", 0, fmt.Errorf("disk %q already exists in zone %s; delete or rename it before restoring from snapshot %q", diskName, c.Zone, snapName)
	} else if !IsNotFound(err) {
		return "", 0, err
	}

	if strings.TrimSpace(diskType) == "" {
		diskType = "pd-balanced"
	}
	createURL, err := c.computeURL("projects", c.Project, "zones", c.Zone, "disks")
	if err != nil {
		return "", 0, err
	}
	payload := map[string]any{
		"name":           diskName,
		"sourceSnapshot": fmt.Sprintf("global/snapshots/%s", snapName),
		"type":           fmt.Sprintf("zones/%s/diskTypes/%s", c.Zone, diskType),
		"labels": map[string]string{
			"managed-by": managedByLabelValue,
			"role":       "games-library",
		},
	}
	if sizeGB > 0 {
		payload["sizeGb"] = strconv.Itoa(sizeGB)
	}
	if err := c.postAndWait(ctx, createURL, payload, c.waitOp); err != nil {
		return "", 0, err
	}
	return fmt.Sprintf("zones/%s/disks/%s", c.Zone, diskName), effectiveSizeGB, nil
}

// DeleteDisk permanently removes a persistent disk in the client's zone.
// It inspects disk users before issuing DELETE and rejects deletion when
// attachments exist. Missing disks (404) are treated as already deleted.
func (c *Client) DeleteDisk(ctx context.Context, diskName string) error {
	if err := validateGCPName("disk", diskName); err != nil {
		return err
	}
	_, found, err := c.resolveDiskZone(ctx, diskName)
	if err != nil {
		return err
	}
	if !found {
		return nil
	}
	getURL, err := c.computeURLWithQuery(url.Values{"fields": {fieldsDiskUsers}}, "projects", c.Project, "zones", c.Zone, "disks", diskName)
	if err != nil {
		return err
	}
	var existing gceDiskResp
	if _, err := c.doJSON(ctx, http.MethodGet, getURL, nil, &existing); err != nil {
		if IsNotFound(err) {
			return nil
		}
		return err
	}
	if len(existing.Users) > 0 {
		attached := make([]string, 0, len(existing.Users))
		for _, u := range existing.Users {
			if n := shortName(strings.TrimSpace(u)); n != "" {
				attached = append(attached, n)
			}
		}
		if len(attached) > 0 {
			return fmt.Errorf("disk %q in zone %s is still attached to %s", diskName, c.Zone, strings.Join(attached, ", "))
		}
		return fmt.Errorf("disk %q in zone %s is still attached to %d instance(s)", diskName, c.Zone, len(existing.Users))
	}
	reqURL, err := c.computeURL("projects", c.Project, "zones", c.Zone, "disks", diskName)
	if err != nil {
		return err
	}
	var op gceOperation
	if _, err := c.doJSON(ctx, http.MethodDelete, reqURL, nil, &op); err != nil {
		if IsNotFound(err) {
			return nil
		}
		return err
	}
	if strings.TrimSpace(op.Name) == "" {
		return nil
	}
	return c.waitOp(ctx, op.Name)
}

// CreateGamesSnapshot creates a compressed GCP snapshot of the persistent games
// disk so you can delete the disk when taking a long break (~$0.026/GB/mo).
func (c *Client) CreateGamesSnapshot(ctx context.Context, instanceName string) (string, error) {
	return c.CreateDiskSnapshot(ctx, cloudutil.GamesStorageName(instanceName))
}

// CreateDiskSnapshot creates a compressed GCP snapshot of any persistent disk.
func (c *Client) CreateDiskSnapshot(ctx context.Context, diskName string) (string, error) {
	diskName = strings.TrimSpace(diskName)
	if err := validateGCPName("disk", diskName); err != nil {
		return "", err
	}
	_, found, err := c.resolveDiskZone(ctx, diskName)
	if err != nil {
		return "", err
	}
	if !found {
		return "", fmt.Errorf("disk %q not found in project %s", diskName, c.Project)
	}
	diskURL, err := c.computeURLWithQuery(
		url.Values{"fields": {fieldsDiskStatus}},
		"projects", c.Project, "zones", c.Zone, "disks", diskName,
	)
	if err != nil {
		return "", err
	}
	var disk gceDiskResp
	if _, err := c.doJSON(ctx, http.MethodGet, diskURL, nil, &disk); err != nil {
		if IsNotFound(err) {
			return "", fmt.Errorf("disk %q not found in zone %s", diskName, c.Zone)
		}
		return "", err
	}
	if status := strings.ToUpper(strings.TrimSpace(disk.Status)); status != "READY" {
		if status == "" {
			status = "UNKNOWN"
		}
		return "", fmt.Errorf("disk %q in zone %s is not READY (status: %s); wait for disk operations to complete before creating a snapshot", diskName, c.Zone, status)
	}

	snapName := fmt.Sprintf("%s-%s", diskName, time.Now().UTC().Format("20060102-150405"))
	reqURL, err := c.computeURL("projects", c.Project, "zones", c.Zone, "disks", diskName, "createSnapshot")
	if err != nil {
		return "", err
	}
	payload := map[string]any{
		"name":        snapName,
		"description": "CloudRig games library snapshot",
		"labels": map[string]string{
			"managed-by": managedByLabelValue,
		},
	}
	if err := c.postAndWait(ctx, reqURL, payload, c.waitOp); err != nil {
		return "", err
	}
	if err := c.waitSnapshotReady(ctx, snapName); err != nil {
		return "", err
	}
	return snapName, nil
}

func (c *Client) waitSnapshotReady(ctx context.Context, snapName string) error {
	snapName = strings.TrimSpace(snapName)
	if snapName == "" {
		return fmt.Errorf("gcp snapshot name is empty")
	}
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, defaultOpTimeout)
		defer cancel()
	}
	reqURL, err := c.computeURLWithQuery(
		url.Values{"fields": {fieldsSnapshot}},
		"projects", c.Project, "global", "snapshots", snapName,
	)
	if err != nil {
		return err
	}
	ticker := time.NewTicker(c.opPollInterval(3 * time.Second))
	defer ticker.Stop()

	for {
		var snap gceSnapshotResp
		if _, err := c.doJSON(ctx, http.MethodGet, reqURL, nil, &snap); err != nil {
			return err
		}
		switch status := strings.ToUpper(strings.TrimSpace(snap.Status)); status {
		case "READY":
			return nil
		case "FAILED", "DELETING":
			return fmt.Errorf("gcp snapshot %q failed to become READY (status: %s)", snapName, status)
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("waiting for gcp snapshot %q to become READY: %w", snapName, ctx.Err())
		case <-ticker.C:
		}
	}
}

// ListSnapshots returns all CloudRig-managed disk snapshots in the project.
func (c *Client) ListSnapshots(ctx context.Context) ([]SnapshotInfo, error) {
	reqURL, err := c.computeURLWithQuery(
		url.Values{
			"fields": {fieldsSnapshotsList},
			"filter": {"labels.managed-by=" + managedByLabelValue},
		},
		"projects", c.Project, "global", "snapshots",
	)
	if err != nil {
		return nil, err
	}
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
	if _, err := c.doJSON(ctx, http.MethodGet, reqURL, nil, &resp); err != nil {
		return nil, err
	}
	out := make([]SnapshotInfo, 0, len(resp.Items))
	for _, it := range resp.Items {
		sb, _ := strconv.ParseInt(it.StorageBytes, 10, 64)
		rawSource := strings.TrimSpace(it.SourceDisk)
		_, sourceZone := parseSourceDiskPath(rawSource)
		out = append(out, SnapshotInfo{
			Name:          it.Name,
			Status:        it.Status,
			DiskSizeGB:    it.DiskSizeGb,
			StorageMB:     sb / (1024 * 1024),
			CreatedAt:     it.CreationTimestamp,
			SourceDisk:    shortName(rawSource),
			SourceZone:    sourceZone,
			SourceDiskURL: rawSource,
		})
	}
	return out, nil
}

// DeleteSnapshot deletes a GCP snapshot by name and waits for the global
// operation to complete when GCP returns an operation name. Missing snapshots
// (404) are treated as already deleted.
func (c *Client) DeleteSnapshot(ctx context.Context, snapName string) error {
	reqURL, err := c.computeURL("projects", c.Project, "global", "snapshots", snapName)
	if err != nil {
		return err
	}
	var op gceOperation
	if _, err := c.doJSON(ctx, http.MethodDelete, reqURL, nil, &op); err != nil {
		if IsNotFound(err) {
			return nil
		}
		return err
	}
	if strings.TrimSpace(op.Name) == "" {
		return nil
	}
	return c.waitGlobalOp(ctx, op.Name)
}
