package aws

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/skyzea1/cloudrig-slint/internal/config"
)

func stubExecAWS(t *testing.T, fn func(ctx context.Context, region string, args ...string) ([]byte, error)) {
	t.Helper()
	orig := runAWSFunc
	runAWSFunc = fn
	t.Cleanup(func() {
		runAWSFunc = orig
	})
}

func makeTestEnv(overrides map[string]string) *config.Env {
	vals := map[string]string{
		"AWS_REGION":        "ap-southeast-1",
		"AWS_INSTANCE_NAME": "cloudrig-box",
		"AWS_INSTANCE_TYPE": "g4dn.xlarge",
		"AWS_DISK_GB":       "80",
		"AWS_DISK_TYPE":     "gp3",
		"AWS_SPOT":          "1",
		"AWS_KEY_NAME":      "",
		"AWS_CUSTOM_AMI":    "",
		"VM_OS_MODE":        "linux",
		"SUNSHINE_USER":     "cloudrig",
		"SUNSHINE_PASS":     "cloudrig-pass",
	}
	for k, v := range overrides {
		vals[k] = v
	}
	return &config.Env{Values: vals}
}

func TestCreateInstanceRejectsMalformedInputsBeforeExec(t *testing.T) {
	var calls [][]string
	stubExecAWS(t, func(_ context.Context, _ string, args ...string) ([]byte, error) {
		calls = append(calls, slices.Clone(args))
		return []byte(`{}`), nil
	})

	cases := []struct {
		name      string
		overrides map[string]string
	}{
		{
			name:      "json quote injection in AWS_DISK_TYPE",
			overrides: map[string]string{"AWS_DISK_TYPE": `gp3","SnapshotId":"snap-test`},
		},
		{
			name:      "leading dash in AWS_REGION",
			overrides: map[string]string{"AWS_REGION": "--endpoint-url"},
		},
		{
			name:      "leading dash in AWS_INSTANCE_TYPE",
			overrides: map[string]string{"AWS_INSTANCE_TYPE": "--dry-run"},
		},
		{
			name:      "leading dash in AWS_KEY_NAME",
			overrides: map[string]string{"AWS_KEY_NAME": "--key"},
		},
		{
			name:      "leading dash in AWS_INSTANCE_NAME",
			overrides: map[string]string{"AWS_INSTANCE_NAME": "--dry-run"},
		},
		{
			name: "malformed AWS_CUSTOM_AMI in windows mode",
			overrides: map[string]string{
				"VM_OS_MODE":     "windows",
				"AWS_CUSTOM_AMI": "--image-id",
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := makeTestEnv(tc.overrides)
			if err := CreateInstance(context.Background(), env); err == nil {
				t.Fatalf("expected error for %s, got nil", tc.name)
			}
		})
	}

	if len(calls) > 0 {
		t.Fatalf("expected aws CLI never to be executed, got calls: %v", calls)
	}
}

func TestCreateInstanceAndGetStatusUseSafeJSONEncoding(t *testing.T) {
	var calls [][]string
	stubExecAWS(t, func(_ context.Context, _ string, args ...string) ([]byte, error) {
		calls = append(calls, slices.Clone(args))
		if len(args) >= 2 && args[1] == "get-parameter" {
			return []byte("ami-0123456789abcdef0\n"), nil
		}
		if len(args) >= 2 && args[1] == "describe-instances" {
			return []byte(`{"Reservations":[]}`), nil
		}
		return []byte(`{}`), nil
	})

	// Shorthand delimiters in AWS_INSTANCE_NAME must be safely JSON-encoded, not parsed as shorthand.
	injectedName := "box},{Key=Injected,Value=1"
	env := makeTestEnv(map[string]string{
		"AWS_INSTANCE_NAME": injectedName,
		"AWS_DISK_TYPE":     "gp3",
	})

	if err := CreateInstance(context.Background(), env); err != nil {
		t.Fatalf("CreateInstance failed: %v", err)
	}
	if _, err := GetStatus(context.Background(), env); err != nil {
		t.Fatalf("GetStatus failed: %v", err)
	}

	var allArgs []string
	for _, c := range calls {
		allArgs = append(allArgs, c...)
	}
	joined := strings.Join(allArgs, "\n")

	if strings.Contains(joined, "{Key=Injected,Value=1}") {
		t.Fatalf("shorthand tag injection reproduced in aws argv:\n%s", joined)
	}
	if strings.Contains(joined, "ResourceType=instance") {
		t.Fatalf("expected JSON encoding for --tag-specifications, got shorthand:\n%s", joined)
	}
	if strings.Contains(joined, "Name=tag:Name,Values=") {
		t.Fatalf("expected JSON encoding for --filters, got shorthand:\n%s", joined)
	}

	// Verify the marshaled JSON arguments parse cleanly back to the exact expected structures.
	expectedTags, _ := json.Marshal([]tagSpecification{
		{
			ResourceType: "instance",
			Tags: []ec2Tag{
				{Key: "Name", Value: injectedName},
				{Key: "ManagedBy", Value: "cloudrig-slint"},
			},
		},
	})
	if !slices.Contains(allArgs, string(expectedTags)) {
		t.Fatalf("expected JSON tag specification %s in args:\n%s", string(expectedTags), joined)
	}

	expectedBlockDev, _ := json.Marshal([]blockDeviceMapping{
		{
			DeviceName: "/dev/sda1",
			Ebs: ebsBlockDevice{
				VolumeSize:          80,
				VolumeType:          "gp3",
				DeleteOnTermination: true,
			},
		},
	})
	if !slices.Contains(allArgs, string(expectedBlockDev)) {
		t.Fatalf("expected JSON block device mapping %s in args:\n%s", string(expectedBlockDev), joined)
	}

	expectedFilters, _ := json.Marshal([]ec2Filter{
		{Name: "tag:Name", Values: []string{injectedName}},
		{Name: "instance-state-name", Values: []string{"pending", "running", "stopping", "stopped"}},
	})
	if !slices.Contains(allArgs, string(expectedFilters)) {
		t.Fatalf("expected JSON filters %s in args:\n%s", string(expectedFilters), joined)
	}
}

func TestStopInstanceByIDValidation(t *testing.T) {
	var calls [][]string
	stubExecAWS(t, func(_ context.Context, _ string, args ...string) ([]byte, error) {
		calls = append(calls, slices.Clone(args))
		return []byte(`{}`), nil
	})

	for _, badID := range []string{"", "--dry-run", "-i", "i-123", "i-ZZZZZZZZ", "i-0123456789abcdef0 --dry-run"} {
		if err := StopInstanceByID(context.Background(), "ap-southeast-1", badID); err == nil {
			t.Errorf("expected StopInstanceByID to reject %q", badID)
		}
	}
	if len(calls) > 0 {
		t.Fatalf("expected aws CLI not to run on invalid IDs, got: %v", calls)
	}

	if err := StopInstanceByID(context.Background(), "ap-southeast-1", "i-0123456789abcdef0"); err != nil {
		t.Fatalf("expected valid instance ID to succeed, got: %v", err)
	}
	want := []string{"ec2", "stop-instances", "--instance-ids", "i-0123456789abcdef0"}
	if len(calls) != 1 || !slices.Equal(calls[0], want) {
		t.Fatalf("unexpected aws stop args: got %v, want %v", calls, want)
	}
}

func TestGetStatusOffline(t *testing.T) {
	env := &config.Env{
		Values: map[string]string{
			"AWS_REGION":        "ap-southeast-1",
			"AWS_INSTANCE_NAME": "cloudrig-spot",
		},
	}

	t.Run("running spot instance", func(t *testing.T) {
		stubExecAWS(t, func(_ context.Context, region string, args ...string) ([]byte, error) {
			if region != "ap-southeast-1" {
				t.Fatalf("unexpected region %q", region)
			}
			if len(args) < 2 || args[0] != "ec2" || args[1] != "describe-instances" {
				t.Fatalf("unexpected args %v", args)
			}
			return []byte(`{
				"Reservations": [{
					"Instances": [{
						"InstanceId": "i-0abc1234567890def",
						"InstanceType": "g4dn.xlarge",
						"PublicIpAddress": "198.51.100.10",
						"InstanceLifecycle": "spot",
						"State": {"Name": "running"}
					}]
				}]
			}`), nil
		})

		st, err := GetStatus(context.Background(), env)
		if err != nil {
			t.Fatalf("GetStatus failed: %v", err)
		}
		if !st.Exists || !st.Spot || st.Status != "RUNNING" || st.InstanceID != "i-0abc1234567890def" || st.MachineType != "g4dn.xlarge" || st.ExternalIP != "198.51.100.10" {
			t.Fatalf("unexpected status: %+v", st)
		}
	})

	t.Run("not found when reservations empty", func(t *testing.T) {
		stubExecAWS(t, func(_ context.Context, _ string, _ ...string) ([]byte, error) {
			return []byte(`{"Reservations": []}`), nil
		})
		st, err := GetStatus(context.Background(), env)
		if err != nil {
			t.Fatalf("GetStatus failed: %v", err)
		}
		if st.Exists || st.Status != "NOT_FOUND" {
			t.Fatalf("expected NOT_FOUND, got %+v", st)
		}
	})

	t.Run("propagates CLI error", func(t *testing.T) {
		stubExecAWS(t, func(_ context.Context, _ string, _ ...string) ([]byte, error) {
			return nil, errors.New("credentials expired")
		})
		if _, err := GetStatus(context.Background(), env); err == nil {
			t.Fatalf("expected error from GetStatus")
		}
	})
}

func TestLifecycleHelpersOffline(t *testing.T) {
	env := &config.Env{
		Values: map[string]string{
			"AWS_REGION":        "ap-southeast-1",
			"AWS_INSTANCE_NAME": "cloudrig-spot",
		},
	}

	var calls []string
	stubExecAWS(t, func(_ context.Context, _ string, args ...string) ([]byte, error) {
		calls = append(calls, strings.Join(args, " "))
		if len(args) >= 2 && args[1] == "describe-instances" {
			return []byte(`{"Reservations":[{"Instances":[{"InstanceId":"i-0123456789abcdef0","State":{"Name":"stopped"}}]}]}`), nil
		}
		if len(args) >= 2 && args[1] == "describe-volumes" {
			return []byte(`{"Volumes":[{"VolumeId":"vol-0123456789abcdef0"},{"VolumeId":"vol-0123456789abcdef1"}]}`), nil
		}
		return []byte(`{}`), nil
	})

	if err := StopInstanceByID(context.Background(), "ap-southeast-1", "i-0123456789abcdef0"); err != nil {
		t.Fatalf("StopInstanceByID failed: %v", err)
	}
	if err := StartInstance(context.Background(), env); err != nil {
		t.Fatalf("StartInstance failed: %v", err)
	}
	if err := DeleteInstance(context.Background(), env); err != nil {
		t.Fatalf("DeleteInstance failed: %v", err)
	}
	n, err := DeleteRelatedVolumes(context.Background(), env)
	if err != nil || n != 2 {
		t.Fatalf("DeleteRelatedVolumes = (%d, %v), want (2, nil)", n, err)
	}
	if len(calls) == 0 {
		t.Fatalf("expected stubbed AWS calls to be recorded")
	}
}
