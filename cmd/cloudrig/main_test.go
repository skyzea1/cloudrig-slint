package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/skyzea1/cloudrig-slint/internal/config"
	"github.com/skyzea1/cloudrig-slint/internal/output"
)

func setupTestEnvFile(t *testing.T, initial map[string]string) string {
	t.Helper()
	envPath := filepath.Join(t.TempDir(), ".env")
	t.Setenv("CLOUDRIG_ENV", envPath)
	t.Setenv("CLOUDRIG_JSON", "")
	t.Setenv("AYIS_JSON", "")
	if len(initial) > 0 {
		env := config.Load(envPath)
		entries := make([][2]string, 0, len(initial))
		for k, v := range initial {
			entries = append(entries, [2]string{k, v})
		}
		if err := env.SetBatch(entries); err != nil {
			t.Fatalf("seed test .env: %v", err)
		}
	}
	return envPath
}

func stubCloudHandlers(t *testing.T) (*[][]string, *[][]string) {
	t.Helper()
	var gcpCalls, awsCalls [][]string
	origGCP, origAWS := gcpHandler, awsHandler
	gcpHandler = func(_ context.Context, _ *config.Env, args []string, _ *output.Out) int {
		gcpCalls = append(gcpCalls, slices.Clone(args))
		return 0
	}
	awsHandler = func(_ context.Context, _ *config.Env, args []string, _ *output.Out) int {
		awsCalls = append(awsCalls, slices.Clone(args))
		return 0
	}
	t.Cleanup(func() {
		gcpHandler = origGCP
		awsHandler = origAWS
	})
	return &gcpCalls, &awsCalls
}

func TestRunTopLevelStopAndDestroyForwardFlags(t *testing.T) {
	ctx := context.Background()

	t.Run("gcp stop forwards name and zone flags", func(t *testing.T) {
		setupTestEnvFile(t, map[string]string{"CLOUD_PROVIDER": "gcp"})
		gcpCalls, awsCalls := stubCloudHandlers(t)

		rc := run(ctx, []string{"stop", "--name", "gaming-vm", "--zone", "us-central1-a"})
		if rc != 0 {
			t.Fatalf("expected rc=0, got %d", rc)
		}
		if len(*awsCalls) != 0 {
			t.Fatalf("expected no AWS calls, got %v", *awsCalls)
		}
		want := []string{"stop", "--name", "gaming-vm", "--zone", "us-central1-a"}
		if len(*gcpCalls) != 1 || !slices.Equal((*gcpCalls)[0], want) {
			t.Fatalf("gcp stop args = %v, want %v", *gcpCalls, want)
		}
	})

	t.Run("aws stop forwards instance-id flag", func(t *testing.T) {
		setupTestEnvFile(t, map[string]string{"CLOUD_PROVIDER": "aws"})
		gcpCalls, awsCalls := stubCloudHandlers(t)

		rc := run(ctx, []string{"stop", "--instance-id", "i-0abc1234567890def"})
		if rc != 0 {
			t.Fatalf("expected rc=0, got %d", rc)
		}
		if len(*gcpCalls) != 0 {
			t.Fatalf("expected no GCP calls, got %v", *gcpCalls)
		}
		want := []string{"stop", "--instance-id", "i-0abc1234567890def"}
		if len(*awsCalls) != 1 || !slices.Equal((*awsCalls)[0], want) {
			t.Fatalf("aws stop args = %v, want %v", *awsCalls, want)
		}
	})

	t.Run("gcp destroy forwards include-disks name and zone flags", func(t *testing.T) {
		setupTestEnvFile(t, map[string]string{"CLOUD_PROVIDER": "gcp"})
		gcpCalls, _ := stubCloudHandlers(t)

		rc := run(ctx, []string{"destroy", "--include-disks", "--name", "gaming-vm", "--zone", "asia-southeast1-b"})
		if rc != 0 {
			t.Fatalf("expected rc=0, got %d", rc)
		}
		want := []string{"destroy", "--include-disks", "--name", "gaming-vm", "--zone", "asia-southeast1-b"}
		if len(*gcpCalls) != 1 || !slices.Equal((*gcpCalls)[0], want) {
			t.Fatalf("gcp destroy args = %v, want %v", *gcpCalls, want)
		}
	})

	t.Run("aws destroy forwards purge flag", func(t *testing.T) {
		setupTestEnvFile(t, map[string]string{"CLOUD_PROVIDER": "aws"})
		_, awsCalls := stubCloudHandlers(t)

		rc := run(ctx, []string{"destroy", "--purge"})
		if rc != 0 {
			t.Fatalf("expected rc=0, got %d", rc)
		}
		want := []string{"destroy", "--purge"}
		if len(*awsCalls) != 1 || !slices.Equal((*awsCalls)[0], want) {
			t.Fatalf("aws destroy args = %v, want %v", *awsCalls, want)
		}
	})
}

func TestRunDispatchAndBuiltins(t *testing.T) {
	ctx := context.Background()

	t.Run("version contract and help succeed", func(t *testing.T) {
		setupTestEnvFile(t, nil)
		for _, args := range [][]string{
			{"--version"},
			{"--contract"},
			{},
			{"help"},
			{"-h"},
			{"--help"},
		} {
			if rc := run(ctx, args); rc != 0 {
				t.Fatalf("run(%v) = %d, want 0", args, rc)
			}
		}
	})

	t.Run("unknown command returns 1", func(t *testing.T) {
		setupTestEnvFile(t, nil)
		if rc := run(ctx, []string{"--json", "not-a-command"}); rc != 1 {
			t.Fatalf("expected rc=1 for unknown command, got %d", rc)
		}
	})

	t.Run("explicit gcp aws status and open routing", func(t *testing.T) {
		setupTestEnvFile(t, map[string]string{"CLOUD_PROVIDER": "aws"})
		gcpCalls, awsCalls := stubCloudHandlers(t)

		if rc := run(ctx, []string{"gcp", "quota"}); rc != 0 {
			t.Fatalf("gcp quota rc=%d", rc)
		}
		if rc := run(ctx, []string{"aws", "discover"}); rc != 0 {
			t.Fatalf("aws discover rc=%d", rc)
		}
		if rc := run(ctx, []string{"status"}); rc != 0 {
			t.Fatalf("status rc=%d", rc)
		}
		if rc := run(ctx, []string{"open"}); rc != 0 {
			t.Fatalf("open rc=%d", rc)
		}

		if len(*gcpCalls) != 1 || !slices.Equal((*gcpCalls)[0], []string{"quota"}) {
			t.Fatalf("unexpected gcp calls: %v", *gcpCalls)
		}
		if len(*awsCalls) != 3 ||
			!slices.Equal((*awsCalls)[0], []string{"discover"}) ||
			!slices.Equal((*awsCalls)[1], []string{"status"}) ||
			!slices.Equal((*awsCalls)[2], []string{"open"}) {
			t.Fatalf("unexpected aws calls: %v", *awsCalls)
		}
	})
}

func TestHandleConfig(t *testing.T) {
	envPath := setupTestEnvFile(t, nil)
	env := config.Load(envPath)

	var stdout, stderr bytes.Buffer
	out := &output.Out{Stdout: &stdout, Stderr: &stderr, JSON: true}

	if rc := handleConfig(env, []string{"set", "CLOUD_PROVIDER", "aws"}, out); rc != 0 {
		t.Fatalf("config set single failed: rc=%d stderr=%s", rc, stderr.String())
	}
	if got := env.Get("CLOUD_PROVIDER"); got != "aws" {
		t.Fatalf("CLOUD_PROVIDER = %q, want aws", got)
	}

	if rc := handleConfig(env, []string{"set", "AWS_REGION=us-east-1", "AWS_INSTANCE_NAME=rig1"}, out); rc != 0 {
		t.Fatalf("config set batch failed: rc=%d stderr=%s", rc, stderr.String())
	}
	if env.Get("AWS_REGION") != "us-east-1" || env.Get("AWS_INSTANCE_NAME") != "rig1" {
		t.Fatalf("batch config values not persisted: region=%q name=%q", env.Get("AWS_REGION"), env.Get("AWS_INSTANCE_NAME"))
	}

	stdout.Reset()
	if rc := handleConfig(env, []string{"list"}, out); rc != 0 {
		t.Fatalf("config list JSON failed: rc=%d", rc)
	}
	var listed map[string]string
	if err := json.Unmarshal(stdout.Bytes(), &listed); err != nil {
		t.Fatalf("unmarshal config list JSON: %v", err)
	}
	if listed["AWS_REGION"] != "us-east-1" {
		t.Fatalf("listed AWS_REGION = %q, want us-east-1", listed["AWS_REGION"])
	}

	if rc := handleConfig(env, []string{"get"}, out); rc != 1 {
		t.Fatalf("config get without key should fail with rc=1, got %d", rc)
	}
	if rc := handleConfig(env, []string{"set"}, out); rc != 1 {
		t.Fatalf("config set without args should fail with rc=1, got %d", rc)
	}
	if rc := handleConfig(env, []string{"unknown"}, out); rc != 1 {
		t.Fatalf("config unknown subcommand should fail with rc=1, got %d", rc)
	}
	if !strings.Contains(stderr.String(), `"t":"error"`) {
		t.Fatalf("expected error NDJSON events in stderr, got: %s", stderr.String())
	}
}

func TestRunLatencyBypassesUnrelatedEnvValidation(t *testing.T) {
	envPath := setupTestEnvFile(t, nil)
	if err := os.WriteFile(envPath, []byte("AWS_DISK_TYPE=invalid-disk\n"), 0o600); err != nil {
		t.Fatalf("write invalid .env: %v", err)
	}

	// Operational commands must still fail fast on invalid .env.
	if rc := run(context.Background(), []string{"status"}); rc != 1 {
		t.Fatalf("expected status to fail on invalid .env, got rc=%d", rc)
	}

	// Latency command should bypass unrelated .env errors and reach handleLatency
	// flag validation (e.g., rejecting an unknown flag rather than failing on AWS_DISK_TYPE).
	var stdout, stderr bytes.Buffer
	env := config.Load(envPath)
	out := &output.Out{Stdout: &stdout, Stderr: &stderr, JSON: true}
	if rc := handleLatency(context.Background(), env, []string{"--provider", "invalid"}, out); rc != 1 {
		t.Fatalf("expected handleLatency to reject unsupported provider, got rc=%d", rc)
	}
	if !strings.Contains(stderr.String(), "unsupported provider") {
		t.Fatalf("expected unsupported provider error, got: %s", stderr.String())
	}
	if rc := run(context.Background(), []string{"latency", "--provider", "invalid"}); rc != 1 {
		t.Fatalf("expected latency with invalid provider to return rc=1, got %d", rc)
	}
}

func TestContainsASCIIFold(t *testing.T) {
	tests := []struct {
		s      string
		needle string
		want   bool
	}{
		{"", "", true},
		{"abc", "", true},
		{"", "a", false},
		{"short", "longer-needle", false},
		{"[CloudRig] Starting", "[cloudrig]", true},
		{"[CLOUDRIG] Starting", "[cloudrig]", true},
		{"running Startup-Script now", "startup-script", true},
		{"ReInstall driver", "reinstall", true},
		{"TailScale connected", "tailscale", true},
		{"SUNSHINE service ready", "sunshine", true},
		{"NVIDIA GeForce RTX", "nvidia", true},
		{"GCEMetadataScripts: finished", "gcemetadatascripts", true},
		{"unrelated boot line", "[cloudrig]", false},
		{"partial cloudrig without brackets", "[cloudrig]", false},
		{"utf8 ✓ NVIDIA driver", "nvidia", true},
		{"suffix match tailscale", "tailscale", true},
	}

	for _, tc := range tests {
		got := containsASCIIFold(tc.s, tc.needle)
		if got != tc.want {
			t.Errorf("containsASCIIFold(%q, %q) = %v, want %v", tc.s, tc.needle, got, tc.want)
		}
	}
}

func TestExtractSerialBootstrapLines(t *testing.T) {
	const waitingMsg = "VM is booting — waiting for first-boot startup script output on Serial Port 1..."

	t.Run("installing", func(t *testing.T) {
		raw := "[cloudrig] Downloading nvidia-driver...\n[cloudrig] Installing nvidia-driver...\n"
		ready, lines := extractSerialBootstrapLines(raw)
		if ready {
			t.Fatalf("expected ready=false while installing")
		}
		if len(lines) != 2 {
			t.Fatalf("expected 2 relevant lines, got %d: %v", len(lines), lines)
		}
	})

	t.Run("ready", func(t *testing.T) {
		raw := "[cloudrig] Installing steam...\n[cloudrig] Bootstrap complete\n"
		ready, failed, lines := parseSerialBootstrapStatus(raw)
		if !ready || failed {
			t.Fatalf("expected ready=true failed=false, got ready=%v failed=%v", ready, failed)
		}
		if len(lines) != 2 {
			t.Fatalf("expected 2 relevant lines, got %d", len(lines))
		}
	})

	t.Run("failed_marker_prevents_ready", func(t *testing.T) {
		raw := strings.Join([]string{
			"[cloudrig] Downloading virtual-display-driver...",
			"Remove-Item -Path 'C:\\cloudrig-ready' -Force",
			"[cloudrig] Bootstrap failed: step=virtual-display-driver exit_code=404 error=Download failed",
		}, "\n")
		ready, failed, lines := parseSerialBootstrapStatus(raw)
		if ready {
			t.Fatalf("expected ready=false on bootstrap failure")
		}
		if !failed {
			t.Fatalf("expected failed=true on bootstrap failure")
		}
		gotReady, _ := extractSerialBootstrapLines(raw)
		if gotReady {
			t.Fatalf("extractSerialBootstrapLines must return ready=false when bootstrap failed")
		}
		foundFailure := false
		for _, l := range lines {
			if strings.Contains(l, "Bootstrap failed") {
				foundFailure = true
			}
		}
		if !foundFailure {
			t.Fatalf("expected failure line to be included in extracted lines: %v", lines)
		}
	})

	t.Run("cloudrig_failed_file_prevents_ready", func(t *testing.T) {
		raw := "[cloudrig] Bootstrap complete\nWrote C:\\cloudrig-failed due to installer exit code 1603\n"
		ready, failed, _ := parseSerialBootstrapStatus(raw)
		if ready || !failed {
			t.Fatalf("expected ready=false failed=true when C:\\cloudrig-failed appears after ready, got ready=%v failed=%v", ready, failed)
		}
	})

	t.Run("cleanup_line_does_not_trigger_ready", func(t *testing.T) {
		raw := "if not exist \"C:\\cloudrig-ready\" (\n  powershell.exe -File bootstrap.ps1\n)\n"
		ready, failed, _ := parseSerialBootstrapStatus(raw)
		if ready || failed {
			t.Fatalf("expected ready=false failed=false for SetupComplete.cmd check, got ready=%v failed=%v", ready, failed)
		}
	})

	t.Run("empty and whitespace-only inputs", func(t *testing.T) {
		for _, raw := range []string{"", "   ", "\n\n\r\n  \t \r\n", "\r\r\r"} {
			ready, lines := extractSerialBootstrapLines(raw)
			if ready {
				t.Errorf("raw=%q: got ready=true, want false", raw)
			}
			want := []string{waitingMsg}
			if !slices.Equal(lines, want) {
				t.Errorf("raw=%q: got lines=%q, want %q", raw, lines, want)
			}
		}
	})

	t.Run("readiness markers", func(t *testing.T) {
		cases := []struct {
			name string
			raw  string
			want bool
		}{
			{"bootstrap complete", "[cloudrig] Bootstrap complete\n", true},
			{"windows path ready marker", "Created C:\\cloudrig-ready\n", true},
			{"plain ready marker", "marker: cloudrig-ready\n", true},
			{"not ready", "[cloudrig] Installing drivers...\n", false},
		}
		for _, tc := range cases {
			ready, _ := extractSerialBootstrapLines(tc.raw)
			if ready != tc.want {
				t.Errorf("%s: got ready=%v, want %v", tc.name, ready, tc.want)
			}
		}
	})

	t.Run("readiness marker earlier than last 40 relevant lines", func(t *testing.T) {
		var b strings.Builder
		b.WriteString("Created C:\\cloudrig-ready\n")
		for i := 1; i <= 50; i++ {
			fmt.Fprintf(&b, "[cloudrig] step %d\n", i)
		}
		ready, lines := extractSerialBootstrapLines(b.String())
		if !ready {
			t.Fatalf("got ready=false, want true when marker precedes last 40 relevant lines")
		}
		if len(lines) != 40 {
			t.Fatalf("got %d lines, want 40", len(lines))
		}
		if lines[0] != "[cloudrig] step 11" || lines[39] != "[cloudrig] step 50" {
			t.Fatalf("got range [%q .. %q], want [[cloudrig] step 11 .. [cloudrig] step 50]", lines[0], lines[39])
		}
	})

	t.Run("mixed-case keywords and filtering", func(t *testing.T) {
		raw := strings.Join([]string{
			"BIOS POST OK",
			"  [CloudRig] init  ",
			"random noise",
			"Running STARTUP-SCRIPT phase 1",
			"Attempting ReInstall of display adapter",
			"TailScale up succeeded",
			"SUNSHINE listening on 47989",
			"NVIDIA SMI OK",
			"GCEMetadataScripts: done",
			"more noise",
		}, "\n")

		ready, lines := extractSerialBootstrapLines(raw)
		if ready {
			t.Fatalf("got ready=true, want false")
		}
		want := []string{
			"[CloudRig] init",
			"Running STARTUP-SCRIPT phase 1",
			"Attempting ReInstall of display adapter",
			"TailScale up succeeded",
			"SUNSHINE listening on 47989",
			"NVIDIA SMI OK",
			"GCEMetadataScripts: done",
		}
		if !slices.Equal(lines, want) {
			t.Fatalf("got lines=%q, want %q", lines, want)
		}
	})

	t.Run("CRLF and interior carriage returns", func(t *testing.T) {
		raw := "  [cloudrig] downloading 10%\r50%\r100%  \r\n" +
			"progress\r\rupdate\r\n" +
			"  NVIDIA\r driver\r installed\r\n\r\n"

		ready, lines := extractSerialBootstrapLines(raw)
		if ready {
			t.Fatalf("got ready=true, want false")
		}
		want := []string{
			"[cloudrig] downloading 10%50%100%",
			"NVIDIA driver installed",
		}
		if !slices.Equal(lines, want) {
			t.Fatalf("got lines=%q, want %q", lines, want)
		}
	})

	t.Run("fallback non-empty lines truncated to last 40 in chronological order", func(t *testing.T) {
		var b strings.Builder
		for i := 1; i <= 55; i++ {
			fmt.Fprintf(&b, "boot message %d\r\n", i)
		}
		b.WriteString("\n  \r\n")

		ready, lines := extractSerialBootstrapLines(b.String())
		if ready {
			t.Fatalf("got ready=true, want false")
		}
		if len(lines) != 40 {
			t.Fatalf("got %d lines, want 40", len(lines))
		}
		if lines[0] != "boot message 16" || lines[39] != "boot message 55" {
			t.Fatalf("got range [%q .. %q], want [boot message 16 .. boot message 55]", lines[0], lines[39])
		}
	})

	t.Run("early relevant line still wins over more than 40 trailing non-empty lines", func(t *testing.T) {
		var b strings.Builder
		b.WriteString("GCEMetadataScripts: starting\n")
		for i := 1; i <= 60; i++ {
			fmt.Fprintf(&b, "generic kernel line %d\n", i)
		}
		ready, lines := extractSerialBootstrapLines(b.String())
		if ready {
			t.Fatalf("got ready=true, want false")
		}
		want := []string{"GCEMetadataScripts: starting"}
		if !slices.Equal(lines, want) {
			t.Fatalf("got lines=%q, want %q", lines, want)
		}
	})
}

func BenchmarkExtractSerialBootstrapLines1MiB(b *testing.B) {
	var sb strings.Builder
	sb.Grow(1024 * 1024)
	for i := 0; sb.Len() < 1024*1024; i++ {
		switch i % 25 {
		case 0:
			fmt.Fprintf(&sb, "2026-01-01T00:00:00Z [CloudRig] Bootstrap step %05d: checking NVIDIA / Tailscale / Sunshine status\r\n", i)
		case 12:
			fmt.Fprintf(&sb, "2026-01-01T00:00:00Z GCEMetadataScripts: windows-startup-script-ps1 progress %05d\r\n", i)
		default:
			fmt.Fprintf(&sb, "2026-01-01T00:00:00Z kernel: pci 0000:00:%02x.0: generic serial console boot line payload %05d\r\n", i%32, i)
		}
	}
	raw := sb.String()

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		ready, lines := extractSerialBootstrapLines(raw)
		if ready || len(lines) != 40 {
			b.Fatalf("unexpected result: ready=%v len=%d", ready, len(lines))
		}
	}
}
