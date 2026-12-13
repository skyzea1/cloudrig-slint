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
	origExec := execAWS
	origPoll := startPollInterval
	origTimeout := startWaitTimeout
	t.Cleanup(func() {
		execAWS = origExec
		startPollInterval = origPoll
		startWaitTimeout = origTimeout
	})

	startPollInterval = 5 * time.Millisecond
	startWaitTimeout = 2 * time.Second

	pollStates := []string{"pending", "pending", "running"}
	pollIdx := 0
	started := false

	execAWS = func(ctx context.Context, region string, args ...string) ([]byte, error) {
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
	}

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
	origExec := execAWS
	origPoll := startPollInterval
	origTimeout := startWaitTimeout
	t.Cleanup(func() {
		execAWS = origExec
		startPollInterval = origPoll
		startWaitTimeout = origTimeout
	})

	startPollInterval = 500 * time.Millisecond
	startWaitTimeout = 10 * time.Second

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	polls := 0
	execAWS = func(callCtx context.Context, region string, args ...string) ([]byte, error) {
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
	}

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
	origExec := execAWS
	origPoll := startPollInterval
	origTimeout := startWaitTimeout
	t.Cleanup(func() {
		execAWS = origExec
		startPollInterval = origPoll
		startWaitTimeout = origTimeout
	})

	startPollInterval = 5 * time.Millisecond
	startWaitTimeout = 2 * time.Second

	execAWS = func(ctx context.Context, region string, args ...string) ([]byte, error) {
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
	}

	err := StartInstance(context.Background(), testAWSEnv())
	if err == nil || !strings.Contains(err.Error(), "terminated") {
		t.Fatalf("expected terminated error, got %v", err)
	}
}
