package aws

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
)

func TestValidateSnapshotID(t *testing.T) {
	valid := []string{
		"snap-01234567",
		"snap-0123456789abcdef0",
		"snap-deadbeef1234",
	}
	for _, id := range valid {
		if err := ValidateSnapshotID(id); err != nil {
			t.Errorf("ValidateSnapshotID(%q) unexpected error: %v", id, err)
		}
	}

	invalid := []string{
		"",
		"-snap-01234567",
		"snap-1234567",            // too short
		"snap-0123456789abcdef01", // too long (18 hex chars)
		"snap-01234567G",          // non-hex
		"vol-0123456789abcdef0",   // wrong prefix
		"snap-01234567;rm -rf /",  // injection attempt
	}
	for _, id := range invalid {
		if err := ValidateSnapshotID(id); err == nil {
			t.Errorf("ValidateSnapshotID(%q) expected error, got nil", id)
		}
	}
}

func TestResizeVolume(t *testing.T) {
	t.Run("resizes volume when new size exceeds current size", func(t *testing.T) {
		var calls [][]string
		stubExecAWS(t, func(_ context.Context, region string, args ...string) ([]byte, error) {
			if region != "ap-southeast-1" {
				t.Fatalf("unexpected region %q", region)
			}
			calls = append(calls, slices.Clone(args))
			if len(args) >= 2 && args[1] == "describe-volumes" {
				return []byte(`{"Volumes":[{"VolumeId":"vol-0123456789abcdef0","Size":100}]}`), nil
			}
			if len(args) >= 2 && args[1] == "modify-volume" {
				return []byte(`{"VolumeModification":{"VolumeId":"vol-0123456789abcdef0","TargetSize":200}}`), nil
			}
			return nil, errors.New("unexpected aws command")
		})

		if err := ResizeVolume(context.Background(), "ap-southeast-1", "vol-0123456789abcdef0", 200); err != nil {
			t.Fatalf("ResizeVolume unexpected error: %v", err)
		}
		if len(calls) != 2 {
			t.Fatalf("expected 2 aws calls, got %d: %v", len(calls), calls)
		}
		wantModify := []string{"ec2", "modify-volume", "--volume-id", "vol-0123456789abcdef0", "--size", "200"}
		if !slices.Equal(calls[1], wantModify) {
			t.Fatalf("modify-volume args = %v, want %v", calls[1], wantModify)
		}
	})

	t.Run("blocks shrink or equal size", func(t *testing.T) {
		modifyCalled := false
		stubExecAWS(t, func(_ context.Context, _ string, args ...string) ([]byte, error) {
			if len(args) >= 2 && args[1] == "describe-volumes" {
				return []byte(`{"Volumes":[{"VolumeId":"vol-0123456789abcdef0","Size":150}]}`), nil
			}
			modifyCalled = true
			return nil, nil
		})

		err := ResizeVolume(context.Background(), "ap-southeast-1", "vol-0123456789abcdef0", 150)
		if err == nil || !strings.Contains(err.Error(), "only be increased") {
			t.Fatalf("expected shrink rejection error, got %v", err)
		}
		if modifyCalled {
			t.Fatalf("modify-volume should not be called when requested size <= current size")
		}
	})

	t.Run("rejects invalid volume id before invoking aws cli", func(t *testing.T) {
		called := false
		stubExecAWS(t, func(_ context.Context, _ string, _ ...string) ([]byte, error) {
			called = true
			return nil, nil
		})
		if err := ResizeVolume(context.Background(), "ap-southeast-1", "--bad-vol", 200); err == nil {
			t.Fatalf("expected error for invalid volume ID")
		}
		if called {
			t.Fatalf("aws cli must not be invoked for invalid volume ID")
		}
	})
}

func TestDeleteVolume(t *testing.T) {
	t.Run("calls ec2 delete-volume with validated volume id", func(t *testing.T) {
		var gotArgs []string
		stubExecAWS(t, func(_ context.Context, region string, args ...string) ([]byte, error) {
			if region != "us-east-1" {
				t.Fatalf("unexpected region %q", region)
			}
			gotArgs = slices.Clone(args)
			return []byte(`{}`), nil
		})

		if err := DeleteVolume(context.Background(), "us-east-1", "vol-0abc1234567890def"); err != nil {
			t.Fatalf("DeleteVolume unexpected error: %v", err)
		}
		want := []string{"ec2", "delete-volume", "--volume-id", "vol-0abc1234567890def"}
		if !slices.Equal(gotArgs, want) {
			t.Fatalf("delete-volume args = %v, want %v", gotArgs, want)
		}
	})

	t.Run("treats InvalidVolume.NotFound as success", func(t *testing.T) {
		stubExecAWS(t, func(_ context.Context, _ string, _ ...string) ([]byte, error) {
			return nil, errors.New("An error occurred (InvalidVolume.NotFound) when calling DeleteVolume")
		})
		if err := DeleteVolume(context.Background(), "us-east-1", "vol-0abc1234567890def"); err != nil {
			t.Fatalf("expected nil on InvalidVolume.NotFound, got %v", err)
		}
	})

	t.Run("rejects invalid volume id", func(t *testing.T) {
		if err := DeleteVolume(context.Background(), "us-east-1", "not-a-volume"); err == nil {
			t.Fatalf("expected validation error")
		}
	})
}

func TestCreateListDeleteSnapshot(t *testing.T) {
	t.Run("create-snapshot builds typed tag specifications and parses snapshot id", func(t *testing.T) {
		var gotArgs []string
		stubExecAWS(t, func(_ context.Context, region string, args ...string) ([]byte, error) {
			if region != "ap-southeast-1" {
				t.Fatalf("unexpected region %q", region)
			}
			gotArgs = slices.Clone(args)
			return []byte(`{"SnapshotId":"snap-0123456789abcdef0"}`), nil
		})

		snapID, err := CreateSnapshot(context.Background(), "ap-southeast-1", "vol-0123456789abcdef0", "Before DLC install")
		if err != nil {
			t.Fatalf("CreateSnapshot unexpected error: %v", err)
		}
		if snapID != "snap-0123456789abcdef0" {
			t.Fatalf("snapID = %q, want snap-0123456789abcdef0", snapID)
		}
		if len(gotArgs) < 8 || gotArgs[0] != "ec2" || gotArgs[1] != "create-snapshot" {
			t.Fatalf("unexpected create-snapshot args: %v", gotArgs)
		}
		if gotArgs[2] != "--volume-id" || gotArgs[3] != "vol-0123456789abcdef0" {
			t.Fatalf("unexpected volume-id args: %v", gotArgs)
		}
		if gotArgs[4] != "--description" || gotArgs[5] != "Before DLC install" {
			t.Fatalf("unexpected description args: %v", gotArgs)
		}
		var specs []tagSpecification
		if err := json.Unmarshal([]byte(gotArgs[7]), &specs); err != nil {
			t.Fatalf("tag-specifications is not valid JSON: %v", err)
		}
		if len(specs) != 1 || specs[0].ResourceType != "snapshot" {
			t.Fatalf("unexpected tag specifications: %+v", specs)
		}
	})

	t.Run("list-snapshots filters self-owned CloudRig snapshots", func(t *testing.T) {
		var gotArgs []string
		stubExecAWS(t, func(_ context.Context, _ string, args ...string) ([]byte, error) {
			gotArgs = slices.Clone(args)
			return []byte(`{
				"Snapshots": [{
					"SnapshotId": "snap-0123456789abcdef0",
					"State": "completed",
					"VolumeSize": 120,
					"StartTime": "2026-06-01T10:00:00Z",
					"VolumeId": "vol-0123456789abcdef0",
					"Description": "CloudRig EBS volume snapshot"
				}]
			}`), nil
		})

		snaps, err := ListSnapshots(context.Background(), "ap-southeast-1")
		if err != nil {
			t.Fatalf("ListSnapshots unexpected error: %v", err)
		}
		if len(gotArgs) < 6 || gotArgs[1] != "describe-snapshots" || gotArgs[2] != "--owner-ids" || gotArgs[3] != "self" {
			t.Fatalf("unexpected describe-snapshots args: %v", gotArgs)
		}
		if len(snaps) != 1 || snaps[0].Name != "snap-0123456789abcdef0" || snaps[0].DiskSizeGB != "120" || snaps[0].Status != "completed" || snaps[0].SourceDisk != "vol-0123456789abcdef0" {
			t.Fatalf("unexpected snapshots: %+v", snaps)
		}
	})

	t.Run("delete-snapshot validates snapshot id and calls ec2 delete-snapshot", func(t *testing.T) {
		var gotArgs []string
		stubExecAWS(t, func(_ context.Context, _ string, args ...string) ([]byte, error) {
			gotArgs = slices.Clone(args)
			return []byte(`{}`), nil
		})

		if err := DeleteSnapshot(context.Background(), "ap-southeast-1", "snap-0123456789abcdef0"); err != nil {
			t.Fatalf("DeleteSnapshot unexpected error: %v", err)
		}
		want := []string{"ec2", "delete-snapshot", "--snapshot-id", "snap-0123456789abcdef0"}
		if !slices.Equal(gotArgs, want) {
			t.Fatalf("delete-snapshot args = %v, want %v", gotArgs, want)
		}
	})

	t.Run("delete-snapshot rejects invalid snapshot id without calling aws", func(t *testing.T) {
		called := false
		stubExecAWS(t, func(_ context.Context, _ string, _ ...string) ([]byte, error) {
			called = true
			return nil, nil
		})
		if err := DeleteSnapshot(context.Background(), "ap-southeast-1", "bad-snap"); err == nil {
			t.Fatalf("expected validation error for bad snapshot id")
		}
		if called {
			t.Fatalf("aws cli must not be invoked for invalid snapshot ID")
		}
	})
}
