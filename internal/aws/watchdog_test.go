package aws

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
)

func TestCron5ToEventBridge(t *testing.T) {
	cases := []struct {
		in      string
		want    string
		wantErr bool
	}{
		{"0 4 * * *", "cron(0 4 * * ? *)", false},
		{"30 3 * * *", "cron(30 3 * * ? *)", false},
		{"0 4 1 * *", "cron(0 4 1 * ? *)", false},
		{"0 4 * * MON-FRI", "cron(0 4 ? * MON-FRI *)", false},
		{"cron(0 3 * * ? *)", "cron(0 3 * * ? *)", false},
		{"rate(1 day)", "rate(1 day)", false},
		{"", "", true},
		{"0 4 *", "", true},
		{"0 4 15 * MON", "", true},
		{"cron(0 4 * * ? *", "", true},
	}

	for _, tc := range cases {
		got, err := Cron5ToEventBridge(tc.in)
		if tc.wantErr {
			if err == nil {
				t.Errorf("Cron5ToEventBridge(%q) expected error, got %q", tc.in, got)
			}
			continue
		}
		if err != nil {
			t.Errorf("Cron5ToEventBridge(%q) unexpected error: %v", tc.in, err)
			continue
		}
		if got != tc.want {
			t.Errorf("Cron5ToEventBridge(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestScheduleAndRoleNames(t *testing.T) {
	if got := ScheduleName("CloudRig_Box 01"); got != "cloudrig-cloudrig-box-01-daily-stop" {
		t.Fatalf("ScheduleName = %q", got)
	}
	if got := RoleName("CloudRig_Box 01"); got != "cloudrig-sched-cloudrig-box-01" {
		t.Fatalf("RoleName = %q", got)
	}
	longName := strings.Repeat("a", 100)
	if len(ScheduleName(longName)) > 64 {
		t.Fatalf("ScheduleName exceeded 64 chars: %d", len(ScheduleName(longName)))
	}
	if len(RoleName(longName)) > 64 {
		t.Fatalf("RoleName exceeded 64 chars: %d", len(RoleName(longName)))
	}
}

func TestLeastPrivilegeStopPolicy(t *testing.T) {
	raw := buildStopInstancePolicy("ap-southeast-1", "123456789012", "i-0123456789abcdef0")
	var doc struct {
		Statement []struct {
			Effect   string   `json:"Effect"`
			Action   []string `json:"Action"`
			Resource string   `json:"Resource"`
		} `json:"Statement"`
	}
	if err := json.Unmarshal([]byte(raw), &doc); err != nil {
		t.Fatalf("invalid policy JSON: %v", err)
	}
	if len(doc.Statement) != 1 {
		t.Fatalf("expected 1 statement, got %d", len(doc.Statement))
	}
	st := doc.Statement[0]
	if st.Effect != "Allow" || len(st.Action) != 1 || st.Action[0] != "ec2:StopInstances" {
		t.Fatalf("expected least-privilege ec2:StopInstances, got %+v", st)
	}
	wantARN := "arn:aws:ec2:ap-southeast-1:123456789012:instance/i-0123456789abcdef0"
	if st.Resource != wantARN {
		t.Fatalf("Resource = %q, want %q", st.Resource, wantARN)
	}
}

func TestPermissionRemediationMessage(t *testing.T) {
	err := errors.New("An error occurred (AccessDeniedException) when calling CreateRole")
	if !isAccessDeniedError(err) {
		t.Fatalf("expected AccessDeniedException to be detected")
	}
	msg := formatWatchdogPermissionError("IAM create-role", err).Error()
	for _, want := range []string{"iam:CreateRole", "iam:PutRolePolicy", "iam:PassRole", "scheduler:GetSchedule/CreateSchedule/UpdateSchedule"} {
		if !strings.Contains(msg, want) {
			t.Errorf("remediation message missing %q: %s", want, msg)
		}
	}
}

func TestSpotPricingCacheAndStatusTimestamp(t *testing.T) {
	region := "test-aws-region"
	defer os.Remove(awsSpotCachePath(region))

	saveAWSSpotCache(region, map[string]float64{
		"g4dn.xlarge": 0.194,
	})

	got := estimateInstanceHourlyUSD(context.Background(), region, "g4dn.xlarge", true)
	if got != 0.19 {
		t.Fatalf("estimateInstanceHourlyUSD = %.2f, want 0.19", got)
	}

	if ts := normalizeRFC3339("2026-12-12T18:15:30.000+00:00"); ts != "2026-12-12T18:15:30Z" {
		t.Fatalf("normalizeRFC3339 = %q, want 2026-12-12T18:15:30Z", ts)
	}
}
