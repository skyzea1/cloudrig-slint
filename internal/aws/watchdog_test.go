package aws

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/skyzea1/cloudrig-slint/internal/config"
)

func TestToAWSSchedulerCron(t *testing.T) {
	tests := []struct {
		in      string
		want    string
		wantErr bool
	}{
		{"0 4 * * *", "cron(0 4 * * ? *)", false},
		{"30 23 * * 0", "cron(30 23 ? * 1 *)", false},
		{"30 23 * * 7", "cron(30 23 ? * 1 *)", false},
		{"0 3 * * 1-5", "cron(0 3 ? * 2-6 *)", false},
		{"0 3 * * 0-7", "cron(0 3 ? * 1-7 *)", false},
		{"0 3 * * 5-7", "cron(0 3 ? * 6-7,1 *)", false},
		{"15 2 1,15 * *", "cron(15 2 1,15 * ? *)", false},
		{"0 4 15 * 1", "", true}, // both dom and dow specified
		{"0 4 * *", "", true},    // 4 fields
		{"60 4 * * *", "", true}, // invalid minute
	}
	for _, tc := range tests {
		got, err := ToAWSSchedulerCron(tc.in)
		if tc.wantErr {
			if err == nil {
				t.Errorf("ToAWSSchedulerCron(%q) expected error, got %q", tc.in, got)
			}
			continue
		}
		if err != nil {
			t.Errorf("ToAWSSchedulerCron(%q) unexpected error: %v", tc.in, err)
			continue
		}
		if got != tc.want {
			t.Errorf("ToAWSSchedulerCron(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestScheduleName(t *testing.T) {
	if got := ScheduleName("cloudrig-box"); got != "cloudrig-box-daily-stop" {
		t.Fatalf("ScheduleName got %q", got)
	}
	if got := ScheduleName("my gaming pc"); got != "cloudrig-my-gaming-pc-daily-stop" {
		t.Fatalf("ScheduleName got %q", got)
	}
}

func TestCreateAndDeleteInstanceWireScheduler(t *testing.T) {
	origRun := runAWSFunc
	origDelay := schedulerRetryDelay
	schedulerRetryDelay = time.Millisecond
	t.Cleanup(func() {
		runAWSFunc = origRun
		schedulerRetryDelay = origDelay
	})

	var calls []string
	var capturedPolicyDoc string
	var capturedTarget string
	instanceCreated := false

	runAWSFunc = func(ctx context.Context, region string, args ...string) ([]byte, error) {
		joined := strings.Join(args, " ")
		calls = append(calls, joined)
		switch {
		case strings.HasPrefix(joined, "ssm get-parameter"):
			return []byte("ami-12345678"), nil
		case strings.HasPrefix(joined, "ec2 describe-instance-type-offerings"):
			return []byte(`{"InstanceTypeOfferings":[{"Location":"ap-southeast-1a"}]}`), nil
		case strings.HasPrefix(joined, "ec2 run-instances"):
			instanceCreated = true
			return []byte(`{"Instances":[{"InstanceId":"i-0abcdef1234567890"}]}`), nil
		case strings.HasPrefix(joined, "sts get-caller-identity"):
			return []byte(`{"Account":"123456789012"}`), nil
		case strings.HasPrefix(joined, "iam get-role"):
			return nil, fmt.Errorf("NoSuchEntity")
		case strings.HasPrefix(joined, "iam create-role"):
			return []byte(`{"Role":{"Arn":"arn:aws:iam::123456789012:role/CloudRigEventBridgeStopRole"}}`), nil
		case strings.HasPrefix(joined, "iam put-role-policy"):
			for i := 0; i < len(args)-1; i++ {
				if args[i] == "--policy-document" {
					capturedPolicyDoc = args[i+1]
				}
			}
			return []byte(`{}`), nil
		case strings.HasPrefix(joined, "scheduler get-schedule"):
			return nil, fmt.Errorf("ResourceNotFoundException: Schedule does not exist")
		case strings.HasPrefix(joined, "scheduler create-schedule"):
			for i := 0; i < len(args)-1; i++ {
				if args[i] == "--target" {
					capturedTarget = args[i+1]
				}
			}
			return []byte(`{"ScheduleArn":"arn:aws:scheduler:ap-southeast-1:123456789012:schedule/default/cloudrig-box-daily-stop"}`), nil
		case strings.HasPrefix(joined, "ec2 describe-instances"):
			if !instanceCreated {
				return []byte(`{"Reservations":[]}`), nil
			}
			return []byte(`{"Reservations":[{"Instances":[{"InstanceId":"i-0abcdef1234567890","InstanceType":"g4dn.xlarge","State":{"Name":"running"}}]}]}`), nil
		case strings.HasPrefix(joined, "ec2 terminate-instances"):
			return []byte(`{}`), nil
		case strings.HasPrefix(joined, "ec2 wait instance-terminated"):
			return []byte(`{}`), nil
		case strings.HasPrefix(joined, "scheduler delete-schedule"):
			return []byte(`{}`), nil
		default:
			return nil, fmt.Errorf("unexpected aws call: %s", joined)
		}
	}

	env := &config.Env{
		Values: map[string]string{
			"AWS_REGION":             "ap-southeast-1",
			"AWS_INSTANCE_NAME":      "cloudrig-box",
			"AWS_INSTANCE_TYPE":      "g4dn.xlarge",
			"AWS_DISK_GB":            "80",
			"AWS_GAMES_DISK_GB":      "0",
			"AWS_DISK_TYPE":          "gp3",
			"AWS_SPOT":               "1",
			"VM_OS_MODE":             "linux",
			"GAME_IDLE_MIN":          "15",
			"GAME_MAX_SESSION_HOURS": "6",
			"AWS_DAILY_STOP_CRON":    "0 4 * * *",
			"AWS_TIMEZONE":           "Asia/Kuala_Lumpur",
		},
	}

	if err := CreateInstance(context.Background(), env); err != nil {
		t.Fatalf("CreateInstance failed: %v", err)
	}
	if !strings.Contains(capturedPolicyDoc, `"ec2:StopInstances"`) {
		t.Fatalf("expected least-privilege ec2:StopInstances in policy doc, got: %s", capturedPolicyDoc)
	}
	if !strings.Contains(capturedPolicyDoc, `arn:aws:ec2:ap-southeast-1:123456789012:instance/i-0abcdef1234567890`) {
		t.Fatalf("expected instance-scoped resource ARN in policy doc, got: %s", capturedPolicyDoc)
	}
	if !strings.Contains(capturedPolicyDoc, `"ec2:ResourceTag/ManagedBy":"cloudrig-slint"`) {
		t.Fatalf("expected ManagedBy tag condition in policy doc, got: %s", capturedPolicyDoc)
	}
	if !strings.Contains(capturedTarget, schedulerTargetARN) || !strings.Contains(capturedTarget, `i-0abcdef1234567890`) {
		t.Fatalf("expected EventBridge ec2:stopInstances target with InstanceId, got: %s", capturedTarget)
	}

	if err := DeleteInstance(context.Background(), env, false); err != nil {
		t.Fatalf("DeleteInstance(false) failed: %v", err)
	}
	for _, c := range calls {
		if strings.HasPrefix(c, "scheduler delete-schedule") {
			t.Fatalf("expected DeleteInstance(false) to preserve EventBridge schedule, calls:\n%s", strings.Join(calls, "\n"))
		}
	}

	if err := DeleteInstance(context.Background(), env, true); err != nil {
		t.Fatalf("DeleteInstance(true) failed: %v", err)
	}
	foundDelete := false
	for _, c := range calls {
		if strings.HasPrefix(c, "scheduler delete-schedule --name cloudrig-box-daily-stop") {
			foundDelete = true
		}
	}
	if !foundDelete {
		t.Fatalf("expected DeleteInstance(true) to remove EventBridge schedule, calls:\n%s", strings.Join(calls, "\n"))
	}
}
