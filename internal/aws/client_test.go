package aws

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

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

func makeDescribeResponse(instanceID, state, publicIP string) []byte {
	payload := map[string]any{
		"Reservations": []map[string]any{
			{
				"Instances": []map[string]any{
					{
						"InstanceId":        instanceID,
						"InstanceType":      "g4dn.xlarge",
						"PublicIpAddress":   publicIP,
						"InstanceLifecycle": "spot",
						"State":             map[string]any{"Name": state},
					},
				},
			},
		},
	}
	b, _ := json.Marshal(payload)
	return b
}

func testAWSEnv() *config.Env {
	return &config.Env{
		Values: map[string]string{
			"AWS_REGION":        "ap-southeast-1",
			"AWS_INSTANCE_NAME": "cloudrig-gpu",
		},
	}
}

func TestStartInstanceWaitsUntilRunning(t *testing.T) {
	origInterval := startWaitInterval
	origTimeout := startWaitTimeout
	t.Cleanup(func() {
		startWaitInterval = origInterval
		startWaitTimeout = origTimeout
	})

	startWaitInterval = 5 * time.Millisecond
	startWaitTimeout = time.Second

	describeCalls := 0
	startCalls := 0
	states := []string{"stopped", "pending", "pending", "running"}

	stubExecAWS(t, func(ctx context.Context, region string, args ...string) ([]byte, error) {
		if len(args) >= 2 && args[0] == "ec2" && args[1] == "start-instances" {
			startCalls++
			return []byte(`{}`), nil
		}
		if len(args) >= 2 && args[0] == "ec2" && args[1] == "describe-instances" {
			idx := describeCalls
			if idx >= len(states) {
				idx = len(states) - 1
			}
			describeCalls++
			ip := ""
			if states[idx] == "running" {
				ip = "54.169.10.20"
			}
			return makeDescribeResponse("i-0123456789abcdef0", states[idx], ip), nil
		}
		return nil, errors.New("unexpected aws command")
	})

	if err := StartInstance(context.Background(), testAWSEnv()); err != nil {
		t.Fatalf("StartInstance returned unexpected error: %v", err)
	}
	if startCalls != 1 {
		t.Fatalf("expected 1 start-instances call, got %d", startCalls)
	}
	if describeCalls != len(states) {
		t.Fatalf("expected %d describe-instances calls, got %d", len(states), describeCalls)
	}
}

func TestStartInstanceRespectsContextCancel(t *testing.T) {
	origInterval := startWaitInterval
	origTimeout := startWaitTimeout
	t.Cleanup(func() {
		startWaitInterval = origInterval
		startWaitTimeout = origTimeout
	})

	startWaitInterval = 50 * time.Millisecond
	startWaitTimeout = 5 * time.Second

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	describeCalls := 0
	stubExecAWS(t, func(callCtx context.Context, region string, args ...string) ([]byte, error) {
		if len(args) >= 2 && args[0] == "ec2" && args[1] == "start-instances" {
			return []byte(`{}`), nil
		}
		if len(args) >= 2 && args[0] == "ec2" && args[1] == "describe-instances" {
			describeCalls++
			if describeCalls == 2 {
				cancel()
			}
			return makeDescribeResponse("i-0123456789abcdef0", "pending", ""), nil
		}
		return nil, errors.New("unexpected aws command")
	})

	err := StartInstance(ctx, testAWSEnv())
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
}

func TestStartInstanceTimesOutIfNeverRunning(t *testing.T) {
	origInterval := startWaitInterval
	origTimeout := startWaitTimeout
	t.Cleanup(func() {
		startWaitInterval = origInterval
		startWaitTimeout = origTimeout
	})

	startWaitInterval = 5 * time.Millisecond
	startWaitTimeout = 30 * time.Millisecond

	stubExecAWS(t, func(callCtx context.Context, region string, args ...string) ([]byte, error) {
		if len(args) >= 2 && args[0] == "ec2" && args[1] == "start-instances" {
			return []byte(`{}`), nil
		}
		if len(args) >= 2 && args[0] == "ec2" && args[1] == "describe-instances" {
			return makeDescribeResponse("i-0123456789abcdef0", "pending", ""), nil
		}
		return nil, errors.New("unexpected aws command")
	})

	err := StartInstance(context.Background(), testAWSEnv())
	if err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("expected timeout error, got %v", err)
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
	started := false
	stubExecAWS(t, func(_ context.Context, _ string, args ...string) ([]byte, error) {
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
