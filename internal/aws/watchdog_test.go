package aws

import (
	"context"
	"fmt"
	"strings"
	"sync"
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

	var mu sync.Mutex
	var calls []string
	var capturedPolicyDoc string
	var capturedTarget string
	instanceCreated := false

	runAWSFunc = func(ctx context.Context, region string, args ...string) ([]byte, error) {
		joined := strings.Join(args, " ")
		mu.Lock()
		calls = append(calls, joined)
		created := instanceCreated
		mu.Unlock()
		switch {
		case strings.HasPrefix(joined, "ssm get-parameter"):
			return []byte("ami-12345678"), nil
		case strings.HasPrefix(joined, "ec2 describe-instance-type-offerings"):
			return []byte(`{"InstanceTypeOfferings":[{"Location":"ap-southeast-1a"}]}`), nil
		case strings.HasPrefix(joined, "ec2 run-instances"):
			mu.Lock()
			instanceCreated = true
			mu.Unlock()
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
					mu.Lock()
					capturedPolicyDoc = args[i+1]
					mu.Unlock()
				}
			}
			return []byte(`{}`), nil
		case strings.HasPrefix(joined, "scheduler get-schedule"):
			return nil, fmt.Errorf("ResourceNotFoundException: Schedule does not exist")
		case strings.HasPrefix(joined, "scheduler create-schedule"):
			for i := 0; i < len(args)-1; i++ {
				if args[i] == "--target" {
					mu.Lock()
					capturedTarget = args[i+1]
					mu.Unlock()
				}
			}
			return []byte(`{"ScheduleArn":"arn:aws:scheduler:ap-southeast-1:123456789012:schedule/default/cloudrig-box-daily-stop"}`), nil
		case strings.HasPrefix(joined, "ec2 describe-instances"):
			if !created {
				return []byte(`{"Reservations":[]}`), nil
			}
			return []byte(`{"Reservations":[{"Instances":[{"InstanceId":"i-0abcdef1234567890","InstanceType":"g4dn.xlarge","State":{"Name":"running"}}]}]}`), nil
		case strings.HasPrefix(joined, "ec2 terminate-instances"):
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
		t.Fatalf("DeleteInstance failed: %v", err)
	}
	foundDelete := false
	for _, c := range calls {
		if strings.HasPrefix(c, "scheduler delete-schedule --name cloudrig-box-daily-stop") {
			foundDelete = true
		}
	}
	if !foundDelete {
		t.Fatalf("expected DeleteInstance to remove EventBridge schedule, calls:\n%s", strings.Join(calls, "\n"))
	}
}

func TestScheduleNameForInstanceUniquePerInstanceID(t *testing.T) {
	s1 := ScheduleNameForInstance("cloudrig-box", "i-01111111111111111")
	s2 := ScheduleNameForInstance("cloudrig-box", "i-02222222222222222")
	if s1 == s2 {
		t.Fatalf("expected distinct schedule names for different instance IDs, both got %q", s1)
	}
	if s1 == ScheduleName("cloudrig-box") {
		t.Fatalf("expected per-instance schedule name %q not to collide with default %q", s1, ScheduleName("cloudrig-box"))
	}
	if len(s1) > 64 || len(s2) > 64 {
		t.Fatalf("expected schedule names <= 64 chars, got %d and %d", len(s1), len(s2))
	}
	longName := strings.Repeat("a", 80)
	sLong := ScheduleNameForInstance(longName, "i-0abcdef1234567890")
	if len(sLong) > 64 || !strings.Contains(sLong, "i-0abcdef1234567890") {
		t.Fatalf("expected truncated schedule name <= 64 chars preserving instance ID, got %q (len=%d)", sLong, len(sLong))
	}
}

func TestAttachDailyStopScheduleByIDTargetsExplicitInstanceWithoutOverwritingDefault(t *testing.T) {
	origRun := runAWSFunc
	origDelay := schedulerRetryDelay
	schedulerRetryDelay = time.Millisecond
	t.Cleanup(func() {
		runAWSFunc = origRun
		schedulerRetryDelay = origDelay
	})

	var capturedScheduleName string
	var capturedPolicyName string
	var capturedPolicyDoc string
	var capturedTarget string

	runAWSFunc = func(ctx context.Context, region string, args ...string) ([]byte, error) {
		joined := strings.Join(args, " ")
		switch {
		case strings.HasPrefix(joined, "ec2 describe-instances --instance-ids i-0abc1234567890def"):
			return []byte(`{"Reservations":[{"Instances":[{"InstanceId":"i-0abc1234567890def","InstanceType":"g4dn.xlarge","State":{"Name":"running"},"Tags":[{"Key":"Name","Value":"vm-2"}]}]}]}`), nil
		case strings.HasPrefix(joined, "sts get-caller-identity"):
			return []byte(`{"Account":"123456789012"}`), nil
		case strings.HasPrefix(joined, "iam get-role"):
			return []byte(`{"Role":{"Arn":"arn:aws:iam::123456789012:role/CloudRigEventBridgeStopRole"}}`), nil
		case strings.HasPrefix(joined, "iam put-role-policy"):
			for i := 0; i < len(args)-1; i++ {
				if args[i] == "--policy-name" {
					capturedPolicyName = args[i+1]
				}
				if args[i] == "--policy-document" {
					capturedPolicyDoc = args[i+1]
				}
			}
			return []byte(`{}`), nil
		case strings.HasPrefix(joined, "scheduler get-schedule"):
			return nil, fmt.Errorf("ResourceNotFoundException: Schedule does not exist")
		case strings.HasPrefix(joined, "scheduler create-schedule"):
			for i := 0; i < len(args)-1; i++ {
				if args[i] == "--name" {
					capturedScheduleName = args[i+1]
				}
				if args[i] == "--target" {
					capturedTarget = args[i+1]
				}
			}
			return []byte(`{}`), nil
		default:
			return nil, fmt.Errorf("unexpected aws call: %s", joined)
		}
	}

	env := &config.Env{
		Values: map[string]string{
			"AWS_REGION":          "ap-southeast-1",
			"AWS_INSTANCE_NAME":   "cloudrig-box",
			"AWS_DAILY_STOP_CRON": "0 4 * * *",
			"AWS_TIMEZONE":        "Asia/Kuala_Lumpur",
		},
	}

	if err := AttachDailyStopScheduleByID(context.Background(), env, "i-0abc1234567890def"); err != nil {
		t.Fatalf("AttachDailyStopScheduleByID failed: %v", err)
	}
	if capturedScheduleName != "cloudrig-vm-2-i-0abc1234567890def-daily-stop" {
		t.Fatalf("expected unique per-instance schedule name, got %q", capturedScheduleName)
	}
	if !strings.Contains(capturedPolicyName, "i-0abc1234567890def") {
		t.Fatalf("expected per-instance IAM policy name containing instance ID, got %q", capturedPolicyName)
	}
	if !strings.Contains(capturedPolicyDoc, "instance/i-0abc1234567890def") {
		t.Fatalf("expected IAM policy scoped to secondary instance ID, got %s", capturedPolicyDoc)
	}
	if !strings.Contains(capturedTarget, "i-0abc1234567890def") {
		t.Fatalf("expected scheduler target to stop secondary instance ID, got %s", capturedTarget)
	}
}

func TestEnsureDailyStopScheduleRunsLookupsConcurrentlyAndRetriesPropagation(t *testing.T) {
	origRun := runAWSFunc
	origDelay := schedulerRetryDelay
	schedulerRetryDelay = time.Millisecond
	t.Cleanup(func() {
		runAWSFunc = origRun
		schedulerRetryDelay = origDelay
	})

	const delay = 45 * time.Millisecond
	var (
		mu             sync.Mutex
		inFlight       int
		maxInFlight    int
		createAttempts int
		putPolicySeen  bool
	)

	runAWSFunc = func(ctx context.Context, region string, args ...string) ([]byte, error) {
		joined := strings.Join(args, " ")
		mu.Lock()
		inFlight++
		if inFlight > maxInFlight {
			maxInFlight = inFlight
		}
		mu.Unlock()

		time.Sleep(delay)

		mu.Lock()
		inFlight--
		mu.Unlock()

		switch {
		case strings.HasPrefix(joined, "sts get-caller-identity"):
			return []byte(`{"Account":"123456789012"}`), nil
		case strings.HasPrefix(joined, "iam get-role"):
			return nil, fmt.Errorf("NoSuchEntity")
		case strings.HasPrefix(joined, "iam create-role"):
			return []byte(`{"Role":{"Arn":"arn:aws:iam::123456789012:role/CloudRigEventBridgeStopRole"}}`), nil
		case strings.HasPrefix(joined, "iam put-role-policy"):
			mu.Lock()
			putPolicySeen = true
			mu.Unlock()
			return []byte(`{}`), nil
		case strings.HasPrefix(joined, "scheduler get-schedule"):
			return nil, fmt.Errorf("ResourceNotFoundException: Schedule does not exist")
		case strings.HasPrefix(joined, "scheduler create-schedule"):
			mu.Lock()
			createAttempts++
			attempt := createAttempts
			mu.Unlock()
			if attempt == 1 {
				return nil, fmt.Errorf("ValidationException: The execution role you provide must allow AWS EventBridge Scheduler to assume the role")
			}
			return []byte(`{"ScheduleArn":"arn:aws:scheduler:ap-southeast-1:123456789012:schedule/default/cloudrig-box-daily-stop"}`), nil
		default:
			return nil, fmt.Errorf("unexpected aws call: %s", joined)
		}
	}

	env := &config.Env{Values: map[string]string{
		"AWS_REGION":          "ap-southeast-1",
		"AWS_INSTANCE_NAME":   "cloudrig-box",
		"AWS_DAILY_STOP_CRON": "0 4 * * *",
		"AWS_TIMEZONE":        "UTC",
	}}

	if err := EnsureDailyStopSchedule(context.Background(), env, "i-0123456789abcdef0"); err != nil {
		t.Fatalf("EnsureDailyStopSchedule failed: %v", err)
	}
	if maxInFlight < 3 {
		t.Fatalf("expected sts get-caller-identity, iam get-role, and scheduler get-schedule to run concurrently, got max in-flight %d", maxInFlight)
	}
	if !putPolicySeen {
		t.Fatalf("expected iam put-role-policy to be invoked")
	}
	if createAttempts != 2 {
		t.Fatalf("expected scheduler create-schedule propagation retry (2 attempts), got %d", createAttempts)
	}
}

func TestEnsureDailyStopScheduleCancelsSiblingsOnError(t *testing.T) {
	origRun := runAWSFunc
	t.Cleanup(func() { runAWSFunc = origRun })

	var (
		mu            sync.Mutex
		createRoleRan bool
		canceledCalls int
	)

	runAWSFunc = func(ctx context.Context, region string, args ...string) ([]byte, error) {
		joined := strings.Join(args, " ")
		switch {
		case strings.HasPrefix(joined, "sts get-caller-identity"):
			return nil, fmt.Errorf("ExpiredToken")
		case strings.HasPrefix(joined, "iam get-role"), strings.HasPrefix(joined, "scheduler get-schedule"):
			select {
			case <-ctx.Done():
				mu.Lock()
				canceledCalls++
				mu.Unlock()
				return nil, ctx.Err()
			case <-time.After(2 * time.Second):
				return nil, fmt.Errorf("expected sibling %s to be canceled", joined)
			}
		case strings.HasPrefix(joined, "iam create-role"):
			mu.Lock()
			createRoleRan = true
			mu.Unlock()
			return nil, fmt.Errorf("should not create role after sibling cancellation")
		default:
			return nil, fmt.Errorf("unexpected aws call: %s", joined)
		}
	}

	env := &config.Env{Values: map[string]string{
		"AWS_REGION":          "ap-southeast-1",
		"AWS_INSTANCE_NAME":   "cloudrig-box",
		"AWS_DAILY_STOP_CRON": "0 4 * * *",
		"AWS_TIMEZONE":        "UTC",
	}}

	err := EnsureDailyStopSchedule(context.Background(), env, "i-0123456789abcdef0")
	if err == nil || !strings.Contains(err.Error(), "ExpiredToken") {
		t.Fatalf("expected ExpiredToken root-cause error, got: %v", err)
	}
	if createRoleRan {
		t.Fatalf("iam create-role must not run when iam get-role was canceled by sibling error")
	}
	if canceledCalls < 2 {
		t.Fatalf("expected both iam get-role and scheduler get-schedule to observe cancellation, got %d", canceledCalls)
	}
}

func TestDeleteDailyStopScheduleByName(t *testing.T) {
	origRun := runAWSFunc
	t.Cleanup(func() { runAWSFunc = origRun })

	var calls []string
	runAWSFunc = func(ctx context.Context, region string, args ...string) ([]byte, error) {
		calls = append(calls, region+":"+strings.Join(args, " "))
		if strings.Contains(strings.Join(args, " "), "missing-vm-daily-stop") {
			return nil, fmt.Errorf("ResourceNotFoundException: Schedule does not exist")
		}
		return []byte(`{}`), nil
	}

	if err := DeleteDailyStopScheduleByName(context.Background(), "ap-southeast-1", "secondary-rig"); err != nil {
		t.Fatalf("DeleteDailyStopScheduleByName() error: %v", err)
	}
	if len(calls) != 1 || calls[0] != "ap-southeast-1:scheduler delete-schedule --name cloudrig-secondary-rig-daily-stop" {
		t.Fatalf("unexpected calls: %v", calls)
	}

	// Missing schedule is ignored.
	if err := DeleteDailyStopScheduleByName(context.Background(), "ap-southeast-1", "missing-vm"); err != nil {
		t.Fatalf("expected missing schedule to be ignored, got: %v", err)
	}

	// Empty instance name is a no-op without calling AWS CLI.
	callsBefore := len(calls)
	if err := DeleteDailyStopScheduleByName(context.Background(), "ap-southeast-1", "   "); err != nil {
		t.Fatalf("expected empty instance name to be no-op, got: %v", err)
	}
	if len(calls) != callsBefore {
		t.Fatalf("expected no AWS CLI call for empty instance name, got %v", calls[callsBefore:])
	}
}
