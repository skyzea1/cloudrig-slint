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

func TestBootstrapScriptsHardenedDefaultsAndFirewallRules(t *testing.T) {
	bootstrapShBytes, err := os.ReadFile(filepath.Join("..", "..", "lib", "bootstrap.sh"))
	if err != nil {
		t.Fatalf("read lib/bootstrap.sh: %v", err)
	}
	bootstrapSh := string(bootstrapShBytes)

	winPs1Bytes, err := os.ReadFile(filepath.Join("..", "..", "lib", "windows-bootstrap.ps1"))
	if err != nil {
		t.Fatalf("read lib/windows-bootstrap.ps1: %v", err)
	}
	winPs1 := string(winPs1Bytes)

	env := &config.Env{
		Values: map[string]string{
			"SUNSHINE_USER": "cloudrig",
			"SUNSHINE_PASS": "StrongGenerated#Pass99",
			"WIN_PASSWORD":  "StrongWinAdmin#Pass99",
		},
	}
	winBootstrap := BuildWindowsBootstrapScript(env)
	winReinstall := BuildWindowsReinstallScript(env, true)

	scripts := map[string]string{
		"lib/bootstrap.sh":            bootstrapSh,
		"lib/windows-bootstrap.ps1":   winPs1,
		"BuildWindowsBootstrapScript": winBootstrap,
		"BuildWindowsReinstallScript": winReinstall,
	}
	for name, content := range scripts {
		for _, forbidden := range []string{
			"cloudrig-pass",
			"CloudRig2026!",
			"origin_web_ui_allowed = wan",
			"csrf_allowed_origins = *",
		} {
			if strings.Contains(content, forbidden) {
				t.Errorf("%s contains forbidden string %q", name, forbidden)
			}
		}
	}

	// Verify origin_web_ui_allowed = lan in Linux & Windows Sunshine configs
	if !strings.Contains(bootstrapSh, "origin_web_ui_allowed = lan") {
		t.Error("lib/bootstrap.sh missing origin_web_ui_allowed = lan")
	}
	if !strings.Contains(bootstrapSh, `runuser -u gamer -- sunshine --creds "$SUNSHINE_USER" "$SUNSHINE_PASS"`) {
		t.Error("lib/bootstrap.sh missing safe runuser invocation for sunshine --creds")
	}
	if !strings.Contains(winBootstrap, "origin_web_ui_allowed = lan") {
		t.Error("BuildWindowsBootstrapScript missing origin_web_ui_allowed = lan")
	}

	// Verify Windows firewall rules are scoped to Tailscale + private LAN ranges
	for _, cidr := range []string{"100.64.0.0/10", "10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16"} {
		if !strings.Contains(winBootstrap, cidr) {
			t.Errorf("BuildWindowsBootstrapScript missing firewall CIDR %s", cidr)
		}
		if !strings.Contains(winPs1, cidr) {
			t.Errorf("lib/windows-bootstrap.ps1 missing firewall CIDR %s", cidr)
		}
	}
	if !strings.Contains(winBootstrap, "-RemoteAddress") {
		t.Error("BuildWindowsBootstrapScript firewall rules missing -RemoteAddress")
	}
	if !strings.Contains(winPs1, "-RemoteAddress") {
		t.Error("lib/windows-bootstrap.ps1 firewall rules missing -RemoteAddress")
	}

	// Verify empty password aborts credential setup rather than falling back
	emptyEnv := &config.Env{Values: map[string]string{}}
	emptyReinstall := BuildWindowsReinstallScript(emptyEnv, true)
	if strings.Contains(emptyReinstall, "reinstall.sh") || !strings.Contains(emptyReinstall, "exit 1") {
		t.Fatalf("BuildWindowsReinstallScript should abort on empty password, got:\n%s", emptyReinstall)
	}
	emptyWinBoot := BuildWindowsBootstrapScript(emptyEnv)
	if strings.Contains(emptyWinBoot, "--creds") || !strings.Contains(emptyWinBoot, "exit 1") {
		t.Fatalf("BuildWindowsBootstrapScript should abort credential setup on empty password")
	}
}

func TestLinuxBootstrapShellQuotingNoCommandInjection(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("bash execution test runs on Unix")
	}
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash not found on PATH")
	}

	markerFile := filepath.Join(t.TempDir(), "pwned")
	trickyPass := `p'a s$s $(touch ` + markerFile + `) ` + "`touch " + markerFile + "`" + ` ; & | " \`
	env := &config.Env{
		Values: map[string]string{
			"TAILSCALE_AUTH_KEY":     "",
			"TAILSCALE_HOSTNAME":     "cloudrig-box",
			"GAME_IDLE_MIN":          "15",
			"GAME_MAX_SESSION_HOURS": "6",
			"SUNSHINE_USER":          "cloudrig",
			"SUNSHINE_PASS":          trickyPass,
			"GAME_RES":               "1920x1080",
		},
	}

	fullScript, err := BuildStartupScript(env)
	if err != nil {
		t.Fatalf("BuildStartupScript: %v", err)
	}

	// Extract the generated export header from BuildStartupScript
	headerEnd := strings.Index(fullScript, "\n#!/usr/bin/env bash")
	if headerEnd < 0 {
		t.Fatalf("could not locate embedded bootstrap.sh boundary in BuildStartupScript")
	}
	header := fullScript[:headerEnd]

	// Execute the header + the exact SUNSHINE_PASS assignment & runuser line from lib/bootstrap.sh
	// with a stub runuser function that prints received args delimited by NUL.
	outFile := filepath.Join(t.TempDir(), "args.txt")
	harness := header + "\n" + `
SUNSHINE_USER="${CLOUDRIG_SUNSHINE_USER:-cloudrig}"
SUNSHINE_PASS="${CLOUDRIG_SUNSHINE_PASS:-}"
runuser() {
  printf '%s\0' "$@" > ` + shellSingleQuote(outFile) + `
}
runuser -u gamer -- sunshine --creds "$SUNSHINE_USER" "$SUNSHINE_PASS"
`
	cmd := exec.Command("bash", "-euo", "pipefail", "-c", harness)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("bash harness failed: %v\n%s", err, string(out))
	}

	if _, err := os.Stat(markerFile); !os.IsNotExist(err) {
		t.Fatalf("command injection occurred: marker file %s was created!", markerFile)
	}

	rawArgs, err := os.ReadFile(outFile)
	if err != nil {
		t.Fatalf("read captured args: %v", err)
	}
	parts := strings.Split(strings.TrimSuffix(string(rawArgs), "\x00"), "\x00")
	want := []string{"-u", "gamer", "--", "sunshine", "--creds", "cloudrig", trickyPass}
	if len(parts) != len(want) {
		t.Fatalf("captured %d args (%q), want %d (%q)", len(parts), parts, len(want), want)
	}
	for i := range want {
		if parts[i] != want[i] {
			t.Fatalf("arg[%d] = %q, want %q", i, parts[i], want[i])
		}
	}
}
