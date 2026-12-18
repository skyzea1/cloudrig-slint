package aws

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
)

// SnapshotInfo summarizes an AWS EBS snapshot in the same normalized JSON shape
// used by GCP snapshots so the GUI can display both providers uniformly.
type SnapshotInfo struct {
	Name        string `json:"name"`
	Status      string `json:"status"`
	DiskSizeGB  string `json:"disk_size_gb"`
	CreatedAt   string `json:"created_at"`
	SourceDisk  string `json:"source_disk,omitempty"`
	Description string `json:"description,omitempty"`
}

func isSnapshotNotFoundErr(err error) bool {
	if err == nil {
		return false
	}
	lower := strings.ToLower(err.Error())
	return strings.Contains(lower, "invalidsnapshot.notfound") ||
		strings.Contains(lower, "does not exist")
}

// ResizeVolume increases the size of an AWS EBS volume.
// EBS volumes can only be increased in size, never shrunk.
func ResizeVolume(ctx context.Context, region, volID string, newSizeGB int) error {
	region = strings.TrimSpace(region)
	if err := ValidateRegion(region); err != nil {
		return err
	}
	volID = strings.TrimSpace(volID)
	if err := ValidateVolumeID(volID); err != nil {
		return err
	}
	if newSizeGB <= 0 {
		return fmt.Errorf("new volume size must be positive (got %d GB)", newSizeGB)
	}

	raw, err := runAWS(ctx, region, "ec2", "describe-volumes", "--volume-ids", volID)
	if err != nil {
		return fmt.Errorf("describe volume %s: %w", volID, err)
	}
	var resp struct {
		Volumes []struct {
			VolumeId string `json:"VolumeId"`
			Size     int    `json:"Size"`
		} `json:"Volumes"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return fmt.Errorf("parse describe-volumes response: %w", err)
	}
	if len(resp.Volumes) == 0 {
		return fmt.Errorf("volume %q not found in region %s", volID, region)
	}
	curGB := resp.Volumes[0].Size
	if curGB > 0 && newSizeGB <= curGB {
		return fmt.Errorf("volume %q is already %d GB; AWS EBS volumes can only be increased in size (requested %d GB)", volID, curGB, newSizeGB)
	}

	if _, err := runAWS(ctx, region, "ec2", "modify-volume",
		"--volume-id", volID,
		"--size", strconv.Itoa(newSizeGB)); err != nil {
		return fmt.Errorf("modify volume %s: %w", volID, err)
	}
	return nil
}

// DeleteVolume permanently deletes an unattached AWS EBS volume.
// Missing volumes (InvalidVolume.NotFound) are treated as already deleted.
func DeleteVolume(ctx context.Context, region, volID string) error {
	region = strings.TrimSpace(region)
	if err := ValidateRegion(region); err != nil {
		return err
	}
	volID = strings.TrimSpace(volID)
	if err := ValidateVolumeID(volID); err != nil {
		return err
	}
	if _, err := runAWS(ctx, region, "ec2", "delete-volume", "--volume-id", volID); err != nil {
		if isVolumeNotFoundErr(err) {
			return nil
		}
		return fmt.Errorf("delete volume %s: %w", volID, err)
	}
	return nil
}

// CreateSnapshot creates an EBS snapshot of volID tagged with ManagedBy=cloudrig-slint.
func CreateSnapshot(ctx context.Context, region, volID, description string) (string, error) {
	region = strings.TrimSpace(region)
	if err := ValidateRegion(region); err != nil {
		return "", err
	}
	volID = strings.TrimSpace(volID)
	if err := ValidateVolumeID(volID); err != nil {
		return "", err
	}
	description = strings.TrimSpace(description)
	if description == "" {
		description = "CloudRig EBS volume snapshot"
	}
	if strings.HasPrefix(description, "-") || hasControlChar(description) || len(description) > 255 {
		return "", fmt.Errorf("invalid snapshot description: must not start with '-' or contain control characters")
	}

	tagSpecsJSON, err := json.Marshal([]tagSpecification{
		{
			ResourceType: "snapshot",
			Tags: []ec2Tag{
				{Key: "ManagedBy", Value: "cloudrig-slint"},
				{Key: "SourceVolume", Value: volID},
			},
		},
	})
	if err != nil {
		return "", fmt.Errorf("encode snapshot tag specifications: %w", err)
	}

	raw, err := runAWS(ctx, region, "ec2", "create-snapshot",
		"--volume-id", volID,
		"--description", description,
		"--tag-specifications", string(tagSpecsJSON))
	if err != nil {
		return "", fmt.Errorf("create snapshot for %s: %w", volID, err)
	}
	var resp struct {
		SnapshotId string `json:"SnapshotId"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return "", fmt.Errorf("parse create-snapshot response: %w", err)
	}
	snapID := strings.TrimSpace(resp.SnapshotId)
	if snapID == "" {
		return "", fmt.Errorf("create-snapshot returned empty SnapshotId")
	}
	return snapID, nil
}

// ListSnapshots returns all CloudRig-managed EBS snapshots owned by the current AWS account in region.
func ListSnapshots(ctx context.Context, region string) ([]SnapshotInfo, error) {
	region = strings.TrimSpace(region)
	if err := ValidateRegion(region); err != nil {
		return nil, err
	}
	filtersJSON, err := json.Marshal([]ec2Filter{
		{Name: "tag:ManagedBy", Values: []string{"cloudrig-slint"}},
	})
	if err != nil {
		return nil, fmt.Errorf("encode snapshot filters: %w", err)
	}
	raw, err := runAWS(ctx, region, "ec2", "describe-snapshots",
		"--owner-ids", "self",
		"--filters", string(filtersJSON))
	if err != nil {
		return nil, fmt.Errorf("describe snapshots: %w", err)
	}
	var resp struct {
		Snapshots []struct {
			SnapshotId  string `json:"SnapshotId"`
			State       string `json:"State"`
			VolumeSize  int    `json:"VolumeSize"`
			StartTime   string `json:"StartTime"`
			VolumeId    string `json:"VolumeId"`
			Description string `json:"Description"`
		} `json:"Snapshots"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return nil, fmt.Errorf("parse describe-snapshots response: %w", err)
	}
	out := make([]SnapshotInfo, 0, len(resp.Snapshots))
	for _, s := range resp.Snapshots {
		out = append(out, SnapshotInfo{
			Name:        s.SnapshotId,
			Status:      s.State,
			DiskSizeGB:  strconv.Itoa(s.VolumeSize),
			CreatedAt:   s.StartTime,
			SourceDisk:  s.VolumeId,
			Description: s.Description,
		})
	}
	return out, nil
}

// DeleteSnapshot permanently deletes an AWS EBS snapshot by ID.
// Missing snapshots (InvalidSnapshot.NotFound) are treated as already deleted.
func DeleteSnapshot(ctx context.Context, region, snapID string) error {
	region = strings.TrimSpace(region)
	if err := ValidateRegion(region); err != nil {
		return err
	}
	snapID = strings.TrimSpace(snapID)
	if err := ValidateSnapshotID(snapID); err != nil {
		return err
	}
	if _, err := runAWS(ctx, region, "ec2", "delete-snapshot", "--snapshot-id", snapID); err != nil {
		if isSnapshotNotFoundErr(err) {
			return nil
		}
		return fmt.Errorf("delete snapshot %s: %w", snapID, err)
	}
	return nil
}

func listSnapshots(ctx context.Context, region string) []SnapshotInfo {
	snaps, err := ListSnapshots(ctx, region)
	if err != nil {
		return nil
	}
	return snaps
}
