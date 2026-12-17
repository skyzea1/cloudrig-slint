package stream

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestParseBootstrapLogOutputLinuxSSHFailed(t *testing.T) {
	raw := strings.Join([]string{
		"__FAILED__",
		"__FAIL_META_BEGIN__",
		"timestamp=2026-12-15T12:00:00Z",
		"step=sunshine",
		"index=6",
		"total=8",
		"exit_code=22",
		"error=Download failed for sunshine (HTTP 503). Ready marker was skipped.",
		"__FAIL_META_END__",
		"__STAGES_BEGIN__",
		"[cloudrig:stage] id=tailscale index=1 total=8 state=ok msg=Tailscale VPN connected",
		"[cloudrig:stage] id=desktop-audio index=2 total=8 state=ok msg=Desktop and audio packages installed",
		"[cloudrig:stage] id=gamer-user index=3 total=8 state=ok msg=Gamer user and permissions configured",
		"[cloudrig:stage] id=games-disk index=4 total=8 state=ok msg=No secondary games disk attached",
		"[cloudrig:stage] id=nvidia-display index=5 total=8 state=ok msg=NVIDIA driver configured",
		"[cloudrig:stage] id=sunshine index=6 total=8 state=running msg=Installing Sunshine streaming server",
		"[cloudrig:stage] id=sunshine index=6 total=8 state=failed msg=Download failed for sunshine (HTTP 503). Ready marker was skipped.",
		"__STAGES_END__",
		"[cloudrig] [6/8] Installing Sunshine streaming server...",
		"curl: (22) The requested URL returned error: 503",
		"[cloudrig] Bootstrap failed: step=sunshine exit_code=22 error=Download failed for sunshine (HTTP 503). Ready marker was skipped.",
	}, "\n")

	bs := parseBootstrapLogOutput("100.64.0.10", raw)
	if bs.Ready {
		t.Fatalf("expected Ready=false on failure")
	}
	if !bs.Failed {
		t.Fatalf("expected Failed=true")
	}
	if bs.OverallState != "failed" {
		t.Fatalf("OverallState = %q, want failed", bs.OverallState)
	}
	if bs.Source != "SSH" {
		t.Fatalf("Source = %q, want SSH", bs.Source)
	}
	if bs.FailedStage != "Stage 6 of 8 failed: Sunshine Streaming Server" {
		t.Fatalf("FailedStage = %q", bs.FailedStage)
	}
	if !strings.Contains(bs.FailureReason, "HTTP 503") {
		t.Fatalf("FailureReason = %q, want HTTP 503", bs.FailureReason)
	}
	if bs.RecoveryHint == "" {
		t.Fatalf("expected non-empty RecoveryHint")
	}
	if len(bs.Stages) != 8 {
		t.Fatalf("len(Stages) = %d, want 8", len(bs.Stages))
	}
	for i := 0; i < 5; i++ {
		if bs.Stages[i].State != "ok" {
			t.Errorf("stage %d (%s) state = %q, want ok", i+1, bs.Stages[i].ID, bs.Stages[i].State)
		}
	}
	if bs.Stages[5].State != "failed" {
		t.Errorf("stage 6 state = %q, want failed", bs.Stages[5].State)
	}
	if bs.Stages[6].State != "skipped" || bs.Stages[7].State != "skipped" {
		t.Errorf("stages 7-8 states = %q, %q; want skipped, skipped", bs.Stages[6].State, bs.Stages[7].State)
	}
	if len(bs.Lines) != 3 {
		t.Errorf("expected 3 raw console lines (no internal markers), got %d: %#v", len(bs.Lines), bs.Lines)
	}
}

func TestParseBootstrapLogOutputLinuxSSHDegraded(t *testing.T) {
	raw := strings.Join([]string{
		"__READY__",
		"__STAGES_BEGIN__",
		"[cloudrig:stage] id=tailscale index=1 total=8 state=ok msg=Tailscale VPN connected",
		"[cloudrig:stage] id=desktop-audio index=2 total=8 state=ok msg=Desktop installed",
		"[cloudrig:stage] id=gamer-user index=3 total=8 state=ok msg=Gamer user configured",
		"[cloudrig:stage] id=games-disk index=4 total=8 state=warn msg=Mounted persistent games disk but online resize2fs failed",
		"[cloudrig:stage] id=nvidia-display index=5 total=8 state=ok msg=NVIDIA driver configured",
		"[cloudrig:stage] id=sunshine index=6 total=8 state=ok msg=Sunshine configured",
		"[cloudrig:stage] id=steam index=7 total=8 state=warn msg=Steam install failed (optional)",
		"[cloudrig:stage] id=watchdog index=8 total=8 state=ok msg=Watchdog installed",
		"__STAGES_END__",
		"[cloudrig] Bootstrap complete",
	}, "\n")

	bs := parseBootstrapLogOutput("100.64.0.10", raw)
	if !bs.Ready || bs.Failed {
		t.Fatalf("expected Ready=true Failed=false for degraded ready, got Ready=%v Failed=%v", bs.Ready, bs.Failed)
	}
	if bs.OverallState != "degraded" {
		t.Fatalf("OverallState = %q, want degraded", bs.OverallState)
	}
	if bs.Stages[3].State != "warn" || bs.Stages[6].State != "warn" {
		t.Fatalf("expected warn states on stages 4 and 7, got %q and %q", bs.Stages[3].State, bs.Stages[6].State)
	}
}

func TestParseBootstrapLogOutputWindowsSSHSubStepFailureAndRedaction(t *testing.T) {
	raw := strings.Join([]string{
		"__FAILED__",
		"__FAIL_META_BEGIN__",
		"timestamp=2026-12-15T12:00:00Z",
		"step=tailscale-auth",
		"index=8",
		"total=12",
		"exit_code=1",
		"error=tailscale up --authkey=tskey-auth-kSecret12345 failed",
		"__FAIL_META_END__",
		"__STAGES_BEGIN__",
		"[cloudrig:stage] id=power-plan index=1 total=12 state=ok msg=Power plan configured",
		"[cloudrig:stage] id=firewall index=2 total=12 state=ok msg=Windows Firewall rules configured",
		"[cloudrig:stage] id=nvidia-driver index=3 total=12 state=ok msg=NVIDIA GPU driver ready",
		"[cloudrig:stage] id=virtual-display-driver index=4 total=12 state=ok msg=Virtual Display Driver configured",
		"[cloudrig:stage] id=gaming-runtimes index=5 total=12 state=ok msg=Gaming runtimes installed",
		"[cloudrig:stage] id=vb-audio index=6 total=12 state=ok msg=VB-Audio Virtual Cable ready",
		"[cloudrig:stage] id=cloudrig-boot-task index=7 total=12 state=ok msg=Boot task ready",
		"[cloudrig:stage] id=tailscale index=8 total=12 state=running msg=Authenticating Tailscale VPN (tailscale-auth)",
		"[cloudrig:stage] id=tailscale-auth index=8 total=12 state=failed msg=tailscale up --authkey=tskey-auth-kSecret12345 failed",
		"__STAGES_END__",
		"[cloudrig] Bootstrap failed: step=tailscale-auth exit_code=1 error=tailscale up --authkey=tskey-auth-kSecret12345 failed",
	}, "\n")

	bs := parseBootstrapLogOutput("100.64.0.20", raw)
	if bs.Ready || !bs.Failed || bs.OverallState != "failed" {
		t.Fatalf("expected failed Windows bootstrap, got ready=%v failed=%v overall=%q", bs.Ready, bs.Failed, bs.OverallState)
	}
	if len(bs.Stages) != 12 {
		t.Fatalf("len(Stages) = %d, want 12", len(bs.Stages))
	}
	if bs.Stages[7].ID != "tailscale" || bs.Stages[7].State != "failed" {
		t.Fatalf("stage 8 = %+v, want tailscale failed", bs.Stages[7])
	}
	if bs.Stages[8].State != "skipped" || bs.Stages[11].State != "skipped" {
		t.Fatalf("expected stages 9..12 skipped, got stage9=%q stage12=%q", bs.Stages[8].State, bs.Stages[11].State)
	}
	if strings.Contains(bs.FailureReason, "tskey-auth-kSecret12345") || strings.Contains(bs.Stages[7].Message, "tskey-auth-kSecret12345") {
		t.Fatalf("secret leaked in FailureReason=%q or Stage.Message=%q", bs.FailureReason, bs.Stages[7].Message)
	}
	if !strings.Contains(bs.RecoveryHint, "TAILSCALE_AUTH_KEY") {
		t.Fatalf("expected Tailscale recovery hint, got %q", bs.RecoveryHint)
	}
}

func TestParseConsoleBootstrapStatusGCPSerialAndAWSConsole(t *testing.T) {
	t.Run("GCP Serial Port 1 with timestamp prefix and early stage markers beyond 40 lines", func(t *testing.T) {
		var b strings.Builder
		b.WriteString("2026-12-15T12:00:01Z google_metadata_script_runner[400]: [cloudrig:stage] id=tailscale index=1 total=8 state=ok msg=Tailscale VPN connected\n")
		b.WriteString("2026-12-15T12:00:05Z google_metadata_script_runner[400]: [cloudrig:stage] id=desktop-audio index=2 total=8 state=ok msg=Desktop installed\n")
		for i := 0; i < 45; i++ {
			b.WriteString("2026-12-15T12:00:10Z startup-script: Unpacking package...\n")
		}
		b.WriteString("2026-12-15T12:01:00Z google_metadata_script_runner[400]: [cloudrig:stage] id=gamer-user index=3 total=8 state=running msg=Configuring gamer user\n")

		bs := ParseConsoleBootstrapStatus("34.1.2.3", "GCP Serial", b.String())
		if bs.Ready || bs.Failed || bs.OverallState != "installing" {
			t.Fatalf("expected installing state, got ready=%v failed=%v overall=%q", bs.Ready, bs.Failed, bs.OverallState)
		}
		if bs.Source != "GCP Serial" {
			t.Fatalf("Source = %q, want GCP Serial", bs.Source)
		}
		if len(bs.Stages) != 8 {
			t.Fatalf("len(Stages) = %d, want 8", len(bs.Stages))
		}
		if bs.Stages[0].State != "ok" || bs.Stages[1].State != "ok" || bs.Stages[2].State != "running" || bs.Stages[3].State != "pending" {
			t.Fatalf("unexpected stage states: 1=%q 2=%q 3=%q 4=%q", bs.Stages[0].State, bs.Stages[1].State, bs.Stages[2].State, bs.Stages[3].State)
		}
		if len(bs.Lines) > 40 {
			t.Fatalf("expected at most 40 lines, got %d", len(bs.Lines))
		}
	})

	t.Run("AWS Console Windows reinstall milestones", func(t *testing.T) {
		raw := strings.Join([]string{
			"[cloudrig:stage] id=reinstall-stage index=1 total=3 state=ok msg=Staged handoff payloads",
			"[cloudrig:stage] id=reinstall-convert index=2 total=3 state=running msg=Running reinstall.sh windows mode",
		}, "\n")

		bs := ParseConsoleBootstrapStatus("i-0123456789abcdef0", "AWS Console", raw)
		if bs.Source != "AWS Console" {
			t.Fatalf("Source = %q, want AWS Console", bs.Source)
		}
		if len(bs.Stages) != 3 {
			t.Fatalf("len(Stages) = %d, want 3", len(bs.Stages))
		}
		if bs.Stages[0].State != "ok" || bs.Stages[1].State != "running" || bs.Stages[2].State != "pending" {
			t.Fatalf("unexpected reinstall stages: %+v", bs.Stages)
		}
	})
}

func TestParseLegacyMarkerlessLogsFallback(t *testing.T) {
	t.Run("legacy Linux [1/8]..[4/8] logs", func(t *testing.T) {
		raw := strings.Join([]string{
			"__INSTALLING__",
			"[cloudrig] [1/8] Installing Tailscale VPN...",
			"[cloudrig] [2/8] Installing desktop, audio, and system packages...",
			"[cloudrig] [2/8] Configuring gamer user...",
			"[cloudrig] [4/8] Configuring NVIDIA desktop driver and headless virtual display...",
		}, "\n")

		bs := parseBootstrapLogOutput("100.64.0.10", raw)
		if bs.OverallState != "installing" {
			t.Fatalf("OverallState = %q, want installing", bs.OverallState)
		}
		if len(bs.Stages) != 8 {
			t.Fatalf("len(Stages) = %d, want 8", len(bs.Stages))
		}
		if bs.Stages[0].State != "ok" || bs.Stages[3].State != "ok" || bs.Stages[4].State != "running" || bs.Stages[5].State != "pending" {
			t.Fatalf("unexpected legacy Linux stages: 1=%q 4=%q 5=%q 6=%q", bs.Stages[0].State, bs.Stages[3].State, bs.Stages[4].State, bs.Stages[5].State)
		}
	})

	t.Run("legacy Windows installer logs with failure", func(t *testing.T) {
		raw := strings.Join([]string{
			"[cloudrig] Downloading nvidia-driver...",
			"[cloudrig] Installing nvidia-driver...",
			"[cloudrig] Downloading sunshine...",
			"[cloudrig] Bootstrap failed: step=sunshine exit_code=503 error=Download failed for sunshine (HTTP 503)",
		}, "\n")

		bs := ParseConsoleBootstrapStatus("35.1.2.3", "GCP Serial", raw)
		if !bs.Failed || bs.Ready || bs.OverallState != "failed" {
			t.Fatalf("expected failed legacy Windows status, got ready=%v failed=%v overall=%q", bs.Ready, bs.Failed, bs.OverallState)
		}
		if len(bs.Stages) != 12 {
			t.Fatalf("len(Stages) = %d, want 12", len(bs.Stages))
		}
		if bs.Stages[8].ID != "sunshine" || bs.Stages[8].State != "failed" {
			t.Fatalf("stage 9 = %+v, want sunshine failed", bs.Stages[8])
		}
	})
}

func TestBootstrapStatusJSONBackwardCompatibility(t *testing.T) {
	bs := &BootstrapStatus{
		Host:          "100.64.0.10",
		Ready:         false,
		Failed:        true,
		OverallState:  "failed",
		Source:        "SSH",
		FailedStage:   "Stage 6 of 8 failed: Sunshine Streaming Server",
		FailureReason: "Download failed for sunshine (HTTP 503)",
		RecoveryHint:  "Check network connectivity.",
		Stages: []BootstrapStage{
			{ID: "tailscale", Name: "Tailscale VPN", Index: 1, Total: 8, State: "ok"},
		},
		Lines: []string{"line 1"},
	}

	data, err := json.Marshal(bs)
	if err != nil {
		t.Fatalf("json.Marshal failed: %v", err)
	}
	var m map[string]any
	if err := json.Unmarshal(data, &m); err != nil {
		t.Fatalf("json.Unmarshal failed: %v", err)
	}
	for _, key := range []string{"host", "ready", "failed", "overall_state", "source", "stages", "failed_stage", "failure_reason", "recovery_hint", "lines"} {
		if _, ok := m[key]; !ok {
			t.Errorf("JSON output missing expected key %q: %s", key, string(data))
		}
	}
}
