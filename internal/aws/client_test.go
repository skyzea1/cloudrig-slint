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

func mockDescribePayload(instanceID, state, publicIP string) []byte {
	payload := map[string]any{
		"Reservations": []any{
			map[string]any{
				"Instances": []any{
					map[string]any{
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

func testAWSEnv(t *testing.T) *config.Env {
	t.Helper()
	env := config.Load(t.TempDir() + "/.env")
	_ = env.Set("AWS_REGION", "ap-southeast-1")
	_ = env.Set("AWS_INSTANCE_NAME", "cloudrig-box")
	return env
}

func TestStartInstanceWaitsForRunning(t *testing.T) {
	origRunner := runAWSFunc
	origDelay := startPollDelay
	t.Cleanup(func() {
		runAWSFunc = origRunner
		startPollDelay = origDelay
	})
	startPollDelay = 5 * time.Millisecond

	states := []struct {
		state string
		ip    string
	}{
		{"stopped", ""},
		{"pending", ""},
		{"pending", ""},
		{"running", "54.169.42.18"},
	}
	describeCalls := 0
	startCalls := 0

	runAWSFunc = func(ctx context.Context, region string, args ...string) ([]byte, error) {
		if len(args) >= 2 && args[1] == "start-instances" {
			startCalls++
			return []byte(`{}`), nil
		}
		if len(args) >= 2 && args[1] == "describe-instances" {
			idx := describeCalls
			if idx >= len(states) {
				idx = len(states) - 1
			}
			describeCalls++
			return mockDescribePayload("i-0123456789abcdef0", states[idx].state, states[idx].ip), nil
		}
		t.Fatalf("unexpected aws args: %v", args)
		return nil, nil
	}

	env := testAWSEnv(t)
	if err := StartInstance(context.Background(), env); err != nil {
		t.Fatalf("StartInstance() returned error: %v", err)
	}
	if startCalls != 1 {
		t.Fatalf("expected 1 start-instances call, got %d", startCalls)
	}
	if describeCalls != 4 {
		t.Fatalf("expected 4 describe-instances calls (1 initial + 3 polls), got %d", describeCalls)
	}
}

func TestWaitUntilRunningHonorsContextCancel(t *testing.T) {
	origRunner := runAWSFunc
	origDelay := startPollDelay
	t.Cleanup(func() {
		runAWSFunc = origRunner
		startPollDelay = origDelay
	})
	startPollDelay = 50 * time.Millisecond

	runAWSFunc = func(ctx context.Context, region string, args ...string) ([]byte, error) {
		return mockDescribePayload("i-0123456789abcdef0", "pending", ""), nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()

	env := testAWSEnv(t)
	_, err := WaitUntilRunning(ctx, env)
	if err == nil {
		t.Fatal("expected error on context deadline, got nil")
	}
	if !strings.Contains(err.Error(), "timed out waiting for AWS instance") {
		t.Fatalf("unexpected error message: %v", err)
	}
}

func TestWaitUntilRunningFailsOnTerminated(t *testing.T) {
	origRunner := runAWSFunc
	origDelay := startPollDelay
	t.Cleanup(func() {
		runAWSFunc = origRunner
		startPollDelay = origDelay
	})
	startPollDelay = 5 * time.Millisecond

	runAWSFunc = func(ctx context.Context, region string, args ...string) ([]byte, error) {
		return mockDescribePayload("i-0123456789abcdef0", "terminated", ""), nil
	}

	env := testAWSEnv(t)
	_, err := WaitUntilRunning(context.Background(), env)
	if err == nil {
		t.Fatal("expected error for terminated instance, got nil")
	}
	if !strings.Contains(err.Error(), "TERMINATED") {
		t.Fatalf("expected TERMINATED in error, got: %v", err)
	}
}

func TestStartInstanceByIDWaitsForRunningAndReadsNameTag(t *testing.T) {
	origRunner := runAWSFunc
	origDelay := startPollDelay
	t.Cleanup(func() {
		runAWSFunc = origRunner
		startPollDelay = origDelay
	})
	startPollDelay = 5 * time.Millisecond

	describeCalls := 0
	startCalls := 0
	runAWSFunc = func(ctx context.Context, region string, args ...string) ([]byte, error) {
		if len(args) >= 2 && args[1] == "start-instances" {
			startCalls++
			return []byte(`{}`), nil
		}
		if len(args) >= 2 && args[1] == "describe-instances" {
			describeCalls++
			state := "pending"
			ip := ""
			if describeCalls >= 2 {
				state = "running"
				ip = "54.169.99.10"
			}
			payload := map[string]any{
				"Reservations": []any{
					map[string]any{
						"Instances": []any{
							map[string]any{
								"InstanceId":        "i-target123",
								"InstanceType":      "g4dn.xlarge",
								"PublicIpAddress":   ip,
								"InstanceLifecycle": "spot",
								"State":             map[string]any{"Name": state},
								"Tags":              []any{map[string]any{"Key": "Name", "Value": "cloudrig-dev"}},
							},
						},
					},
				},
			}
			b, _ := json.Marshal(payload)
			return b, nil
		}
		t.Fatalf("unexpected aws args: %v", args)
		return nil, nil
	}

	if err := StartInstanceByID(context.Background(), "ap-southeast-1", "i-target123"); err != nil {
		t.Fatalf("StartInstanceByID() error: %v", err)
	}
	if startCalls != 1 || describeCalls != 2 {
		t.Fatalf("expected 1 start + 2 describe calls, got start=%d describe=%d", startCalls, describeCalls)
	}

	st, err := GetStatusByID(context.Background(), "ap-southeast-1", "i-target123")
	if err != nil {
		t.Fatalf("GetStatusByID() error: %v", err)
	}
	if st.Name != "cloudrig-dev" || st.ExternalIP != "54.169.99.10" {
		t.Fatalf("unexpected status: %+v", st)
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
	origDelay := startPollDelay
	t.Cleanup(func() {
		startPollDelay = origDelay
	})
	startPollDelay = 5 * time.Millisecond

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
