package gcp

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/skyzea1/cloudrig-slint/internal/config"
)

func TestLinuxBootstrapScriptStageMarkersAndNoDuplicateStage2(t *testing.T) {
	script, err := BuildStartupScript(&config.Env{Values: map[string]string{
		"TAILSCALE_AUTH_KEY": "tskey-auth-test-12345",
		"TAILSCALE_HOSTNAME": "cloudrig-test",
		"SUNSHINE_USER":      "cloudrig",
		"SUNSHINE_PASS":      "TestPass123!",
	}})
	if err != nil {
		t.Fatalf("BuildStartupScript failed: %v", err)
	}

	if got := strings.Count(script, "[2/8]"); got != 1 {
		t.Fatalf("expected exactly one [2/8] marker in lib/bootstrap.sh, got %d", got)
	}
	for _, want := range []string{
		`begin_stage "tailscale" 1 8`,
		`begin_stage "desktop-audio" 2 8`,
		`begin_stage "gamer-user" 3 8`,
		`begin_stage "games-disk" 4 8`,
		`begin_stage "nvidia-display" 5 8`,
		`begin_stage "sunshine" 6 8`,
		`begin_stage "steam" 7 8`,
		`begin_stage "watchdog" 8 8`,
		`FAILED_FILE="/var/lib/cloudrig/cloudrig-failed"`,
		`trap 'on_bootstrap_err $? $LINENO' ERR`,
		`[cloudrig:stage] id=${id} index=${idx} total=${total} state=${state} msg=${msg}`,
	} {
		if !strings.Contains(script, want) {
			t.Errorf("Linux bootstrap script missing %q", want)
		}
	}
}

func TestLinuxBootstrapScriptFailFastTrapBehavioral(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("bash behavioral test runs on Unix")
	}
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash not found in PATH")
	}

	script, err := BuildStartupScript(&config.Env{Values: map[string]string{}})
	if err != nil {
		t.Fatalf("BuildStartupScript failed: %v", err)
	}
	startIdx := strings.Index(script, `FAILED_FILE="/var/lib/cloudrig/cloudrig-failed"`)
	endIdx := strings.Index(script, `trap 'on_bootstrap_err $? $LINENO' ERR`)
	if startIdx < 0 || endIdx < 0 || endIdx <= startIdx {
		t.Fatalf("could not locate fail-fast trap block in lib/bootstrap.sh")
	}
	trapBlock := script[startIdx : endIdx+len(`trap 'on_bootstrap_err $? $LINENO' ERR`)]

	cases := []struct {
		name     string
		step     string
		index    string
		errMsg   string
		failCode int
	}{
		{
			name:     "simulated Tailscale join failure",
			step:     "tailscale",
			index:    "1",
			errMsg:   "Tailscale join failed -- verify TAILSCALE_AUTH_KEY is reusable and not expired",
			failCode: 1,
		},
		{
			name:     "simulated Sunshine download failure",
			step:     "sunshine",
			index:    "6",
			errMsg:   "Download failed for sunshine",
			failCode: 22,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tmpDir := t.TempDir()
			readyFile := filepath.Join(tmpDir, "cloudrig-ready")
			failedFile := filepath.Join(tmpDir, "cloudrig-failed")

			harness := strings.Join([]string{
				"set -Eeuo pipefail",
				"READY_FILE=" + shellSingleQuote(readyFile),
				strings.Replace(trapBlock, `FAILED_FILE="/var/lib/cloudrig/cloudrig-failed"`, `FAILED_FILE=`+shellSingleQuote(failedFile), 1),
				`begin_stage ` + shellSingleQuote(tc.step) + ` ` + tc.index + ` 8 "Starting"`,
				`CURRENT_ERROR=` + shellSingleQuote(tc.errMsg),
				`(exit ` + strings.TrimSpace(string(rune('0'+tc.failCode/10))) + string(rune('0'+tc.failCode%10)) + `)`,
				`touch "$READY_FILE"`,
			}, "\n")

			out, err := exec.Command("bash", "-c", harness).CombinedOutput()
			if err == nil {
				t.Fatalf("expected non-zero exit on simulated %s failure, got nil (output: %s)", tc.step, string(out))
			}
			if _, statErr := os.Stat(readyFile); !os.IsNotExist(statErr) {
				t.Fatalf("ready marker %s must not be created on failure", readyFile)
			}
			failData, readErr := os.ReadFile(failedFile)
			if readErr != nil {
				t.Fatalf("expected failure marker %s to be written: %v\noutput:\n%s", failedFile, readErr, string(out))
			}
			failStr := string(failData)
			for _, want := range []string{
				"step=" + tc.step,
				"index=" + tc.index,
				"total=8",
				"error=" + tc.errMsg,
			} {
				if !strings.Contains(failStr, want) {
					t.Errorf("cloudrig-failed missing %q:\n%s", want, failStr)
				}
			}
			if !strings.Contains(string(out), "[cloudrig:stage] id="+tc.step+" index="+tc.index+" total=8 state=failed") {
				t.Errorf("output missing failed stage marker:\n%s", string(out))
			}
		})
	}
}

func TestBuildWindowsBootstrapScriptStageMarkers(t *testing.T) {
	env := &config.Env{Values: map[string]string{
		"TAILSCALE_AUTH_KEY": "tskey-auth-test-12345",
		"TAILSCALE_HOSTNAME": "cloudrig-win",
		"SUNSHINE_USER":      "cloudrig",
		"SUNSHINE_PASS":      "WinPass123!",
	}}
	script := BuildWindowsBootstrapScript(env)

	if !strings.Contains(script, "$ErrorActionPreference = 'Stop'") {
		t.Fatalf("BuildWindowsBootstrapScript must preserve $ErrorActionPreference = 'Stop'")
	}
	if !strings.Contains(script, `C:\cloudrig-failed`) {
		t.Fatalf("BuildWindowsBootstrapScript must preserve C:\\cloudrig-failed")
	}

	wantMarkers := []string{
		"Write-CloudRigStage -Id 'power-plan' -Index 1",
		"Write-CloudRigStage -Id 'firewall' -Index 2",
		"Write-CloudRigStage -Id 'nvidia-driver' -Index 3",
		"Write-CloudRigStage -Id 'virtual-display-driver' -Index 4",
		"Write-CloudRigStage -Id 'gaming-runtimes' -Index 5",
		"Write-CloudRigStage -Id 'vb-audio' -Index 6",
		"Write-CloudRigStage -Id 'tailscale' -Index 7",
		"tailscale-auth",
		"Write-CloudRigStage -Id 'sunshine' -Index 8",
		"sunshine-config",
		"sunshine-creds",
		"Write-CloudRigStage -Id 'steam' -Index 9",
		"Write-CloudRigStage -Id 'games-disk' -Index 10",
		"Write-CloudRigStage -Id 'cloudrig-boot-task' -Index 11",
		"Write-CloudRigStage -Id 'cloudrig-watchdog' -Index 12",
		"[cloudrig:stage] id=$Id index=$Index total=$($script:CurrentStepTotal) state=$State msg=$clean",
	}
	for _, want := range wantMarkers {
		if !strings.Contains(script, want) {
			t.Errorf("BuildWindowsBootstrapScript missing %q", want)
		}
	}
}

func TestBuildWindowsReinstallScriptStageMarkers(t *testing.T) {
	env := &config.Env{Values: map[string]string{
		"WIN_PASSWORD":       "WinPass123!",
		"TAILSCALE_AUTH_KEY": "tskey-auth-test-12345",
		"SUNSHINE_PASS":      "SunPass123!",
	}}
	script := BuildWindowsReinstallScript(env, true, "")
	for _, want := range []string{
		"[cloudrig:stage] id=reinstall-stage index=1 total=3 state=running",
		"[cloudrig:stage] id=reinstall-stage index=1 total=3 state=ok",
		"[cloudrig:stage] id=reinstall-convert index=2 total=3 state=running",
		"[cloudrig:stage] id=reinstall-convert index=2 total=3 state=ok",
		"[cloudrig:stage] id=reinstall-handoff index=3 total=3 state=running",
		"[cloudrig:stage] id=reinstall-handoff index=3 total=3 state=ok",
	} {
		if !strings.Contains(script, want) {
			t.Errorf("BuildWindowsReinstallScript missing %q", want)
		}
	}
}
