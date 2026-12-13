package aws

import (
	"encoding/base64"
	"regexp"
	"strings"
	"testing"

	"github.com/skyzea1/cloudrig-slint/internal/config"
	"github.com/skyzea1/cloudrig-slint/internal/gcp"
)

func TestBuildWindowsUserDataDefaultPassesHardenedBootstrap(t *testing.T) {
	env := &config.Env{
		Values: map[string]string{
			"VM_OS_MODE":         "windows",
			"TAILSCALE_AUTH_KEY": "tskey-auth-aws-test",
			"TAILSCALE_HOSTNAME": "aws-rig",
			"SUNSHINE_USER":      "cloudrig",
			"SUNSHINE_PASS":      "secret-pass",
		},
	}

	userData := buildWindowsUserData(env, "")
	if strings.Contains(userData, "--force-boot-mode bios") {
		t.Fatalf("AWS reinstall script should not pass GCP-only --force-boot-mode bios")
	}

	re := regexp.MustCompile(`(?s)<<'CLOUDRIG_BOOTSTRAP_B64'[^\n]*\n([A-Za-z0-9+/=\r\n]+)\nCLOUDRIG_BOOTSTRAP_B64`)
	m := re.FindStringSubmatch(userData)
	if len(m) < 2 {
		t.Fatalf("expected AWS default Windows user-data to stage hardened bootstrap payload")
	}
	decoded, err := base64.StdEncoding.DecodeString(strings.TrimSpace(m[1]))
	if err != nil {
		t.Fatalf("failed to decode staged bootstrap payload: %v", err)
	}
	wantBootstrap := gcp.BuildWindowsBootstrapScript(env)
	if string(decoded) != wantBootstrap {
		t.Fatalf("AWS staged bootstrap payload does not match BuildWindowsBootstrapScript")
	}
	if !strings.Contains(userData, "SetupComplete.cmd") {
		t.Fatalf("expected AWS default Windows user-data to stage SetupComplete.cmd")
	}
}

func TestBuildWindowsUserDataCustomAMI(t *testing.T) {
	env := &config.Env{
		Values: map[string]string{
			"TAILSCALE_AUTH_KEY": "tskey-auth-custom",
			"TAILSCALE_HOSTNAME": "aws-custom",
		},
	}

	userData := buildWindowsUserData(env, "ami-1234567890abcdef0")
	if !strings.HasPrefix(userData, "<powershell>\n") || !strings.HasSuffix(userData, "</powershell>\n") {
		t.Fatalf("expected custom AMI user-data wrapped in <powershell>, got:\n%s", userData)
	}
	if !strings.Contains(userData, "tailscale.exe") {
		t.Fatalf("expected custom AMI user-data to run BuildWindowsBootScript")
	}
}
