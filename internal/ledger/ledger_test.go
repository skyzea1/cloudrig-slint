package ledger

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/skyzea1/cloudrig-slint/internal/config"
)

func TestLedgerSaveLoadAtomicRoundTrip(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "CloudRig", "spend-ledger.json")

	l, err := Load(path)
	if err != nil {
		t.Fatalf("Load missing file failed: %v", err)
	}
	if len(l.Sessions) != 0 {
		t.Fatalf("expected empty sessions, got %d", len(l.Sessions))
	}

	start := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	stop := start.Add(2 * time.Hour)
	l.RecordStart("gcp", "cloudrig-box", "asia-southeast1-a", "", "n1-standard-4", 0.25, start)
	if !l.RecordStop("gcp", "cloudrig-box", "", stop, "auto-stop") {
		t.Fatal("expected RecordStop to match open session")
	}
	l.UpdateStorage("gcp", ComputeStorageSnapshot("gcp",
		[]DiskUsage{
			{SizeGB: 60, DiskType: "pd-balanced"},
			{SizeGB: 100, DiskType: "pd-ssd"},
		},
		[]SnapshotUsage{
			{StorageMB: 20480, DiskSizeGB: 100}, // 20 GB actual stored * 0.026 = $0.52
		},
		stop,
	))

	if err := l.Save(path); err != nil {
		t.Fatalf("Save failed: %v", err)
	}

	// Ensure no leftover temp files exist
	entries, err := os.ReadDir(filepath.Dir(path))
	if err != nil {
		t.Fatalf("ReadDir failed: %v", err)
	}
	if len(entries) != 1 || entries[0].Name() != "spend-ledger.json" {
		t.Fatalf("unexpected files in ledger dir: %v", entries)
	}

	reloaded, err := Load(path)
	if err != nil {
		t.Fatalf("Load saved file failed: %v", err)
	}
	if len(reloaded.Sessions) != 1 {
		t.Fatalf("expected 1 session, got %d", len(reloaded.Sessions))
	}
	if reloaded.Sessions[0].StopReason != "auto-stop" {
		t.Fatalf("unexpected stop reason: %q", reloaded.Sessions[0].StopReason)
	}
	snap, ok := reloaded.Storage["gcp"]
	if !ok {
		t.Fatal("expected gcp storage snapshot")
	}
	// 60*0.10 + 100*0.17 = 6.00 + 17.00 = 23.00; snapshot 20*0.026 = 0.52 -> 23.52
	if snap.MonthlyDiskUSD != 23.00 {
		t.Fatalf("expected MonthlyDiskUSD=23.00, got %.2f", snap.MonthlyDiskUSD)
	}
	if snap.MonthlySnapUSD != 0.52 {
		t.Fatalf("expected MonthlySnapUSD=0.52, got %.2f", snap.MonthlySnapUSD)
	}
	if snap.MonthlyTotalUSD != 23.52 {
		t.Fatalf("expected MonthlyTotalUSD=23.52, got %.2f", snap.MonthlyTotalUSD)
	}
}

func TestMonthToDateSummaryClampingAndActiveSession(t *testing.T) {
	l := &Ledger{Version: 1, Storage: make(map[string]StorageSnapshot)}

	// Session spanning previous month into December: 2h in Nov + 3h in Dec at $1.00/hr -> $3.00 in Dec
	prevStart := time.Date(2026, 11, 30, 22, 0, 0, 0, time.UTC)
	prevStop := time.Date(2026, 12, 1, 3, 0, 0, 0, time.UTC)
	l.RecordStart("gcp", "box-1", "us-central1-a", "", "g2-standard-4", 1.00, prevStart)
	l.RecordStop("gcp", "box-1", "", prevStop, "manual-stop")

	// Active (unstopped) session running for 1.5h at $0.40/hr -> $0.60
	activeStart := time.Date(2026, 12, 16, 10, 30, 0, 0, time.UTC)
	l.RecordStart("gcp", "box-1", "us-central1-a", "", "g2-standard-4", 0.40, activeStart)

	// AWS session should not affect GCP summary
	l.RecordStart("aws", "aws-box", "ap-southeast-1", "i-123", "g4dn.xlarge", 5.00, activeStart)

	// Storage burn: $31.00/month -> at exact halfway through 31-day December (15.5 days), MTD = $15.50
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	l.UpdateStorage("gcp", StorageSnapshot{
		UpdatedAt:       now,
		MonthlyDiskUSD:  31.00,
		MonthlyTotalUSD: 31.00,
		DiskCount:       2,
	})

	sum := l.MonthToDateSummary("gcp", now)
	if sum.ComputeUSD != 3.60 {
		t.Fatalf("expected ComputeUSD=3.60, got %.2f", sum.ComputeUSD)
	}
	if sum.ActiveSessionUSD != 0.60 {
		t.Fatalf("expected ActiveSessionUSD=0.60, got %.2f", sum.ActiveSessionUSD)
	}
	if sum.StorageUSD != 15.50 {
		t.Fatalf("expected StorageUSD=15.50, got %.2f", sum.StorageUSD)
	}
	if sum.MonthlyStorageBurnUSD != 31.00 {
		t.Fatalf("expected MonthlyStorageBurnUSD=31.00, got %.2f", sum.MonthlyStorageBurnUSD)
	}
	if sum.TotalUSD != 19.10 {
		t.Fatalf("expected TotalUSD=19.10, got %.2f", sum.TotalUSD)
	}
	if sum.SessionCount != 2 {
		t.Fatalf("expected SessionCount=2, got %d", sum.SessionCount)
	}
}

func TestBuildSpendReportIncludesEstimatedAndConsoleURL(t *testing.T) {
	path := filepath.Join(t.TempDir(), "spend-ledger.json")
	t.Setenv("CLOUDRIG_LEDGER_PATH", path)

	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	RecordStartBestEffort("gcp", "my-rig", "asia-southeast1-a", "", "n1-standard-4", 0.50, now.Add(-2*time.Hour))
	RecordStopBestEffort("gcp", "my-rig", "", now, "auto-stop")

	env := &config.Env{Values: map[string]string{"GCP_PROJECT": "demo-proj"}}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()

	rep := BuildSpendReport(ctx, env, "gcp", now)
	if !rep.Available || !rep.Estimated {
		t.Fatalf("expected Available=true and Estimated=true, got %+v", rep)
	}
	if rep.ComputeUSD != 1.00 || rep.TotalUSD != 1.00 {
		t.Fatalf("expected $1.00 compute/total, got compute=%.2f total=%.2f", rep.ComputeUSD, rep.TotalUSD)
	}
	if rep.ConsoleURL != "https://console.cloud.google.com/billing?project=demo-proj" {
		t.Fatalf("unexpected console URL: %q", rep.ConsoleURL)
	}
}
