package aws

import (
	"context"
	"errors"
	"fmt"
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

func describeJSON(instanceID, state, publicIP string) []byte {
	return []byte(fmt.Sprintf(`{
		"Reservations": [{
			"Instances": [{
				"InstanceId": %q,
				"InstanceType": "g4dn.xlarge",
				"PublicIpAddress": %q,
				"InstanceLifecycle": "spot",
				"State": {"Name": %q}
			}]
		}]
	}`, instanceID, publicIP, state))
}

func testAWSEnv() *config.Env {
	return &config.Env{
		Values: map[string]string{
			"AWS_REGION":        "ap-southeast-1",
			"AWS_INSTANCE_NAME": "cloudrig-box",
		},
	}
}

func TestStartInstanceWaitsUntilRunning(t *testing.T) {
	origPoll := startPollInterval
	origTimeout := startWaitTimeout
	t.Cleanup(func() {
		startPollInterval = origPoll
		startWaitTimeout = origTimeout
	})

	startPollInterval = 5 * time.Millisecond
	startWaitTimeout = 2 * time.Second

	pollStates := []string{"pending", "pending", "running"}
	pollIdx := 0
	started := false

	stubExecAWS(t, func(ctx context.Context, region string, args ...string) ([]byte, error) {
		joined := strings.Join(args, " ")
		switch {
		case strings.HasPrefix(joined, "ec2 describe-instances --filters"):
			return describeJSON("i-12345", "stopped", ""), nil
		case strings.HasPrefix(joined, "ec2 start-instances --instance-ids i-12345"):
			started = true
			return []byte(`{}`), nil
		case strings.HasPrefix(joined, "ec2 describe-instances --instance-ids i-12345"):
			if !started {
				t.Fatalf("describe-instances by id called before start-instances")
			}
			state := pollStates[pollIdx]
			if pollIdx < len(pollStates)-1 {
				pollIdx++
			}
			ip := ""
			if state == "running" {
				ip = "54.1.2.3"
			}
			return describeJSON("i-12345", state, ip), nil
		default:
			t.Fatalf("unexpected aws args: %v", args)
			return nil, nil
		}
	})

	if err := StartInstance(context.Background(), testAWSEnv()); err != nil {
		t.Fatalf("StartInstance failed: %v", err)
	}
	if !started {
		t.Fatalf("expected ec2 start-instances to be invoked")
	}
	if pollIdx != len(pollStates)-1 {
		t.Fatalf("expected polling through all pending states, pollIdx=%d", pollIdx)
	}
}

func TestStartInstanceRespectsContextCancellation(t *testing.T) {
	origPoll := startPollInterval
	origTimeout := startWaitTimeout
	t.Cleanup(func() {
		startPollInterval = origPoll
		startWaitTimeout = origTimeout
	})

	startPollInterval = 500 * time.Millisecond
	startWaitTimeout = 10 * time.Second

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	polls := 0
	stubExecAWS(t, func(callCtx context.Context, region string, args ...string) ([]byte, error) {
		joined := strings.Join(args, " ")
		switch {
		case strings.HasPrefix(joined, "ec2 describe-instances --filters"):
			return describeJSON("i-99999", "stopped", ""), nil
		case strings.HasPrefix(joined, "ec2 start-instances"):
			return []byte(`{}`), nil
		case strings.HasPrefix(joined, "ec2 describe-instances --instance-ids i-99999"):
			polls++
			if polls == 1 {
				go func() {
					time.Sleep(20 * time.Millisecond)
					cancel()
				}()
			}
			return describeJSON("i-99999", "pending", ""), nil
		default:
			t.Fatalf("unexpected aws args: %v", args)
			return nil, nil
		}
	})

	start := time.Now()
	err := StartInstance(ctx, testAWSEnv())
	elapsed := time.Since(start)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	if elapsed > 300*time.Millisecond {
		t.Fatalf("StartInstance did not exit promptly on cancellation (took %v)", elapsed)
	}
}

func TestStartInstanceFailsOnTerminalState(t *testing.T) {
	origPoll := startPollInterval
	origTimeout := startWaitTimeout
	t.Cleanup(func() {
		startPollInterval = origPoll
		startWaitTimeout = origTimeout
	})

	startPollInterval = 5 * time.Millisecond
	startWaitTimeout = 2 * time.Second

	stubExecAWS(t, func(ctx context.Context, region string, args ...string) ([]byte, error) {
		joined := strings.Join(args, " ")
		switch {
		case strings.HasPrefix(joined, "ec2 describe-instances --filters"):
			return describeJSON("i-dead", "stopped", ""), nil
		case strings.HasPrefix(joined, "ec2 start-instances"):
			return []byte(`{}`), nil
		case strings.HasPrefix(joined, "ec2 describe-instances --instance-ids i-dead"):
			return describeJSON("i-dead", "terminated", ""), nil
		default:
			t.Fatalf("unexpected aws args: %v", args)
			return nil, nil
		}
	})

	err := StartInstance(context.Background(), testAWSEnv())
	if err == nil || !strings.Contains(err.Error(), "terminated") {
		t.Fatalf("expected terminated error, got %v", err)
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
		joined := strings.Join(args, " ")
		calls = append(calls, joined)
		if len(args) >= 2 && args[1] == "describe-instances" {
			if strings.Contains(joined, "--instance-ids") {
				return []byte(`{"Reservations":[{"Instances":[{"InstanceId":"i-123","State":{"Name":"running"}}]}]}`), nil
			}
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
