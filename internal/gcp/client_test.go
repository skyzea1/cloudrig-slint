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

func TestBuildStartupScriptQuotingAndHardening(t *testing.T) {
	env := &config.Env{
		Values: map[string]string{
			"TAILSCALE_AUTH_KEY":     "tskey-auth-$(id)`whoami`$HOME'quote'\ninjected",
			"TAILSCALE_HOSTNAME":     "rig-$USER'01\r\n",
			"GAME_IDLE_MIN":          "15$(touch /tmp/pwn)",
			"GAME_MAX_SESSION_HOURS": "6`id`",
			"SUNSHINE_USER":          "admin'$(whoami)",
			"SUNSHINE_PASS":          `p@ss'word"$HOME$(id)` + "`uname`",
			"GAME_RES":               "2560x1440",
		},
	}

	script, err := BuildStartupScript(env)
	if err != nil {
		t.Fatalf("BuildStartupScript returned error: %v", err)
	}

	// Verify all 7 exports use single quotes, not double quotes, and strip newlines.
	wantLines := []string{
		`export CLOUDRIG_TS_AUTH_KEY='tskey-auth-$(id)` + "`whoami`" + `$HOME'\''quote'\''injected'`,
		`export CLOUDRIG_TS_HOSTNAME='rig-$USER'\''01'`,
		`export CLOUDRIG_IDLE_MIN='15$(touch /tmp/pwn)'`,
		`export CLOUDRIG_MAX_SESSION_HOURS='6` + "`id`" + `'`,
		`export CLOUDRIG_SUNSHINE_USER='admin'\''$(whoami)'`,
		`export CLOUDRIG_SUNSHINE_PASS='p@ss'\''word"$HOME$(id)` + "`uname`" + `'`,
		`export CLOUDRIG_GAME_RES='2560x1440'`,
	}
	for _, want := range wantLines {
		if !strings.Contains(script, want) {
			t.Errorf("expected script to contain %q\nheader:\n%s", want, script[:min(len(script), 500)])
		}
	}
	if strings.Contains(script, "\ninjected") {
		t.Fatalf("newline injection was not stripped from startup script header")
	}

	// Verify embedded bootstrap.sh hardening.
	requiredSnippets := []string{
		`READY_FILE="/var/lib/cloudrig/cloudrig-ready"`,
		`if [ -f "$READY_FILE" ]; then`,
		`if [ ! -f /home/gamer/.config/sunshine/sunshine.conf ]; then`,
		`runuser -u gamer -- sunshine --creds "$SUNSHINE_USER" "$SUNSHINE_PASS"`,
		`IDLE_LIMIT='${IDLE_MIN}'`,
		`MAX_SESSION_HOURS='${MAX_SESSION_HOURS}'`,
		`Virtual     ${GAME_RES_W} ${GAME_RES_H}`,
		`Modes      "${GAME_RES}"`,
		`touch "$READY_FILE"`,
	}
	for _, snippet := range requiredSnippets {
		if !strings.Contains(script, snippet) {
			t.Errorf("expected bootstrap script to contain %q", snippet)
		}
	}
	if strings.Contains(script, "su - gamer -c") {
		t.Errorf("expected legacy su - gamer -c invocation to be removed")
	}

	readyIdx := strings.Index(script, `touch "$READY_FILE"`)
	rebootIdx := strings.Index(script, `/sbin/reboot`)
	if readyIdx == -1 || rebootIdx == -1 || readyIdx >= rebootIdx {
		t.Errorf("expected touch \"$READY_FILE\" (idx %d) before /sbin/reboot (idx %d)", readyIdx, rebootIdx)
	}

	// On Unix with bash available, execute the generated header to prove no shell expansion occurs.
	if runtime.GOOS != "windows" {
		if _, err := exec.LookPath("bash"); err == nil {
			headerEnd := strings.Index(script, "\n#!/usr/bin/env bash")
			if headerEnd == -1 {
				t.Fatalf("could not locate end of generated export header")
			}
			header := script[:headerEnd]
			probe := header + "\n" + `printf '%s\0%s\0%s\0%s\0%s\0%s\0%s' "$CLOUDRIG_TS_AUTH_KEY" "$CLOUDRIG_TS_HOSTNAME" "$CLOUDRIG_IDLE_MIN" "$CLOUDRIG_MAX_SESSION_HOURS" "$CLOUDRIG_SUNSHINE_USER" "$CLOUDRIG_SUNSHINE_PASS" "$CLOUDRIG_GAME_RES"`
			out, err := exec.Command("bash", "-c", probe).CombinedOutput()
			if err != nil {
				t.Fatalf("bash evaluation of startup header failed: %v\noutput: %s", err, out)
			}
			parts := strings.Split(string(out), "\x00")
			wantVals := []string{
				"tskey-auth-$(id)`whoami`$HOME'quote'injected",
				"rig-$USER'01",
				"15$(touch /tmp/pwn)",
				"6`id`",
				"admin'$(whoami)",
				`p@ss'word"$HOME$(id)` + "`uname`",
				"2560x1440",
			}
			if len(parts) != len(wantVals) {
				t.Fatalf("got %d exported values, want %d", len(parts), len(wantVals))
			}
			for i, want := range wantVals {
				if parts[i] != want {
					t.Errorf("export[%d] = %q, want %q", i, parts[i], want)
				}
			}
		}
	}
}

func TestBootstrapGuardAndValidationBehavior(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("bash behavioral test runs on Unix")
	}
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash not found in PATH")
	}

	script, err := BuildStartupScript(&config.Env{})
	if err != nil {
		t.Fatalf("BuildStartupScript: %v", err)
	}
	startIdx := strings.Index(script, `READY_FILE="/var/lib/cloudrig/cloudrig-ready"`)
	endIdx := strings.Index(script, "export DEBIAN_FRONTEND=noninteractive")
	if startIdx == -1 || endIdx == -1 || startIdx >= endIdx {
		t.Fatalf("failed to extract bootstrap guard & validation section")
	}
	section := script[startIdx:endIdx]

	t.Run("reboot guard exits cleanly when ready file exists", func(t *testing.T) {
		tmpDir := t.TempDir()
		readyFile := filepath.Join(tmpDir, "cloudrig-ready")
		if err := os.WriteFile(readyFile, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		custom := strings.Replace(section, `READY_FILE="/var/lib/cloudrig/cloudrig-ready"`, `READY_FILE=`+shellSingleQuote(readyFile), 1)
		cmd := exec.Command("bash", "-euo", "pipefail", "-c", custom+"\necho SHOULD_NOT_RUN\n")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("expected clean exit 0, got %v\noutput: %s", err, out)
		}
		if strings.Contains(string(out), "SHOULD_NOT_RUN") {
			t.Fatalf("expected script to exit before continuing, output:\n%s", out)
		}
		if !strings.Contains(string(out), "cloudrig-ready") {
			t.Errorf("expected skip message mentioning cloudrig-ready, got:\n%s", out)
		}
	})

	t.Run("validates resolution and watchdog integers with fallbacks", func(t *testing.T) {
		tmpDir := t.TempDir()
		readyFile := filepath.Join(tmpDir, "missing-ready")
		custom := strings.Replace(section, `READY_FILE="/var/lib/cloudrig/cloudrig-ready"`, `READY_FILE=`+shellSingleQuote(readyFile), 1)

		cases := []struct {
			name        string
			res         string
			idle        string
			maxH        string
			wantRes     string
			wantW       string
			wantH       string
			wantIdle    string
			wantMaxH    string
		}{
			{
				name:     "valid custom values",
				res:      "2560x1440",
				idle:     "30",
				maxH:     "12",
				wantRes:  "2560x1440",
				wantW:    "2560",
				wantH:    "1440",
				wantIdle: "30",
				wantMaxH: "12",
			},
			{
				name:     "zero watchdog limits and leading zeros",
				res:      "3840x2160",
				idle:     "0",
				maxH:     "08",
				wantRes:  "3840x2160",
				wantW:    "3840",
				wantH:    "2160",
				wantIdle: "0",
				wantMaxH: "8",
			},
			{
				name:     "empty values fall back to defaults",
				res:      "",
				idle:     "",
				maxH:     "",
				wantRes:  "1920x1080",
				wantW:    "1920",
				wantH:    "1080",
				wantIdle: "15",
				wantMaxH: "6",
			},
			{
				name:     "malformed injection values fall back to defaults",
				res:      "1920x1080; whoami",
				idle:     "15$(id)",
				maxH:     "-4",
				wantRes:  "1920x1080",
				wantW:    "1920",
				wantH:    "1080",
				wantIdle: "15",
				wantMaxH: "6",
			},
			{
				name:     "zero width resolution falls back",
				res:      "0x1080",
				idle:     "abc",
				maxH:     "6`id`",
				wantRes:  "1920x1080",
				wantW:    "1920",
				wantH:    "1080",
				wantIdle: "15",
				wantMaxH: "6",
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				probe := custom + "\n" + `printf 'RESULT=%s|%s|%s|%s|%s\n' "$GAME_RES" "$GAME_RES_W" "$GAME_RES_H" "$IDLE_MIN" "$MAX_SESSION_HOURS"`
				cmd := exec.Command("bash", "-euo", "pipefail", "-c", probe)
				cmd.Env = append(os.Environ(),
					"CLOUDRIG_GAME_RES="+tc.res,
					"CLOUDRIG_IDLE_MIN="+tc.idle,
					"CLOUDRIG_MAX_SESSION_HOURS="+tc.maxH,
				)
				out, err := cmd.CombinedOutput()
				if err != nil {
					t.Fatalf("bash validation failed: %v\noutput: %s", err, out)
				}
				want := "RESULT=" + strings.Join([]string{tc.wantRes, tc.wantW, tc.wantH, tc.wantIdle, tc.wantMaxH}, "|")
				if !strings.Contains(string(out), want) {
					t.Fatalf("expected output to contain %q, got:\n%s", want, out)
				}
			})
		}
	})
}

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
