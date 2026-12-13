package aws

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/skyzea1/cloudrig-slint/internal/config"
	"github.com/skyzea1/cloudrig-slint/internal/gcp"
)

func stubExecAWS(t *testing.T, fn func(ctx context.Context, region string, args ...string) ([]byte, error)) {
	t.Helper()
	orig := runAWSFunc
	runAWSFunc = fn
	t.Cleanup(func() {
		runAWSFunc = orig
	})
}

type awsCall struct {
	region string
	args   []string
}

func stubAWS(t *testing.T, fn func(ctx context.Context, region string, args ...string) ([]byte, error)) {
	t.Helper()
	stubExecAWS(t, fn)

	origTimeout := volumeDetachTimeout
	origPoll := volumeDetachPollInterval

	volumeDetachTimeout = 40 * time.Millisecond
	volumeDetachPollInterval = 5 * time.Millisecond

	terminatedVolumesMu.Lock()
	terminatedVolumes = map[string][]string{}
	terminatedVolumesMu.Unlock()

	t.Cleanup(func() {
		volumeDetachTimeout = origTimeout
		volumeDetachPollInterval = origPoll
		terminatedVolumesMu.Lock()
		terminatedVolumes = map[string][]string{}
		terminatedVolumesMu.Unlock()
	})
}

func testAWSEnv(overrides map[string]string) *config.Env {
	vals := map[string]string{
		"AWS_REGION":        "ap-southeast-1",
		"AWS_INSTANCE_NAME": "cloudrig-box",
		"AWS_INSTANCE_TYPE": "g4dn.xlarge",
		"AWS_DISK_GB":       "80",
		"AWS_DISK_TYPE":     "gp3",
		"AWS_SPOT":          "1",
		"VM_OS_MODE":        "windows",
		"AWS_CUSTOM_AMI":    "ami-0123456789abcdef0",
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

func tagSpecsFromArgs(t *testing.T, args []string) []tagSpecification {
	t.Helper()
	raw, ok := findArgValue(args, "--tag-specifications")
	if !ok {
		t.Fatalf("missing --tag-specifications in args: %v", args)
	}
	var specs []tagSpecification
	if err := json.Unmarshal([]byte(raw), &specs); err != nil {
		t.Fatalf("unmarshal --tag-specifications %q: %v", raw, err)
	}
	return specs
}

func assertTagSpecsEqual(t *testing.T, got, want []tagSpecification) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("tag specifications length mismatch:\ngot:  %+v\nwant: %+v", got, want)
	}
	for i := range want {
		if got[i].ResourceType != want[i].ResourceType || !slices.Equal(got[i].Tags, want[i].Tags) {
			t.Fatalf("tag specification[%d] mismatch:\ngot:  %+v\nwant: %+v", i, got[i], want[i])
		}
	}
}

func TestCreateInstanceTagSpecificationsSpot(t *testing.T) {
	var calls []awsCall
	stubAWS(t, func(ctx context.Context, region string, args ...string) ([]byte, error) {
		calls = append(calls, awsCall{region: region, args: slices.Clone(args)})
		return []byte(`{}`), nil
	})

	env := testAWSEnv(map[string]string{"AWS_SPOT": "1"})
	if err := CreateInstance(context.Background(), env); err != nil {
		t.Fatalf("CreateInstance() error: %v", err)
	}
	if len(calls) != 1 {
		t.Fatalf("expected 1 AWS call, got %d", len(calls))
	}
	args := calls[0].args
	if len(args) < 2 || args[0] != "ec2" || args[1] != "run-instances" {
		t.Fatalf("expected ec2 run-instances, got %v", args)
	}

	wantTags := []ec2Tag{
		{Key: "Name", Value: "cloudrig-box"},
		{Key: "ManagedBy", Value: "cloudrig-slint"},
	}
	wantSpecs := []tagSpecification{
		{ResourceType: "instance", Tags: wantTags},
		{ResourceType: "volume", Tags: wantTags},
		{ResourceType: "spot-instances-request", Tags: wantTags},
	}
	gotSpecs := tagSpecsFromArgs(t, args)
	assertTagSpecsEqual(t, gotSpecs, wantSpecs)

	marketIdx := slices.Index(args, "--instance-market-options")
	if marketIdx < 0 || marketIdx+1 >= len(args) {
		t.Fatalf("expected --instance-market-options in args: %v", args)
	}
	marketOpts := args[marketIdx+1]
	if !strings.Contains(marketOpts, `"SpotInstanceType":"persistent"`) || !strings.Contains(marketOpts, `"InstanceInterruptionBehavior":"stop"`) {
		t.Fatalf("expected persistent spot with stop interruption behavior, got %s", marketOpts)
	}
}

func TestCreateInstanceTagSpecificationsOnDemand(t *testing.T) {
	var calls []awsCall
	stubAWS(t, func(ctx context.Context, region string, args ...string) ([]byte, error) {
		calls = append(calls, awsCall{region: region, args: slices.Clone(args)})
		return []byte(`{}`), nil
	})

	env := testAWSEnv(map[string]string{"AWS_SPOT": "0"})
	if err := CreateInstance(context.Background(), env); err != nil {
		t.Fatalf("CreateInstance() error: %v", err)
	}
	if len(calls) != 1 {
		t.Fatalf("expected 1 AWS call, got %d", len(calls))
	}
	args := calls[0].args

	wantTags := []ec2Tag{
		{Key: "Name", Value: "cloudrig-box"},
		{Key: "ManagedBy", Value: "cloudrig-slint"},
	}
	wantSpecs := []tagSpecification{
		{ResourceType: "instance", Tags: wantTags},
		{ResourceType: "volume", Tags: wantTags},
	}
	gotSpecs := tagSpecsFromArgs(t, args)
	assertTagSpecsEqual(t, gotSpecs, wantSpecs)
	if slices.Contains(args, "--instance-market-options") {
		t.Fatalf("did not expect --instance-market-options for On-Demand instance: %v", args)
	}
}

func TestGetStatusDecodesSpotRequestAndVolumes(t *testing.T) {
	stubAWS(t, func(ctx context.Context, region string, args ...string) ([]byte, error) {
		return []byte(`{
			"Reservations": [{
				"Instances": [{
					"InstanceId": "i-0abc123",
					"InstanceType": "g4dn.xlarge",
					"PublicIpAddress": "203.0.113.10",
					"InstanceLifecycle": "spot",
					"SpotInstanceRequestId": "sir-98765432",
					"State": {"Name": "running"},
					"BlockDeviceMappings": [
						{"DeviceName": "/dev/sda1", "Ebs": {"VolumeId": "vol-11111111"}},
						{"DeviceName": "/dev/sdb", "Ebs": {"VolumeId": "vol-22222222"}},
						{"DeviceName": "/dev/sdc", "Ebs": {"VolumeId": "vol-11111111"}}
					]
				}]
			}]
		}`), nil
	})

	st, err := GetStatus(context.Background(), testAWSEnv(nil))
	if err != nil {
		t.Fatalf("GetStatus() error: %v", err)
	}
	if !st.Exists || st.InstanceID != "i-0abc123" || !st.Spot {
		t.Fatalf("unexpected status: %+v", st)
	}
	if st.SpotInstanceRequestID != "sir-98765432" {
		t.Fatalf("SpotInstanceRequestID = %q, want sir-98765432", st.SpotInstanceRequestID)
	}
	wantVols := []string{"vol-11111111", "vol-22222222"}
	if !slices.Equal(st.VolumeIDs, wantVols) {
		t.Fatalf("VolumeIDs = %v, want %v", st.VolumeIDs, wantVols)
	}
}

func TestDeleteInstanceSpotCancelsBeforeTerminate(t *testing.T) {
	var order []string
	stubAWS(t, func(ctx context.Context, region string, args ...string) ([]byte, error) {
		if len(args) >= 2 {
			order = append(order, args[0]+" "+args[1])
		}
		switch {
		case len(args) >= 2 && args[1] == "describe-instances":
			return []byte(`{
				"Reservations": [{
					"Instances": [{
						"InstanceId": "i-spot001",
						"InstanceLifecycle": "spot",
						"SpotInstanceRequestId": "sir-spot001",
						"State": {"Name": "running"},
						"BlockDeviceMappings": [{"Ebs": {"VolumeId": "vol-root001"}}]
					}]
				}]
			}`), nil
		case len(args) >= 2 && args[1] == "cancel-spot-instance-requests":
			if !slices.Contains(args, "sir-spot001") {
				t.Fatalf("expected sir-spot001 in cancel args, got %v", args)
			}
			return []byte(`{}`), nil
		case len(args) >= 2 && args[1] == "terminate-instances":
			if !slices.Contains(args, "i-spot001") {
				t.Fatalf("expected i-spot001 in terminate args, got %v", args)
			}
			return []byte(`{}`), nil
		default:
			t.Fatalf("unexpected AWS command: %v", args)
			return nil, nil
		}
	})

	if err := DeleteInstance(context.Background(), testAWSEnv(nil)); err != nil {
		t.Fatalf("DeleteInstance() error: %v", err)
	}
	wantOrder := []string{
		"ec2 describe-instances",
		"ec2 cancel-spot-instance-requests",
		"ec2 terminate-instances",
	}
	if !slices.Equal(order, wantOrder) {
		t.Fatalf("command order mismatch:\ngot:  %v\nwant: %v", order, wantOrder)
	}
}

func TestDeleteInstanceSpotCancelFailureSkipsTerminate(t *testing.T) {
	var calledTerminate bool
	stubAWS(t, func(ctx context.Context, region string, args ...string) ([]byte, error) {
		switch {
		case len(args) >= 2 && args[1] == "describe-instances":
			return []byte(`{
				"Reservations": [{
					"Instances": [{
						"InstanceId": "i-spot002",
						"InstanceLifecycle": "spot",
						"SpotInstanceRequestId": "sir-spot002",
						"State": {"Name": "running"}
					}]
				}]
			}`), nil
		case len(args) >= 2 && args[1] == "cancel-spot-instance-requests":
			return nil, errors.New("AccessDenied: cannot cancel spot request")
		case len(args) >= 2 && args[1] == "terminate-instances":
			calledTerminate = true
			return []byte(`{}`), nil
		default:
			t.Fatalf("unexpected AWS command: %v", args)
			return nil, nil
		}
	})

	err := DeleteInstance(context.Background(), testAWSEnv(nil))
	if err == nil {
		t.Fatal("expected error when cancel-spot-instance-requests fails, got nil")
	}
	if !strings.Contains(err.Error(), "sir-spot002") {
		t.Fatalf("expected error to mention spot request ID, got: %v", err)
	}
	if calledTerminate {
		t.Fatal("terminate-instances must not be called when cancel-spot-instance-requests fails")
	}
}

func TestDeleteInstanceOnDemandSkipsSpotCancel(t *testing.T) {
	var order []string
	stubAWS(t, func(ctx context.Context, region string, args ...string) ([]byte, error) {
		if len(args) >= 2 {
			order = append(order, args[0]+" "+args[1])
		}
		switch {
		case len(args) >= 2 && args[1] == "describe-instances":
			return []byte(`{
				"Reservations": [{
					"Instances": [{
						"InstanceId": "i-ondemand001",
						"State": {"Name": "stopped"}
					}]
				}]
			}`), nil
		case len(args) >= 2 && args[1] == "terminate-instances":
			return []byte(`{}`), nil
		default:
			t.Fatalf("unexpected AWS command: %v", args)
			return nil, nil
		}
	})

	if err := DeleteInstance(context.Background(), testAWSEnv(map[string]string{"AWS_SPOT": "0"})); err != nil {
		t.Fatalf("DeleteInstance() error: %v", err)
	}
	wantOrder := []string{
		"ec2 describe-instances",
		"ec2 terminate-instances",
	}
	if !slices.Equal(order, wantOrder) {
		t.Fatalf("command order mismatch:\ngot:  %v\nwant: %v", order, wantOrder)
	}
}

func TestDeleteRelatedVolumesLegacyAndTagged(t *testing.T) {
	legacyPolls := 0
	var deletedIDs []string

	stubAWS(t, func(ctx context.Context, region string, args ...string) ([]byte, error) {
		switch {
		case len(args) >= 2 && args[1] == "describe-instances":
			return []byte(`{
				"Reservations": [{
					"Instances": [{
						"InstanceId": "i-legacy001",
						"InstanceLifecycle": "spot",
						"SpotInstanceRequestId": "sir-legacy001",
						"State": {"Name": "running"},
						"BlockDeviceMappings": [
							{"Ebs": {"VolumeId": "vol-legacy-untagged"}},
							{"Ebs": {"VolumeId": "vol-auto-deleted"}},
							{"Ebs": {"VolumeId": "vol-tagged-shared"}}
						]
					}]
				}]
			}`), nil
		case len(args) >= 2 && args[1] == "cancel-spot-instance-requests":
			return []byte(`{}`), nil
		case len(args) >= 2 && args[1] == "terminate-instances":
			return []byte(`{}`), nil
		case len(args) >= 2 && args[1] == "describe-volumes" && slices.Contains(args, "--volume-ids"):
			volID := args[slices.Index(args, "--volume-ids")+1]
			switch volID {
			case "vol-legacy-untagged":
				legacyPolls++
				if legacyPolls == 1 {
					return []byte(`{"Volumes":[{"VolumeId":"vol-legacy-untagged","State":"in-use"}]}`), nil
				}
				return []byte(`{"Volumes":[{"VolumeId":"vol-legacy-untagged","State":"available"}]}`), nil
			case "vol-auto-deleted":
				return nil, errors.New("An error occurred (InvalidVolume.NotFound) when calling the DescribeVolumes operation")
			case "vol-tagged-shared":
				return []byte(`{"Volumes":[{"VolumeId":"vol-tagged-shared","State":"available"}]}`), nil
			default:
				t.Fatalf("unexpected volume poll: %s", volID)
				return nil, nil
			}
		case len(args) >= 2 && args[1] == "describe-volumes" && slices.Contains(args, "--filters"):
			if !slices.Contains(args, "Name=tag:ManagedBy,Values=cloudrig-slint") {
				t.Fatalf("expected ManagedBy=cloudrig-slint filter, got %v", args)
			}
			return []byte(`{"Volumes":[{"VolumeId":"vol-tagged-shared"},{"VolumeId":"vol-tagged-orphan"}]}`), nil
		case len(args) >= 2 && args[1] == "delete-volume":
			volID := args[slices.Index(args, "--volume-id")+1]
			deletedIDs = append(deletedIDs, volID)
			return []byte(`{}`), nil
		default:
			t.Fatalf("unexpected AWS command: %v", args)
			return nil, nil
		}
	})

	env := testAWSEnv(nil)
	if err := DeleteInstance(context.Background(), env); err != nil {
		t.Fatalf("DeleteInstance() error: %v", err)
	}
	n, err := DeleteRelatedVolumes(context.Background(), env)
	if err != nil {
		t.Fatalf("DeleteRelatedVolumes() error: %v", err)
	}
	if n != 3 {
		t.Fatalf("deleted count = %d, want 3", n)
	}
	wantDeleted := []string{"vol-tagged-shared", "vol-legacy-untagged", "vol-tagged-orphan"}
	if !slices.Equal(deletedIDs, wantDeleted) {
		t.Fatalf("deleted volume IDs = %v, want %v", deletedIDs, wantDeleted)
	}
	if legacyPolls < 2 {
		t.Fatalf("expected legacy volume to be polled until detached, got %d polls", legacyPolls)
	}
}

func TestDeleteRelatedVolumesDetachTimeoutAndDeleteError(t *testing.T) {
	stubAWS(t, func(ctx context.Context, region string, args ...string) ([]byte, error) {
		switch {
		case len(args) >= 2 && args[1] == "describe-volumes" && slices.Contains(args, "--volume-ids"):
			return []byte(`{"Volumes":[{"VolumeId":"vol-stuck","State":"in-use"}]}`), nil
		case len(args) >= 2 && args[1] == "describe-volumes" && slices.Contains(args, "--filters"):
			return []byte(`{"Volumes":[{"VolumeId":"vol-ok"},{"VolumeId":"vol-fail"}]}`), nil
		case len(args) >= 2 && args[1] == "delete-volume":
			volID := args[slices.Index(args, "--volume-id")+1]
			if volID == "vol-fail" {
				return nil, errors.New("UnauthorizedOperation")
			}
			return []byte(`{}`), nil
		default:
			t.Fatalf("unexpected AWS command: %v", args)
			return nil, nil
		}
	})

	n, err := DeleteRelatedVolumes(context.Background(), testAWSEnv(nil), "vol-stuck")
	if n != 1 {
		t.Fatalf("deleted count = %d, want 1", n)
	}
	if err == nil {
		t.Fatal("expected error for detach timeout and delete-volume failure, got nil")
	}
	if !strings.Contains(err.Error(), "vol-stuck") {
		t.Fatalf("expected timeout error mentioning vol-stuck, got: %v", err)
	}
	if !strings.Contains(err.Error(), "vol-fail") {
		t.Fatalf("expected delete error mentioning vol-fail, got: %v", err)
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
			return []byte(`{"Reservations":[{"Instances":[{"InstanceId":"i-123","State":{"Name":"stopped"}}]}]}`), nil
		}
		if len(args) >= 2 && args[1] == "describe-volumes" {
			return []byte(`{"Volumes":[{"VolumeId":"vol-1"},{"VolumeId":"vol-2"}]}`), nil
		}
		return []byte(`{}`), nil
	})

	if err := StopInstanceByID(context.Background(), "ap-southeast-1", "i-123"); err != nil {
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
			wantAMI: "ami-ubuntu2204",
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
			wantAMI: "ami-ubuntu2204",
			wantScriptFunc: func(_ *testing.T, env *config.Env) string {
				return gcp.BuildWindowsReinstallScript(env, false)
			},
			wantPrefix: "#!/usr/bin/env bash\n",
		},
		{
			name: "custom windows AMI mode passes raw powershell script via file://",
			overrides: map[string]string{
				"VM_OS_MODE":     "windows",
				"AWS_CUSTOM_AMI": "ami-customwin11",
			},
			wantSSM: false,
			wantAMI: "ami-customwin11",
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
				if len(args) >= 2 && args[0] == "ssm" && args[1] == "get-parameter" {
					ssmCalls++
					return []byte("ami-ubuntu2204\n"), nil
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
		"AWS_CUSTOM_AMI":     "ami-customwin11",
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
		"AWS_CUSTOM_AMI": "ami-customwin11",
	})

	var tmpFilePath string
	stubExecAWS(t, func(_ context.Context, _ string, args ...string) ([]byte, error) {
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
