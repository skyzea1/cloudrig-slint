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
	origRun := runAWS
	origInterval := startWaitInterval
	origTimeout := startWaitTimeout
	t.Cleanup(func() {
		runAWS = origRun
		startWaitInterval = origInterval
		startWaitTimeout = origTimeout
	})

	startWaitInterval = 5 * time.Millisecond
	startWaitTimeout = time.Second

	describeCalls := 0
	startCalls := 0
	states := []string{"stopped", "pending", "pending", "running"}

	runAWS = func(ctx context.Context, region string, args ...string) ([]byte, error) {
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
	}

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
	origRun := runAWS
	origInterval := startWaitInterval
	origTimeout := startWaitTimeout
	t.Cleanup(func() {
		runAWS = origRun
		startWaitInterval = origInterval
		startWaitTimeout = origTimeout
	})

	startWaitInterval = 50 * time.Millisecond
	startWaitTimeout = 5 * time.Second

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	describeCalls := 0
	runAWS = func(callCtx context.Context, region string, args ...string) ([]byte, error) {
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
	}

	err := StartInstance(ctx, testAWSEnv())
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
}

func TestStartInstanceTimesOutIfNeverRunning(t *testing.T) {
	origRun := runAWS
	origInterval := startWaitInterval
	origTimeout := startWaitTimeout
	t.Cleanup(func() {
		runAWS = origRun
		startWaitInterval = origInterval
		startWaitTimeout = origTimeout
	})

	startWaitInterval = 5 * time.Millisecond
	startWaitTimeout = 30 * time.Millisecond

	runAWS = func(callCtx context.Context, region string, args ...string) ([]byte, error) {
		if len(args) >= 2 && args[0] == "ec2" && args[1] == "start-instances" {
			return []byte(`{}`), nil
		}
		if len(args) >= 2 && args[0] == "ec2" && args[1] == "describe-instances" {
			return makeDescribeResponse("i-0123456789abcdef0", "pending", ""), nil
		}
		return nil, errors.New("unexpected aws command")
	}

	err := StartInstance(context.Background(), testAWSEnv())
	if err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("expected timeout error, got %v", err)
	}
}
