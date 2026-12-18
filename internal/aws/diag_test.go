package aws

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/skyzea1/cloudrig-slint/internal/config"
	"github.com/skyzea1/cloudrig-slint/internal/diag"
)

func TestClassifyAWSError(t *testing.T) {
	tests := []struct {
		name     string
		stderr   string
		wantCode string
		wantHint string
	}{
		{
			name: "broken aws.cmd python shim",
			stderr: `Traceback (most recent call last):
  File "C:\Users\gamer\.local\bin\aws.cmd", line 4, in <module>
    import awscli.clidriver
ModuleNotFoundError: No module named 'awscli'`,
			wantCode: diag.CodeAWSBrokenCLI,
			wantHint: "Tools & Updates",
		},
		{
			name:     "expired token",
			stderr:   "An error occurred (ExpiredToken) when calling the DescribeInstances operation: The security token included in the request is expired",
			wantCode: diag.CodeAWSAuthExpired,
			wantHint: "aws configure",
		},
		{
			name:     "invalid client token id",
			stderr:   "An error occurred (InvalidClientTokenId) when calling the GetCallerIdentity operation: The security token included in the request is invalid.",
			wantCode: diag.CodeAWSAuthInvalid,
			wantHint: "aws configure",
		},
		{
			name:     "access denied",
			stderr:   "An error occurred (AccessDeniedException) when calling the GetServiceQuota operation: User is not authorized.",
			wantCode: diag.CodeAWSAccessDenied,
			wantHint: "IAM",
		},
		{
			name:     "vcpu limit exceeded",
			stderr:   "An error occurred (VcpuLimitExceeded) when calling the RunInstances operation: You have requested more vCPU capacity than your current vCPU limit of 0 allows.",
			wantCode: diag.CodeAWSQuotaExceeded,
			wantHint: "Check Live GPU Quotas",
		},
		{
			name:     "opt in required",
			stderr:   "An error occurred (OptInRequired) when calling the RunInstances operation: You are not subscribed to this service.",
			wantCode: diag.CodeAWSOptInRequired,
			wantHint: "AWS Console",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			d := classifyAWSError([]string{"ec2", "run-instances"}, tc.stderr, errors.New("exit status 254"))
			if d.Code != tc.wantCode {
				t.Errorf("Code = %q, want %q", d.Code, tc.wantCode)
			}
			if !strings.Contains(d.Hint, tc.wantHint) {
				t.Errorf("Hint = %q, want substring %q", d.Hint, tc.wantHint)
			}
			if strings.Contains(d.Summary, "Traceback") {
				t.Errorf("Summary must not contain raw traceback: %q", d.Summary)
			}
		})
	}
}

func TestCheckGPUQuotasAndGetMonthSpendAvoidRawTracebacks(t *testing.T) {
	orig := runAWSFunc
	t.Cleanup(func() { runAWSFunc = orig })

	traceback := "Traceback (most recent call last):\n  File \"aws.cmd\", line 1\nModuleNotFoundError: No module named 'awscli'"
	runAWSFunc = func(_ context.Context, _ string, _ ...string) ([]byte, error) {
		return nil, classifyAWSError([]string{"service-quotas"}, traceback, errors.New("exit status 1"))
	}

	env := &config.Env{Values: map[string]string{"AWS_REGION": "ap-southeast-1", "AWS_SPOT": "1"}}
	qRep := CheckGPUQuotas(context.Background(), env)
	if len(qRep.Warnings) == 0 {
		t.Fatalf("expected warnings in QuotaReport")
	}
	for _, w := range qRep.Warnings {
		if strings.Contains(w, "Traceback") || strings.Contains(w, "\n") {
			t.Errorf("QuotaReport.Warnings leaked raw traceback or newline: %q", w)
		}
		if !strings.Contains(w, "AWS CLI v2") {
			t.Errorf("QuotaReport.Warnings missing recovery instruction: %q", w)
		}
	}

	sRep := GetMonthSpend(context.Background(), env)
	if sRep.Available {
		t.Fatalf("expected SpendReport.Available == false")
	}
	if strings.Contains(sRep.Note, "Traceback") || strings.Contains(sRep.Note, "\n") {
		t.Errorf("SpendReport.Note leaked raw traceback or newline: %q", sRep.Note)
	}
	if !strings.Contains(sRep.Note, "AWS CLI v2") {
		t.Errorf("SpendReport.Note missing recovery instruction: %q", sRep.Note)
	}
}
