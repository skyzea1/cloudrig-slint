package aws

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/skyzea1/cloudrig-slint/internal/config"
	"github.com/skyzea1/cloudrig-slint/internal/gcp"
)

func testAWSEnv() *config.Env {
	return &config.Env{
		Values: map[string]string{
			"AWS_REGION":        "ap-southeast-1",
			"AWS_INSTANCE_NAME": "cloudrig-box",
			"AWS_INSTANCE_TYPE": "g4dn.xlarge",
			"AWS_DISK_GB":       "80",
			"AWS_DISK_TYPE":     "gp3",
			"AWS_SPOT":          "1",
			"VM_OS_MODE":        "linux",
		},
	}
}

func TestCreateInstanceRejectsDuplicate(t *testing.T) {
	orig := runAWSFunc
	defer func() { runAWSFunc = orig }()

	runInstancesCalled := false
	runAWSFunc = func(ctx context.Context, region string, args ...string) ([]byte, error) {
		if len(args) >= 2 && args[0] == "ec2" && args[1] == "describe-instances" {
			return []byte(`{"Reservations":[{"Instances":[{"InstanceId":"i-123456","InstanceType":"g4dn.xlarge","InstanceLifecycle":"spot","State":{"Name":"stopped"}}]}]}`), nil
		}
		if len(args) >= 2 && args[0] == "ec2" && args[1] == "run-instances" {
			runInstancesCalled = true
		}
		return nil, fmt.Errorf("unexpected aws call: %v", args)
	}

	err := CreateInstance(context.Background(), testAWSEnv())
	if err == nil {
		t.Fatalf("expected error when instance already exists")
	}
	if !strings.Contains(err.Error(), "already exists") || !strings.Contains(err.Error(), "i-123456") {
		t.Fatalf("expected clear duplicate error, got: %v", err)
	}
	if runInstancesCalled {
		t.Fatalf("run-instances must not be called when an instance already exists")
	}
}

func TestCreateInstanceMultiAZFallback(t *testing.T) {
	orig := runAWSFunc
	defer func() { runAWSFunc = orig }()

	var attemptedAZs []string
	var sawSpotMarket bool
	runAWSFunc = func(ctx context.Context, region string, args ...string) ([]byte, error) {
		if len(args) >= 2 && args[0] == "ec2" && args[1] == "describe-instances" {
			return []byte(`{"Reservations":[]}`), nil
		}
		if len(args) >= 2 && args[0] == "ssm" && args[1] == "get-parameter" {
			return []byte("ami-0123456789abcdef0\n"), nil
		}
		if len(args) >= 2 && args[0] == "ec2" && args[1] == "describe-instance-type-offerings" {
			return []byte(`{"InstanceTypeOfferings":[{"Location":"ap-southeast-1b"},{"Location":"ap-southeast-1a"}]}`), nil
		}
		if len(args) >= 2 && args[0] == "ec2" && args[1] == "run-instances" {
			if slices.Contains(args, "--instance-market-options") {
				sawSpotMarket = true
			}
			az := ""
			for i := 0; i < len(args)-1; i++ {
				if args[i] == "--placement" {
					az = strings.TrimPrefix(args[i+1], "AvailabilityZone=")
				}
			}
			attemptedAZs = append(attemptedAZs, az)
			if az == "ap-southeast-1a" {
				return nil, fmt.Errorf("An error occurred (InsufficientInstanceCapacity) when calling the RunInstances operation: We currently do not have sufficient g4dn.xlarge capacity in ap-southeast-1a")
			}
			return []byte(`{"Instances":[{"InstanceId":"i-new"}]}`), nil
		}
		return nil, fmt.Errorf("unexpected aws call: %v", args)
	}

	if err := CreateInstance(context.Background(), testAWSEnv()); err != nil {
		t.Fatalf("CreateInstance failed: %v", err)
	}
	if !sawSpotMarket {
		t.Fatalf("expected --instance-market-options for Spot launch")
	}
	if len(attemptedAZs) != 2 || attemptedAZs[0] != "ap-southeast-1a" || attemptedAZs[1] != "ap-southeast-1b" {
		t.Fatalf("expected fallback from ap-southeast-1a to ap-southeast-1b, got %v", attemptedAZs)
	}
}

func TestCreateInstanceAllAZsExhaustedAndForceOnDemand(t *testing.T) {
	orig := runAWSFunc
	defer func() { runAWSFunc = orig }()

	var sawSpotFlagInOnDemand bool
	runAWSFunc = func(ctx context.Context, region string, args ...string) ([]byte, error) {
		if len(args) >= 2 && args[0] == "ec2" && args[1] == "describe-instances" {
			return []byte(`{"Reservations":[]}`), nil
		}
		if len(args) >= 2 && args[0] == "ssm" && args[1] == "get-parameter" {
			return []byte("ami-0123456789abcdef0\n"), nil
		}
		if len(args) >= 2 && args[0] == "ec2" && args[1] == "describe-instance-type-offerings" {
			return []byte(`{"InstanceTypeOfferings":[{"Location":"ap-southeast-1a"},{"Location":"ap-southeast-1b"}]}`), nil
		}
		if len(args) >= 2 && args[0] == "ec2" && args[1] == "run-instances" {
			if slices.Contains(args, "--instance-market-options") {
				return nil, fmt.Errorf("InsufficientInstanceCapacity: no spot capacity")
			}
			sawSpotFlagInOnDemand = false
			return []byte(`{"Instances":[{"InstanceId":"i-ondemand"}]}`), nil
		}
		return nil, fmt.Errorf("unexpected aws call: %v", args)
	}

	// Spot launch fails across all AZs without silently switching to On-Demand.
	err := CreateInstance(context.Background(), testAWSEnv())
	if err == nil {
		t.Fatalf("expected error when all AZs exhausted")
	}
	if !IsCapacityError(err) || !strings.Contains(err.Error(), "ap-southeast-1a") || !strings.Contains(err.Error(), "ap-southeast-1b") {
		t.Fatalf("expected exhausted AZs in error, got: %v", err)
	}

	// Explicit ForceOnDemand omits --instance-market-options and succeeds.
	if err := CreateInstanceWithOptions(context.Background(), testAWSEnv(), CreateOptions{ForceOnDemand: true}); err != nil {
		t.Fatalf("CreateInstanceWithOptions(ForceOnDemand) failed: %v", err)
	}
	if sawSpotFlagInOnDemand {
		t.Fatalf("ForceOnDemand must not pass --instance-market-options")
	}
}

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

func findArgValue(args []string, flag string) (string, bool) {
	for i := 0; i+1 < len(args); i++ {
		if args[i] == flag {
			return args[i+1], true
		}
	}
	return "", false
}

func baseAWSEnv(overrides map[string]string) *config.Env {
	vals := map[string]string{
		"AWS_REGION":         "us-east-1",
		"AWS_INSTANCE_NAME":  "cloudrig-test",
		"AWS_INSTANCE_TYPE":  "g5.xlarge",
		"AWS_DISK_GB":        "80",
		"AWS_SPOT":           "1",
		"TAILSCALE_AUTH_KEY": "tskey-auth-secret-test",
		"TAILSCALE_HOSTNAME": "cloudrig-box",
		"SUNSHINE_USER":      "gamer",
		"SUNSHINE_PASS":      "supersecret",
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

func TestCreateInstanceUserDataTempFile(t *testing.T) {
	tests := []struct {
		name           string
		overrides      map[string]string
		wantSSM        bool
		wantAMI        string
		wantScriptFunc func(t *testing.T, env *config.Env) string
		wantPrefix     string
	}{
		{
			name: "linux mode passes raw startup script via file://",
			overrides: map[string]string{
				"VM_OS_MODE": "linux",
			},
			wantSSM: true,
			wantAMI: "ami-0123456789abcdef0",
			wantScriptFunc: func(t *testing.T, env *config.Env) string {
				t.Helper()
				s, err := gcp.BuildStartupScript(env)
				if err != nil {
					t.Fatalf("BuildStartupScript: %v", err)
				}
				return s
			},
			wantPrefix: "#!/usr/bin/env bash\n",
		},
		{
			name: "windows reinstall mode passes raw reinstall script via file://",
			overrides: map[string]string{
				"VM_OS_MODE":     "windows",
				"AWS_CUSTOM_AMI": "",
			},
			wantSSM: true,
			wantAMI: "ami-0123456789abcdef0",
			wantScriptFunc: func(_ *testing.T, env *config.Env) string {
				return gcp.BuildWindowsReinstallScript(env, false)
			},
			wantPrefix: "#!/usr/bin/env bash\n",
		},
		{
			name: "custom windows AMI mode passes raw powershell script via file://",
			overrides: map[string]string{
				"VM_OS_MODE":     "windows",
				"AWS_CUSTOM_AMI": "ami-abcdef01234567890",
			},
			wantSSM: false,
			wantAMI: "ami-abcdef01234567890",
			wantScriptFunc: func(_ *testing.T, env *config.Env) string {
				return "<powershell>\n" + gcp.BuildWindowsBootScript(env) + "</powershell>\n"
			},
			wantPrefix: "<powershell>\n",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			env := baseAWSEnv(tc.overrides)
			wantScript := tc.wantScriptFunc(t, env)

			var (
				ssmCalls    int
				runCalls    int
				tmpFilePath string
				gotContent  string
				gotAMI      string
			)

			stubExecAWS(t, func(_ context.Context, region string, args ...string) ([]byte, error) {
				if region != "us-east-1" {
					t.Errorf("region = %q, want us-east-1", region)
				}
				if len(args) >= 2 && args[0] == "ec2" && args[1] == "describe-instances" {
					return []byte(`{"Reservations":[]}`), nil
				}
				if len(args) >= 2 && args[0] == "ec2" && args[1] == "describe-instance-type-offerings" {
					return []byte(`{"InstanceTypeOfferings":[]}`), nil
				}
				if len(args) >= 2 && args[0] == "ssm" && args[1] == "get-parameter" {
					ssmCalls++
					return []byte("ami-0123456789abcdef0\n"), nil
				}
				if len(args) >= 2 && args[0] == "ec2" && args[1] == "run-instances" {
					runCalls++
					gotAMI, _ = findArgValue(args, "--image-id")
					udArg, ok := findArgValue(args, "--user-data")
					if !ok {
						t.Fatalf("missing --user-data argument in %v", args)
					}
					if !strings.HasPrefix(udArg, "file://") {
						t.Fatalf("--user-data = %q, want file:// prefix", udArg)
					}
					// Ensure secrets do not appear in CLI arguments.
					joined := strings.Join(args, " ")
					if strings.Contains(joined, "tskey-auth-secret-test") || strings.Contains(joined, "supersecret") {
						t.Fatalf("secrets leaked into AWS CLI arguments: %s", joined)
					}

					tmpFilePath = strings.TrimPrefix(udArg, "file://")
					if runtime.GOOS != "windows" {
						info, err := os.Stat(tmpFilePath)
						if err != nil {
							t.Fatalf("stat temp user-data file %q: %v", tmpFilePath, err)
						}
						if perm := info.Mode().Perm(); perm != 0o600 {
							t.Fatalf("temp user-data file perm = %04o, want 0600", perm)
						}
					}
					raw, err := os.ReadFile(tmpFilePath)
					if err != nil {
						t.Fatalf("read temp user-data file %q: %v", tmpFilePath, err)
					}
					gotContent = string(raw)
					return []byte(`{"Instances":[{"InstanceId":"i-12345"}]}`), nil
				}
				t.Fatalf("unexpected runAWS call: %v", args)
				return nil, nil
			})

			if err := CreateInstance(context.Background(), env); err != nil {
				t.Fatalf("CreateInstance returned unexpected error: %v", err)
			}

			if tc.wantSSM && ssmCalls != 1 {
				t.Fatalf("ssm calls = %d, want 1", ssmCalls)
			}
			if !tc.wantSSM && ssmCalls != 0 {
				t.Fatalf("ssm calls = %d, want 0", ssmCalls)
			}
			if runCalls != 1 {
				t.Fatalf("ec2 run-instances calls = %d, want 1", runCalls)
			}
			if gotAMI != tc.wantAMI {
				t.Fatalf("--image-id = %q, want %q", gotAMI, tc.wantAMI)
			}
			if !strings.HasPrefix(gotContent, tc.wantPrefix) {
				t.Fatalf("user-data content does not start with raw prefix %q: got %q", tc.wantPrefix, gotContent[:min(40, len(gotContent))])
			}
			if gotContent != wantScript {
				t.Fatalf("user-data content mismatch (got %d bytes, want %d bytes)", len(gotContent), len(wantScript))
			}
			if len(gotContent) > maxUserDataBytes {
				t.Fatalf("user-data content is %d bytes, exceeds max %d", len(gotContent), maxUserDataBytes)
			}

			if _, err := os.Stat(tmpFilePath); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("expected temp file %q to be removed after CreateInstance, stat err = %v", tmpFilePath, err)
			}
		})
	}
}

func TestCreateInstanceRejectsOversizedUserData(t *testing.T) {
	env := baseAWSEnv(map[string]string{
		"VM_OS_MODE":         "windows",
		"AWS_CUSTOM_AMI":     "ami-abcdef01234567890",
		"TAILSCALE_AUTH_KEY": strings.Repeat("a", maxUserDataBytes+1),
	})

	runCalled := false
	stubExecAWS(t, func(_ context.Context, _ string, _ ...string) ([]byte, error) {
		runCalled = true
		return nil, nil
	})

	err := CreateInstance(context.Background(), env)
	if err == nil {
		t.Fatalf("expected error for oversized user-data, got nil")
	}
	if !strings.Contains(err.Error(), "16384") {
		t.Fatalf("expected error to mention 16384-byte limit, got: %v", err)
	}
	if runCalled {
		t.Fatalf("runAWS should not be called when user-data exceeds limit")
	}
}

func TestCreateInstanceRemovesTempFileOnRunAWSError(t *testing.T) {
	env := baseAWSEnv(map[string]string{
		"VM_OS_MODE":     "windows",
		"AWS_CUSTOM_AMI": "ami-abcdef01234567890",
	})

	var tmpFilePath string
	stubExecAWS(t, func(_ context.Context, _ string, args ...string) ([]byte, error) {
		if len(args) >= 2 && args[0] == "ec2" && args[1] == "describe-instances" {
			return []byte(`{"Reservations":[]}`), nil
		}
		if len(args) >= 2 && args[0] == "ec2" && args[1] == "describe-instance-type-offerings" {
			return []byte(`{"InstanceTypeOfferings":[]}`), nil
		}
		udArg, ok := findArgValue(args, "--user-data")
		if !ok {
			t.Fatalf("missing --user-data argument")
		}
		tmpFilePath = strings.TrimPrefix(udArg, "file://")
		if _, err := os.Stat(tmpFilePath); err != nil {
			t.Fatalf("expected temp file to exist during runAWS, err = %v", err)
		}
		return nil, errors.New("simulated aws failure")
	})

	err := CreateInstance(context.Background(), env)
	if err == nil || !strings.Contains(err.Error(), "simulated aws failure") {
		t.Fatalf("expected simulated aws failure, got: %v", err)
	}
	if _, err := os.Stat(tmpFilePath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected temp file %q to be removed on error, stat err = %v", tmpFilePath, err)
	}
}

func TestRedactAWSArgs(t *testing.T) {
	orig := []string{
		"ec2", "run-instances",
		"--image-id", "ami-123",
		"--user-data", "file:///tmp/secret-userdata",
		"--tag-specifications", "ResourceType=instance",
	}
	got := redactAWSArgs(orig)
	if got[5] != "<redacted>" {
		t.Fatalf("expected --user-data value to be redacted, got %q", got[5])
	}
	if orig[5] != "file:///tmp/secret-userdata" {
		t.Fatalf("redactAWSArgs mutated original slice: %v", orig)
	}
	if got[3] != "ami-123" || got[7] != "ResourceType=instance" {
		t.Fatalf("unexpected modification to non-user-data args: %v", got)
	}

	inline := []string{"ec2", "run-instances", "--user-data=secret-inline-payload"}
	gotInline := redactAWSArgs(inline)
	if gotInline[2] != "--user-data=<redacted>" {
		t.Fatalf("expected inline --user-data= value to be redacted, got %q", gotInline[2])
	}
	if inline[2] != "--user-data=secret-inline-payload" {
		t.Fatalf("redactAWSArgs mutated original inline slice: %v", inline)
	}
}
