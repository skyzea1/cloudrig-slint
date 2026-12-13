package gcp

import (
	"context"
	"os"
	"path/filepath"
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

func assertNoInsecurePatterns(t *testing.T, name, script string) {
	t.Helper()
	forbidden := []string{
		"cloudrig-pass",
		"CloudRig2026!",
		"origin_web_ui_allowed = wan",
		"csrf_allowed_origins = *",
		"NOPASSWD:ALL",
		"gamer ALL=(ALL)",
		"--no-lockout-threshold",
		"set -euxo pipefail",
	}
	for _, bad := range forbidden {
		if strings.Contains(script, bad) {
			t.Errorf("%s contains forbidden pattern %q", name, bad)
		}
	}
	for _, line := range strings.Split(script, "\n") {
		if strings.Contains(line, "New-NetFirewallRule") {
			if !strings.Contains(line, "-RemoteAddress") {
				t.Errorf("%s has New-NetFirewallRule without -RemoteAddress: %s", name, strings.TrimSpace(line))
			}
			if !strings.Contains(line, tailscaleRemoteAddress) {
				t.Errorf("%s has New-NetFirewallRule not scoped to Tailscale CGNAT (%s): %s", name, tailscaleRemoteAddress, strings.TrimSpace(line))
			}
		}
	}
}

func TestSecurityHardeningEmptyEnv(t *testing.T) {
	emptyEnvPath := filepath.Join(t.TempDir(), ".env")
	if err := os.WriteFile(emptyEnvPath, []byte(""), 0o600); err != nil {
		t.Fatalf("write empty .env: %v", err)
	}

	env := config.Load(emptyEnvPath)
	if got := env.Get("SUNSHINE_PASS"); got != "" {
		t.Fatalf("expected empty SUNSHINE_PASS on empty .env, got %q", got)
	}

	linuxScript, err := BuildStartupScript(env)
	if err != nil {
		t.Fatalf("BuildStartupScript(empty env) error: %v", err)
	}
	winReinstallISO := BuildWindowsReinstallScript(env, true)

	envDD := config.Load(emptyEnvPath)
	envDD.Values["WIN_DD_IMAGE_URL"] = "https://example.com/win11.vhd.gz"
	winReinstallDD := BuildWindowsReinstallScript(envDD, true)

	winBootstrap := BuildWindowsBootstrapScript(env)

	assertNoInsecurePatterns(t, "BuildStartupScript", linuxScript)
	assertNoInsecurePatterns(t, "BuildWindowsReinstallScript(ISO)", winReinstallISO)
	assertNoInsecurePatterns(t, "BuildWindowsReinstallScript(DD)", winReinstallDD)
	assertNoInsecurePatterns(t, "BuildWindowsBootstrapScript", winBootstrap)

	if !strings.Contains(linuxScript, "origin_web_ui_allowed = lan") {
		t.Errorf("expected linux startup script to set origin_web_ui_allowed = lan")
	}
	if !strings.Contains(linuxScript, "packet_size = 1024") || !strings.Contains(linuxScript, "encoder = nvenc") {
		t.Errorf("expected linux startup script to preserve Tailscale/NVENC streaming settings")
	}
	if strings.Contains(linuxScript, "-G sudo,") {
		t.Errorf("expected gamer user not to be added to sudo group")
	}
	if !strings.Contains(winBootstrap, "origin_web_ui_allowed = lan") {
		t.Errorf("expected Windows bootstrap script to set origin_web_ui_allowed = lan")
	}
	if !strings.Contains(winBootstrap, "packet_size = 1024") {
		t.Errorf("expected Windows bootstrap script to preserve packet_size = 1024")
	}

	// Verify generated passwords were persisted to .env and are non-empty.
	reloaded := config.Load(emptyEnvPath)
	if reloaded.Get("SUNSHINE_PASS") == "" || config.IsLegacyDefaultPassword(reloaded.Get("SUNSHINE_PASS")) {
		t.Fatalf("expected persisted non-default SUNSHINE_PASS, got %q", reloaded.Get("SUNSHINE_PASS"))
	}
	if reloaded.Get("WIN_PASSWORD") == "" || config.IsLegacyDefaultPassword(reloaded.Get("WIN_PASSWORD")) {
		t.Fatalf("expected persisted non-default WIN_PASSWORD, got %q", reloaded.Get("WIN_PASSWORD"))
	}

	// Also audit lib/windows-bootstrap.ps1 directly.
	ps1Raw, err := os.ReadFile(filepath.Join("..", "..", "lib", "windows-bootstrap.ps1"))
	if err != nil {
		t.Fatalf("read lib/windows-bootstrap.ps1: %v", err)
	}
	assertNoInsecurePatterns(t, "lib/windows-bootstrap.ps1", string(ps1Raw))
}

func TestRejectLegacyDefaultCredentials(t *testing.T) {
	env := &config.Env{
		Values: map[string]string{
			"SUNSHINE_PASS": "cloudrig-pass",
		},
	}
	if _, err := BuildStartupScript(env); err == nil {
		t.Fatalf("expected BuildStartupScript to reject legacy default SUNSHINE_PASS")
	}

	c := &Client{Project: "demo-project", Zone: "us-central1-a"}
	if err := c.CreateInstance(context.Background(), env); err == nil {
		t.Fatalf("expected CreateInstance to reject legacy default SUNSHINE_PASS")
	}

	winEnv := &config.Env{
		Values: map[string]string{
			"VM_OS_MODE":    "windows",
			"SUNSHINE_PASS": "Str0ng!Pass#123456",
			"WIN_PASSWORD":  "CloudRig2026!",
		},
	}
	if err := c.CreateInstance(context.Background(), winEnv); err == nil {
		t.Fatalf("expected CreateInstance to reject legacy default WIN_PASSWORD")
	}

	// Direct calls to Windows script builders must still never emit legacy defaults.
	assertNoInsecurePatterns(t, "BuildWindowsReinstallScript(legacy)", BuildWindowsReinstallScript(winEnv, true))
	assertNoInsecurePatterns(t, "BuildWindowsBootstrapScript(legacy)", BuildWindowsBootstrapScript(env))
}
