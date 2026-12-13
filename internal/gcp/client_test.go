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
	if strings.Contains(script, "--authkey='tskey-auth-") {
		t.Fatalf("raw authkey should not be passed directly on argv:\n%s", script)
	}
	if !strings.Contains(script, `"--authkey=file:$tsKeyFile"`) {
		t.Fatalf("expected --authkey=file:$tsKeyFile in boot script, got:\n%s", script)
	}
	if !strings.Contains(script, "'tskey-auth-''evil''whoami'") {
		t.Fatalf("expected single quotes escaped in authkey file write, got:\n%s", script)
	}
	if !strings.Contains(script, "--hostname='box''01'") {
		t.Fatalf("expected single quotes escaped in hostname, got:\n%s", script)
	}
	if !strings.Contains(script, "Remove-Item -LiteralPath $tsKeyFile") {
		t.Fatalf("expected cleanup of temp authkey file in finally block, got:\n%s", script)
	}
}

func TestBuildWindowsBootstrapScriptSecretsNotOnArgv(t *testing.T) {
	rawKey := "tskey-auth-SECRETKEY12345"
	env := &config.Env{
		Values: map[string]string{
			"TAILSCALE_AUTH_KEY": rawKey,
			"TAILSCALE_HOSTNAME": "cloudrig-win",
			"SUNSHINE_USER":      "cloudrig",
			"SUNSHINE_PASS":      "sunshine-pass-test",
		},
	}
	script := BuildWindowsBootstrapScript(env)
	if strings.Contains(script, "--authkey="+rawKey) || strings.Contains(script, "--authkey='"+rawKey+"'") {
		t.Fatalf("raw TAILSCALE_AUTH_KEY must not be passed directly to --authkey:\n%s", script)
	}
	if !strings.Contains(script, `"--authkey=file:$tsKeyFile"`) {
		t.Fatalf("expected --authkey=file:$tsKeyFile in Windows bootstrap script")
	}
	if !strings.Contains(script, "icacls $tsKeyFile /inheritance:r") {
		t.Fatalf("expected restricted ACL via icacls on temp authkey file")
	}
	if !strings.Contains(script, "finally") || !strings.Contains(script, "Remove-Item -LiteralPath $tsKeyFile") {
		t.Fatalf("expected temp authkey file cleanup in finally block")
	}
}

func TestBuildWindowsReinstallScriptNoXtrace(t *testing.T) {
	for _, tc := range []struct {
		name string
		env  map[string]string
	}{
		{
			name: "iso_mode",
			env: map[string]string{
				"WIN_PASSWORD": "SuperSecretWinPass99!",
			},
		},
		{
			name: "dd_mode",
			env: map[string]string{
				"WIN_DD_IMAGE_URL": "https://example.com/win11.vhd.gz",
				"WIN_PASSWORD":     "SuperSecretWinPass99!",
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			script := BuildWindowsReinstallScript(&config.Env{Values: tc.env}, true)
			if strings.Contains(script, "set -euxo") || strings.Contains(script, "set -x") {
				t.Fatalf("reinstall script must not enable bash -x tracing over --password=:\n%s", script)
			}
			if !strings.Contains(script, "set -euo pipefail") {
				t.Fatalf("expected set -euo pipefail in reinstall script:\n%s", script)
			}
		})
	}
}

func TestBuildStartupScriptTailscaleAuthkeyFile(t *testing.T) {
	rawKey := "tskey-auth-LINUXSECRET999"
	env := &config.Env{
		Values: map[string]string{
			"TAILSCALE_AUTH_KEY": rawKey,
			"TAILSCALE_HOSTNAME": "cloudrig-linux",
			"SUNSHINE_USER":      "cloudrig",
			"SUNSHINE_PASS":      "sunpass-linux",
		},
	}
	script, err := BuildStartupScript(env)
	if err != nil {
		t.Fatalf("BuildStartupScript error: %v", err)
	}
	if strings.Contains(script, `--authkey="$TS_AUTH_KEY"`) || strings.Contains(script, "--authkey="+rawKey) {
		t.Fatalf("Linux bootstrap script must not pass raw authkey directly to --authkey")
	}
	if !strings.Contains(script, `--authkey="file:${key_file}"`) {
		t.Fatalf("expected Linux bootstrap script to use --authkey=\"file:${key_file}\"")
	}
	if !strings.Contains(script, "umask 077") || !strings.Contains(script, `chmod 600 "$key_file"`) {
		t.Fatalf("expected restricted permissions on temporary authkey file")
	}
	if !strings.Contains(script, `trap 'rm -f "$key_file"' EXIT INT TERM`) {
		t.Fatalf("expected cleanup trap for temporary authkey file")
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
