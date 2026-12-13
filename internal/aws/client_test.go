package aws

import (
	"context"
	"encoding/json"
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
