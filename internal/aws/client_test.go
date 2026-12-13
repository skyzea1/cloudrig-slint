package aws

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/skyzea1/cloudrig-slint/internal/config"
)

func stubAWS(t *testing.T, fn func(ctx context.Context, region string, args ...string) ([]byte, error)) {
	t.Helper()
	origFn := runAWSFunc
	origStartPoll := startPollDelay
	origTimeout := volumeDetachTimeout
	origPoll := volumeDetachPollInterval

	runAWSFunc = fn
	startPollDelay = 5 * time.Millisecond
	volumeDetachTimeout = 40 * time.Millisecond
	volumeDetachPollInterval = 5 * time.Millisecond

	terminatedVolumesMu.Lock()
	terminatedVolumes = map[string][]string{}
	terminatedVolumesMu.Unlock()

	t.Cleanup(func() {
		runAWSFunc = origFn
		startPollDelay = origStartPoll
		volumeDetachTimeout = origTimeout
		volumeDetachPollInterval = origPoll
		terminatedVolumesMu.Lock()
		terminatedVolumes = map[string][]string{}
		terminatedVolumesMu.Unlock()
	})
}

func stubExecAWS(t *testing.T, fn func(ctx context.Context, region string, args ...string) ([]byte, error)) {
	t.Helper()
	stubAWS(t, fn)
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

func TestParseDescribeInstancesStatusUsesNameTag(t *testing.T) {
	raw := []byte(`{
		"Reservations": [{
			"Instances": [{
				"InstanceId": "i-0abc123def456",
				"InstanceType": "g4dn.xlarge",
				"PublicIpAddress": "54.169.10.20",
				"InstanceLifecycle": "spot",
				"SpotInstanceRequestId": "sir-98765432",
				"State": {"Name": "running"},
				"Tags": [
					{"Key": "ManagedBy", "Value": "cloudrig-slint"},
					{"Key": "Name", "Value": "cloudrig-secondary"}
				],
				"BlockDeviceMappings": [
					{"Ebs": {"VolumeId": "vol-11111111"}},
					{"Ebs": {"VolumeId": "vol-22222222"}},
					{"Ebs": {"VolumeId": "vol-11111111"}}
				]
			}]
		}]
	}`)

	st, err := parseDescribeInstancesStatus(raw, "i-0abc123def456", "ap-southeast-1")
	if err != nil {
		t.Fatalf("parseDescribeInstancesStatus error: %v", err)
	}
	if !st.Exists {
		t.Fatalf("expected Exists=true")
	}
	if st.InstanceID != "i-0abc123def456" {
		t.Fatalf("InstanceID = %q, want i-0abc123def456", st.InstanceID)
	}
	if st.SpotInstanceRequestID != "sir-98765432" {
		t.Fatalf("SpotInstanceRequestID = %q, want sir-98765432", st.SpotInstanceRequestID)
	}
	if !slices.Equal(st.VolumeIDs, []string{"vol-11111111", "vol-22222222"}) {
		t.Fatalf("VolumeIDs = %v, want [vol-11111111 vol-22222222]", st.VolumeIDs)
	}
	if st.Name != "cloudrig-secondary" {
		t.Fatalf("Name = %q, want cloudrig-secondary", st.Name)
	}
	if st.Status != "RUNNING" {
		t.Fatalf("Status = %q, want RUNNING", st.Status)
	}
	if !st.Spot {
		t.Fatalf("expected Spot=true")
	}
}

func TestParseDescribeInstancesStatusEmptyReturnsNotFound(t *testing.T) {
	raw := []byte(`{"Reservations": []}`)
	st, err := parseDescribeInstancesStatus(raw, "i-missing", "ap-southeast-1")
	if err != nil {
		t.Fatalf("parseDescribeInstancesStatus error: %v", err)
	}
	if st.Exists {
		t.Fatalf("expected Exists=false")
	}
	if st.Status != "NOT_FOUND" {
		t.Fatalf("Status = %q, want NOT_FOUND", st.Status)
	}
	if st.Name != "i-missing" {
		t.Fatalf("Name = %q, want i-missing", st.Name)
	}
}

func TestStartInstanceByIDWaitsUntilRunning(t *testing.T) {
	polls := 0
	var order []string
	stubAWS(t, func(ctx context.Context, region string, args ...string) ([]byte, error) {
		if len(args) >= 2 {
			order = append(order, args[0]+" "+args[1])
		}
		switch {
		case len(args) >= 2 && args[1] == "start-instances":
			if !slices.Contains(args, "i-start001") {
				t.Fatalf("expected i-start001 in start-instances args, got %v", args)
			}
			return []byte(`{}`), nil
		case len(args) >= 2 && args[1] == "describe-instances":
			polls++
			if polls < 2 {
				return []byte(`{"Reservations":[{"Instances":[{"InstanceId":"i-start001","State":{"Name":"pending"}}]}]}`), nil
			}
			return []byte(`{"Reservations":[{"Instances":[{"InstanceId":"i-start001","PublicIpAddress":"54.169.42.18","State":{"Name":"running"}}]}]}`), nil
		default:
			t.Fatalf("unexpected AWS command: %v", args)
			return nil, nil
		}
	})

	if err := StartInstanceByID(context.Background(), "ap-southeast-1", "i-start001"); err != nil {
		t.Fatalf("StartInstanceByID() error: %v", err)
	}
	if polls != 2 {
		t.Fatalf("expected 2 describe-instances polls, got %d", polls)
	}
	wantOrder := []string{
		"ec2 start-instances",
		"ec2 describe-instances",
		"ec2 describe-instances",
	}
	if !slices.Equal(order, wantOrder) {
		t.Fatalf("command order = %v, want %v", order, wantOrder)
	}
}

func TestDeleteInstanceByIDSpotCancelsBeforeTerminateAndTracksVolumes(t *testing.T) {
	var order []string
	var deletedVols []string
	stubAWS(t, func(ctx context.Context, region string, args ...string) ([]byte, error) {
		if len(args) >= 2 {
			order = append(order, args[0]+" "+args[1])
		}
		switch {
		case len(args) >= 2 && args[1] == "describe-instances":
			return []byte(`{
				"Reservations": [{
					"Instances": [{
						"InstanceId": "i-spotbyid",
						"InstanceLifecycle": "spot",
						"SpotInstanceRequestId": "sir-spotbyid",
						"State": {"Name": "running"},
						"BlockDeviceMappings": [{"Ebs": {"VolumeId": "vol-attached-1"}}]
					}]
				}]
			}`), nil
		case len(args) >= 2 && args[1] == "cancel-spot-instance-requests":
			if !slices.Contains(args, "sir-spotbyid") {
				t.Fatalf("expected sir-spotbyid in cancel args, got %v", args)
			}
			return []byte(`{}`), nil
		case len(args) >= 2 && args[1] == "terminate-instances":
			if !slices.Contains(args, "i-spotbyid") {
				t.Fatalf("expected i-spotbyid in terminate args, got %v", args)
			}
			return []byte(`{}`), nil
		case len(args) >= 2 && args[1] == "describe-volumes" && slices.Contains(args, "--volume-ids"):
			return []byte(`{"Volumes":[{"VolumeId":"vol-attached-1","State":"available"}]}`), nil
		case len(args) >= 2 && args[1] == "describe-volumes" && slices.Contains(args, "--filters"):
			return []byte(`{"Volumes":[]}`), nil
		case len(args) >= 2 && args[1] == "delete-volume":
			deletedVols = append(deletedVols, args[slices.Index(args, "--volume-id")+1])
			return []byte(`{}`), nil
		default:
			t.Fatalf("unexpected AWS command: %v", args)
			return nil, nil
		}
	})

	if err := DeleteInstanceByID(context.Background(), "ap-southeast-1", "i-spotbyid"); err != nil {
		t.Fatalf("DeleteInstanceByID() error: %v", err)
	}
	wantOrder := []string{
		"ec2 describe-instances",
		"ec2 cancel-spot-instance-requests",
		"ec2 terminate-instances",
	}
	if !slices.Equal(order, wantOrder) {
		t.Fatalf("command order = %v, want %v", order, wantOrder)
	}

	n, err := DeleteRelatedVolumes(context.Background(), testAWSEnv(nil))
	if err != nil {
		t.Fatalf("DeleteRelatedVolumes() error: %v", err)
	}
	if n != 1 || !slices.Equal(deletedVols, []string{"vol-attached-1"}) {
		t.Fatalf("deleted = %d (%v), want 1 ([vol-attached-1])", n, deletedVols)
	}
}

func TestDeleteInstanceByIDSpotCancelFailureSkipsTerminate(t *testing.T) {
	calledTerminate := false
	stubAWS(t, func(ctx context.Context, region string, args ...string) ([]byte, error) {
		switch {
		case len(args) >= 2 && args[1] == "describe-instances":
			return []byte(`{
				"Reservations": [{
					"Instances": [{
						"InstanceId": "i-spotfail",
						"InstanceLifecycle": "spot",
						"SpotInstanceRequestId": "sir-spotfail",
						"State": {"Name": "running"}
					}]
				}]
			}`), nil
		case len(args) >= 2 && args[1] == "cancel-spot-instance-requests":
			return nil, errors.New("AccessDenied")
		case len(args) >= 2 && args[1] == "terminate-instances":
			calledTerminate = true
			return []byte(`{}`), nil
		default:
			t.Fatalf("unexpected AWS command: %v", args)
			return nil, nil
		}
	})

	err := DeleteInstanceByID(context.Background(), "ap-southeast-1", "i-spotfail")
	if err == nil || !strings.Contains(err.Error(), "sir-spotfail") {
		t.Fatalf("expected cancel error mentioning sir-spotfail, got: %v", err)
	}
	if calledTerminate {
		t.Fatal("terminate-instances must not be called when cancel-spot-instance-requests fails")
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
		stubAWS(t, func(_ context.Context, region string, args ...string) ([]byte, error) {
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
		stubAWS(t, func(_ context.Context, _ string, _ ...string) ([]byte, error) {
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
		stubAWS(t, func(_ context.Context, _ string, _ ...string) ([]byte, error) {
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
	started := false
	stubAWS(t, func(_ context.Context, _ string, args ...string) ([]byte, error) {
		calls = append(calls, strings.Join(args, " "))
		if len(args) >= 2 && args[1] == "start-instances" {
			started = true
			return []byte(`{}`), nil
		}
		if len(args) >= 2 && args[1] == "describe-instances" {
			state := "stopped"
			if started {
				state = "running"
			}
			return []byte(`{"Reservations":[{"Instances":[{"InstanceId":"i-123","State":{"Name":"` + state + `"}}]}]}`), nil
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
