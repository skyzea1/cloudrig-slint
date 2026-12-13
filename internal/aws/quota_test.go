package aws

import "testing"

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
