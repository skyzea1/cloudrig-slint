package gcp

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
	"time"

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
	if strings.Contains(script, ". /etc/cloudrig-watchdog.conf") {
		t.Errorf("expected unsafe sourcing of /etc/cloudrig-watchdog.conf to be removed")
	}
	if !strings.Contains(script, `while IFS='=' read -r key val || [[ -n "$key" ]]; do`) {
		t.Errorf("expected safe KEY=VALUE watchdog config parser to be present")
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
			name     string
			res      string
			idle     string
			maxH     string
			wantRes  string
			wantW    string
			wantH    string
			wantIdle string
			wantMaxH string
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

	t.Run("watchdog config parser safely validates allowed keys without sourcing", func(t *testing.T) {
		parserStart := strings.Index(script, "if [[ -r /etc/cloudrig-watchdog.conf ]]; then")
		parserEnd := strings.Index(script, `STATE="/var/lib/cloudrig-watchdog"`)
		if parserStart == -1 || parserEnd == -1 || parserStart >= parserEnd {
			t.Fatalf("failed to extract watchdog config parser section")
		}
		parserSection := script[parserStart:parserEnd]

		tmpDir := t.TempDir()
		confPath := filepath.Join(tmpDir, "cloudrig-watchdog.conf")
		pwnPath := filepath.Join(tmpDir, "pwned")
		confContent := strings.Join([]string{
			"# comment line",
			"IFACE='wg0'",
			"IDLE_LIMIT='08'",
			`MAX_SESSION_HOURS="12"`,
			"THRESHOLD=512000\r",
			"RX_THRESHOLD='invalid$(touch " + pwnPath + ")'",
			"BOOT_GRACE='25'",
			"STEAM_QUIET='$(touch " + pwnPath + ")'",
			"UNKNOWN_KEY='$(touch " + pwnPath + ")'",
			"$(touch " + pwnPath + ")=1",
		}, "\n") + "\n"
		if err := os.WriteFile(confPath, []byte(confContent), 0o600); err != nil {
			t.Fatal(err)
		}

		custom := strings.ReplaceAll(parserSection, "/etc/cloudrig-watchdog.conf", confPath)
		probe := custom + "\n" + `printf 'PARSED=%s|%s|%s|%s|%s|%s|%s\n' "$IFACE" "$IDLE_LIMIT" "$MAX_SESSION_HOURS" "$THRESHOLD" "$RX_THRESHOLD" "$BOOT_GRACE" "$STEAM_QUIET"`
		cmd := exec.Command("bash", "-euo", "pipefail", "-c", probe)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("watchdog parser failed: %v\noutput: %s", err, out)
		}
		if _, statErr := os.Stat(pwnPath); statErr == nil {
			t.Fatalf("watchdog config parser executed injected command (created %s)", pwnPath)
		}
		want := "PARSED=wg0|8|12|512000|10485760|25|10"
		if !strings.Contains(string(out), want) {
			t.Fatalf("expected output to contain %q, got:\n%s", want, out)
		}
	})
}

type captureTransport struct {
	reqs []*http.Request
	resp func(*http.Request) *http.Response
}

func (t *captureTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	t.reqs = append(t.reqs, req)
	if t.resp != nil {
		return t.resp(req), nil
	}
	return &http.Response{
		StatusCode: http.StatusOK,
		Body:       io.NopCloser(strings.NewReader(`{}`)),
		Header:     make(http.Header),
		Request:    req,
	}, nil
}

func newCaptureTestClient(project, zone, region string) (*Client, *captureTransport) {
	tr := &captureTransport{}
	c := &Client{
		Project: project,
		Zone:    zone,
		Region:  region,
		HTTP:    &http.Client{Transport: tr},
	}
	c.setToken("dummy-oauth-token", time.Now().Add(time.Hour))
	return c, tr
}

func newTestServerClient(srv *httptest.Server, zone, region string) *Client {
	c := &Client{
		Project: "demo-proj",
		Zone:    zone,
		Region:  region,
		HTTP:    srv.Client(),
		BaseURL: srv.URL,
	}
	c.setToken("test-token", time.Now().Add(time.Hour))
	return c
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func jsonResponse(status int, body string) *http.Response {
	return &http.Response{
		StatusCode: status,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

func newTestClient(fn roundTripFunc) *Client {
	c := &Client{
		Project: "test-project",
		Zone:    "us-central1-a",
		Region:  "us-central1",
		HTTP:    &http.Client{Transport: fn},
	}
	c.setToken("test-token", time.Now().Add(time.Hour))
	return c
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
	gz, err := gzip.NewReader(bytes.NewReader(decoded))
	if err != nil {
		t.Fatalf("gzip reader for %s failed: %v", marker, err)
	}
	defer gz.Close()
	raw, err := io.ReadAll(gz)
	if err != nil {
		t.Fatalf("gzip decompress for %s failed: %v", marker, err)
	}
	return string(raw)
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
	wantVDD := "https://github.com/VirtualDrivers/Virtual-Display-Driver/releases/download/25.5.2/Virtual.Display.Driver-v25.05.03-setup-x64.exe"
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

func TestPathTraversalRejectedBeforeHTTP(t *testing.T) {
	ctx := context.Background()

	// Exact acceptance-criteria scenarios
	c, tr := newCaptureTestClient("demo-proj", "us-central1-a", "us-central1")
	if err := c.DeleteSnapshot(ctx, "../../zones/us-central1-a/instances/target-vm"); err == nil {
		t.Fatalf("expected DeleteSnapshot to reject path traversal")
	}
	if len(tr.reqs) != 0 {
		t.Fatalf("expected 0 HTTP requests on DeleteSnapshot traversal, got %d", len(tr.reqs))
	}

	if err := c.DeleteInstance(ctx, "../../../../other-proj/zones/us-central1-a/instances/other-vm"); err == nil {
		t.Fatalf("expected DeleteInstance to reject path traversal")
	}
	if len(tr.reqs) != 0 {
		t.Fatalf("expected 0 HTTP requests on DeleteInstance traversal, got %d", len(tr.reqs))
	}

	badValues := []string{
		"../other",
		"foo/bar",
		"foo?bar=1",
		"foo#frag",
		`foo\bar`,
		"..",
		"",
	}
	for _, bad := range badValues {
		c, tr := newCaptureTestClient("demo-proj", "us-central1-a", "us-central1")
		if _, err := c.GetStatus(ctx, bad); err == nil {
			t.Errorf("GetStatus(%q): expected error", bad)
		}
		if err := c.StartInstance(ctx, bad); err == nil {
			t.Errorf("StartInstance(%q): expected error", bad)
		}
		if err := c.StopInstance(ctx, bad); err == nil {
			t.Errorf("StopInstance(%q): expected error", bad)
		}
		if err := c.DeleteInstance(ctx, bad); err == nil {
			t.Errorf("DeleteInstance(%q): expected error", bad)
		}
		if _, err := c.GetSerialPortOutput(ctx, bad); err == nil {
			t.Errorf("GetSerialPortOutput(%q): expected error", bad)
		}
		if err := c.ResizeDisk(ctx, bad, 200); err == nil {
			t.Errorf("ResizeDisk(%q): expected error", bad)
		}
		if err := c.DeleteDisk(ctx, bad); err == nil {
			t.Errorf("DeleteDisk(%q): expected error", bad)
		}
		if _, err := c.CreateGamesSnapshot(ctx, bad); err == nil {
			t.Errorf("CreateGamesSnapshot(%q): expected error", bad)
		}
		if _, err := c.RestoreGamesDiskFromSnapshot(ctx, "cloudrig-box", bad, 100, "pd-balanced"); err == nil {
			t.Errorf("RestoreGamesDiskFromSnapshot(snap=%q): expected error", bad)
		}
		if err := c.DeleteSnapshot(ctx, bad); err == nil {
			t.Errorf("DeleteSnapshot(%q): expected error", bad)
		}
		if err := c.DeleteDailyStopSchedule(ctx, bad); err == nil {
			t.Errorf("DeleteDailyStopSchedule(%q): expected error", bad)
		}
		if err := c.AttachDailyStopSchedule(ctx, bad, "0 4 * * *", "UTC"); err == nil {
			t.Errorf("AttachDailyStopSchedule(%q): expected error", bad)
		}
		if err := c.waitOp(ctx, bad); err == nil {
			t.Errorf("waitOp(%q): expected error", bad)
		}
		if err := c.waitGlobalOp(ctx, bad); err == nil {
			t.Errorf("waitGlobalOp(%q): expected error", bad)
		}
		if len(tr.reqs) != 0 {
			t.Fatalf("expected 0 HTTP requests for malicious identifier %q, got %d", bad, len(tr.reqs))
		}
	}
}

func TestValidRequestsSucceedAndBuildExpectedURLs(t *testing.T) {
	ctx := context.Background()
	c, tr := newCaptureTestClient("demo-proj", "us-central1-a", "us-central1")
	tr.resp = func(req *http.Request) *http.Response {
		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader(`{"name":"op-1","status":"DONE"}`)),
			Header:     make(http.Header),
			Request:    req,
		}
	}

	if err := c.DeleteSnapshot(ctx, "cloudrig-box-games-20261212-120000"); err != nil {
		t.Fatalf("DeleteSnapshot valid failed: %v", err)
	}
	if len(tr.reqs) != 1 {
		t.Fatalf("expected 1 request, got %d", len(tr.reqs))
	}
	want := "https://compute.googleapis.com/compute/v1/projects/demo-proj/global/snapshots/cloudrig-box-games-20261212-120000"
	if got := tr.reqs[0].URL.String(); got != want {
		t.Fatalf("DeleteSnapshot URL = %q, want %q", got, want)
	}

	// Operation names with uppercase/underscores/dots are accepted
	if err := c.waitOp(ctx, "operation_1700000000.ABC-123"); err != nil {
		t.Fatalf("waitOp with valid API operation name failed: %v", err)
	}

	// Legacy domain-scoped project IDs are accepted
	cLegacy, trLegacy := newCaptureTestClient("example.com:demo-proj", "us-central1-a", "us-central1")
	if err := cLegacy.TestConnection(ctx); err != nil {
		t.Fatalf("TestConnection with legacy domain project failed: %v", err)
	}
	if len(trLegacy.reqs) != 1 {
		t.Fatalf("expected 1 request for legacy project, got %d", len(trLegacy.reqs))
	}
}

func TestNewClientValidation(t *testing.T) {
	validCases := []map[string]string{
		{"GCP_PROJECT": "demo-proj", "GCP_ZONE": "us-central1-a", "GCP_REGION": "us-central1"},
		{"GCP_PROJECT": "demo-proj", "GCP_ZONE": "any", "GCP_REGION": "us-central1"},
		{"GCP_PROJECT": "demo-proj", "GCP_ZONE": "", "GCP_REGION": ""},
		{"GCP_PROJECT": "example.com:my-proj", "GCP_ZONE": "asia-southeast1-b", "GCP_REGION": ""},
	}
	for _, vals := range validCases {
		if _, err := NewClient(&config.Env{Values: vals}); err != nil {
			t.Errorf("NewClient(%v) unexpected error: %v", vals, err)
		}
	}

	invalidCases := []map[string]string{
		{"GCP_PROJECT": "../other-proj", "GCP_ZONE": "us-central1-a"},
		{"GCP_PROJECT": "demo-proj/zones", "GCP_ZONE": "us-central1-a"},
		{"GCP_PROJECT": "demo-proj", "GCP_ZONE": "../../other"},
		{"GCP_PROJECT": "demo-proj", "GCP_ZONE": "us-central1-a?x=1"},
		{"GCP_PROJECT": "demo-proj", "GCP_REGION": "us-central1#frag"},
		{"GCP_PROJECT": "demo-proj", "GCP_REGION": "../europe-west1"},
	}
	for _, vals := range invalidCases {
		if _, err := NewClient(&config.Env{Values: vals}); err == nil {
			t.Errorf("NewClient(%v) expected error, got nil", vals)
		}
	}
}

func TestDoJSONDefenseInDepth(t *testing.T) {
	ctx := context.Background()
	c, tr := newCaptureTestClient("demo-proj", "us-central1-a", "us-central1")

	badURLs := []string{
		"https://evil.example.com/compute/v1/projects/demo-proj/zones",
		"http://compute.googleapis.com/compute/v1/projects/demo-proj/zones",
		"https://compute.googleapis.com/compute/v1/projects/demo-proj/global/snapshots/../../zones/us-central1-a/instances/vm",
		"https://compute.googleapis.com/compute/v1/projects/demo-proj/global/snapshots/%2e%2e/instances/vm",
		"https://compute.googleapis.com/compute/v1/projects/demo-proj/zones#fragment",
		"https://user@compute.googleapis.com/compute/v1/projects/demo-proj/zones",
		"https://compute.googleapis.com/other/v1/projects/demo-proj/zones",
	}
	for _, raw := range badURLs {
		if _, err := c.doJSON(ctx, http.MethodGet, raw, nil, nil); err == nil {
			t.Errorf("doJSON(%q): expected error, got nil", raw)
		}
	}
	if len(tr.reqs) != 0 {
		t.Fatalf("expected 0 HTTP requests from rejected doJSON URLs, got %d", len(tr.reqs))
	}

	// Even with a BaseURL test override, mismatched host or traversal is still rejected.
	cOverride, trOverride := newCaptureTestClient("demo-proj", "us-central1-a", "us-central1")
	cOverride.BaseURL = "http://127.0.0.1:18080"
	badOverrideURLs := []string{
		"https://evil.example.com/projects/demo-proj/zones",
		"http://127.0.0.1:18080/projects/demo-proj/global/snapshots/../../zones/us-central1-a/instances/vm",
		"http://127.0.0.1:18080/projects/demo-proj/global/snapshots/%2e%2e/instances/vm",
		"http://127.0.0.1:18080/projects/demo-proj/zones#frag",
	}
	for _, raw := range badOverrideURLs {
		if _, err := cOverride.doJSON(ctx, http.MethodGet, raw, nil, nil); err == nil {
			t.Errorf("doJSON with BaseURL override (%q): expected error, got nil", raw)
		}
	}
	if len(trOverride.reqs) != 0 {
		t.Fatalf("expected 0 HTTP requests from rejected BaseURL override URLs, got %d", len(trOverride.reqs))
	}
}

func TestGetStatusOffline(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer test-token" {
			t.Errorf("Authorization header = %q, want Bearer test-token", got)
		}
		switch r.URL.Path {
		case "/projects/demo-proj/zones/asia-southeast1-b/instances/cloudrig-box":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"name":        "cloudrig-box",
				"status":      "RUNNING",
				"machineType": "https://compute.googleapis.com/compute/v1/projects/demo-proj/zones/asia-southeast1-b/machineTypes/g2-standard-4",
				"guestAccelerators": []map[string]any{
					{"acceleratorType": "zones/asia-southeast1-b/acceleratorTypes/nvidia-l4"},
				},
				"networkInterfaces": []map[string]any{
					{
						"networkIP": "10.148.0.2",
						"accessConfigs": []map[string]any{
							{"natIP": "34.124.10.20", "networkTier": "STANDARD"},
						},
					},
				},
				"scheduling": map[string]any{
					"provisioningModel": "SPOT",
					"preemptible":       true,
				},
			})
		case "/projects/demo-proj/zones/asia-southeast1-b/instances/missing-vm":
			w.WriteHeader(http.StatusNotFound)
		case "/projects/demo-proj/aggregated/instances":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"items": map[string]any{
					"zones/asia-southeast1-b": map[string]any{
						"instances": []map[string]any{
							{
								"name":        "cloudrig-box",
								"status":      "RUNNING",
								"machineType": "zones/asia-southeast1-b/machineTypes/g2-standard-4",
							},
						},
					},
				},
			})
		default:
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer srv.Close()

	ctx := context.Background()

	t.Run("existing spot instance", func(t *testing.T) {
		c := newTestServerClient(srv, "asia-southeast1-b", "asia-southeast1")
		st, err := c.GetStatus(ctx, "cloudrig-box")
		if err != nil {
			t.Fatalf("GetStatus failed: %v", err)
		}
		if !st.Exists || st.Status != "RUNNING" || st.MachineType != "g2-standard-4" || st.GPUType != "nvidia-l4" || !st.Spot || st.ExternalIP != "34.124.10.20" || st.InternalIP != "10.148.0.2" || st.NetworkTier != "STANDARD" {
			t.Fatalf("unexpected status: %+v", st)
		}
	})

	t.Run("not found instance", func(t *testing.T) {
		c := newTestServerClient(srv, "asia-southeast1-b", "asia-southeast1")
		st, err := c.GetStatus(ctx, "missing-vm")
		if err != nil {
			t.Fatalf("GetStatus missing-vm failed: %v", err)
		}
		if st.Exists || st.Status != "NOT_FOUND" {
			t.Fatalf("expected NOT_FOUND, got %+v", st)
		}
	})

	t.Run("empty zone resolves via aggregated instances", func(t *testing.T) {
		c := newTestServerClient(srv, "", "asia-southeast1")
		st, err := c.GetStatus(ctx, "cloudrig-box")
		if err != nil {
			t.Fatalf("GetStatus with empty zone failed: %v", err)
		}
		if !st.Exists || st.Zone != "asia-southeast1-b" {
			t.Fatalf("expected resolved zone asia-southeast1-b, got %+v", st)
		}
	})
}

func TestTestConnectionOffline(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/projects/demo-proj/zones/asia-southeast1-b" {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"name":"asia-southeast1-b"}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	c := newTestServerClient(srv, "asia-southeast1-b", "asia-southeast1")
	if err := c.TestConnection(context.Background()); err != nil {
		t.Fatalf("TestConnection expected nil, got %v", err)
	}

	cMissing := newTestServerClient(srv, "us-unknown1-a", "us-unknown1")
	if err := cMissing.TestConnection(context.Background()); err == nil {
		t.Fatalf("TestConnection expected error for 404 zone")
	}
}

func TestPollOpImmediateDone(t *testing.T) {
	calls := 0
	const wantURL = computeBaseURL + "/projects/test-project/zones/us-central1-a/operations/op-1"
	c := newTestClient(func(req *http.Request) (*http.Response, error) {
		calls++
		if req.Method != http.MethodGet {
			t.Fatalf("expected GET, got %s", req.Method)
		}
		if req.URL.String() != wantURL {
			t.Fatalf("unexpected URL: got %q, want %q", req.URL.String(), wantURL)
		}
		return jsonResponse(http.StatusOK, `{"name":"op-1","status":"DONE"}`), nil
	})

	if err := c.pollOp(context.Background(), wantURL, "op-1", time.Millisecond, "gcp operation"); err != nil {
		t.Fatalf("pollOp returned unexpected error: %v", err)
	}
	if calls != 1 {
		t.Fatalf("expected 1 poll call, got %d", calls)
	}
}

func TestPollOpMultiPollCompletion(t *testing.T) {
	statuses := []string{"PENDING", "RUNNING", "DONE"}
	calls := 0
	const opURL = computeBaseURL + "/projects/test-project/zones/us-central1-a/operations/op-multi"
	c := newTestClient(func(req *http.Request) (*http.Response, error) {
		idx := calls
		if idx >= len(statuses) {
			idx = len(statuses) - 1
		}
		calls++
		return jsonResponse(http.StatusOK, `{"name":"op-multi","status":"`+statuses[idx]+`"}`), nil
	})

	if err := c.pollOp(context.Background(), opURL, "op-multi", time.Millisecond, "gcp operation"); err != nil {
		t.Fatalf("pollOp returned unexpected error: %v", err)
	}
	if calls != 3 {
		t.Fatalf("expected 3 poll calls, got %d", calls)
	}
}

func TestPollOpHTTPErrorPropagation(t *testing.T) {
	const opURL = computeBaseURL + "/projects/test-project/zones/us-central1-a/operations/op-err"
	c := newTestClient(func(req *http.Request) (*http.Response, error) {
		return jsonResponse(http.StatusInternalServerError, `backend failure`), nil
	})

	err := c.pollOp(context.Background(), opURL, "op-err", time.Millisecond, "gcp operation")
	if err == nil {
		t.Fatalf("expected HTTP error, got nil")
	}
	if !strings.Contains(err.Error(), "failed (500)") || !strings.Contains(err.Error(), "backend failure") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestPollOpContextCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	calls := 0
	const opURL = computeBaseURL + "/projects/test-project/zones/us-central1-a/operations/op-cancel"
	c := newTestClient(func(req *http.Request) (*http.Response, error) {
		calls++
		if calls == 2 {
			cancel()
		}
		return jsonResponse(http.StatusOK, `{"name":"op-cancel","status":"RUNNING"}`), nil
	})

	err := c.pollOp(ctx, opURL, "op-cancel", time.Millisecond, "gcp operation")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
}

func TestWaitOpSuccessAndErrorPrefix(t *testing.T) {
	const opName = "op-zonal-123"
	const wantURL = computeBaseURL + "/projects/test-project/zones/us-central1-a/operations/" + opName

	t.Run("success", func(t *testing.T) {
		c := newTestClient(func(req *http.Request) (*http.Response, error) {
			if req.Method != http.MethodGet || req.URL.String() != wantURL {
				t.Fatalf("unexpected request: %s %s", req.Method, req.URL.String())
			}
			return jsonResponse(http.StatusOK, `{"name":"`+opName+`","status":"DONE"}`), nil
		})
		if err := c.waitOp(context.Background(), opName); err != nil {
			t.Fatalf("waitOp returned unexpected error: %v", err)
		}
	})

	t.Run("operation error prefix", func(t *testing.T) {
		c := newTestClient(func(req *http.Request) (*http.Response, error) {
			return jsonResponse(http.StatusOK, `{"name":"`+opName+`","status":"DONE","error":{"errors":[{"code":"QUOTA_EXCEEDED","message":"not enough GPUs"}]}}`), nil
		})
		err := c.waitOp(context.Background(), opName)
		const wantErr = "gcp operation op-zonal-123 failed (QUOTA_EXCEEDED): not enough GPUs"
		if err == nil || err.Error() != wantErr {
			t.Fatalf("waitOp error = %v, want %q", err, wantErr)
		}
	})
}

func TestWaitGlobalOpSuccessAndErrorPrefix(t *testing.T) {
	const opName = "op-global-456"
	const wantURL = computeBaseURL + "/projects/test-project/global/operations/" + opName

	t.Run("success", func(t *testing.T) {
		c := newTestClient(func(req *http.Request) (*http.Response, error) {
			if req.Method != http.MethodGet || req.URL.String() != wantURL {
				t.Fatalf("unexpected request: %s %s", req.Method, req.URL.String())
			}
			return jsonResponse(http.StatusOK, `{"name":"`+opName+`","status":"DONE"}`), nil
		})
		if err := c.waitGlobalOp(context.Background(), opName); err != nil {
			t.Fatalf("waitGlobalOp returned unexpected error: %v", err)
		}
	})

	t.Run("operation error prefix", func(t *testing.T) {
		c := newTestClient(func(req *http.Request) (*http.Response, error) {
			return jsonResponse(http.StatusOK, `{"name":"`+opName+`","status":"DONE","error":{"errors":[{"code":"INVALID_IMAGE","message":"disk busy"}]}}`), nil
		})
		err := c.waitGlobalOp(context.Background(), opName)
		const wantErr = "gcp global operation op-global-456 failed (INVALID_IMAGE): disk busy"
		if err == nil || err.Error() != wantErr {
			t.Fatalf("waitGlobalOp error = %v, want %q", err, wantErr)
		}
	})
}

func TestPostAndWait(t *testing.T) {
	const targetURL = computeBaseURL + "/projects/test-project/zones/us-central1-a/instances/vm-1/start"

	t.Run("posts payload and waits on operation name", func(t *testing.T) {
		var gotBody map[string]string
		c := newTestClient(func(req *http.Request) (*http.Response, error) {
			if req.Method != http.MethodPost {
				t.Fatalf("expected POST, got %s", req.Method)
			}
			if req.URL.String() != targetURL {
				t.Fatalf("unexpected URL: got %q, want %q", req.URL.String(), targetURL)
			}
			if err := json.NewDecoder(req.Body).Decode(&gotBody); err != nil {
				t.Fatalf("decode request body: %v", err)
			}
			return jsonResponse(http.StatusOK, `{"name":"op-post-789","status":"PENDING"}`), nil
		})

		var waitedOp string
		err := c.postAndWait(context.Background(), targetURL, map[string]string{"k": "v"}, func(ctx context.Context, opName string) error {
			waitedOp = opName
			return nil
		})
		if err != nil {
			t.Fatalf("postAndWait returned unexpected error: %v", err)
		}
		if gotBody["k"] != "v" {
			t.Fatalf("unexpected payload sent: %+v", gotBody)
		}
		if waitedOp != "op-post-789" {
			t.Fatalf("wait callback received %q, want %q", waitedOp, "op-post-789")
		}
	})

	t.Run("propagates POST HTTP error without waiting", func(t *testing.T) {
		c := newTestClient(func(req *http.Request) (*http.Response, error) {
			return jsonResponse(http.StatusBadRequest, `bad request`), nil
		})

		waitCalled := false
		err := c.postAndWait(context.Background(), targetURL, nil, func(ctx context.Context, opName string) error {
			waitCalled = true
			return nil
		})
		if err == nil {
			t.Fatalf("expected error, got nil")
		}
		if waitCalled {
			t.Fatalf("wait callback should not be called on POST error")
		}
		if !strings.Contains(err.Error(), "failed (400)") {
			t.Fatalf("unexpected error: %v", err)
		}
	})

	t.Run("propagates wait error", func(t *testing.T) {
		c := newTestClient(func(req *http.Request) (*http.Response, error) {
			return jsonResponse(http.StatusOK, `{"name":"op-wait-err","status":"PENDING"}`), nil
		})

		wantErr := errors.New("poll failed")
		err := c.postAndWait(context.Background(), targetURL, nil, func(ctx context.Context, opName string) error {
			return wantErr
		})
		if !errors.Is(err, wantErr) {
			t.Fatalf("postAndWait error = %v, want %v", err, wantErr)
		}
	})
}

func TestBuildStartupScriptNormalizesLF(t *testing.T) {
	env := &config.Env{
		Values: map[string]string{
			"TAILSCALE_AUTH_KEY":     "tskey-auth-test",
			"TAILSCALE_HOSTNAME":     "cloudrig-box",
			"GAME_IDLE_MIN":          "30",
			"GAME_MAX_SESSION_HOURS": "6",
			"SUNSHINE_USER":          "cloudrig",
			"SUNSHINE_PASS":          "secret",
			"GAME_RES":               "1920x1080",
		},
	}
	script, err := BuildStartupScript(env)
	if err != nil {
		t.Fatalf("BuildStartupScript failed: %v", err)
	}
	if !strings.HasPrefix(script, "#!/usr/bin/env bash\n") {
		t.Fatalf("expected script to start with LF shebang")
	}
	if strings.Contains(script, "\r\n") {
		t.Fatalf("expected BuildStartupScript to normalize CRLF to LF, found \\r\\n in output")
	}
}
