package gcp

import (
	"encoding/base64"
	"os/exec"
	"regexp"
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

func extractHeredocB64(t *testing.T, script, marker string) string {
	t.Helper()
	re := regexp.MustCompile(`(?s)<<'` + regexp.QuoteMeta(marker) + `'[^\n]*\n([A-Za-z0-9+/=\r\n]+)\n` + regexp.QuoteMeta(marker))
	m := re.FindStringSubmatch(script)
	if len(m) < 2 {
		t.Fatalf("heredoc marker %s not found in script", marker)
	}
	decoded, err := base64.StdEncoding.DecodeString(strings.TrimSpace(m[1]))
	if err != nil {
		t.Fatalf("base64 decode for %s failed: %v", marker, err)
	}
	return string(decoded)
}

func TestBuildWindowsReinstallScriptFirstBootHandoff(t *testing.T) {
	env := &config.Env{
		Values: map[string]string{
			"WIN_PASSWORD":       "WinPass'123\nrm -rf /",
			"TAILSCALE_AUTH_KEY": "tskey-auth-secret'key",
			"TAILSCALE_HOSTNAME": "cloudrig-win",
			"SUNSHINE_USER":      "gamer'1",
			"SUNSHINE_PASS":      "sun'pass!99",
		},
	}

	bootstrap := BuildWindowsBootstrapScript(env)
	script := BuildWindowsReinstallScript(env, true, bootstrap)

	// Must not enable bash xtrace (would leak secrets to /var/log/cloudrig-reinstall.log & serial)
	if strings.Contains(script, "set -euxo pipefail") || strings.Contains(script, "set -x") {
		t.Fatalf("reinstall script must not enable bash xtrace (-x)")
	}
	if !strings.Contains(script, "set -euo pipefail") {
		t.Fatalf("expected strict bash error handling (set -euo pipefail)")
	}

	// Verify WIN_PASSWORD shell escaping strips newlines and escapes single quotes
	if strings.Contains(script, "\nrm -rf /") {
		t.Fatalf("newline injection in WIN_PASSWORD was not stripped")
	}
	if !strings.Contains(script, `--password='WinPass'\''123rm -rf /'`) {
		t.Fatalf("expected shellSingleQuote escaping for WIN_PASSWORD, got:\n%s", script)
	}

	// Verify GCP BIOS boot mode flag
	if !strings.Contains(script, "--force-boot-mode bios") {
		t.Fatalf("expected --force-boot-mode bios for GCP")
	}

	// Verify staging of C:\ProgramData\CloudRig\bootstrap.ps1, boot.ps1, and SetupComplete.cmd
	for _, want := range []string{
		`ProgramData/CloudRig/bootstrap.ps1`,
		`ProgramData/CloudRig/boot.ps1`,
		`Setup/Scripts/SetupComplete.cmd`,
		`stage_cloudrig_windows_handoff`,
	} {
		if !strings.Contains(script, want) {
			t.Fatalf("expected reinstall script to contain %q", want)
		}
	}

	// Decode staged payloads and verify exact parity & CloudRigBoot registration
	decodedBootstrap := extractHeredocB64(t, script, "CLOUDRIG_BOOTSTRAP_B64")
	if decodedBootstrap != bootstrap {
		t.Fatalf("staged bootstrap.ps1 payload does not match BuildWindowsBootstrapScript output")
	}

	decodedBoot := extractHeredocB64(t, script, "CLOUDRIG_BOOT_B64")
	if !strings.Contains(decodedBoot, "metadata.google.internal") || !strings.Contains(decodedBoot, "169.254.169.254/latest/user-data") {
		t.Fatalf("staged boot.ps1 must support both GCP and AWS metadata polling, got:\n%s", decodedBoot)
	}

	decodedSetup := extractHeredocB64(t, script, "CLOUDRIG_SETUPCOMPLETE_B64")
	for _, want := range []string{
		`C:\ProgramData\CloudRig`,
		`schtasks /Create /TN "CloudRigBoot" /SC ONSTART /RU SYSTEM /RL HIGHEST /F`,
		`bootstrap.ps1`,
		`boot.ps1`,
		`C:\cloudrig-ready`,
	} {
		if !strings.Contains(decodedSetup, want) {
			t.Fatalf("staged SetupComplete.cmd missing %q:\n%s", want, decodedSetup)
		}
	}

	// Verify bash syntax with bash -n when bash is available
	if bashPath, err := exec.LookPath("bash"); err == nil {
		cmd := exec.Command(bashPath, "-n")
		cmd.Stdin = strings.NewReader(script)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("bash -n syntax check failed: %v\n%s", err, string(out))
		}
	}
}

func TestBuildWindowsBootstrapScriptHardening(t *testing.T) {
	env := &config.Env{
		Values: map[string]string{
			"TAILSCALE_AUTH_KEY": "tskey-auth-'s3cr3t'\nwhoami",
			"TAILSCALE_HOSTNAME": "rig'01",
			"SUNSHINE_USER":      "user'1",
			"SUNSHINE_PASS":      "pass'2\r\nid",
		},
	}

	script := BuildWindowsBootstrapScript(env)

	// Requirement 5: strict error preference and download/installer validation
	if !strings.Contains(script, "$ErrorActionPreference = 'Stop'") {
		t.Fatalf("expected $ErrorActionPreference = 'Stop'")
	}
	if strings.Contains(script, "$ErrorActionPreference = 'Continue'") {
		t.Fatalf("must not use $ErrorActionPreference = 'Continue'")
	}
	for _, want := range []string{
		"function Invoke-CloudRigDownload",
		"function Invoke-CloudRigInstaller",
		"Start-Process -FilePath $FilePath -ArgumentList $ArgumentList -Wait -PassThru",
		"$code -ne 0 -and $code -ne 3010",
		"Invoke-WebRequest -Uri $Uri -OutFile $OutFile -UseBasicParsing -PassThru",
	} {
		if !strings.Contains(script, want) {
			t.Fatalf("expected hardened download/installer helper containing %q", want)
		}
	}

	// Requirement 4: immutable Virtual Display Driver URL (no /releases/latest/download/)
	wantVDD := "https://github.com/VirtualDrivers/Virtual-Display-Driver/releases/download/v24.12.24/Virtual.Display.Driver-v24.12.24-setup-x64.exe"
	if !strings.Contains(script, wantVDD) {
		t.Fatalf("expected immutable VDD URL %q", wantVDD)
	}
	if strings.Contains(script, "Virtual-Display-Driver/releases/latest/download/") {
		t.Fatalf("must not use broken /releases/latest/download/ URL for Virtual Display Driver")
	}

	// Requirement 6: Sunshine config directory created before writing sunshine.conf
	wantDir := "New-Item -ItemType Directory -Force -Path $sunConfDir"
	wantConf := "Set-Content -Path (Join-Path $sunConfDir 'sunshine.conf')"
	dirIdx := strings.Index(script, wantDir)
	confIdx := strings.Index(script, wantConf)
	if dirIdx < 0 || confIdx < 0 || dirIdx > confIdx {
		t.Fatalf("expected %q before %q", wantDir, wantConf)
	}

	// Requirement 7: Windows Firewall allows inbound TCP 48010 alongside TCP 47984-47990 and UDP 47998-48010
	if !strings.Contains(script, "-Protocol TCP -LocalPort @('47984-47990','48010')") {
		t.Fatalf("expected inbound TCP 47984-47990 and 48010 firewall rule")
	}
	if !strings.Contains(script, "-Protocol UDP -LocalPort '47998-48010'") {
		t.Fatalf("expected inbound UDP 47998-48010 firewall rule")
	}

	// Requirement 8: C:\cloudrig-ready and [cloudrig] Bootstrap complete on success, C:\cloudrig-failed on failure
	for _, want := range []string{
		"Set-Content -Path 'C:\\cloudrig-ready'",
		"Write-CloudRigLog '[cloudrig] Bootstrap complete'",
		"Set-Content -Path 'C:\\cloudrig-failed'",
		"Write-CloudRigLog \"[cloudrig] Bootstrap failed: step=$errStep exit_code=$errCode error=$errMsg\"",
		"Remove-Item -Path 'C:\\cloudrig-ready'",
	} {
		if !strings.Contains(script, want) {
			t.Fatalf("expected readiness/failure handling containing %q", want)
		}
	}

	// Secret escaping & no secret printing
	if strings.Contains(script, "\nwhoami") || strings.Contains(script, "\nid") {
		t.Fatalf("newline injection in secrets was not stripped")
	}
	if !strings.Contains(script, "--authkey='tskey-auth-''s3cr3t''whoami'") {
		t.Fatalf("expected escaped TAILSCALE_AUTH_KEY")
	}
	if !strings.Contains(script, "--creds 'user''1' 'pass''2id'") {
		t.Fatalf("expected escaped SUNSHINE_USER and SUNSHINE_PASS")
	}
	// Ensure Write-CloudRigLog never interpolates secret values
	for _, line := range strings.Split(script, "\n") {
		if strings.Contains(line, "Write-CloudRigLog") || strings.Contains(line, "Write-Host") {
			if strings.Contains(line, "tskey-auth-") || strings.Contains(line, "pass''2id") {
				t.Fatalf("secret leaked in log statement: %s", line)
			}
		}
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
