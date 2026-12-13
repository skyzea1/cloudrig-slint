package gcp

import (
	"encoding/json"
	"testing"
)

func TestQuotaReportJSON(t *testing.T) {
	rep := QuotaReport{
		Provider:   "gcp",
		Project:    "demo-proj",
		Region:     "asia-southeast1",
		AllOK:      true,
		ConsoleURL: "https://console.cloud.google.com/iam-admin/quotas?project=demo-proj",
		Quotas: []QuotaItem{
			{Metric: "GPUS_ALL_REGIONS", Scope: "global", Limit: 1, Usage: 0, Available: 1, OK: true},
			{Metric: "PREEMPTIBLE_NVIDIA_T4_GPUS", Scope: "asia-southeast1", Limit: 1, Usage: 0, Available: 1, OK: true},
		},
	}
	b, err := json.Marshal(rep)
	if err != nil {
		t.Fatalf("marshal QuotaReport: %v", err)
	}
	var parsed QuotaReport
	if err := json.Unmarshal(b, &parsed); err != nil {
		t.Fatalf("unmarshal QuotaReport: %v", err)
	}
	if !parsed.AllOK || len(parsed.Quotas) != 2 {
		t.Fatalf("unexpected parsed quota report: %+v", parsed)
	}
}

func TestQuotaConsoleURLEscaping(t *testing.T) {
	if got, want := quotaConsoleURL("demo-proj-123"), "https://console.cloud.google.com/iam-admin/quotas?project=demo-proj-123"; got != want {
		t.Fatalf("quotaConsoleURL(valid) = %q, want %q", got, want)
	}
	got := quotaConsoleURL("demo&calc | whoami")
	want := "https://console.cloud.google.com/iam-admin/quotas?project=demo%26calc+%7C+whoami"
	if got != want {
		t.Fatalf("quotaConsoleURL(special) = %q, want %q", got, want)
	}
}
