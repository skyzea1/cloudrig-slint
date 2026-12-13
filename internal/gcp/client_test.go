package gcp

import (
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

func TestBuildStartupScriptDisplayMatching(t *testing.T) {
	env := &config.Env{
		Values: map[string]string{
			"TAILSCALE_HOSTNAME": "cloudrig-box",
			"GAME_RES":           "auto",
			"GAME_FPS":           "120",
		},
	}
	script, err := BuildStartupScript(env)
	if err != nil {
		t.Fatalf("BuildStartupScript failed: %v", err)
	}
	wantSubstrings := []string{
		`export CLOUDRIG_GAME_RES="1920x1080"`,
		`export CLOUDRIG_GAME_FPS="120"`,
		`options nvidia-drm modeset=0`,
		`VertRefresh     30.0 - 240.0`,
		`VIRTUAL_W=5120`,
		`VIRTUAL_H=2160`,
		`global_prep_cmd = [{"do":"/usr/local/bin/cloudrig-display-switch.sh start","undo":"/usr/local/bin/cloudrig-display-switch.sh stop","elevated":"false"}]`,
		`SUNSHINE_CLIENT_WIDTH`,
		`SUNSHINE_CLIENT_HEIGHT`,
		`SUNSHINE_CLIENT_FPS`,
	}
	for _, s := range wantSubstrings {
		if !strings.Contains(script, s) {
			t.Errorf("BuildStartupScript missing expected substring %q", s)
		}
	}

	// Verify command injection payloads in GAME_RES / GAME_FPS are sanitized.
	evilEnv := &config.Env{
		Values: map[string]string{
			"GAME_RES": "1920x1080; whoami",
			"GAME_FPS": "60; id",
		},
	}
	evilScript, err := BuildStartupScript(evilEnv)
	if err != nil {
		t.Fatalf("BuildStartupScript(evil) failed: %v", err)
	}
	if strings.Contains(evilScript, "whoami") || strings.Contains(evilScript, "60; id") {
		t.Fatalf("unsanitized injection leaked into startup script")
	}
	if !strings.Contains(evilScript, `export CLOUDRIG_GAME_RES="1920x1080"`) || !strings.Contains(evilScript, `export CLOUDRIG_GAME_FPS="60"`) {
		t.Fatalf("expected sanitized fallback values in startup script")
	}
}

func TestBuildWindowsBootstrapScriptDisplayMatching(t *testing.T) {
	env := &config.Env{
		Values: map[string]string{
			"GAME_RES": "2880x1800",
			"GAME_FPS": "75",
		},
	}
	script := BuildWindowsBootstrapScript(env)
	wantSubstrings := []string{
		`https://github.com/VirtualDrivers/Virtual-Display-Driver/releases/download/24.12.24/Virtual.Display.Driver-v24.12.24-setup-x64.exe`,
		`<g_refresh_rate>240</g_refresh_rate>`,
		`<g_refresh_rate>75</g_refresh_rate>`,
		`<width>1920</width><height>1200</height>`,
		`<width>3440</width><height>1440</height>`,
		`<width>2880</width><height>1800</height>`,
		`dd_configuration_option = ensure_only_display`,
		`dd_resolution_option = auto`,
		`dd_refresh_rate_option = auto`,
	}
	for _, s := range wantSubstrings {
		if !strings.Contains(script, s) {
			t.Errorf("BuildWindowsBootstrapScript missing expected substring %q", s)
		}
	}
	if strings.Contains(script, "/releases/latest/download/Virtual.Display.Driver-v24.12.24-setup-x64.exe") {
		t.Errorf("BuildWindowsBootstrapScript still uses broken /releases/latest/download/ URL")
	}
}

