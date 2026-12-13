package gcp

import (
	"os/exec"
	"runtime"
	"strings"
	"testing"

	"github.com/skyzea1/cloudrig-slint/internal/config"
)

func TestBuildWindowsBootScriptEscaping(t *testing.T) {
	env := &config.Env{
		Values: map[string]string{
			"TAILSCALE_AUTH_KEY": "tskey-auth-'evil'\nwhoami",
			"TAILSCALE_HOSTNAME": "box'01\r\n",
		},
	}
	script := BuildWindowsBootScript(env)
	if strings.Contains(script, "\nwhoami") {
		t.Fatalf("newline injection was not stripped:\n%s", script)
	}
	if !strings.Contains(script, "--authkey='tskey-auth-''evil''whoami'") {
		t.Fatalf("expected single quotes escaped in authkey, got:\n%s", script)
	}
	if !strings.Contains(script, "--hostname='box''01'") {
		t.Fatalf("expected single quotes escaped in hostname, got:\n%s", script)
	}
}

func TestHelpers(t *testing.T) {
	if got := RegionFromZone("asia-southeast1-b"); got != "asia-southeast1" {
		t.Fatalf("RegionFromZone got %q, want asia-southeast1", got)
	}
	if got := shortName("https://compute.googleapis.com/compute/v1/projects/p/zones/z/machineTypes/g2-standard-4"); got != "g2-standard-4" {
		t.Fatalf("shortName got %q, want g2-standard-4", got)
	}
	if got := GamesDiskName("cloudrig-box"); got != "cloudrig-box-games" {
		t.Fatalf("GamesDiskName got %q", got)
	}
	if got := SchedulePolicyName("cloudrig-box"); got != "cloudrig-box-daily-stop" {
		t.Fatalf("SchedulePolicyName got %q", got)
	}
}

func TestBuildWindowsReinstallScriptHardening(t *testing.T) {
	env := &config.Env{
		Values: map[string]string{
			"WIN_PASSWORD": "MARKER_WIN_PASS_12345",
		},
	}
	script := BuildWindowsReinstallScript(env, true)

	if strings.Contains(script, "set -euxo pipefail") || strings.Contains(script, "set -x") {
		t.Fatalf("BuildWindowsReinstallScript must not enable xtrace:\n%s", script)
	}
	if !strings.Contains(script, "set -euo pipefail\n") {
		t.Fatalf("expected set -euo pipefail in script:\n%s", script)
	}
	umaskIdx := strings.Index(script, "umask 077\n")
	logIdx := strings.Index(script, "/var/log/cloudrig-reinstall.log")
	if umaskIdx == -1 || logIdx == -1 || umaskIdx > logIdx {
		t.Fatalf("expected umask 077 before creating /var/log/cloudrig-reinstall.log:\n%s", script)
	}

	if runtime.GOOS != "windows" {
		var setLine, reinstallLine string
		for _, line := range strings.Split(script, "\n") {
			trimmed := strings.TrimSpace(line)
			if strings.HasPrefix(trimmed, "set -") {
				setLine = trimmed
			}
			if strings.HasPrefix(trimmed, "bash /root/reinstall.sh ") {
				reinstallLine = strings.Replace(trimmed, "bash /root/reinstall.sh", "stub_reinstall", 1)
			}
		}
		if setLine == "" || reinstallLine == "" {
			t.Fatalf("failed to extract set or reinstall line from script:\n%s", script)
		}
		testCmd := setLine + "\nstub_reinstall() { echo 'stub ran'; }\n" + reinstallLine
		out, err := exec.Command("bash", "-c", testCmd).CombinedOutput()
		if err != nil {
			t.Fatalf("bash execution failed: %v\noutput: %s", err, string(out))
		}
		if strings.Contains(string(out), "MARKER_WIN_PASS_12345") {
			t.Fatalf("reinstall script leaked password to stdout/stderr:\n%s", string(out))
		}
	}
}

func TestBuildWindowsBootstrapScriptTranscriptScoping(t *testing.T) {
	env := &config.Env{
		Values: map[string]string{
			"TAILSCALE_AUTH_KEY": "MARKER_TS_KEY_67890",
			"SUNSHINE_USER":      "cloudrig",
			"SUNSHINE_PASS":      "MARKER_SUN_PASS_54321",
		},
	}
	script := BuildWindowsBootstrapScript(env)

	transcriptActive := false
	sawTS := false
	sawSun := false
	for _, line := range strings.Split(script, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "Start-Transcript") {
			transcriptActive = true
		} else if strings.HasPrefix(trimmed, "Stop-Transcript") {
			transcriptActive = false
		}
		if strings.Contains(trimmed, "MARKER_TS_KEY_67890") {
			sawTS = true
			if transcriptActive {
				t.Fatalf("Start-Transcript was active during tailscale --authkey line: %s", trimmed)
			}
		}
		if strings.Contains(trimmed, "MARKER_SUN_PASS_54321") {
			sawSun = true
			if transcriptActive {
				t.Fatalf("Start-Transcript was active during sunshine --creds line: %s", trimmed)
			}
		}
	}
	if !sawTS || !sawSun {
		t.Fatalf("expected both Tailscale and Sunshine credential invocations in script (sawTS=%v, sawSun=%v)", sawTS, sawSun)
	}
}

func TestBuildStartupScriptRestrictsBootstrapLogPermissions(t *testing.T) {
	env := &config.Env{Values: map[string]string{}}
	script, err := BuildStartupScript(env)
	if err != nil {
		t.Fatalf("BuildStartupScript failed: %v", err)
	}
	if !strings.Contains(script, "chmod 600 \"$LOG\"") {
		t.Fatalf("expected chmod 600 on bootstrap log in startup script")
	}
	if !strings.Contains(script, "umask 077") {
		t.Fatalf("expected umask 077 when creating bootstrap log in startup script")
	}
}
