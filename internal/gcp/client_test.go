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

func TestBuildWindowsReinstallScriptStagesBootstrapForAWS(t *testing.T) {
	env := &config.Env{
		Values: map[string]string{
			"TAILSCALE_AUTH_KEY": "tskey-auth-test",
			"TAILSCALE_HOSTNAME": "aws-win-box",
			"SUNSHINE_USER":      "cloudrig",
			"SUNSHINE_PASS":      "secret123",
		},
	}

	awsScript := BuildWindowsReinstallScript(env, false)
	if !strings.Contains(awsScript, "SetupComplete.cmd") {
		t.Fatalf("expected AWS reinstall script to stage SetupComplete.cmd")
	}
	if !strings.Contains(awsScript, "cloudrig-bootstrap.ps1") {
		t.Fatalf("expected AWS reinstall script to stage cloudrig-bootstrap.ps1")
	}
	if !strings.Contains(awsScript, "CLOUDRIG_WIN_BOOTSTRAP_EOF") {
		t.Fatalf("expected AWS reinstall script to embed base64 bootstrap payload")
	}
	if len(awsScript) >= 16384 {
		t.Fatalf("AWS EC2 user-data script too large: %d bytes (limit 16384)", len(awsScript))
	}

	gcpScript := BuildWindowsReinstallScript(env, true)
	if strings.Contains(gcpScript, "CLOUDRIG_WIN_BOOTSTRAP_EOF") {
		t.Fatalf("expected GCP reinstall script to rely on GCE metadata instead of embedding bootstrap payload")
	}
}

func TestBuildWindowsBootstrapScriptIncludesAWSIMDSv2AndIdempotency(t *testing.T) {
	env := &config.Env{
		Values: map[string]string{
			"TAILSCALE_AUTH_KEY": "tskey-auth-test",
			"TAILSCALE_HOSTNAME": "aws-win-box",
		},
	}
	ps := BuildWindowsBootstrapScript(env)
	for _, want := range []string{
		"http://169.254.169.254/latest/api/token",
		"http://169.254.169.254/latest/user-data",
		"X-aws-ec2-metadata-token",
		"<powershell>(.*?)</powershell>",
		"runtimes.done",
		"C:\\cloudrig-ready",
		"[cloudrig] Bootstrap complete",
	} {
		if !strings.Contains(ps, want) {
			t.Fatalf("BuildWindowsBootstrapScript missing %q", want)
		}
	}
}
