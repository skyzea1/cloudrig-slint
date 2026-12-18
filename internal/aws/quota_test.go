package aws

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"

	"github.com/skyzea1/cloudrig-slint/internal/config"
)

func TestQuotaConsoleURL(t *testing.T) {
	tests := []struct {
		name   string
		region string
		want   string
	}{
		{
			name:   "valid region",
			region: "us-east-1",
			want:   "https://us-east-1.console.aws.amazon.com/servicequotas/home/services/ec2/quotas/L-3819A6DF",
		},
		{
			name:   "valid govcloud region",
			region: "us-gov-west-1",
			want:   "https://us-gov-west-1.console.aws.amazon.com/servicequotas/home/services/ec2/quotas/L-3819A6DF",
		},
		{
			name:   "valid region with surrounding whitespace",
			region: " eu-west-2 ",
			want:   "https://eu-west-2.console.aws.amazon.com/servicequotas/home/services/ec2/quotas/L-3819A6DF",
		},
		{
			name:   "empty falls back to default",
			region: "",
			want:   "https://ap-southeast-1.console.aws.amazon.com/servicequotas/home/services/ec2/quotas/L-3819A6DF",
		},
		{
			name:   "leading hyphen falls back to default",
			region: "-us-east-1",
			want:   "https://ap-southeast-1.console.aws.amazon.com/servicequotas/home/services/ec2/quotas/L-3819A6DF",
		},
		{
			name:   "non-region token falls back to default",
			region: "not-a-region",
			want:   "https://ap-southeast-1.console.aws.amazon.com/servicequotas/home/services/ec2/quotas/L-3819A6DF",
		},
		{
			name:   "shell metacharacters fall back to default",
			region: "us-east-1&calc",
			want:   "https://ap-southeast-1.console.aws.amazon.com/servicequotas/home/services/ec2/quotas/L-3819A6DF",
		},
		{
			name:   "host injection falls back to default",
			region: "evil.example#",
			want:   "https://ap-southeast-1.console.aws.amazon.com/servicequotas/home/services/ec2/quotas/L-3819A6DF",
		},
		{
			name:   "uppercase falls back to default",
			region: "US-EAST-1",
			want:   "https://ap-southeast-1.console.aws.amazon.com/servicequotas/home/services/ec2/quotas/L-3819A6DF",
		},
		{
			name:   "whitespace inside region falls back to default",
			region: "us-east-1 whoami",
			want:   "https://ap-southeast-1.console.aws.amazon.com/servicequotas/home/services/ec2/quotas/L-3819A6DF",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := quotaConsoleURL(tc.region); got != tc.want {
				t.Fatalf("quotaConsoleURL(%q) = %q, want %q", tc.region, got, tc.want)
			}
		})
	}
}

func TestCheckGPUQuotasMatchesSharedFixture(t *testing.T) {
	stubExecAWS(t, func(_ context.Context, _ string, args ...string) ([]byte, error) {
		idx := slices.Index(args, "--quota-code")
		if idx < 0 || idx+1 >= len(args) {
			return nil, fmt.Errorf("missing --quota-code in args: %v", args)
		}
		switch args[idx+1] {
		case "L-3819A6DF":
			return []byte(`{"Quota":{"QuotaName":"All G and VT Spot Instance Requests","Value":4,"Unit":"None"}}`), nil
		case "L-DB2E81BA":
			return []byte(`{"Quota":{"QuotaName":"Running On-Demand G and VT instances","Value":0,"Unit":"None"}}`), nil
		default:
			return nil, fmt.Errorf("unexpected quota code: %s", args[idx+1])
		}
	})

	env := &config.Env{Values: map[string]string{
		"AWS_REGION": "ap-southeast-1",
		"AWS_SPOT":   "1",
	}}
	rep := CheckGPUQuotas(context.Background(), env)
	if !rep.AllOK {
		t.Fatalf("expected AllOK=true when Spot quota >= 4, got %+v", rep)
	}

	gotRaw, err := json.Marshal(rep)
	if err != nil {
		t.Fatalf("marshal QuotaReport: %v", err)
	}
	fixturePath := filepath.Join("..", "..", "testdata", "fixtures", "aws_quota_report.json")
	wantRaw, err := os.ReadFile(fixturePath)
	if err != nil {
		t.Fatalf("read fixture %s: %v", fixturePath, err)
	}
	var gotObj, wantObj any
	if err := json.Unmarshal(gotRaw, &gotObj); err != nil {
		t.Fatalf("unmarshal got: %v", err)
	}
	if err := json.Unmarshal(wantRaw, &wantObj); err != nil {
		t.Fatalf("unmarshal fixture: %v", err)
	}
	if !reflect.DeepEqual(gotObj, wantObj) {
		t.Fatalf("CheckGPUQuotas JSON mismatch with shared fixture:\ngot:  %s\nwant: %s", gotRaw, wantRaw)
	}

	var decoded QuotaReport
	if err := json.Unmarshal(wantRaw, &decoded); err != nil {
		t.Fatalf("unmarshal fixture into QuotaReport: %v", err)
	}
	if decoded.Provider != "aws" || decoded.Region != "ap-southeast-1" || !decoded.AllOK || len(decoded.Quotas) != 2 {
		t.Fatalf("unexpected round-tripped QuotaReport: %+v", decoded)
	}
	if decoded.Quotas[0].Code != "L-3819A6DF" || decoded.Quotas[1].Code != "L-DB2E81BA" {
		t.Fatalf("unexpected AWS quota codes: %+v", decoded.Quotas)
	}
}
