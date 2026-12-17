package gcp

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/skyzea1/cloudrig-slint/internal/cloudutil"
	"github.com/skyzea1/cloudrig-slint/internal/config"
	"github.com/skyzea1/cloudrig-slint/internal/stream"
)

type rewriteTransport struct {
	target *url.URL
	base   http.RoundTripper
}

func (rt *rewriteTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	clone.URL.Scheme = rt.target.Scheme
	clone.URL.Host = rt.target.Host
	return rt.base.RoundTrip(clone)
}

func newTestGCPClient(t *testing.T, srv *httptest.Server, region, zone string) *Client {
	t.Helper()
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatalf("parse test server URL: %v", err)
	}
	c := &Client{
		Project: "demo-proj",
		Region:  region,
		Zone:    zone,
		HTTP: &http.Client{
			Transport: &rewriteTransport{
				target: u,
				base:   srv.Client().Transport,
			},
			Timeout: 10 * time.Second,
		},
	}
	c.setToken("test-token", time.Now().Add(time.Hour))
	return c
}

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

	// Verify secret vars are NOT exported, while non-secret vars remain exported,
	// and all values use single quotes with newlines stripped.
	wantLines := []string{
		`CLOUDRIG_TS_AUTH_KEY='tskey-auth-$(id)` + "`whoami`" + `$HOME'\''quote'\''injected'`,
		`export CLOUDRIG_TS_HOSTNAME='rig-$USER'\''01'`,
		`export CLOUDRIG_IDLE_MIN='15$(touch /tmp/pwn)'`,
		`export CLOUDRIG_MAX_SESSION_HOURS='6` + "`id`" + `'`,
		`export CLOUDRIG_SUNSHINE_USER='admin'\''$(whoami)'`,
		`CLOUDRIG_SUNSHINE_PASS='p@ss'\''word"$HOME$(id)` + "`uname`" + `'`,
		`export CLOUDRIG_GAME_RES='2560x1440'`,
	}
	for _, want := range wantLines {
		if !strings.Contains(script, want) {
			t.Errorf("expected script to contain %q\nheader:\n%s", want, script[:min(len(script), 500)])
		}
	}
	for _, forbidden := range []string{
		"export CLOUDRIG_TS_AUTH_KEY=",
		"export CLOUDRIG_SUNSHINE_PASS=",
	} {
		if strings.Contains(script, forbidden) {
			t.Errorf("expected secret variable not to be exported: found %q", forbidden)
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
		`unset CLOUDRIG_TS_AUTH_KEY TS_AUTH_KEY`,
		`unset CLOUDRIG_SUNSHINE_PASS SUNSHINE_PASS`,
		`IDLE_LIMIT='${IDLE_MIN}'`,
		`MAX_SESSION_HOURS='${MAX_SESSION_HOURS}'`,
		`Virtual     ${VIRTUAL_W} ${VIRTUAL_H}`,
		`Modes      ${XORG_MODES}`,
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
		custom = strings.Replace(custom, `if [ -f "$READY_FILE" ]; then`, "mount_games_disk() { :; }\n"+`if [ -f "$READY_FILE" ]; then`, 1)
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

	t.Run("mount_games_disk reboot expansion, ext4 validation, and UUID fstab", func(t *testing.T) {
		writeExec := func(dir, name, body string) {
			t.Helper()
			p := filepath.Join(dir, name)
			if err := os.WriteFile(p, []byte("#!/usr/bin/env bash\n"+body+"\n"), 0o755); err != nil {
				t.Fatal(err)
			}
		}

		setupEnv := func(t *testing.T, withDevice bool, readyExists bool, mountpointRC int, blkidScript string, mountRC int, resizeRC int) (string, string, string, string) {
			t.Helper()
			tmpDir := t.TempDir()
			binDir := filepath.Join(tmpDir, "bin")
			if err := os.MkdirAll(binDir, 0o755); err != nil {
				t.Fatal(err)
			}
			logFile := filepath.Join(tmpDir, "calls.log")
			fstabFile := filepath.Join(tmpDir, "fstab")
			if err := os.WriteFile(fstabFile, []byte("# mock fstab\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			mountDir := filepath.Join(tmpDir, "Games")
			readyFile := filepath.Join(tmpDir, "cloudrig-ready")
			if readyExists {
				if err := os.WriteFile(readyFile, nil, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			fakeDev := filepath.Join(tmpDir, "fake-games-dev")
			if withDevice {
				if err := os.WriteFile(fakeDev, []byte("dev"), 0o600); err != nil {
					t.Fatal(err)
				}
			}

			writeExec(binDir, "blkid", blkidScript)
			writeExec(binDir, "mkfs.ext4", fmt.Sprintf(`echo "mkfs.ext4 $*" >> %s`, shellSingleQuote(logFile)))
			writeExec(binDir, "mountpoint", fmt.Sprintf(`echo "mountpoint $*" >> %s; exit %d`, shellSingleQuote(logFile), mountpointRC))
			writeExec(binDir, "mount", fmt.Sprintf(`echo "mount $*" >> %s; exit %d`, shellSingleQuote(logFile), mountRC))
			writeExec(binDir, "resize2fs", fmt.Sprintf(`echo "resize2fs $*" >> %s; exit %d`, shellSingleQuote(logFile), resizeRC))
			writeExec(binDir, "chown", fmt.Sprintf(`echo "chown $*" >> %s`, shellSingleQuote(logFile)))

			custom := section
			custom = strings.Replace(custom, `READY_FILE="/var/lib/cloudrig/cloudrig-ready"`, `READY_FILE=`+shellSingleQuote(readyFile), 1)
			custom = strings.ReplaceAll(custom, `/dev/disk/by-id/google-cloudrig-games /dev/sdb`, fakeDev)
			custom = strings.ReplaceAll(custom, `[ -b "$candidate" ]`, `[ -e "$candidate" ]`)
			custom = strings.ReplaceAll(custom, `/home/gamer/Games`, mountDir)
			custom = strings.ReplaceAll(custom, `/etc/fstab`, fstabFile)
			return custom, binDir, logFile, fstabFile
		}

		t.Run("reboot expands already-mounted ext4 disk and writes UUID fstab", func(t *testing.T) {
			blkid := `
case "$*" in
  *"-s TYPE"*) echo "ext4" ;;
  *"-s PTTYPE"*) ;;
  *"-s UUID"*) echo "1111-2222-3333" ;;
esac`
			custom, binDir, logFile, fstabFile := setupEnv(t, true, true, 0, blkid, 0, 0)
			cmd := exec.Command("bash", "-euo", "pipefail", "-c", custom+"\necho SHOULD_NOT_RUN\n")
			cmd.Env = append(os.Environ(), "PATH="+binDir+":"+os.Getenv("PATH"))
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("expected exit 0, got %v\noutput: %s", err, out)
			}
			if strings.Contains(string(out), "SHOULD_NOT_RUN") {
				t.Fatalf("expected reboot guard to exit before continuing, got:\n%s", out)
			}
			calls, _ := os.ReadFile(logFile)
			callStr := string(calls)
			if strings.Contains(callStr, "mkfs.ext4") {
				t.Errorf("should not format existing ext4 disk, calls:\n%s", callStr)
			}
			if strings.Contains(callStr, "\nmount ") || strings.HasPrefix(callStr, "mount ") {
				t.Errorf("should skip mount when already mounted, calls:\n%s", callStr)
			}
			if !strings.Contains(callStr, "resize2fs ") {
				t.Errorf("expected resize2fs on reboot, calls:\n%s", callStr)
			}
			fstab, _ := os.ReadFile(fstabFile)
			if !strings.Contains(string(fstab), "UUID=1111-2222-3333 ") {
				t.Errorf("expected UUID= entry in fstab, got:\n%s", fstab)
			}
		})

		t.Run("blank disk formats as ext4, mounts, resizes, and writes UUID fstab", func(t *testing.T) {
			tmpFlag := filepath.Join(t.TempDir(), "formatted")
			blkid := fmt.Sprintf(`
if [ -f %s ]; then
  case "$*" in
    *"-s TYPE"*) echo "ext4" ;;
    *"-s PTTYPE"*) ;;
    *"-s UUID"*) echo "aaaa-bbbb-cccc" ;;
  esac
else
  exit 2
fi`, shellSingleQuote(tmpFlag))
			custom, binDir, logFile, fstabFile := setupEnv(t, true, true, 1, blkid, 0, 0)
			writeExec(binDir, "mkfs.ext4", fmt.Sprintf(`echo "mkfs.ext4 $*" >> %s; touch %s`, shellSingleQuote(logFile), shellSingleQuote(tmpFlag)))

			cmd := exec.Command("bash", "-euo", "pipefail", "-c", custom)
			cmd.Env = append(os.Environ(), "PATH="+binDir+":"+os.Getenv("PATH"))
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("expected exit 0, got %v\noutput: %s", err, out)
			}
			calls, _ := os.ReadFile(logFile)
			callStr := string(calls)
			for _, want := range []string{"mkfs.ext4 -F ", "mount -o defaults,noatime ", "resize2fs "} {
				if !strings.Contains(callStr, want) {
					t.Errorf("expected %q in calls:\n%s", want, callStr)
				}
			}
			fstab, _ := os.ReadFile(fstabFile)
			if !strings.Contains(string(fstab), "UUID=aaaa-bbbb-cccc ") {
				t.Errorf("expected UUID= entry in fstab, got:\n%s", fstab)
			}
			if strings.Contains(string(fstab), "fake-games-dev") {
				t.Errorf("fstab should not contain raw device path, got:\n%s", fstab)
			}
		})

		t.Run("partitioned disk fails without formatting or mounting", func(t *testing.T) {
			blkid := `
case "$*" in
  *"-s TYPE"*) ;;
  *"-s PTTYPE"*) echo "gpt" ;;
esac`
			custom, binDir, logFile, fstabFile := setupEnv(t, true, true, 1, blkid, 0, 0)
			cmd := exec.Command("bash", "-euo", "pipefail", "-c", custom)
			cmd.Env = append(os.Environ(), "PATH="+binDir+":"+os.Getenv("PATH"))
			out, err := cmd.CombinedOutput()
			if err == nil {
				t.Fatalf("expected non-zero exit for partitioned disk, output:\n%s", out)
			}
			if !strings.Contains(string(out), "partition table") {
				t.Errorf("expected partition table error, got:\n%s", out)
			}
			calls, _ := os.ReadFile(logFile)
			if len(calls) != 0 {
				t.Errorf("expected no mkfs/mount/resize calls, got:\n%s", calls)
			}
			fstab, _ := os.ReadFile(fstabFile)
			if strings.Contains(string(fstab), "UUID=") {
				t.Errorf("expected fstab unchanged, got:\n%s", fstab)
			}
		})

		t.Run("non-ext4 filesystem fails without formatting or mounting", func(t *testing.T) {
			blkid := `
case "$*" in
  *"-s TYPE"*) echo "ntfs" ;;
  *"-s PTTYPE"*) ;;
esac`
			custom, binDir, logFile, fstabFile := setupEnv(t, true, true, 1, blkid, 0, 0)
			cmd := exec.Command("bash", "-euo", "pipefail", "-c", custom)
			cmd.Env = append(os.Environ(), "PATH="+binDir+":"+os.Getenv("PATH"))
			out, err := cmd.CombinedOutput()
			if err == nil {
				t.Fatalf("expected non-zero exit for ntfs disk, output:\n%s", out)
			}
			if !strings.Contains(string(out), "unsupported filesystem") {
				t.Errorf("expected unsupported filesystem error, got:\n%s", out)
			}
			calls, _ := os.ReadFile(logFile)
			if len(calls) != 0 {
				t.Errorf("expected no mkfs/mount/resize calls, got:\n%s", calls)
			}
			fstab, _ := os.ReadFile(fstabFile)
			if strings.Contains(string(fstab), "UUID=") {
				t.Errorf("expected fstab unchanged, got:\n%s", fstab)
			}
		})

		t.Run("mount failure fails script and does not write fstab", func(t *testing.T) {
			blkid := `
case "$*" in
  *"-s TYPE"*) echo "ext4" ;;
  *"-s PTTYPE"*) ;;
  *"-s UUID"*) echo "1111-2222-3333" ;;
esac`
			custom, binDir, _, fstabFile := setupEnv(t, true, true, 1, blkid, 32, 0)
			cmd := exec.Command("bash", "-euo", "pipefail", "-c", custom)
			cmd.Env = append(os.Environ(), "PATH="+binDir+":"+os.Getenv("PATH"))
			if out, err := cmd.CombinedOutput(); err == nil {
				t.Fatalf("expected mount failure to abort script, output:\n%s", out)
			}
			fstab, _ := os.ReadFile(fstabFile)
			if strings.Contains(string(fstab), "UUID=") {
				t.Errorf("expected fstab not written when mount fails, got:\n%s", fstab)
			}
		})

		t.Run("resize2fs failure fails script", func(t *testing.T) {
			blkid := `
case "$*" in
  *"-s TYPE"*) echo "ext4" ;;
  *"-s PTTYPE"*) ;;
  *"-s UUID"*) echo "1111-2222-3333" ;;
esac`
			custom, binDir, _, _ := setupEnv(t, true, true, 0, blkid, 0, 1)
			cmd := exec.Command("bash", "-euo", "pipefail", "-c", custom)
			cmd.Env = append(os.Environ(), "PATH="+binDir+":"+os.Getenv("PATH"))
			if out, err := cmd.CombinedOutput(); err == nil {
				t.Fatalf("expected resize2fs failure to abort script, output:\n%s", out)
			}
		})

		t.Run("no secondary disk returns 0 cleanly on reboot", func(t *testing.T) {
			custom, binDir, logFile, _ := setupEnv(t, false, true, 1, "", 0, 0)
			cmd := exec.Command("bash", "-euo", "pipefail", "-c", custom+"\necho SHOULD_NOT_RUN\n")
			cmd.Env = append(os.Environ(), "PATH="+binDir+":"+os.Getenv("PATH"))
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("expected clean exit 0 without secondary disk, got %v\noutput: %s", err, out)
			}
			if strings.Contains(string(out), "SHOULD_NOT_RUN") {
				t.Fatalf("expected reboot guard exit, got:\n%s", out)
			}
			calls, _ := os.ReadFile(logFile)
			if len(calls) != 0 {
				t.Errorf("expected no disk tool calls without secondary disk, got:\n%s", calls)
			}
		})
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

func TestBootstrapI386OrderingAndSunshineFailureGating(t *testing.T) {
	script, err := BuildStartupScript(&config.Env{})
	if err != nil {
		t.Fatalf("BuildStartupScript: %v", err)
	}

	// 1. Verify i386 architecture is added once without || true before apt-get update -y.
	if strings.Contains(script, "dpkg --add-architecture i386 || true") {
		t.Fatalf("expected dpkg --add-architecture i386 not to mask errors with || true")
	}
	if count := strings.Count(script, "dpkg --add-architecture i386"); count != 1 {
		t.Fatalf("expected exactly 1 dpkg --add-architecture i386 call, got %d", count)
	}
	archIdx := strings.Index(script, "dpkg --add-architecture i386")
	aptUpdateIdx := strings.Index(script, "apt-get update -y")
	if archIdx == -1 || aptUpdateIdx == -1 || archIdx >= aptUpdateIdx {
		t.Fatalf("expected dpkg --add-architecture i386 (idx %d) before apt-get update -y (idx %d)", archIdx, aptUpdateIdx)
	}

	// 2. Verify ERR trap and failure marker are installed after DEBIAN_FRONTEND=noninteractive.
	debFrontendIdx := strings.Index(script, "export DEBIAN_FRONTEND=noninteractive")
	trapIdx := strings.Index(script, "trap on_bootstrap_error ERR")
	if debFrontendIdx == -1 || trapIdx == -1 || trapIdx <= debFrontendIdx {
		t.Fatalf("expected trap on_bootstrap_error ERR (idx %d) after export DEBIAN_FRONTEND=noninteractive (idx %d)", trapIdx, debFrontendIdx)
	}
	if !strings.Contains(script, `FAILED_FILE="/var/lib/cloudrig/cloudrig-failed"`) {
		t.Fatalf("expected FAILED_FILE definition in bootstrap script")
	}

	// 3. Verify Sunshine download/install do not mask errors and Sunshine is verified before READY_FILE.
	if strings.Contains(script, `sunshine-ubuntu-22.04-amd64.deb" -o "$SUNSHINE_DEB" || true`) {
		t.Fatalf("expected Sunshine download not to mask errors with || true")
	}
	if strings.Contains(script, `apt-get install -y "$SUNSHINE_DEB" || apt-get -f install -y`) {
		t.Fatalf("expected Sunshine apt-get install not to mask errors with fallback")
	}
	readyIdx := strings.Index(script, `touch "$READY_FILE"`)
	verifySunshineIdx := strings.LastIndex(script, `command -v sunshine >/dev/null 2>&1`)
	verifyServiceIdx := strings.Index(script, `systemctl is-enabled cloudrig-sunshine.service`)
	if readyIdx == -1 || verifySunshineIdx == -1 || verifyServiceIdx == -1 {
		t.Fatalf("missing ready or sunshine verification commands (ready=%d, sunshine=%d, service=%d)", readyIdx, verifySunshineIdx, verifyServiceIdx)
	}
	if verifySunshineIdx >= readyIdx || verifyServiceIdx >= readyIdx {
		t.Fatalf("expected sunshine (%d) and service (%d) verification before touch READY_FILE (%d)", verifySunshineIdx, verifyServiceIdx, readyIdx)
	}

	// 4. Behavioral bash tests for ERR trap, Sunshine failure gating, and optional steam-installer tolerance.
	if runtime.GOOS == "windows" {
		t.Skip("bash behavioral test runs on Unix")
	}
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash not found in PATH")
	}

	trapStart := strings.Index(script, "export DEBIAN_FRONTEND=noninteractive")
	trapEnd := strings.Index(script, "run_tailscale_up()")
	if trapStart == -1 || trapEnd == -1 || trapStart >= trapEnd {
		t.Fatalf("failed to extract ERR trap section")
	}
	trapSection := script[trapStart:trapEnd]

	sunStart := strings.Index(script, `CURRENT_STEP="sunshine-install"`)
	sunEnd := strings.Index(script, `CURRENT_STEP="sunshine-config"`)
	if sunStart == -1 || sunEnd == -1 || sunStart >= sunEnd {
		t.Fatalf("failed to extract sunshine-install section")
	}
	sunshineInstallSection := script[sunStart:sunEnd]

	verifyStart := strings.Index(script, `CURRENT_STEP="verify-sunshine"`)
	verifyEnd := strings.Index(script, `if [ "$NEED_REBOOT" -eq 1 ]; then`)
	if verifyStart == -1 || verifyEnd == -1 || verifyStart >= verifyEnd {
		t.Fatalf("failed to extract verify-sunshine section")
	}
	verifySection := script[verifyStart:verifyEnd]

	writeStub := func(t *testing.T, dir, name, body string) {
		t.Helper()
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte("#!/usr/bin/env bash\n"+body+"\n"), 0o755); err != nil {
			t.Fatalf("write stub %s: %v", name, err)
		}
	}

	t.Run("sunshine download failure triggers ERR trap and writes failed marker", func(t *testing.T) {
		tmpDir := t.TempDir()
		binDir := filepath.Join(tmpDir, "bin")
		if err := os.MkdirAll(binDir, 0o755); err != nil {
			t.Fatal(err)
		}
		writeStub(t, binDir, "curl", "exit 22")
		writeStub(t, binDir, "apt-get", "exit 0")

		readyFile := filepath.Join(tmpDir, "cloudrig-ready")
		legacyReady := filepath.Join(tmpDir, "legacy-ready")
		failedFile := filepath.Join(tmpDir, "cloudrig-failed")
		sunDeb := filepath.Join(tmpDir, "sunshine.deb")
		if err := os.WriteFile(readyFile, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(legacyReady, nil, 0o600); err != nil {
			t.Fatal(err)
		}

		body := "READY_FILE=" + shellSingleQuote(readyFile) + "\n" +
			"FAILED_FILE=" + shellSingleQuote(failedFile) + "\n" +
			strings.ReplaceAll(trapSection, "/var/run/cloudrig-ready", legacyReady) + "\n" +
			strings.ReplaceAll(sunshineInstallSection, "/tmp/sunshine.deb", sunDeb) + "\n" +
			"echo SHOULD_NOT_REACH\n"

		cmd := exec.Command("bash", "-euo", "pipefail", "-c", body)
		cmd.Env = append(os.Environ(), "PATH="+binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
		out, err := cmd.CombinedOutput()
		if err == nil {
			t.Fatalf("expected non-zero exit on curl failure, output:\n%s", out)
		}
		if strings.Contains(string(out), "SHOULD_NOT_REACH") {
			t.Fatalf("script continued past failed Sunshine download:\n%s", out)
		}
		if !strings.Contains(string(out), "[cloudrig] Bootstrap failed: step=sunshine-install exit_code=22") {
			t.Fatalf("expected failure log with step and exit code, got:\n%s", out)
		}
		if _, statErr := os.Stat(readyFile); !errors.Is(statErr, os.ErrNotExist) {
			t.Errorf("expected READY_FILE to be removed, stat err = %v", statErr)
		}
		if _, statErr := os.Stat(legacyReady); !errors.Is(statErr, os.ErrNotExist) {
			t.Errorf("expected legacy ready file to be removed, stat err = %v", statErr)
		}
		failedBytes, readErr := os.ReadFile(failedFile)
		if readErr != nil {
			t.Fatalf("expected FAILED_FILE to be written: %v", readErr)
		}
		failedText := string(failedBytes)
		if !strings.Contains(failedText, "step=sunshine-install") || !strings.Contains(failedText, "exit_code=22") {
			t.Errorf("unexpected FAILED_FILE content:\n%s", failedText)
		}
	})

	t.Run("sunshine sha256 mismatch removes deb and triggers ERR trap", func(t *testing.T) {
		tmpDir := t.TempDir()
		binDir := filepath.Join(tmpDir, "bin")
		if err := os.MkdirAll(binDir, 0o755); err != nil {
			t.Fatal(err)
		}
		sunDeb := filepath.Join(tmpDir, "sunshine.deb")
		writeStub(t, binDir, "curl", "printf 'tampered-bytes' > "+shellSingleQuote(sunDeb))
		writeStub(t, binDir, "sha256sum", "exit 1")
		writeStub(t, binDir, "apt-get", "exit 0")

		readyFile := filepath.Join(tmpDir, "cloudrig-ready")
		legacyReady := filepath.Join(tmpDir, "legacy-ready")
		failedFile := filepath.Join(tmpDir, "cloudrig-failed")

		body := "READY_FILE=" + shellSingleQuote(readyFile) + "\n" +
			"FAILED_FILE=" + shellSingleQuote(failedFile) + "\n" +
			strings.ReplaceAll(trapSection, "/var/run/cloudrig-ready", legacyReady) + "\n" +
			strings.ReplaceAll(sunshineInstallSection, "/tmp/sunshine.deb", sunDeb) + "\n" +
			"echo SHOULD_NOT_REACH\n"

		cmd := exec.Command("bash", "-euo", "pipefail", "-c", body)
		cmd.Env = append(os.Environ(), "PATH="+binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
		out, err := cmd.CombinedOutput()
		if err == nil {
			t.Fatalf("expected non-zero exit on sha256 mismatch, output:\n%s", out)
		}
		if strings.Contains(string(out), "SHOULD_NOT_REACH") {
			t.Fatalf("script continued past SHA-256 verification failure:\n%s", out)
		}
		if !strings.Contains(string(out), "[cloudrig] Bootstrap failed: step=sunshine-install exit_code=1") {
			t.Fatalf("expected failure log with step=sunshine-install exit_code=1, got:\n%s", out)
		}
		if _, statErr := os.Stat(sunDeb); !errors.Is(statErr, os.ErrNotExist) {
			t.Errorf("expected unverified sunshine.deb to be removed, stat err = %v", statErr)
		}
		failedBytes, readErr := os.ReadFile(failedFile)
		if readErr != nil {
			t.Fatalf("expected FAILED_FILE to be written: %v", readErr)
		}
		if !strings.Contains(string(failedBytes), "step=sunshine-install") {
			t.Errorf("unexpected FAILED_FILE content:\n%s", string(failedBytes))
		}
	})

	t.Run("sunshine apt-get install failure triggers ERR trap", func(t *testing.T) {
		tmpDir := t.TempDir()
		binDir := filepath.Join(tmpDir, "bin")
		if err := os.MkdirAll(binDir, 0o755); err != nil {
			t.Fatal(err)
		}
		sunDeb := filepath.Join(tmpDir, "sunshine.deb")
		writeStub(t, binDir, "curl", "printf 'deb-bytes' > "+shellSingleQuote(sunDeb))
		writeStub(t, binDir, "sha256sum", "exit 0")
		writeStub(t, binDir, "apt-get", "exit 100")

		readyFile := filepath.Join(tmpDir, "cloudrig-ready")
		legacyReady := filepath.Join(tmpDir, "legacy-ready")
		failedFile := filepath.Join(tmpDir, "cloudrig-failed")

		body := "READY_FILE=" + shellSingleQuote(readyFile) + "\n" +
			"FAILED_FILE=" + shellSingleQuote(failedFile) + "\n" +
			strings.ReplaceAll(trapSection, "/var/run/cloudrig-ready", legacyReady) + "\n" +
			strings.ReplaceAll(sunshineInstallSection, "/tmp/sunshine.deb", sunDeb) + "\n"

		cmd := exec.Command("bash", "-euo", "pipefail", "-c", body)
		cmd.Env = append(os.Environ(), "PATH="+binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
		out, err := cmd.CombinedOutput()
		if err == nil {
			t.Fatalf("expected non-zero exit on apt-get failure, output:\n%s", out)
		}
		if !strings.Contains(string(out), "[cloudrig] Bootstrap failed: step=sunshine-install exit_code=100") {
			t.Fatalf("expected failure log with exit_code=100, got:\n%s", out)
		}
		failedBytes, readErr := os.ReadFile(failedFile)
		if readErr != nil {
			t.Fatalf("expected FAILED_FILE to be written: %v", readErr)
		}
		if !strings.Contains(string(failedBytes), "exit_code=100") {
			t.Errorf("unexpected FAILED_FILE content:\n%s", string(failedBytes))
		}
	})

	t.Run("disabled sunshine service fails before writing ready marker", func(t *testing.T) {
		tmpDir := t.TempDir()
		binDir := filepath.Join(tmpDir, "bin")
		if err := os.MkdirAll(binDir, 0o755); err != nil {
			t.Fatal(err)
		}
		writeStub(t, binDir, "sunshine", "exit 0")
		writeStub(t, binDir, "systemctl", "exit 1")

		readyFile := filepath.Join(tmpDir, "cloudrig-ready")
		legacyReady := filepath.Join(tmpDir, "legacy-ready")
		failedFile := filepath.Join(tmpDir, "cloudrig-failed")

		body := "READY_FILE=" + shellSingleQuote(readyFile) + "\n" +
			"FAILED_FILE=" + shellSingleQuote(failedFile) + "\n" +
			strings.ReplaceAll(trapSection, "/var/run/cloudrig-ready", legacyReady) + "\n" +
			strings.ReplaceAll(verifySection, "/var/run/cloudrig-ready", legacyReady) + "\n"

		cmd := exec.Command("bash", "-euo", "pipefail", "-c", body)
		cmd.Env = append(os.Environ(), "PATH="+binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
		out, err := cmd.CombinedOutput()
		if err == nil {
			t.Fatalf("expected non-zero exit when cloudrig-sunshine.service is not enabled, output:\n%s", out)
		}
		if strings.Contains(string(out), "[cloudrig] Bootstrap complete") {
			t.Fatalf("must not log Bootstrap complete when sunshine service is disabled:\n%s", out)
		}
		if !strings.Contains(string(out), "[cloudrig] Bootstrap failed: step=verify-sunshine") {
			t.Fatalf("expected verify-sunshine failure log, got:\n%s", out)
		}
		if _, statErr := os.Stat(readyFile); !errors.Is(statErr, os.ErrNotExist) {
			t.Errorf("expected READY_FILE not to exist, stat err = %v", statErr)
		}
		if _, statErr := os.Stat(failedFile); statErr != nil {
			t.Errorf("expected FAILED_FILE to exist, stat err = %v", statErr)
		}
	})

	t.Run("optional steam-installer failure does not trip ERR trap and stale failed file is cleared", func(t *testing.T) {
		tmpDir := t.TempDir()
		binDir := filepath.Join(tmpDir, "bin")
		if err := os.MkdirAll(binDir, 0o755); err != nil {
			t.Fatal(err)
		}
		writeStub(t, binDir, "sunshine", "exit 0")
		writeStub(t, binDir, "systemctl", "exit 0")
		writeStub(t, binDir, "debconf-set-selections", "exit 1")
		writeStub(t, binDir, "apt-get", "exit 1")

		readyFile := filepath.Join(tmpDir, "cloudrig-ready")
		legacyReady := filepath.Join(tmpDir, "legacy-ready")
		failedFile := filepath.Join(tmpDir, "cloudrig-failed")
		if err := os.WriteFile(failedFile, []byte("stale failure\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		steamStart := strings.Index(script, `CURRENT_STEP="steam"`)
		steamEnd := strings.Index(script, `CURRENT_STEP="watchdog"`)
		if steamStart == -1 || steamEnd == -1 || steamStart >= steamEnd {
			t.Fatalf("failed to extract steam section")
		}
		steamSection := script[steamStart:steamEnd]

		body := "READY_FILE=" + shellSingleQuote(readyFile) + "\n" +
			"FAILED_FILE=" + shellSingleQuote(failedFile) + "\n" +
			strings.ReplaceAll(trapSection, "/var/run/cloudrig-ready", legacyReady) + "\n" +
			steamSection + "\n" +
			strings.ReplaceAll(verifySection, "/var/run/cloudrig-ready", legacyReady) + "\n"

		cmd := exec.Command("bash", "-euo", "pipefail", "-c", body)
		cmd.Env = append(os.Environ(), "PATH="+binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("expected clean exit 0 when optional steam-installer fails, got %v\noutput:\n%s", err, out)
		}
		if !strings.Contains(string(out), "[cloudrig] Bootstrap complete") {
			t.Fatalf("expected Bootstrap complete log, got:\n%s", out)
		}
		if _, statErr := os.Stat(readyFile); statErr != nil {
			t.Errorf("expected READY_FILE to exist, stat err = %v", statErr)
		}
		if _, statErr := os.Stat(failedFile); !errors.Is(statErr, os.ErrNotExist) {
			t.Errorf("expected stale FAILED_FILE to be removed, stat err = %v", statErr)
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
	cases := []struct {
		name      string
		authKey   string
		hostname  string
		wantKey   string
		wantHost  string
		forbidden []string
	}{
		{
			name:     "ascii_quotes_and_newlines",
			authKey:  "tskey-auth-'evil'\nwhoami",
			hostname: "box'01\r\n",
			wantKey:  "tskey-auth-'evil'\nwhoami",
			wantHost: "box'01",
			forbidden: []string{
				"\nwhoami",
				"--authkey='",
				"--hostname='",
			},
		},
		{
			name:     "unicode_single_quotes_u2018_u2019_u201a_u201b",
			authKey:  "tskey\u2018; Write-Output key_marker; #",
			hostname: "box\u2019\u201a\u201b; Write-Output cloudrig_marker; #",
			wantKey:  "tskey\u2018; Write-Output key_marker; #",
			wantHost: "box\u2019\u201a\u201b; Write-Output cloudrig_marker; #",
			forbidden: []string{
				"Write-Output key_marker",
				"Write-Output cloudrig_marker",
				"--authkey='",
				"--hostname='",
			},
		},
		{
			name:     "ec2_closing_powershell_tag",
			authKey:  "tskey-auth-123",
			hostname: "box</powershell><script>echo cloudrig_marker</script><powershell>",
			wantKey:  "tskey-auth-123",
			wantHost: "box</powershell><script>echo cloudrig_marker</script><powershell>",
			forbidden: []string{
				"</powershell>",
				"<script>",
				"cloudrig_marker",
			},
		},
		{
			name:     "normal_ascii_values",
			authKey:  "tskey-auth-abc123",
			hostname: "my-gaming-rig",
			wantKey:  "tskey-auth-abc123",
			wantHost: "my-gaming-rig",
			forbidden: []string{
				"--authkey='",
				"--hostname='",
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := &config.Env{
				Values: map[string]string{
					"TAILSCALE_AUTH_KEY": tc.authKey,
					"TAILSCALE_HOSTNAME": tc.hostname,
				},
			}
			script := BuildWindowsBootScript(env)
			for _, bad := range tc.forbidden {
				if strings.Contains(strings.ToLower(script), strings.ToLower(bad)) {
					t.Fatalf("script must not contain %q:\n%s", bad, script)
				}
			}
			wantKeyLine := fmt.Sprintf("$tsKey = [System.Text.Encoding]::UTF8.GetString([System.Convert]::FromBase64String('%s'))",
				base64.StdEncoding.EncodeToString([]byte(tc.wantKey)))
			wantHostLine := fmt.Sprintf("$tsHost = [System.Text.Encoding]::UTF8.GetString([System.Convert]::FromBase64String('%s'))",
				base64.StdEncoding.EncodeToString([]byte(tc.wantHost)))
			if !strings.Contains(script, wantKeyLine) {
				t.Fatalf("expected Base64 $tsKey assignment %q, got:\n%s", wantKeyLine, script)
			}
			if !strings.Contains(script, wantHostLine) {
				t.Fatalf("expected Base64 $tsHost assignment %q, got:\n%s", wantHostLine, script)
			}
			if !strings.Contains(script, "[System.IO.File]::WriteAllText($tsKeyFile, $tsKey, (New-Object System.Text.UTF8Encoding($false)))") {
				t.Fatalf("expected $tsKey to be written to restricted temp file, got:\n%s", script)
			}
			if !strings.Contains(script, `"--authkey=file:$tsKeyFile" --hostname=$tsHost --unattended`) {
				t.Fatalf("expected tailscale.exe to receive --authkey=file:$tsKeyFile and $tsHost, got:\n%s", script)
			}
			if !strings.Contains(script, "icacls $tsKeyFile /inheritance:r") || !strings.Contains(script, "Remove-Item -LiteralPath $tsKeyFile") {
				t.Fatalf("expected restricted ACL and finally cleanup of temp authkey file, got:\n%s", script)
			}
		})
	}

	t.Run("empty_auth_key_omits_tailscale_up", func(t *testing.T) {
		env := &config.Env{
			Values: map[string]string{
				"TAILSCALE_AUTH_KEY": "   ",
				"TAILSCALE_HOSTNAME": "box\u2019; Write-Output cloudrig_marker; #",
			},
		}
		script := BuildWindowsBootScript(env)
		if strings.Contains(script, "tailscale.exe") || strings.Contains(script, "$tsKey") || strings.Contains(script, "$tsHost") {
			t.Fatalf("expected tailscale.exe up to be omitted when TAILSCALE_AUTH_KEY is empty, got:\n%s", script)
		}
	})

	t.Run("writes_updated_watchdog_config", func(t *testing.T) {
		env := &config.Env{
			Values: map[string]string{
				"TAILSCALE_AUTH_KEY":     "tskey-auth-abc123",
				"TAILSCALE_HOSTNAME":     "my-gaming-rig",
				"GAME_IDLE_MIN":          "25",
				"GAME_MAX_SESSION_HOURS": "8",
			},
		}
		script := BuildWindowsBootScript(env)
		if !strings.Contains(script, `"IDLE_LIMIT":25,"MAX_SESSION_HOURS":8,"BOOT_GRACE":20`) {
			t.Fatalf("expected BuildWindowsBootScript to write updated watchdog.json, got:\n%s", script)
		}
	})
}

func TestBuildWindowsBootstrapScriptEscaping(t *testing.T) {
	authKey := "tskey\u2018\u2019; Write-Output key_marker; #"
	hostname := "box\u201a\u201b</powershell><script>echo host_marker</script>"
	sunUser := "admin\u2019; Write-Output user_marker; #"
	sunPass := "p@ss'\u2018\nWrite-Output pass_marker</PowerShell>"

	env := &config.Env{
		Values: map[string]string{
			"TAILSCALE_AUTH_KEY": authKey,
			"TAILSCALE_HOSTNAME": hostname,
			"SUNSHINE_USER":      sunUser,
			"SUNSHINE_PASS":      sunPass,
		},
	}
	script := BuildWindowsBootstrapScript(env)

	for _, bad := range []string{
		"key_marker",
		"host_marker",
		"user_marker",
		"pass_marker",
		"</powershell><script>",
		"pass_marker</powershell>",
		"--authkey='",
		"--hostname='",
		"--creds '",
	} {
		if strings.Contains(strings.ToLower(script), strings.ToLower(bad)) {
			t.Fatalf("bootstrap script must not contain %q:\n%s", bad, script)
		}
	}

	wantLines := []string{
		fmt.Sprintf("$tsKey = [System.Text.Encoding]::UTF8.GetString([System.Convert]::FromBase64String('%s'))",
			base64.StdEncoding.EncodeToString([]byte(authKey))),
		fmt.Sprintf("$tsHost = [System.Text.Encoding]::UTF8.GetString([System.Convert]::FromBase64String('%s'))",
			base64.StdEncoding.EncodeToString([]byte(hostname))),
		"  [System.IO.File]::WriteAllText($tsKeyFile, $tsKey, (New-Object System.Text.UTF8Encoding($false)))",
		"  & 'C:\\Program Files\\Tailscale\\tailscale.exe' up \"--authkey=file:$tsKeyFile\" --hostname=$tsHost --unattended *>$null",
		fmt.Sprintf("  $sunUser = [System.Text.Encoding]::UTF8.GetString([System.Convert]::FromBase64String('%s'))",
			base64.StdEncoding.EncodeToString([]byte(sunUser))),
		fmt.Sprintf("  $sunPass = [System.Text.Encoding]::UTF8.GetString([System.Convert]::FromBase64String('%s'))",
			base64.StdEncoding.EncodeToString([]byte(sunPass))),
		"  & 'C:\\Program Files\\Sunshine\\sunshine.exe' --creds $sunUser $sunPass *>$null",
	}
	for _, want := range wantLines {
		if !strings.Contains(script, want) {
			t.Fatalf("bootstrap script missing expected line %q", want)
		}
	}

	t.Run("empty_auth_key_omits_tailscale_up", func(t *testing.T) {
		emptyEnv := &config.Env{Values: map[string]string{}}
		s := BuildWindowsBootstrapScript(emptyEnv)
		if strings.Contains(s, "tailscale.exe' up") || strings.Contains(s, "$tsKey") {
			t.Fatalf("expected tailscale.exe up to be omitted when TAILSCALE_AUTH_KEY is empty")
		}
		if !strings.Contains(s, "--creds $sunUser $sunPass") {
			t.Fatalf("expected sunshine --creds $sunUser $sunPass to still be present")
		}
	})
}

func TestEscapePowerShellSingleQuoted(t *testing.T) {
	in := "a'b\u2018c\u2019d\u201ae\u201bf\rg\nh\x00i\u0085j\u2028k\u2029l"
	want := "a''b\u2018\u2018c\u2019\u2019d\u201a\u201ae\u201b\u201bfghijkl"
	if got := escapePowerShellSingleQuoted(in); got != want {
		t.Fatalf("escapePowerShellSingleQuoted(%q) = %q, want %q", in, got, want)
	}
}

func TestBuildWindowsBootstrapScriptInstallsWatchdog(t *testing.T) {
	env := &config.Env{
		Values: map[string]string{
			"TAILSCALE_AUTH_KEY":     "tskey-auth-test",
			"TAILSCALE_HOSTNAME":     "cloudrig-win",
			"SUNSHINE_USER":          "cloudrig",
			"SUNSHINE_PASS":          "pass",
			"GAME_IDLE_MIN":          "20",
			"GAME_MAX_SESSION_HOURS": "4",
		},
	}
	script := BuildWindowsBootstrapScript(env)
	required := []string{
		`watchdog.json`,
		`"IDLE_LIMIT":20,"MAX_SESSION_HOURS":4,"BOOT_GRACE":20`,
		`watchdog.ps1`,
		`schtasks /Create /TN 'CloudRigWatchdog' /SC MINUTE /MO 1 /RU SYSTEM /RL HIGHEST /F`,
		`$txThreshold = [int64]204800`,
		`$rxThreshold = [int64]10485760`,
		`-band 1024`,
		`$bootGrace = 20`,
		`msg.exe *`,
		`shutdown.exe /s /t 120`,
		`shutdown.exe /a`,
	}
	for _, want := range required {
		if !strings.Contains(script, want) {
			t.Errorf("BuildWindowsBootstrapScript missing %q", want)
		}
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
			script := BuildWindowsReinstallScript(&config.Env{Values: tc.env}, true, "")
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

func TestGetStatusPopulatesHourlyCostAndLastStartTime(t *testing.T) {
	region := "test-region-pricing"
	zone := region + "-b"
	prevDir := billingCacheDir
	billingCacheDir = t.TempDir()
	defer func() { billingCacheDir = prevDir }()

	saveBillingCache(map[string]regionBillingRates{
		region: {
			Spot: map[string]float64{
				"nvidia-l4": 0.25,
				"g2_cpu":    0.02,
				"g2_ram":    0.005,
			},
			OnDemand: map[string]float64{
				"nvidia-l4": 0.70,
				"g2_cpu":    0.05,
				"g2_ram":    0.01,
			},
		},
	})

	mockBody := `{
		"name": "cloudrig-box",
		"status": "RUNNING",
		"machineType": "https://compute.googleapis.com/compute/v1/projects/p/zones/test-region-pricing-b/machineTypes/g2-standard-4",
		"lastStartTimestamp": "2026-12-12T10:15:30.123-08:00",
		"scheduling": { "provisioningModel": "SPOT", "preemptible": true },
		"guestAccelerators": [{ "acceleratorType": "projects/p/zones/test-region-pricing-b/acceleratorTypes/nvidia-l4", "acceleratorCount": 1 }],
		"networkInterfaces": [{ "networkIP": "10.0.0.2", "accessConfigs": [{ "natIP": "34.1.2.3", "networkTier": "STANDARD" }] }]
	}`

	c := &Client{
		Project: "test-proj",
		Zone:    zone,
		Region:  region,
		HTTP: &http.Client{
			Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(strings.NewReader(mockBody)),
					Header:     make(http.Header),
				}, nil
			}),
		},
	}
	c.setToken("test-token", time.Now().Add(time.Hour))

	st, err := c.GetStatus(context.Background(), "cloudrig-box")
	if err != nil {
		t.Fatalf("GetStatus failed: %v", err)
	}
	if !st.Exists || st.Status != "RUNNING" {
		t.Fatalf("unexpected status: %+v", st)
	}
	// Expected Spot hourly: 1*0.25 (L4) + 4*0.02 (CPU) + 16*0.005 (RAM) = 0.25 + 0.08 + 0.08 = 0.41
	if st.EstHourlyUSD != 0.41 {
		t.Fatalf("EstHourlyUSD = %.2f, want 0.41", st.EstHourlyUSD)
	}
	if st.LastStartTime != "2026-12-12T18:15:30Z" {
		t.Fatalf("LastStartTime = %q, want 2026-12-12T18:15:30Z", st.LastStartTime)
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

	// Verify WIN_PASSWORD shell escaping strips newlines, escapes single quotes into the 0600 temp file,
	// and avoids embedding a literal password directly in reinstall.sh argv.
	if strings.Contains(script, "\nrm -rf /") {
		t.Fatalf("newline injection in WIN_PASSWORD was not stripped")
	}
	if !strings.Contains(script, `printf '%s' 'WinPass'\''123rm -rf /' > "$WIN_PASS_FILE"`) {
		t.Fatalf("expected shellSingleQuote escaping for WIN_PASSWORD temp file write, got:\n%s", script)
	}
	if strings.Contains(script, `--password='WinPass`) {
		t.Fatalf("expected reinstall.sh command to avoid inline literal --password=..., got:\n%s", script)
	}
	if !strings.Contains(script, `"--password=$WIN_PASS_VAL"`) {
		t.Fatalf("expected reinstall.sh to read password from WIN_PASS_VAL, got:\n%s", script)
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

	// Secret encoding & no secret printing
	if strings.Contains(script, "\nwhoami") || strings.Contains(script, "\nid") {
		t.Fatalf("newline injection in secrets was not encoded")
	}
	wantKeyLine := fmt.Sprintf("$tsKey = [System.Text.Encoding]::UTF8.GetString([System.Convert]::FromBase64String('%s'))",
		base64.StdEncoding.EncodeToString([]byte("tskey-auth-'s3cr3t'\nwhoami")))
	wantHostLine := fmt.Sprintf("$tsHost = [System.Text.Encoding]::UTF8.GetString([System.Convert]::FromBase64String('%s'))",
		base64.StdEncoding.EncodeToString([]byte("rig'01")))
	wantUserLine := fmt.Sprintf("  $sunUser = [System.Text.Encoding]::UTF8.GetString([System.Convert]::FromBase64String('%s'))",
		base64.StdEncoding.EncodeToString([]byte("user'1")))
	wantPassLine := fmt.Sprintf("  $sunPass = [System.Text.Encoding]::UTF8.GetString([System.Convert]::FromBase64String('%s'))",
		base64.StdEncoding.EncodeToString([]byte("pass'2\r\nid")))
	for _, want := range []string{
		wantKeyLine,
		wantHostLine,
		"  [System.IO.File]::WriteAllText($tsKeyFile, $tsKey, (New-Object System.Text.UTF8Encoding($false)))",
		"  & 'C:\\Program Files\\Tailscale\\tailscale.exe' up \"--authkey=file:$tsKeyFile\" --hostname=$tsHost --unattended *>$null",
		wantUserLine,
		wantPassLine,
		"  & 'C:\\Program Files\\Sunshine\\sunshine.exe' --creds $sunUser $sunPass *>$null",
	} {
		if !strings.Contains(script, want) {
			t.Fatalf("expected Base64-decoded secret handling containing %q", want)
		}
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
	if got := cloudutil.GamesStorageName("cloudrig-box"); got != "cloudrig-box-games" {
		t.Fatalf("GamesStorageName got %q", got)
	}
	if got := SchedulePolicyName("cloudrig-box"); got != "cloudrig-box-daily-stop" {
		t.Fatalf("SchedulePolicyName got %q", got)
	}
	if got := escapeFilterValue(`foo"bar\baz`); got != `foo\"bar\\baz` {
		t.Fatalf("escapeFilterValue got %q", got)
	}
}

func TestResolveZoneForMachineParallelAggregated(t *testing.T) {
	var totalCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		totalCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/compute/v1/projects/demo-proj/zones":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"items": []map[string]any{
					{"name": "us-central1-a", "status": "UP"},
					{"name": "asia-southeast1-a", "status": "UP"},
					{"name": "asia-southeast1-b", "status": "UP"},
					{"name": "asia-southeast1-c", "status": "DOWN"},
					{"name": "asia-southeast1-d", "status": "UP"},
				},
			})
		case "/compute/v1/projects/demo-proj/aggregated/machineTypes":
			if got := r.URL.Query().Get("returnPartialSuccess"); got != "true" {
				t.Errorf("machineTypes returnPartialSuccess = %q, want true", got)
			}
			if got := r.URL.Query().Get("filter"); got != `name="n1-standard-4"` {
				t.Errorf("machineTypes filter = %q, want name=\"n1-standard-4\"", got)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"items": map[string]any{
					"zones/us-central1-a":     map[string]any{"machineTypes": []map[string]any{{"name": "n1-standard-4"}}},
					"zones/asia-southeast1-a": map[string]any{"machineTypes": []map[string]any{{"name": "n1-standard-4"}}},
					"zones/asia-southeast1-b": map[string]any{"machineTypes": []map[string]any{{"name": "n1-standard-4"}}},
					"zones/asia-southeast1-d": map[string]any{"machineTypes": []map[string]any{{"name": "n1-standard-4"}}},
				},
			})
		case "/compute/v1/projects/demo-proj/aggregated/acceleratorTypes":
			if got := r.URL.Query().Get("returnPartialSuccess"); got != "true" {
				t.Errorf("acceleratorTypes returnPartialSuccess = %q, want true", got)
			}
			if got := r.URL.Query().Get("filter"); got != `name="nvidia-tesla-t4"` {
				t.Errorf("acceleratorTypes filter = %q, want name=\"nvidia-tesla-t4\"", got)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"items": map[string]any{
					"zones/us-central1-a":     map[string]any{"acceleratorTypes": []map[string]any{{"name": "nvidia-tesla-t4", "maximumCardsPerInstance": 4}}},
					"zones/asia-southeast1-b": map[string]any{"acceleratorTypes": []map[string]any{{"name": "nvidia-tesla-t4-vws", "maximumCardsPerInstance": 4}}},
					"zones/asia-southeast1-d": map[string]any{"acceleratorTypes": []map[string]any{{"name": "nvidia-tesla-t4", "description": "NVIDIA T4", "maximumCardsPerInstance": 4}}},
				},
			})
		default:
			t.Errorf("unexpected request path: %s", r.URL.Path)
			http.Error(w, "unexpected path", http.StatusNotFound)
		}
	}))
	defer srv.Close()

	c := newTestGCPClient(t, srv, "asia-southeast1", "")
	zone, maxCards, err := c.resolveZoneForMachine(context.Background(), "n1-standard-4", "nvidia-tesla-t4")
	if err != nil {
		t.Fatalf("resolveZoneForMachine failed: %v", err)
	}
	if zone != "asia-southeast1-d" {
		t.Fatalf("zone = %q, want asia-southeast1-d", zone)
	}
	if c.Zone != "asia-southeast1-d" {
		t.Fatalf("c.Zone = %q, want asia-southeast1-d", c.Zone)
	}
	if maxCards != 4 {
		t.Fatalf("maxCards = %d, want 4", maxCards)
	}
	if calls := totalCalls.Load(); calls > 3 {
		t.Fatalf("expected at most 3 HTTP calls, got %d", calls)
	}
}

func TestResolveZoneForMachineBuiltInGPUSkipsAcceleratorQuery(t *testing.T) {
	var totalCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		totalCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/compute/v1/projects/demo-proj/zones":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"items": []map[string]any{
					{"name": "asia-southeast1-a", "status": "UP"},
					{"name": "asia-southeast1-b", "status": "UP"},
				},
			})
		case "/compute/v1/projects/demo-proj/aggregated/machineTypes":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"items": map[string]any{
					"zones/asia-southeast1-b": map[string]any{"machineTypes": []map[string]any{{"name": "g2-standard-4"}}},
				},
			})
		default:
			t.Errorf("unexpected request path for built-in GPU: %s", r.URL.Path)
			http.Error(w, "unexpected path", http.StatusNotFound)
		}
	}))
	defer srv.Close()

	c := newTestGCPClient(t, srv, "asia-southeast1", "")
	zone, err := c.ResolveZoneForMachine(context.Background(), "g2-standard-4", "nvidia-l4")
	if err != nil {
		t.Fatalf("ResolveZoneForMachine failed: %v", err)
	}
	if zone != "asia-southeast1-b" {
		t.Fatalf("zone = %q, want asia-southeast1-b", zone)
	}
	if calls := totalCalls.Load(); calls != 2 {
		t.Fatalf("expected 2 HTTP calls for built-in GPU, got %d", calls)
	}
}

func TestResolveZoneForMachineAggregatedPagination(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/compute/v1/projects/demo-proj/zones":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"items": []map[string]any{
					{"name": "asia-southeast1-a", "status": "UP"},
					{"name": "asia-southeast1-b", "status": "UP"},
				},
			})
		case "/compute/v1/projects/demo-proj/aggregated/machineTypes":
			if r.URL.Query().Get("pageToken") == "" {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"items":         map[string]any{},
					"nextPageToken": "page-2",
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"items": map[string]any{
					"zones/asia-southeast1-b": map[string]any{"machineTypes": []map[string]any{{"name": "n1-standard-4"}}},
				},
			})
		case "/compute/v1/projects/demo-proj/aggregated/acceleratorTypes":
			if r.URL.Query().Get("pageToken") == "" {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"items":         map[string]any{},
					"nextPageToken": "page-2",
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"items": map[string]any{
					"zones/asia-southeast1-b": map[string]any{
						"acceleratorTypes": []map[string]any{
							{"name": "nvidia-tesla-t4", "maximumCardsPerInstance": 2},
						},
					},
				},
			})
		default:
			http.Error(w, "unexpected path", http.StatusNotFound)
		}
	}))
	defer srv.Close()

	c := newTestGCPClient(t, srv, "asia-southeast1", "")
	zone, maxCards, err := c.resolveZoneForMachine(context.Background(), "n1-standard-4", "nvidia-tesla-t4")
	if err != nil {
		t.Fatalf("resolveZoneForMachine failed: %v", err)
	}
	if zone != "asia-southeast1-b" || maxCards != 2 {
		t.Fatalf("got zone=%q maxCards=%d, want asia-southeast1-b and 2", zone, maxCards)
	}
}

func TestResolveZoneForMachineFallbackAndEmptyCandidates(t *testing.T) {
	t.Run("fallback to candidates[0] on aggregated error", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/compute/v1/projects/demo-proj/zones":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"items": []map[string]any{
						{"name": "asia-southeast1-a", "status": "UP"},
						{"name": "asia-southeast1-b", "status": "UP"},
					},
				})
			default:
				http.Error(w, "backend error", http.StatusInternalServerError)
			}
		}))
		defer srv.Close()

		c := newTestGCPClient(t, srv, "asia-southeast1", "")
		zone, maxCards, err := c.resolveZoneForMachine(context.Background(), "n1-standard-4", "nvidia-tesla-t4")
		if err != nil {
			t.Fatalf("unexpected error on fallback: %v", err)
		}
		if zone != "asia-southeast1-a" || maxCards != 0 {
			t.Fatalf("got zone=%q maxCards=%d, want asia-southeast1-a and 0", zone, maxCards)
		}
	})

	t.Run("error when no live candidate zones", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"items": []map[string]any{}})
		}))
		defer srv.Close()

		c := newTestGCPClient(t, srv, "asia-southeast1", "")
		if _, err := c.ResolveZoneForMachine(context.Background(), "n1-standard-4", "nvidia-tesla-t4"); err == nil {
			t.Fatal("expected error when no live candidate zones exist")
		}
	})
}

func TestCreateInstanceReusesMaxCardsWithoutDuplicateFetch(t *testing.T) {
	var (
		mu             sync.Mutex
		paths          []string
		createdPayload map[string]any
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		paths = append(paths, r.Method+" "+r.URL.Path)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")

		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/compute/v1/projects/demo-proj/zones":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"items": []map[string]any{
					{"name": "asia-southeast1-a", "status": "UP"},
					{"name": "asia-southeast1-b", "status": "UP"},
				},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/compute/v1/projects/demo-proj/aggregated/machineTypes":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"items": map[string]any{
					"zones/asia-southeast1-b": map[string]any{"machineTypes": []map[string]any{{"name": "n1-standard-4"}}},
				},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/compute/v1/projects/demo-proj/aggregated/acceleratorTypes":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"items": map[string]any{
					"zones/asia-southeast1-b": map[string]any{
						"acceleratorTypes": []map[string]any{
							{"name": "nvidia-tesla-t4", "maximumCardsPerInstance": 4},
						},
					},
				},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/compute/v1/projects/demo-proj/zones/asia-southeast1-b/instances":
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("decode instance create payload: %v", err)
			}
			mu.Lock()
			createdPayload = body
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"name": "op-create", "status": "RUNNING"})
		case r.Method == http.MethodGet && r.URL.Path == "/compute/v1/projects/demo-proj/zones/asia-southeast1-b/operations/op-create":
			_ = json.NewEncoder(w).Encode(map[string]any{"name": "op-create", "status": "DONE"})
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.String())
			http.Error(w, "unexpected request", http.StatusNotFound)
		}
	}))
	defer srv.Close()

	c := newTestGCPClient(t, srv, "asia-southeast1", "")
	env := &config.Env{
		Values: map[string]string{
			"GCP_INSTANCE_NAME": "cloudrig-box",
			"GCP_MACHINE_TYPE":  "n1-standard-4",
			"GCP_GPU_TYPE":      "nvidia-tesla-t4",
			"GCP_GPU_COUNT":     "8",
			"GCP_DISK_GB":       "60",
			"GCP_GAMES_DISK_GB": "0",
			"GCP_DISK_TYPE":     "pd-balanced",
			"GCP_NETWORK_TIER":  "PREMIUM",
			"VM_OS_MODE":        "linux",
		},
	}

	if err := c.CreateInstance(context.Background(), env); err != nil {
		t.Fatalf("CreateInstance failed: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	for _, p := range paths {
		if strings.Contains(p, "/zones/asia-southeast1-b/acceleratorTypes") {
			t.Fatalf("unexpected duplicate accelerator lookup: %s", p)
		}
	}
	accels, ok := createdPayload["guestAccelerators"].([]any)
	if !ok || len(accels) != 1 {
		t.Fatalf("unexpected guestAccelerators: %#v", createdPayload["guestAccelerators"])
	}
	accelMap := accels[0].(map[string]any)
	if got := int(accelMap["acceleratorCount"].(float64)); got != 4 {
		t.Fatalf("acceleratorCount = %d, want 4 (clamped to MaxCards)", got)
	}
}

func TestCreateInstancePreSetZoneUsesTargetedAcceleratorLookup(t *testing.T) {
	var (
		mu             sync.Mutex
		sawTargetedGet bool
		createdPayload map[string]any
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/compute/v1/projects/demo-proj/zones/asia-southeast1-b/acceleratorTypes/nvidia-tesla-t4":
			mu.Lock()
			sawTargetedGet = true
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"name":                    "nvidia-tesla-t4",
				"description":             "NVIDIA T4",
				"maximumCardsPerInstance": 2,
			})
		case r.Method == http.MethodPost && r.URL.Path == "/compute/v1/projects/demo-proj/zones/asia-southeast1-b/instances":
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("decode instance create payload: %v", err)
			}
			mu.Lock()
			createdPayload = body
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"name": "op-create", "status": "RUNNING"})
		case r.Method == http.MethodGet && r.URL.Path == "/compute/v1/projects/demo-proj/zones/asia-southeast1-b/operations/op-create":
			_ = json.NewEncoder(w).Encode(map[string]any{"name": "op-create", "status": "DONE"})
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.String())
			http.Error(w, "unexpected request", http.StatusNotFound)
		}
	}))
	defer srv.Close()

	c := newTestGCPClient(t, srv, "asia-southeast1", "asia-southeast1-b")
	env := &config.Env{
		Values: map[string]string{
			"GCP_INSTANCE_NAME": "cloudrig-box",
			"GCP_MACHINE_TYPE":  "n1-standard-4",
			"GCP_GPU_TYPE":      "nvidia-tesla-t4",
			"GCP_GPU_COUNT":     "6",
			"GCP_DISK_GB":       "60",
			"GCP_GAMES_DISK_GB": "0",
			"GCP_DISK_TYPE":     "pd-balanced",
			"GCP_NETWORK_TIER":  "PREMIUM",
			"VM_OS_MODE":        "linux",
		},
	}

	if err := c.CreateInstance(context.Background(), env); err != nil {
		t.Fatalf("CreateInstance failed: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if !sawTargetedGet {
		t.Fatal("expected targeted GET /zones/asia-southeast1-b/acceleratorTypes/nvidia-tesla-t4")
	}
	accels := createdPayload["guestAccelerators"].([]any)
	accelMap := accels[0].(map[string]any)
	if got := int(accelMap["acceleratorCount"].(float64)); got != 2 {
		t.Fatalf("acceleratorCount = %d, want 2 (clamped to MaxCards)", got)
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
	script, err := buildStartupScript(env, func() (stream.DisplayMode, error) {
		return stream.DisplayMode{}, errors.New("headless test runner")
	})
	if err != nil {
		t.Fatalf("BuildStartupScript failed: %v", err)
	}
	wantSubstrings := []string{
		`export CLOUDRIG_GAME_RES='1920x1080'`,
		`export CLOUDRIG_GAME_FPS='120'`,
		`options nvidia-drm modeset=0`,
		`VertRefresh     24.0 - 240.0`,
		`VIRTUAL_W=7680`,
		`VIRTUAL_H=4320`,
		`CLOUDRIG_PREP_ENTRY='{"do":"/usr/local/bin/cloudrig-display-switch.sh start","undo":"/usr/local/bin/cloudrig-display-switch.sh stop","elevated":"false"}'`,
		`global_prep_cmd = [${CLOUDRIG_PREP_ENTRY}]`,
		`elif ! grep -q '/usr/local/bin/cloudrig-display-switch.sh' "$SUNSHINE_CONF"; then`,
		`SUNSHINE_CLIENT_WIDTH`,
		`SUNSHINE_CLIENT_HEIGHT`,
		`SUNSHINE_CLIENT_FPS`,
	}
	for _, s := range wantSubstrings {
		if !strings.Contains(script, s) {
			t.Errorf("BuildStartupScript missing expected substring %q", s)
		}
	}

	if strings.Contains(script, "\r") {
		t.Errorf("BuildStartupScript must emit Unix LF line endings without CR bytes")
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
	if !strings.Contains(evilScript, `export CLOUDRIG_GAME_RES='1920x1080'`) || !strings.Contains(evilScript, `export CLOUDRIG_GAME_FPS='60'`) {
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
		`https://github.com/VirtualDrivers/Virtual-Display-Driver/releases/download/25.5.2/Virtual.Display.Driver-v25.05.03-setup-x64.exe`,
		`<g_refresh_rate>240</g_refresh_rate>`,
		`<g_refresh_rate>75</g_refresh_rate>`,
		`<width>1920</width><height>1200</height>`,
		`<width>3440</width><height>1440</height>`,
		`<width>2880</width><height>1800</height>`,
		`C:\ProgramData\CloudRig\vdd-sync.ps1`,
		`Global\CloudRigVddSync`,
		`P $env:SUNSHINE_CLIENT_WIDTH 640 7680`,
		`P $env:SUNSHINE_CLIENT_HEIGHT 480 4320`,
		`P $env:SUNSHINE_CLIENT_FPS 24 240`,
		`if($hasRes -and $hasFps){exit 0}`,
		`[IO.File]::Replace($tp,$xp,$null)`,
		`Disable-PnpDevice -InstanceId`,
		`Enable-PnpDevice -InstanceId`,
		`dd_configuration_option = ensure_only_display`,
		`dd_resolution_option = auto`,
		`dd_refresh_rate_option = auto`,
		`global_prep_cmd = [{"do":"powershell.exe -NoProfile -ExecutionPolicy Bypass -File C:\\ProgramData\\CloudRig\\vdd-sync.ps1","undo":"","elevated":"true"}]`,
		`<logging>true</logging>`,
		`<debuglogging>false</debuglogging>`,
	}
	for _, s := range wantSubstrings {
		if !strings.Contains(script, s) {
			t.Errorf("BuildWindowsBootstrapScript missing expected substring %q", s)
		}
	}
	if strings.Contains(script, "/releases/latest/download/Virtual.Display.Driver") {
		t.Errorf("BuildWindowsBootstrapScript still uses broken /releases/latest/download/ URL")
	}
	if strings.Contains(script, "24.12.24/Virtual.Display.Driver-v24.12.24-setup-x64.exe") {
		t.Errorf("BuildWindowsBootstrapScript still uses removed 24.12.24 .exe installer URL")
	}

	// Verify VDD PnP reload appears after initial vdd_settings.xml creation.
	xmlIdx := strings.Index(script, `Set-Content -Path 'C:\VirtualDisplayDriver\vdd_settings.xml'`)
	reloadIdx := strings.Index(script, `Get-PnpDevice -Class Display`)
	if xmlIdx == -1 || reloadIdx == -1 || reloadIdx <= xmlIdx {
		t.Errorf("expected VDD PnP reload after vdd_settings.xml creation (xmlIdx=%d, reloadIdx=%d)", xmlIdx, reloadIdx)
	}
}

func TestDoJSONParsesMultilineGCEError(t *testing.T) {
	prettyErr := `{
  "error": {
    "code": 403,
    "message": "Required 'compute.instances.start' permission for 'projects/demo/zones/asia-southeast1-b/instances/box'",
    "errors": [
      {
        "message": "Required 'compute.instances.start' permission for 'projects/demo/zones/asia-southeast1-b/instances/box'",
        "domain": "global",
        "reason": "forbidden"
      }
    ],
    "status": "PERMISSION_DENIED"
  }
}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(prettyErr))
	}))
	defer srv.Close()

	c := &Client{
		Project: "demo",
		Zone:    "asia-southeast1-b",
		HTTP:    srv.Client(),
		BaseURL: srv.URL,
	}
	c.setToken("test-token", time.Now().Add(time.Hour))

	code, err := c.doJSON(context.Background(), http.MethodPost, srv.URL+"/start", nil, nil)
	if code != http.StatusForbidden {
		t.Fatalf("status code = %d, want 403", code)
	}
	if err == nil {
		t.Fatalf("expected error for 403 response")
	}
	msg := err.Error()
	if strings.Contains(msg, "\n") {
		t.Fatalf("expected single-line error, got:\n%s", msg)
	}
	for _, want := range []string{"403", "PERMISSION_DENIED", "forbidden", "compute.instances.start"} {
		if !strings.Contains(msg, want) {
			t.Fatalf("expected error %q to contain %q", msg, want)
		}
	}
}

type fakeGCPOpts struct {
	zones            []string
	supportedZones   map[string]bool
	stockoutZones    map[string]bool
	existingDiskZone string
	existingVMZone   string
	instanceName     string
}

type fakeGCPState struct {
	mu                     sync.Mutex
	createdInstancesZones  []string
	createdSchedulingModel []string
	createdDisks           []string
	deletedDisks           []string
	stoppedZones           []string
	deletedInstanceZones   []string
	snapshotZones          []string
	watchdogZones          []string
	disksPresent           map[string]bool // "zone/name" -> true
}

func newFakeGCPServer(t *testing.T, opts fakeGCPOpts) (*httptest.Server, *fakeGCPState) {
	t.Helper()
	st := &fakeGCPState{
		disksPresent: make(map[string]bool),
	}
	if opts.existingDiskZone != "" {
		st.disksPresent[opts.existingDiskZone+"/"+cloudutil.GamesStorageName(opts.instanceName)] = true
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		p := r.URL.Path
		st.mu.Lock()
		defer st.mu.Unlock()

		// List zones
		if r.Method == http.MethodGet && p == "/projects/test-proj/zones" {
			items := make([]map[string]string, 0, len(opts.zones))
			for _, z := range opts.zones {
				items = append(items, map[string]string{"name": z, "status": "UP"})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"items": items})
			return
		}

		// Aggregated machine types
		if r.Method == http.MethodGet && p == "/projects/test-proj/aggregated/machineTypes" {
			items := map[string]any{}
			for _, z := range opts.zones {
				if opts.supportedZones == nil || opts.supportedZones[z] {
					items["zones/"+z] = map[string]any{
						"machineTypes": []map[string]any{
							{"name": "n1-standard-4", "guestCpus": 4, "memoryMb": 15360},
						},
					}
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"items": items})
			return
		}

		// Aggregated accelerator types
		if r.Method == http.MethodGet && p == "/projects/test-proj/aggregated/acceleratorTypes" {
			items := map[string]any{}
			for _, z := range opts.zones {
				if opts.supportedZones == nil || opts.supportedZones[z] {
					items["zones/"+z] = map[string]any{
						"acceleratorTypes": []map[string]any{
							{"name": "nvidia-tesla-t4", "maximumCardsPerInstance": 4},
						},
					}
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"items": items})
			return
		}

		// Targeted accelerator type in zone
		if r.Method == http.MethodGet && strings.Contains(p, "/acceleratorTypes/") {
			parts := strings.Split(p, "/")
			zone := parts[4]
			if opts.supportedZones == nil || opts.supportedZones[zone] {
				_ = json.NewEncoder(w).Encode(map[string]any{"name": "nvidia-tesla-t4", "maximumCardsPerInstance": 4})
				return
			}
			w.WriteHeader(http.StatusNotFound)
			return
		}

		// Machine types per zone
		if r.Method == http.MethodGet && strings.HasSuffix(p, "/machineTypes") {
			parts := strings.Split(p, "/")
			zone := parts[4]
			items := []map[string]any{}
			if opts.supportedZones == nil || opts.supportedZones[zone] {
				items = append(items, map[string]any{"name": "n1-standard-4", "guestCpus": 4, "memoryMb": 15360})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"items": items})
			return
		}

		// Accelerator types per zone
		if r.Method == http.MethodGet && strings.HasSuffix(p, "/acceleratorTypes") {
			parts := strings.Split(p, "/")
			zone := parts[4]
			items := []map[string]any{}
			if opts.supportedZones == nil || opts.supportedZones[zone] {
				items = append(items, map[string]any{"name": "nvidia-tesla-t4", "maximumCardsPerInstance": 4})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"items": items})
			return
		}

		// Aggregated disks
		if r.Method == http.MethodGet && p == "/projects/test-proj/aggregated/disks" {
			items := map[string]any{}
			for k := range st.disksPresent {
				z, dname, _ := strings.Cut(k, "/")
				items["zones/"+z] = map[string]any{
					"disks": []map[string]any{
						{"name": dname, "sizeGb": "100", "type": "zones/" + z + "/diskTypes/pd-balanced", "status": "READY"},
					},
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"items": items})
			return
		}

		// Aggregated instances
		if r.Method == http.MethodGet && p == "/projects/test-proj/aggregated/instances" {
			items := map[string]any{}
			if opts.existingVMZone != "" {
				items["zones/"+opts.existingVMZone] = map[string]any{
					"instances": []map[string]any{
						{
							"name":        opts.instanceName,
							"status":      "RUNNING",
							"machineType": "zones/" + opts.existingVMZone + "/machineTypes/n1-standard-4",
						},
					},
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"items": items})
			return
		}

		// Disks GET/POST/DELETE/createSnapshot
		if strings.Contains(p, "/disks") {
			parts := strings.Split(p, "/")
			zone := parts[4]
			if r.Method == http.MethodGet && len(parts) == 7 {
				diskName := parts[6]
				if st.disksPresent[zone+"/"+diskName] {
					_ = json.NewEncoder(w).Encode(map[string]any{"name": diskName, "sizeGb": "100", "status": "READY"})
					return
				}
				w.WriteHeader(http.StatusNotFound)
				return
			}
			if r.Method == http.MethodPost && len(parts) == 6 && parts[5] == "disks" {
				var body map[string]any
				_ = json.NewDecoder(r.Body).Decode(&body)
				diskName, _ := body["name"].(string)
				st.disksPresent[zone+"/"+diskName] = true
				st.createdDisks = append(st.createdDisks, zone+"/"+diskName)
				_ = json.NewEncoder(w).Encode(map[string]any{"name": "op-disk-create", "status": "DONE"})
				return
			}
			if r.Method == http.MethodDelete && len(parts) == 7 {
				diskName := parts[6]
				delete(st.disksPresent, zone+"/"+diskName)
				st.deletedDisks = append(st.deletedDisks, zone+"/"+diskName)
				_ = json.NewEncoder(w).Encode(map[string]any{"name": "op-disk-del", "status": "DONE"})
				return
			}
			if r.Method == http.MethodPost && strings.HasSuffix(p, "/createSnapshot") {
				st.snapshotZones = append(st.snapshotZones, zone)
				_ = json.NewEncoder(w).Encode(map[string]any{"name": "op-snap", "status": "DONE"})
				return
			}
		}

		// Global snapshots GET
		if r.Method == http.MethodGet && strings.HasPrefix(p, "/projects/test-proj/global/snapshots/") {
			snapName := strings.TrimPrefix(p, "/projects/test-proj/global/snapshots/")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"name":       snapName,
				"status":     "READY",
				"diskSizeGb": "100",
			})
			return
		}

		// Resource policies (regional)
		if strings.Contains(p, "/resourcePolicies") {
			if r.Method == http.MethodGet {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"name": "op-policy", "status": "DONE"})
			return
		}

		// Instances POST/DELETE/stop/addResourcePolicies
		if strings.Contains(p, "/instances") {
			parts := strings.Split(p, "/")
			zone := parts[4]
			if r.Method == http.MethodPost && len(parts) == 6 && parts[5] == "instances" {
				var body map[string]any
				_ = json.NewDecoder(r.Body).Decode(&body)
				st.createdInstancesZones = append(st.createdInstancesZones, zone)
				if sched, ok := body["scheduling"].(map[string]any); ok {
					if pm, ok := sched["provisioningModel"].(string); ok {
						st.createdSchedulingModel = append(st.createdSchedulingModel, pm)
					}
				}
				if opts.stockoutZones[zone] {
					_ = json.NewEncoder(w).Encode(map[string]any{"name": "op-stockout-" + zone, "status": "RUNNING"})
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"name": "op-ok-" + zone, "status": "DONE"})
				return
			}
			if r.Method == http.MethodPost && strings.HasSuffix(p, "/stop") {
				st.stoppedZones = append(st.stoppedZones, zone)
				_ = json.NewEncoder(w).Encode(map[string]any{"name": "op-stop", "status": "DONE"})
				return
			}
			if r.Method == http.MethodDelete && len(parts) == 7 {
				st.deletedInstanceZones = append(st.deletedInstanceZones, zone)
				_ = json.NewEncoder(w).Encode(map[string]any{"name": "op-del", "status": "DONE"})
				return
			}
			if r.Method == http.MethodPost && strings.HasSuffix(p, "/addResourcePolicies") {
				st.watchdogZones = append(st.watchdogZones, zone)
				_ = json.NewEncoder(w).Encode(map[string]any{"name": "op-watchdog", "status": "DONE"})
				return
			}
		}

		// Operations polling
		if r.Method == http.MethodGet && strings.Contains(p, "/operations/") {
			opName := p[strings.LastIndex(p, "/")+1:]
			if strings.HasPrefix(opName, "op-stockout-") {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"name":   opName,
					"status": "DONE",
					"error": map[string]any{
						"errors": []map[string]string{
							{
								"code":    "ZONE_RESOURCE_POOL_EXHAUSTED",
								"message": "The zone does not have enough resources available to fulfill the request.",
							},
						},
					},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"name": opName, "status": "DONE"})
			return
		}

		w.WriteHeader(http.StatusNotFound)
	}))
	return srv, st
}

func newFakeGCPClient(srv *httptest.Server, region, zone string) *Client {
	c := &Client{
		Project:      "test-proj",
		Region:       region,
		Zone:         zone,
		HTTP:         srv.Client(),
		BaseURL:      srv.URL,
		PollInterval: time.Millisecond,
	}
	c.setToken("fake-token", time.Now().Add(time.Hour))
	return c
}

func TestCreateInstanceMultiZoneFallbackAndEnvPersistence(t *testing.T) {
	srv, st := newFakeGCPServer(t, fakeGCPOpts{
		zones:         []string{"asia-southeast1-a", "asia-southeast1-b", "asia-southeast1-c"},
		stockoutZones: map[string]bool{"asia-southeast1-a": true},
		instanceName:  "cloudrig-box",
	})
	defer srv.Close()

	envPath := filepath.Join(t.TempDir(), ".env")
	env := &config.Env{
		Path: envPath,
		Values: map[string]string{
			"GCP_PROJECT":       "test-proj",
			"GCP_REGION":        "asia-southeast1",
			"GCP_ZONE":          "",
			"GCP_INSTANCE_NAME": "cloudrig-box",
			"GCP_MACHINE_TYPE":  "n1-standard-4",
			"GCP_GPU_TYPE":      "nvidia-tesla-t4",
			"GCP_DISK_GB":       "60",
			"GCP_GAMES_DISK_GB": "100",
			"GCP_DISK_TYPE":     "pd-balanced",
			"GCP_NETWORK_TIER":  "STANDARD",
			"GCP_SPOT":          "1",
		},
	}

	c := newFakeGCPClient(srv, "asia-southeast1", "")
	if err := c.CreateInstance(context.Background(), env); err != nil {
		t.Fatalf("CreateInstance failed: %v", err)
	}

	if c.Zone != "asia-southeast1-b" {
		t.Fatalf("expected winning zone asia-southeast1-b, got %q", c.Zone)
	}
	if len(st.createdInstancesZones) != 2 || st.createdInstancesZones[0] != "asia-southeast1-a" || st.createdInstancesZones[1] != "asia-southeast1-b" {
		t.Fatalf("unexpected creation attempts: %v", st.createdInstancesZones)
	}
	// Newly created empty games disk in failed zone asia-southeast1-a must be cleaned up.
	if len(st.deletedDisks) != 1 || st.deletedDisks[0] != "asia-southeast1-a/cloudrig-box-games" {
		t.Fatalf("expected cleanup of failed zone games disk, got deletedDisks=%v", st.deletedDisks)
	}
	// Winning zone must be persisted to .env.
	reloaded := config.Load(envPath)
	if got := reloaded.Get("GCP_ZONE"); got != "asia-southeast1-b" {
		t.Fatalf("expected persisted GCP_ZONE=asia-southeast1-b in .env, got %q", got)
	}
}

func TestCreateInstanceExistingGamesDiskFailsClosedByDefault(t *testing.T) {
	srv, st := newFakeGCPServer(t, fakeGCPOpts{
		zones:            []string{"asia-southeast1-a", "asia-southeast1-b", "asia-southeast1-c"},
		stockoutZones:    map[string]bool{"asia-southeast1-c": true},
		existingDiskZone: "asia-southeast1-c",
		instanceName:     "cloudrig-box",
	})
	defer srv.Close()

	envPath := filepath.Join(t.TempDir(), ".env")
	if err := os.WriteFile(envPath, []byte("GCP_ZONE=asia-southeast1-b\n"), 0o600); err != nil {
		t.Fatalf("write .env: %v", err)
	}
	env := &config.Env{
		Path: envPath,
		Values: map[string]string{
			"GCP_ZONE":          "asia-southeast1-b",
			"GCP_INSTANCE_NAME": "cloudrig-box",
			"GCP_MACHINE_TYPE":  "n1-standard-4",
			"GCP_GPU_TYPE":      "nvidia-tesla-t4",
			"GCP_DISK_GB":       "60",
			"GCP_GAMES_DISK_GB": "100",
			"GCP_DISK_TYPE":     "pd-balanced",
			"GCP_NETWORK_TIER":  "STANDARD",
			"GCP_SPOT":          "1",
		},
	}

	var warnings []string
	c := newFakeGCPClient(srv, "asia-southeast1", "asia-southeast1-b")
	err := c.CreateInstanceWithOptions(context.Background(), env, CreateOptions{
		OnWarn: func(msg string) { warnings = append(warnings, msg) },
	})
	if err == nil {
		t.Fatalf("expected stockout error when existing games disk zone is exhausted and AllowNewGamesDisk is false")
	}
	if !IsStockoutError(err) {
		t.Fatalf("expected IsStockoutError(err) == true, got: %v", err)
	}
	errMsg := err.Error()
	for _, want := range []string{
		"ZONE_RESOURCE_POOL_EXHAUSTED",
		"cloudrig-box-games",
		"asia-southeast1-c",
		"--on-demand",
		"docs/VM_TRANSITIONS_AND_STORAGE.md",
		"--allow-new-games-disk",
	} {
		if !strings.Contains(errMsg, want) {
			t.Fatalf("expected error to contain %q, got: %v", want, errMsg)
		}
	}
	// Must only attempt existing games disk zone (c) and never fall back to other zones.
	if len(st.createdInstancesZones) != 1 || st.createdInstancesZones[0] != "asia-southeast1-c" {
		t.Fatalf("expected only [asia-southeast1-c] to be attempted, got %v", st.createdInstancesZones)
	}
	// Existing games disk in asia-southeast1-c must remain intact and no disk may be created in other zones.
	if len(st.deletedDisks) != 0 {
		t.Fatalf("existing games disk must not be deleted on stockout, got deletedDisks=%v", st.deletedDisks)
	}
	if len(st.disksPresent) != 1 || !st.disksPresent["asia-southeast1-c/cloudrig-box-games"] {
		t.Fatalf("expected only existing games disk in asia-southeast1-c, got disksPresent=%v", st.disksPresent)
	}
	// c.Zone and .env GCP_ZONE must remain unchanged on failed creation.
	if c.Zone != "asia-southeast1-b" {
		t.Fatalf("expected c.Zone restored to asia-southeast1-b, got %q", c.Zone)
	}
	reloaded := config.Load(envPath)
	if got := reloaded.Get("GCP_ZONE"); got != "asia-southeast1-b" {
		t.Fatalf("expected GCP_ZONE unchanged in .env (asia-southeast1-b), got %q", got)
	}
	if len(warnings) != 0 {
		t.Fatalf("expected no fallback warnings when failing closed, got %v", warnings)
	}
}

func TestCreateInstanceExistingGamesDiskZonePriorityAndWarning(t *testing.T) {
	srv, st := newFakeGCPServer(t, fakeGCPOpts{
		zones:            []string{"asia-southeast1-a", "asia-southeast1-b", "asia-southeast1-c"},
		stockoutZones:    map[string]bool{"asia-southeast1-c": true},
		existingDiskZone: "asia-southeast1-c",
		instanceName:     "cloudrig-box",
	})
	defer srv.Close()

	env := &config.Env{
		Values: map[string]string{
			"GCP_INSTANCE_NAME": "cloudrig-box",
			"GCP_MACHINE_TYPE":  "n1-standard-4",
			"GCP_GPU_TYPE":      "nvidia-tesla-t4",
			"GCP_DISK_GB":       "60",
			"GCP_GAMES_DISK_GB": "100",
			"GCP_DISK_TYPE":     "pd-balanced",
			"GCP_NETWORK_TIER":  "STANDARD",
			"GCP_SPOT":          "1",
		},
	}

	var warnings []string
	c := newFakeGCPClient(srv, "asia-southeast1", "asia-southeast1-b")
	err := c.CreateInstanceWithOptions(context.Background(), env, CreateOptions{
		AllowNewGamesDisk: true,
		OnWarn:            func(msg string) { warnings = append(warnings, msg) },
	})
	if err != nil {
		t.Fatalf("CreateInstanceWithOptions failed: %v", err)
	}
	// Existing games disk zone (c) must be tried first, then preferred zone (b).
	if len(st.createdInstancesZones) != 2 || st.createdInstancesZones[0] != "asia-southeast1-c" || st.createdInstancesZones[1] != "asia-southeast1-b" {
		t.Fatalf("expected [asia-southeast1-c, asia-southeast1-b], got %v", st.createdInstancesZones)
	}
	// Existing games disk in asia-southeast1-c must NOT be deleted, and fallback disk is created in b.
	if len(st.deletedDisks) != 0 {
		t.Fatalf("existing games disk must not be deleted on stockout, got deletedDisks=%v", st.deletedDisks)
	}
	if !st.disksPresent["asia-southeast1-c/cloudrig-box-games"] || !st.disksPresent["asia-southeast1-b/cloudrig-box-games"] {
		t.Fatalf("expected both original and fallback games disks when AllowNewGamesDisk=true, got %v", st.disksPresent)
	}
	if len(warnings) == 0 || !strings.Contains(warnings[0], "asia-southeast1-c") || !strings.Contains(warnings[0], "asia-southeast1-b") {
		t.Fatalf("expected warning naming existing and fallback zones, got %v", warnings)
	}
}

func TestCreateInstanceAllZonesExhaustedNeverSwitchesToStandard(t *testing.T) {
	srv, st := newFakeGCPServer(t, fakeGCPOpts{
		zones: []string{"asia-southeast1-a", "asia-southeast1-b"},
		stockoutZones: map[string]bool{
			"asia-southeast1-a": true,
			"asia-southeast1-b": true,
		},
		instanceName: "cloudrig-box",
	})
	defer srv.Close()

	env := &config.Env{
		Values: map[string]string{
			"GCP_INSTANCE_NAME": "cloudrig-box",
			"GCP_MACHINE_TYPE":  "n1-standard-4",
			"GCP_GPU_TYPE":      "nvidia-tesla-t4",
			"GCP_DISK_GB":       "60",
			"GCP_GAMES_DISK_GB": "0",
			"GCP_DISK_TYPE":     "pd-balanced",
			"GCP_NETWORK_TIER":  "STANDARD",
			"GCP_SPOT":          "1",
		},
	}

	c := newFakeGCPClient(srv, "asia-southeast1", "")
	err := c.CreateInstance(context.Background(), env)
	if err == nil {
		t.Fatalf("expected stockout error when all zones exhausted")
	}
	if !IsStockoutError(err) || !strings.Contains(err.Error(), "asia-southeast1-a") || !strings.Contains(err.Error(), "asia-southeast1-b") {
		t.Fatalf("expected exhausted zones in error, got: %v", err)
	}
	for _, m := range st.createdSchedulingModel {
		if m != "SPOT" {
			t.Fatalf("must never silently switch to STANDARD, got model %q", m)
		}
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

	bootstrap := BuildWindowsBootstrapScript(env)
	awsScript := BuildWindowsReinstallScript(env, false, bootstrap)
	if strings.Contains(awsScript, "set -euxo pipefail") {
		t.Fatalf("expected set -x to be omitted so secrets are not traced")
	}
	if !strings.Contains(awsScript, "SetupComplete.cmd") {
		t.Fatalf("expected AWS reinstall script to stage SetupComplete.cmd")
	}
	if !strings.Contains(awsScript, "CLOUDRIG_BOOTSTRAP_B64") {
		t.Fatalf("expected AWS reinstall script to embed base64 bootstrap payload")
	}
	if !strings.Contains(awsScript, "stage_cloudrig_windows_handoff") {
		t.Fatalf("expected AWS reinstall script to invoke stage_cloudrig_windows_handoff")
	}
	if len(awsScript) >= 16384 {
		t.Fatalf("AWS EC2 user-data script too large: %d bytes (limit 16384)", len(awsScript))
	}

	gcpScript := BuildWindowsReinstallScript(env, true, bootstrap)
	if !strings.Contains(gcpScript, "--force-boot-mode bios") {
		t.Fatalf("expected GCP reinstall script to include --force-boot-mode bios")
	}
	if !strings.Contains(gcpScript, "CLOUDRIG_BOOTSTRAP_B64") {
		t.Fatalf("expected GCP reinstall script to also stage native first-boot handoff")
	}
}

func TestBuildWindowsBootstrapScriptIncludesAWSIMDSv2AndHardening(t *testing.T) {
	env := &config.Env{
		Values: map[string]string{
			"TAILSCALE_AUTH_KEY": "tskey-auth-test",
			"TAILSCALE_HOSTNAME": "aws-win-box",
		},
	}
	ps := BuildWindowsBootstrapScript(env)
	for _, want := range []string{
		"$ErrorActionPreference = 'Stop'",
		"Invoke-CloudRigDownload",
		"Invoke-CloudRigInstaller",
		"https://github.com/VirtualDrivers/Virtual-Display-Driver/releases/download/25.5.2/Virtual.Display.Driver-v25.05.03-setup-x64.exe",
		"@('47984-47990','48010')",
		"New-Item -ItemType Directory -Force -Path $sunConfDir",
		"Set-Disk -Number $_.Number -IsOffline $false",
		"http://169.254.169.254/latest/api/token",
		"http://169.254.169.254/latest/user-data",
		"X-aws-ec2-metadata-token",
		"<powershell>(.*?)</powershell>",
		"C:\\cloudrig-ready",
		"C:\\cloudrig-failed",
		"[cloudrig] Bootstrap complete",
		"[cloudrig] Bootstrap failed:",
	} {
		if !strings.Contains(ps, want) {
			t.Fatalf("BuildWindowsBootstrapScript missing %q", want)
		}
	}
	if strings.Contains(ps, "releases/latest/download/Virtual.Display.Driver") {
		t.Fatalf("broken /releases/latest/download/ VDD URL must not be used")
	}
}

func newTestWatchdogGCPClient(t *testing.T, handler http.HandlerFunc) *Client {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)

	c := &Client{
		Project:      "demo-proj",
		Zone:         "asia-southeast1-b",
		Region:       "asia-southeast1",
		HTTP:         srv.Client(),
		BaseURL:      srv.URL,
		PollInterval: 5 * time.Millisecond,
	}
	c.setToken("test-token", time.Now().Add(time.Hour))
	return c
}

func TestEnsureDailyStopSchedulePollsRegionalOp(t *testing.T) {
	var mu sync.Mutex
	opPolls := 0
	created := false

	c := newTestWatchdogGCPClient(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/projects/demo-proj/regions/asia-southeast1/resourcePolicies/cloudrig-box-daily-stop":
			w.WriteHeader(http.StatusNotFound)
		case r.Method == http.MethodPost && r.URL.Path == "/projects/demo-proj/regions/asia-southeast1/resourcePolicies":
			created = true
			_ = json.NewEncoder(w).Encode(map[string]any{"name": "op-create-1", "status": "RUNNING"})
		case r.Method == http.MethodGet && r.URL.Path == "/projects/demo-proj/regions/asia-southeast1/operations/op-create-1":
			opPolls++
			status := "RUNNING"
			if opPolls >= 2 {
				status = "DONE"
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"name": "op-create-1", "status": status})
		default:
			http.Error(w, "unexpected request: "+r.Method+" "+r.URL.Path, http.StatusBadRequest)
		}
	})

	ref, err := c.EnsureDailyStopSchedule(context.Background(), "cloudrig-box", "0 4 * * *", "Asia/Kuala_Lumpur")
	if err != nil {
		t.Fatalf("EnsureDailyStopSchedule failed: %v", err)
	}
	mu.Lock()
	gotCreated := created
	gotPolls := opPolls
	mu.Unlock()
	if !gotCreated {
		t.Fatalf("expected resourcePolicy POST")
	}
	if gotPolls < 2 {
		t.Fatalf("expected regional operation to be polled until DONE, got %d polls", gotPolls)
	}
	wantRef := "projects/demo-proj/regions/asia-southeast1/resourcePolicies/cloudrig-box-daily-stop"
	if ref != wantRef {
		t.Fatalf("got ref %q, want %q", ref, wantRef)
	}
}

func TestEnsureDailyStopScheduleRecreatesOnDrift(t *testing.T) {
	var mu sync.Mutex
	var calls []string
	c := newTestWatchdogGCPClient(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		calls = append(calls, r.Method+" "+r.URL.Path)
		mu.Unlock()
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/projects/demo-proj/regions/asia-southeast1/resourcePolicies/cloudrig-box-daily-stop":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"name": "cloudrig-box-daily-stop",
				"instanceSchedulePolicy": map[string]any{
					"timeZone":       "UTC",
					"vmStopSchedule": map[string]string{"schedule": "0 3 * * *"},
				},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/projects/demo-proj/zones/asia-southeast1-b/instances/cloudrig-box/removeResourcePolicies":
			_ = json.NewEncoder(w).Encode(map[string]any{"name": "op-detach-1", "status": "DONE"})
		case r.Method == http.MethodGet && r.URL.Path == "/projects/demo-proj/zones/asia-southeast1-b/operations/op-detach-1":
			_ = json.NewEncoder(w).Encode(map[string]any{"name": "op-detach-1", "status": "DONE"})
		case r.Method == http.MethodDelete && r.URL.Path == "/projects/demo-proj/regions/asia-southeast1/resourcePolicies/cloudrig-box-daily-stop":
			_ = json.NewEncoder(w).Encode(map[string]any{"name": "op-del-1", "status": "RUNNING"})
		case r.Method == http.MethodGet && r.URL.Path == "/projects/demo-proj/regions/asia-southeast1/operations/op-del-1":
			_ = json.NewEncoder(w).Encode(map[string]any{"name": "op-del-1", "status": "DONE"})
		case r.Method == http.MethodPost && r.URL.Path == "/projects/demo-proj/regions/asia-southeast1/resourcePolicies":
			_ = json.NewEncoder(w).Encode(map[string]any{"name": "op-create-2", "status": "RUNNING"})
		case r.Method == http.MethodGet && r.URL.Path == "/projects/demo-proj/regions/asia-southeast1/operations/op-create-2":
			_ = json.NewEncoder(w).Encode(map[string]any{"name": "op-create-2", "status": "DONE"})
		default:
			http.Error(w, "unexpected request: "+r.Method+" "+r.URL.Path, http.StatusBadRequest)
		}
	})

	if _, err := c.EnsureDailyStopSchedule(context.Background(), "cloudrig-box", "0 4 * * *", "Asia/Kuala_Lumpur"); err != nil {
		t.Fatalf("EnsureDailyStopSchedule drift recreate failed: %v", err)
	}
	mu.Lock()
	joined := strings.Join(calls, "\n")
	mu.Unlock()
	for _, want := range []string{
		"POST /projects/demo-proj/zones/asia-southeast1-b/instances/cloudrig-box/removeResourcePolicies",
		"DELETE /projects/demo-proj/regions/asia-southeast1/resourcePolicies/cloudrig-box-daily-stop",
		"GET /projects/demo-proj/regions/asia-southeast1/operations/op-del-1",
		"POST /projects/demo-proj/regions/asia-southeast1/resourcePolicies",
		"GET /projects/demo-proj/regions/asia-southeast1/operations/op-create-2",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("expected call %q in sequence:\n%s", want, joined)
		}
	}
}

func TestFormatGCEAPIErrorNonJSON(t *testing.T) {
	err := formatGCEAPIError(http.MethodGet, "https://compute.googleapis.com/x", 503, []byte("service\n  temporarily\n\tunavailable"))
	msg := err.Error()
	if strings.Contains(msg, "\n") {
		t.Fatalf("expected single-line error, got %q", msg)
	}
	if !strings.Contains(msg, "503") || !strings.Contains(msg, "service temporarily unavailable") {
		t.Fatalf("unexpected formatted error: %q", msg)
	}
}

func TestCreateInstanceForceOnDemandDoesNotMutateSpotSetting(t *testing.T) {
	srv, st := newFakeGCPServer(t, fakeGCPOpts{
		zones:        []string{"asia-southeast1-a"},
		instanceName: "cloudrig-box",
	})
	defer srv.Close()

	envPath := filepath.Join(t.TempDir(), ".env")
	env := &config.Env{
		Path: envPath,
		Values: map[string]string{
			"GCP_INSTANCE_NAME": "cloudrig-box",
			"GCP_MACHINE_TYPE":  "n1-standard-4",
			"GCP_GPU_TYPE":      "nvidia-tesla-t4",
			"GCP_DISK_GB":       "60",
			"GCP_GAMES_DISK_GB": "0",
			"GCP_DISK_TYPE":     "pd-balanced",
			"GCP_NETWORK_TIER":  "STANDARD",
			"GCP_SPOT":          "1",
		},
	}

	c := newFakeGCPClient(srv, "asia-southeast1", "")
	err := c.CreateInstanceWithOptions(context.Background(), env, CreateOptions{ForceOnDemand: true})
	if err != nil {
		t.Fatalf("CreateInstanceWithOptions(ForceOnDemand) failed: %v", err)
	}
	if len(st.createdSchedulingModel) != 1 || st.createdSchedulingModel[0] != "STANDARD" {
		t.Fatalf("expected STANDARD scheduling model, got %v", st.createdSchedulingModel)
	}
	reloaded := config.Load(envPath)
	if got := reloaded.Get("GCP_SPOT"); got != "1" {
		t.Fatalf("GCP_SPOT in .env must remain 1 after one-shot --on-demand, got %q", got)
	}
}

func TestAnyZoneLifecycleCommandsResolveLiveZone(t *testing.T) {
	srv, st := newFakeGCPServer(t, fakeGCPOpts{
		zones:            []string{"asia-southeast1-a", "asia-southeast1-b"},
		existingDiskZone: "asia-southeast1-b",
		existingVMZone:   "asia-southeast1-b",
		instanceName:     "cloudrig-box",
	})
	defer srv.Close()

	// Stop with empty Zone (GCP_ZONE=Any)
	cStop := newFakeGCPClient(srv, "asia-southeast1", "")
	if err := cStop.StopInstance(context.Background(), "cloudrig-box"); err != nil {
		t.Fatalf("StopInstance with empty zone failed: %v", err)
	}
	if len(st.stoppedZones) != 1 || st.stoppedZones[0] != "asia-southeast1-b" {
		t.Fatalf("expected stop in asia-southeast1-b, got %v", st.stoppedZones)
	}

	// Snapshot create with empty Zone
	cSnap := newFakeGCPClient(srv, "asia-southeast1", "")
	if _, err := cSnap.CreateGamesSnapshot(context.Background(), "cloudrig-box"); err != nil {
		t.Fatalf("CreateGamesSnapshot with empty zone failed: %v", err)
	}
	if len(st.snapshotZones) != 1 || st.snapshotZones[0] != "asia-southeast1-b" {
		t.Fatalf("expected snapshot in asia-southeast1-b, got %v", st.snapshotZones)
	}

	// Watchdog attach with empty Zone
	cWatch := newFakeGCPClient(srv, "asia-southeast1", "")
	if err := cWatch.AttachDailyStopSchedule(context.Background(), "cloudrig-box", "0 4 * * *", "Asia/Kuala_Lumpur"); err != nil {
		t.Fatalf("AttachDailyStopSchedule with empty zone failed: %v", err)
	}
	if len(st.watchdogZones) != 1 || st.watchdogZones[0] != "asia-southeast1-b" {
		t.Fatalf("expected watchdog attach in asia-southeast1-b, got %v", st.watchdogZones)
	}

	// Destroy with empty Zone
	cDel := newFakeGCPClient(srv, "asia-southeast1", "")
	if err := cDel.DeleteInstance(context.Background(), "cloudrig-box"); err != nil {
		t.Fatalf("DeleteInstance with empty zone failed: %v", err)
	}
	if len(st.deletedInstanceZones) != 1 || st.deletedInstanceZones[0] != "asia-southeast1-b" {
		t.Fatalf("expected delete in asia-southeast1-b, got %v", st.deletedInstanceZones)
	}
}

func TestBuildWindowsReinstallScriptHardening(t *testing.T) {
	env := &config.Env{
		Values: map[string]string{
			"WIN_PASSWORD": "MARKER_WIN_PASS_12345",
		},
	}
	script := BuildWindowsReinstallScript(env, true, "")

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

	for _, want := range []string{
		`chmod 600 "$WIN_PASS_FILE"`,
		`trap 'rm -f "${WIN_PASS_FILE:-}"' EXIT INT TERM`,
		`redact_reinstall_output`,
		`unset WIN_PASS_VAL`,
	} {
		if !strings.Contains(script, want) {
			t.Fatalf("expected ISO reinstall script to contain %q:\n%s", want, script)
		}
	}

	// Verify DD mode omits WIN_PASSWORD completely from reinstall.sh argv and script body.
	ddEnv := &config.Env{
		Values: map[string]string{
			"WIN_DD_IMAGE_URL": "https://example.com/win11.raw.gz",
			"WIN_PASSWORD":     "MARKER_DD_SECRET_99999",
		},
	}
	ddScript := BuildWindowsReinstallScript(ddEnv, true, "")
	if strings.Contains(ddScript, "MARKER_DD_SECRET_99999") {
		t.Fatalf("DD mode reinstall script must not embed WIN_PASSWORD:\n%s", ddScript)
	}
	var ddCmdLine string
	for _, line := range strings.Split(ddScript, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "bash /root/reinstall.sh dd ") {
			ddCmdLine = line
			break
		}
	}
	if ddCmdLine == "" {
		t.Fatalf("expected DD mode reinstall.sh command line in script:\n%s", ddScript)
	}
	if strings.Contains(ddCmdLine, "--password") {
		t.Fatalf("DD mode reinstall.sh argv must omit --password, got: %s", ddCmdLine)
	}

	if runtime.GOOS != "windows" {
		// Extract redact_reinstall_output and the ISO password + reinstall block, stubbing reinstall.sh
		// to echo the password and verifying that output is redacted and the temp file is removed.
		startIdx := strings.Index(script, "redact_reinstall_output() {")
		endIdx := strings.Index(script, "stage_cloudrig_windows_handoff() {")
		if startIdx == -1 || endIdx == -1 || endIdx <= startIdx {
			t.Fatalf("failed to extract reinstall block from script:\n%s", script)
		}
		block := strings.Replace(
			script[startIdx:endIdx],
			"bash /root/reinstall.sh",
			"stub_reinstall",
			1,
		)
		testCmd := "set -euo pipefail\numask 077\nstub_reinstall() { echo \"echoing $* and MARKER_WIN_PASS_12345\"; }\n" + block + "\nif [ -e \"${WIN_PASS_FILE:-}\" ]; then echo 'TEMP_FILE_LEAKED'; exit 1; fi\n"
		out, err := exec.Command("bash", "-c", testCmd).CombinedOutput()
		if err != nil {
			t.Fatalf("bash execution failed: %v\noutput: %s", err, string(out))
		}
		if strings.Contains(string(out), "MARKER_WIN_PASS_12345") {
			t.Fatalf("reinstall script leaked password to stdout/stderr:\n%s", string(out))
		}
		if !strings.Contains(string(out), "[REDACTED]") {
			t.Fatalf("expected redacted marker in stub_reinstall output:\n%s", string(out))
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
	tsKeyB64 := base64.StdEncoding.EncodeToString([]byte("MARKER_TS_KEY_67890"))
	sunPassB64 := base64.StdEncoding.EncodeToString([]byte("MARKER_SUN_PASS_54321"))

	transcriptActive := false
	sawTSKey := false
	sawTSCmd := false
	sawSunPass := false
	sawSunCmd := false
	for _, line := range strings.Split(script, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "Start-Transcript") {
			transcriptActive = true
		} else if strings.HasPrefix(trimmed, "Stop-Transcript") {
			transcriptActive = false
		}
		if strings.Contains(trimmed, "$tsKey =") && strings.Contains(trimmed, tsKeyB64) {
			sawTSKey = true
			if transcriptActive {
				t.Fatalf("Start-Transcript was active during Base64 $tsKey assignment: %s", trimmed)
			}
		}
		if strings.Contains(trimmed, "tailscale.exe' up") {
			sawTSCmd = true
			if transcriptActive {
				t.Fatalf("Start-Transcript was active during tailscale.exe up line: %s", trimmed)
			}
		}
		if strings.Contains(trimmed, "$sunPass =") && strings.Contains(trimmed, sunPassB64) {
			sawSunPass = true
			if transcriptActive {
				t.Fatalf("Start-Transcript was active during Base64 $sunPass assignment: %s", trimmed)
			}
		}
		if strings.Contains(trimmed, "sunshine.exe' --creds") {
			sawSunCmd = true
			if transcriptActive {
				t.Fatalf("Start-Transcript was active during sunshine.exe --creds line: %s", trimmed)
			}
		}
	}
	if !sawTSKey || !sawTSCmd || !sawSunPass || !sawSunCmd {
		t.Fatalf(
			"expected Tailscale and Sunshine Base64 assignments and invocations in script (sawTSKey=%v, sawTSCmd=%v, sawSunPass=%v, sawSunCmd=%v)",
			sawTSKey, sawTSCmd, sawSunPass, sawSunCmd,
		)
	}
}

func TestBuildStartupScriptRestrictsBootstrapLogPermissions(t *testing.T) {
	env := &config.Env{Values: map[string]string{}}
	script, err := BuildStartupScript(env)
	if err != nil {
		t.Fatalf("BuildStartupScript failed: %v", err)
	}
	if !strings.Contains(script, `chown root:gamer "$LOG" && chmod 0640 "$LOG"`) {
		t.Fatalf("expected chown root:gamer and chmod 0640 on bootstrap log in startup script")
	}
	if !strings.Contains(script, "umask 077") {
		t.Fatalf("expected umask 077 when creating bootstrap log in startup script")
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

func newMockGCPClient(t *testing.T, handler http.HandlerFunc) (*Client, *httptest.Server) {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	c := &Client{
		Project:      "test-proj",
		HTTP:         srv.Client(),
		BaseURL:      srv.URL,
		PollInterval: 5 * time.Millisecond,
	}
	c.setToken("test-token", time.Now().Add(time.Hour))
	return c, srv
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func TestDoJSONReturnsTyped404Error(t *testing.T) {
	c, _ := newMockGCPClient(t, func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"error":{"code":404,"message":"not found"}}`, http.StatusNotFound)
	})
	code, err := c.doJSON(context.Background(), http.MethodGet, c.baseURL()+"/projects/test-proj/zones/us-central1-a/instances/missing", nil, nil)
	if code != http.StatusNotFound {
		t.Fatalf("status code = %d, want 404", code)
	}
	if err == nil {
		t.Fatalf("expected non-nil error on HTTP 404")
	}
	if !IsNotFound(err) {
		t.Fatalf("expected IsNotFound(err) == true, got false (err=%v)", err)
	}
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusNotFound {
		t.Fatalf("expected *APIError with StatusCode 404, got %T %v", err, err)
	}
}

func TestZonalURLRejectsEmptyZone(t *testing.T) {
	var hits int
	c, _ := newMockGCPClient(t, func(w http.ResponseWriter, r *http.Request) {
		hits++
		w.WriteHeader(http.StatusOK)
	})
	c.Zone = ""
	if _, err := c.computeURL("projects", c.Project, "zones", c.Zone, "instances", "cloudrig-box"); err == nil {
		t.Fatalf("expected error from computeURL with empty zone")
	}
	if _, err := c.EnsureGamesDisk(context.Background(), "cloudrig-box", 100, "pd-balanced", "linux"); err == nil {
		t.Fatalf("expected EnsureGamesDisk to reject empty zone")
	}
	if hits != 0 {
		t.Fatalf("expected 0 HTTP requests when zone is empty, got %d", hits)
	}
}

func TestWaitOpAndWaitGlobalOpRejectEmptyNameAndFailFastOn404(t *testing.T) {
	var hits int
	c, _ := newMockGCPClient(t, func(w http.ResponseWriter, r *http.Request) {
		hits++
		http.Error(w, "operation not found", http.StatusNotFound)
	})
	c.Zone = "asia-southeast1-b"

	if err := c.waitOp(context.Background(), ""); err == nil {
		t.Fatalf("waitOp should reject empty operation name")
	}
	if err := c.waitGlobalOp(context.Background(), "   "); err == nil {
		t.Fatalf("waitGlobalOp should reject empty operation name")
	}
	if hits != 0 {
		t.Fatalf("expected 0 HTTP hits for empty operation names, got %d", hits)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	err := c.waitOp(ctx, "op-missing")
	if !IsNotFound(err) {
		t.Fatalf("waitOp on 404: expected typed 404 error, got %v", err)
	}
	err = c.waitGlobalOp(ctx, "global-op-missing")
	if !IsNotFound(err) {
		t.Fatalf("waitGlobalOp on 404: expected typed 404 error, got %v", err)
	}
	if hits != 2 {
		t.Fatalf("expected exactly 2 HTTP hits (no retry/polling on 404), got %d", hits)
	}
}

func TestMutatorsFailImmediatelyOn404(t *testing.T) {
	var hits atomic.Int64
	c, _ := newMockGCPClient(t, func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		switch r.URL.Path {
		case "/projects/test-proj/zones/us-central1-a/instances/box":
			if r.Method == http.MethodGet {
				writeJSON(w, http.StatusOK, map[string]any{
					"name":   "box",
					"status": "TERMINATED",
					"disks": []map[string]any{
						{
							"boot":       true,
							"source":     "projects/test-proj/zones/us-central1-a/disks/box-boot",
							"deviceName": "persistent-disk-0",
						},
					},
				})
				return
			}
		case "/projects/test-proj/zones/us-central1-a/instances/box/serialPort":
			if r.Method == http.MethodGet {
				writeJSON(w, http.StatusOK, map[string]any{
					"contents": "[cloudrig] Bootstrap complete\n",
				})
				return
			}
		case "/projects/test-proj/zones/us-central1-a/disks/box-games":
			if r.Method == http.MethodGet {
				writeJSON(w, http.StatusOK, map[string]any{
					"name":   "box-games",
					"sizeGb": "100",
					"status": "READY",
				})
				return
			}
		}
		http.Error(w, "not found", http.StatusNotFound)
	})
	c.Zone = "us-central1-a"
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	if err := c.StartInstance(ctx, "box"); !IsNotFound(err) {
		t.Fatalf("StartInstance on 404: got %v, want typed 404", err)
	}
	if err := c.StopInstance(ctx, "box"); !IsNotFound(err) {
		t.Fatalf("StopInstance on 404: got %v, want typed 404", err)
	}

	env := &config.Env{Values: map[string]string{
		"GCP_INSTANCE_NAME": "box",
		"GCP_MACHINE_TYPE":  "g2-standard-4",
		"GCP_DISK_GB":       "60",
		"GCP_GAMES_DISK_GB": "100",
		"GCP_DISK_TYPE":     "pd-balanced",
		"GCP_NETWORK_TIER":  "STANDARD",
		"GCP_SPOT":          "1",
		"VM_OS_MODE":        "linux",
	}}
	if err := c.CreateInstance(ctx, env); !IsNotFound(err) {
		t.Fatalf("CreateInstance on 404: got %v, want typed 404", err)
	}
	if _, err := c.CreateImageFromBootDisk(ctx, "box", "img-test"); !IsNotFound(err) {
		t.Fatalf("CreateImageFromBootDisk on 404: got %v, want typed 404", err)
	}
}

func TestDeleteInstanceAndDiskWithEmptyZone(t *testing.T) {
	t.Run("resolves zone from aggregated inventory and deletes", func(t *testing.T) {
		var mu sync.Mutex
		var paths []string
		c, _ := newMockGCPClient(t, func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			paths = append(paths, r.Method+" "+r.URL.Path)
			mu.Unlock()
			if strings.Contains(r.URL.Path, "/zones//") {
				t.Errorf("malformed empty-zone URL sent: %s", r.URL.Path)
			}
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/projects/test-proj/aggregated/instances":
				writeJSON(w, http.StatusOK, map[string]any{
					"items": map[string]any{
						"zones/asia-southeast1-b": map[string]any{
							"instances": []map[string]any{{"name": "cloudrig-box", "status": "RUNNING"}},
						},
					},
				})
			case r.Method == http.MethodDelete && r.URL.Path == "/projects/test-proj/zones/asia-southeast1-b/instances/cloudrig-box":
				writeJSON(w, http.StatusOK, map[string]any{"name": "op-del-vm"})
			case r.Method == http.MethodGet && r.URL.Path == "/projects/test-proj/zones/asia-southeast1-b/operations/op-del-vm":
				writeJSON(w, http.StatusOK, map[string]any{"name": "op-del-vm", "status": "DONE"})
			case r.Method == http.MethodGet && r.URL.Path == "/projects/test-proj/aggregated/disks":
				writeJSON(w, http.StatusOK, map[string]any{
					"items": map[string]any{
						"zones/asia-southeast1-c": map[string]any{
							"disks": []map[string]any{{"name": "cloudrig-box-games", "sizeGb": "100"}},
						},
					},
				})
			case r.Method == http.MethodGet && r.URL.Path == "/projects/test-proj/zones/asia-southeast1-c/disks/cloudrig-box-games":
				writeJSON(w, http.StatusOK, map[string]any{"name": "cloudrig-box-games", "users": []string{}})
			case r.Method == http.MethodDelete && r.URL.Path == "/projects/test-proj/zones/asia-southeast1-c/disks/cloudrig-box-games":
				writeJSON(w, http.StatusOK, map[string]any{"name": "op-del-disk"})
			case r.Method == http.MethodGet && r.URL.Path == "/projects/test-proj/zones/asia-southeast1-c/operations/op-del-disk":
				writeJSON(w, http.StatusOK, map[string]any{"name": "op-del-disk", "status": "DONE"})
			default:
				http.Error(w, "unexpected request: "+r.Method+" "+r.URL.Path, http.StatusNotFound)
			}
		})

		c.Zone = ""
		if err := c.DeleteInstance(context.Background(), "cloudrig-box"); err != nil {
			t.Fatalf("DeleteInstance failed: %v", err)
		}
		if c.Zone != "asia-southeast1-b" {
			t.Fatalf("expected resolved VM zone asia-southeast1-b, got %q", c.Zone)
		}

		// Reset zone to test independent disk resolution
		c.Zone = ""
		if err := c.DeleteDisk(context.Background(), "cloudrig-box-games"); err != nil {
			t.Fatalf("DeleteDisk failed: %v", err)
		}
		if c.Zone != "asia-southeast1-c" {
			t.Fatalf("expected resolved disk zone asia-southeast1-c, got %q", c.Zone)
		}
	})

	t.Run("missing resource in any zone succeeds without malformed URL", func(t *testing.T) {
		var sawDelete bool
		c, _ := newMockGCPClient(t, func(w http.ResponseWriter, r *http.Request) {
			if strings.Contains(r.URL.Path, "/zones//") {
				t.Errorf("malformed empty-zone URL sent: %s", r.URL.Path)
			}
			if r.Method == http.MethodDelete {
				sawDelete = true
			}
			writeJSON(w, http.StatusOK, map[string]any{"items": map[string]any{}})
		})

		c.Zone = ""
		if err := c.DeleteInstance(context.Background(), "nonexistent"); err != nil {
			t.Fatalf("DeleteInstance missing resource returned error: %v", err)
		}
		if err := c.DeleteDisk(context.Background(), "nonexistent-games"); err != nil {
			t.Fatalf("DeleteDisk missing resource returned error: %v", err)
		}
		if sawDelete {
			t.Fatalf("expected no DELETE request when resource does not exist in inventory")
		}
	})
}

func TestEmptyZoneResolutionAcrossLifecycleMethods(t *testing.T) {
	c, _ := newMockGCPClient(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/zones//") {
			t.Errorf("malformed empty-zone URL sent: %s", r.URL.Path)
		}
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/projects/test-proj/aggregated/instances":
			writeJSON(w, http.StatusOK, map[string]any{
				"items": map[string]any{
					"zones/asia-southeast1-b": map[string]any{
						"instances": []map[string]any{{"name": "cloudrig-box", "status": "TERMINATED"}},
					},
				},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/projects/test-proj/aggregated/disks":
			writeJSON(w, http.StatusOK, map[string]any{
				"items": map[string]any{
					"zones/asia-southeast1-b": map[string]any{
						"disks": []map[string]any{{"name": "cloudrig-box-games", "sizeGb": "100", "status": "READY"}},
					},
				},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/projects/test-proj/zones":
			writeJSON(w, http.StatusOK, map[string]any{
				"items": []map[string]any{
					{"name": "us-central1-a", "status": "UP"},
					{"name": "asia-southeast1-a", "status": "UP"},
				},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/projects/test-proj/zones/asia-southeast1-b/instances/cloudrig-box/start":
			writeJSON(w, http.StatusOK, map[string]any{"name": "op-start"})
		case r.Method == http.MethodPost && r.URL.Path == "/projects/test-proj/zones/asia-southeast1-b/instances/cloudrig-box/stop":
			writeJSON(w, http.StatusOK, map[string]any{"name": "op-stop"})
		case r.Method == http.MethodGet && r.URL.Path == "/projects/test-proj/zones/asia-southeast1-b/instances/cloudrig-box/serialPort":
			writeJSON(w, http.StatusOK, map[string]any{"contents": "boot log line"})
		case r.Method == http.MethodGet && r.URL.Path == "/projects/test-proj/zones/asia-southeast1-b/disks/cloudrig-box-games":
			writeJSON(w, http.StatusOK, map[string]any{"name": "cloudrig-box-games", "sizeGb": "100", "status": "READY"})
		case r.Method == http.MethodPost && r.URL.Path == "/projects/test-proj/zones/asia-southeast1-b/disks/cloudrig-box-games/resize":
			writeJSON(w, http.StatusOK, map[string]any{"name": "op-resize"})
		case r.Method == http.MethodPost && r.URL.Path == "/projects/test-proj/zones/asia-southeast1-b/disks/cloudrig-box-games/createSnapshot":
			writeJSON(w, http.StatusOK, map[string]any{"name": "op-snap"})
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/projects/test-proj/global/snapshots/"):
			snapName := strings.TrimPrefix(r.URL.Path, "/projects/test-proj/global/snapshots/")
			writeJSON(w, http.StatusOK, map[string]any{"name": snapName, "status": "READY", "diskSizeGb": "100"})
		case r.Method == http.MethodPost && r.URL.Path == "/projects/test-proj/zones/asia-southeast1-a/disks":
			writeJSON(w, http.StatusOK, map[string]any{"name": "op-restore"})
		case r.Method == http.MethodGet && r.URL.Path == "/projects/test-proj/regions/asia-southeast1/resourcePolicies/cloudrig-box-daily-stop":
			http.Error(w, "not found", http.StatusNotFound)
		case r.Method == http.MethodPost && r.URL.Path == "/projects/test-proj/regions/asia-southeast1/resourcePolicies":
			writeJSON(w, http.StatusOK, map[string]any{"name": "op-policy"})
		case r.Method == http.MethodPost && r.URL.Path == "/projects/test-proj/zones/asia-southeast1-b/instances/cloudrig-box/addResourcePolicies":
			writeJSON(w, http.StatusOK, map[string]any{"name": "op-attach"})
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/operations/"):
			writeJSON(w, http.StatusOK, map[string]any{"name": "op", "status": "DONE"})
		default:
			http.Error(w, "unexpected request: "+r.Method+" "+r.URL.Path, http.StatusNotFound)
		}
	})
	ctx := context.Background()

	c.Zone = ""
	if err := c.StartInstance(ctx, "cloudrig-box"); err != nil || c.Zone != "asia-southeast1-b" {
		t.Fatalf("StartInstance: err=%v zone=%q", err, c.Zone)
	}

	c.Zone = ""
	if err := c.StopInstance(ctx, "cloudrig-box"); err != nil || c.Zone != "asia-southeast1-b" {
		t.Fatalf("StopInstance: err=%v zone=%q", err, c.Zone)
	}

	c.Zone = ""
	out, err := c.GetSerialPortOutput(ctx, "cloudrig-box")
	if err != nil || out != "boot log line" || c.Zone != "asia-southeast1-b" {
		t.Fatalf("GetSerialPortOutput: err=%v out=%q zone=%q", err, out, c.Zone)
	}

	c.Zone = ""
	if err := c.ResizeDisk(ctx, "cloudrig-box-games", 200); err != nil || c.Zone != "asia-southeast1-b" {
		t.Fatalf("ResizeDisk: err=%v zone=%q", err, c.Zone)
	}

	c.Zone = ""
	snap, err := c.CreateGamesSnapshot(ctx, "cloudrig-box")
	if err != nil || snap == "" || c.Zone != "asia-southeast1-b" {
		t.Fatalf("CreateGamesSnapshot: err=%v snap=%q zone=%q", err, snap, c.Zone)
	}

	c.Zone = ""
	c.Region = "asia-southeast1"
	ref, restoredSize, err := c.RestoreGamesDiskFromSnapshot(ctx, "cloudrig-box", "snap-1", 150, "pd-balanced")
	if err != nil || ref != "zones/asia-southeast1-a/disks/cloudrig-box-games" || restoredSize != 150 || c.Zone != "asia-southeast1-a" {
		t.Fatalf("RestoreGamesDiskFromSnapshot: err=%v ref=%q size=%d zone=%q", err, ref, restoredSize, c.Zone)
	}

	c.Zone = ""
	c.Region = ""
	if err := c.AttachDailyStopSchedule(ctx, "cloudrig-box", "0 4 * * *", "Asia/Kuala_Lumpur"); err != nil || c.Zone != "asia-southeast1-b" {
		t.Fatalf("AttachDailyStopSchedule: err=%v zone=%q", err, c.Zone)
	}
}

func TestResizeDiskValidationAndNoOp(t *testing.T) {
	t.Run("rejects non-READY disk without calling resize", func(t *testing.T) {
		for _, status := range []string{"CREATING", "RESTORING", ""} {
			t.Run("status="+status, func(t *testing.T) {
				var resizeCalled bool
				c, _ := newMockGCPClient(t, func(w http.ResponseWriter, r *http.Request) {
					switch {
					case r.Method == http.MethodGet && r.URL.Path == "/projects/test-proj/zones/asia-southeast1-b/disks/cloudrig-box-games":
						if got := r.URL.Query().Get("fields"); got != fieldsDiskResize {
							t.Errorf("GET fields = %q, want %q", got, fieldsDiskResize)
						}
						writeJSON(w, http.StatusOK, map[string]any{"sizeGb": "100", "status": status})
					case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/resize"):
						resizeCalled = true
						writeJSON(w, http.StatusOK, map[string]any{"name": "op-resize"})
					default:
						http.Error(w, "unexpected: "+r.Method+" "+r.URL.Path, http.StatusNotFound)
					}
				})
				c.Zone = "asia-southeast1-b"
				err := c.ResizeDisk(context.Background(), "cloudrig-box-games", 200)
				if err == nil || !strings.Contains(err.Error(), "not READY") {
					t.Fatalf("expected not READY error, got %v", err)
				}
				if resizeCalled {
					t.Fatalf("expected /resize not to be called when disk is not READY")
				}
			})
		}
	})

	t.Run("same-size request is a clean no-op without calling resize", func(t *testing.T) {
		var resizeCalled bool
		c, _ := newMockGCPClient(t, func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/projects/test-proj/zones/asia-southeast1-b/disks/cloudrig-box-games":
				writeJSON(w, http.StatusOK, map[string]any{"sizeGb": "200", "status": "READY"})
			case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/resize"):
				resizeCalled = true
				writeJSON(w, http.StatusOK, map[string]any{"name": "op-resize"})
			default:
				http.Error(w, "unexpected: "+r.Method+" "+r.URL.Path, http.StatusNotFound)
			}
		})
		c.Zone = "asia-southeast1-b"
		if err := c.ResizeDisk(context.Background(), "cloudrig-box-games", 200); err != nil {
			t.Fatalf("expected nil for same-size resize, got %v", err)
		}
		if resizeCalled {
			t.Fatalf("expected /resize not to be called for same-size request")
		}
	})

	t.Run("shrink request returns error without calling resize", func(t *testing.T) {
		var resizeCalled bool
		c, _ := newMockGCPClient(t, func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/projects/test-proj/zones/asia-southeast1-b/disks/cloudrig-box-games":
				writeJSON(w, http.StatusOK, map[string]any{"sizeGb": "200", "status": "READY"})
			case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/resize"):
				resizeCalled = true
				writeJSON(w, http.StatusOK, map[string]any{"name": "op-resize"})
			default:
				http.Error(w, "unexpected: "+r.Method+" "+r.URL.Path, http.StatusNotFound)
			}
		})
		c.Zone = "asia-southeast1-b"
		err := c.ResizeDisk(context.Background(), "cloudrig-box-games", 150)
		if err == nil || !strings.Contains(err.Error(), "only be increased") {
			t.Fatalf("expected shrink error, got %v", err)
		}
		if resizeCalled {
			t.Fatalf("expected /resize not to be called for shrink request")
		}
	})
}

func TestRegionPreferenceAndMultiZoneAmbiguity(t *testing.T) {
	c, _ := newMockGCPClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/projects/test-proj/aggregated/instances":
			writeJSON(w, http.StatusOK, map[string]any{
				"items": map[string]any{
					"zones/us-central1-a": map[string]any{
						"instances": []map[string]any{{"name": "dup-vm", "status": "RUNNING"}},
					},
					"zones/asia-southeast1-b": map[string]any{
						"instances": []map[string]any{{"name": "dup-vm", "status": "RUNNING"}},
					},
				},
			})
		case "/projects/test-proj/aggregated/disks":
			writeJSON(w, http.StatusOK, map[string]any{
				"items": map[string]any{
					"zones/asia-southeast1-a": map[string]any{
						"disks": []map[string]any{{"name": "dup-disk", "sizeGb": "100"}},
					},
					"zones/asia-southeast1-b": map[string]any{
						"disks": []map[string]any{{"name": "dup-disk", "sizeGb": "100"}},
					},
				},
			})
		default:
			http.Error(w, "unexpected: "+r.URL.Path, http.StatusNotFound)
		}
	})

	// Region prefers matching zone across regions
	c.Zone = ""
	c.Region = "asia-southeast1"
	zone, found, err := c.resolveInstanceZone(context.Background(), "dup-vm")
	if err != nil || !found || zone != "asia-southeast1-b" {
		t.Fatalf("expected regional preference asia-southeast1-b, got zone=%q found=%v err=%v", zone, found, err)
	}

	// Without region disambiguation, duplicate instance across zones returns ambiguity error listing both zones
	c.Zone = ""
	c.Region = ""
	err = c.StopInstance(context.Background(), "dup-vm")
	if err == nil {
		t.Fatalf("expected ambiguity error for duplicate instance across zones")
	}
	if !strings.Contains(err.Error(), "asia-southeast1-b") || !strings.Contains(err.Error(), "us-central1-a") {
		t.Fatalf("ambiguity error should list matching zones, got: %v", err)
	}

	// Duplicate disk within the same region returns ambiguity error listing both zones
	c.Zone = ""
	c.Region = "asia-southeast1"
	err = c.DeleteDisk(context.Background(), "dup-disk")
	if err == nil {
		t.Fatalf("expected ambiguity error for duplicate disk in same region")
	}
	if !strings.Contains(err.Error(), "asia-southeast1-a") || !strings.Contains(err.Error(), "asia-southeast1-b") {
		t.Fatalf("ambiguity error should list matching zones, got: %v", err)
	}
}

func TestReadAndDeleteCallersHandleTyped404(t *testing.T) {
	var createdDisk, createdPolicy bool
	c, _ := newMockGCPClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/projects/test-proj/zones/us-central1-a/instances/missing":
			http.Error(w, "not found", http.StatusNotFound)
		case r.Method == http.MethodGet && r.URL.Path == "/projects/test-proj/zones/us-central1-a/disks/box-games":
			http.Error(w, "not found", http.StatusNotFound)
		case r.Method == http.MethodPost && r.URL.Path == "/projects/test-proj/zones/us-central1-a/disks":
			createdDisk = true
			writeJSON(w, http.StatusOK, map[string]any{"name": "op-create-disk"})
		case r.Method == http.MethodGet && r.URL.Path == "/projects/test-proj/zones/us-central1-a/operations/op-create-disk":
			writeJSON(w, http.StatusOK, map[string]any{"name": "op-create-disk", "status": "DONE"})
		case r.Method == http.MethodGet && r.URL.Path == "/projects/test-proj/regions/us-central1/resourcePolicies/box-daily-stop":
			http.Error(w, "not found", http.StatusNotFound)
		case r.Method == http.MethodPost && r.URL.Path == "/projects/test-proj/regions/us-central1/resourcePolicies":
			createdPolicy = true
			writeJSON(w, http.StatusOK, map[string]any{"name": "op-create-policy"})
		case r.Method == http.MethodGet && r.URL.Path == "/projects/test-proj/regions/us-central1/operations/op-create-policy":
			writeJSON(w, http.StatusOK, map[string]any{"name": "op-create-policy", "status": "DONE"})
		case r.Method == http.MethodDelete && r.URL.Path == "/projects/test-proj/zones/us-central1-a/instances/missing":
			http.Error(w, "not found", http.StatusNotFound)
		case r.Method == http.MethodGet && r.URL.Path == "/projects/test-proj/zones/us-central1-a/disks/missing":
			http.Error(w, "not found", http.StatusNotFound)
		case r.Method == http.MethodDelete && r.URL.Path == "/projects/test-proj/zones/us-central1-a/disks/missing":
			http.Error(w, "not found", http.StatusNotFound)
		case r.Method == http.MethodDelete && r.URL.Path == "/projects/test-proj/global/snapshots/missing":
			http.Error(w, "not found", http.StatusNotFound)
		case r.Method == http.MethodDelete && r.URL.Path == "/projects/test-proj/regions/us-central1/resourcePolicies/missing-daily-stop":
			http.Error(w, "not found", http.StatusNotFound)
		default:
			http.Error(w, "unexpected: "+r.Method+" "+r.URL.Path, http.StatusInternalServerError)
		}
	})
	c.Zone = "us-central1-a"
	c.Region = "us-central1"
	ctx := context.Background()

	st, err := c.GetStatus(ctx, "missing")
	if err != nil || st.Exists || st.Status != "NOT_FOUND" {
		t.Fatalf("GetStatus on 404: st=%+v err=%v", st, err)
	}
	if _, err := c.EnsureGamesDisk(ctx, "box", 100, "pd-balanced", "linux"); err != nil || !createdDisk {
		t.Fatalf("EnsureGamesDisk on 404: err=%v createdDisk=%v", err, createdDisk)
	}
	if _, err := c.EnsureDailyStopSchedule(ctx, "box", "0 4 * * *", "UTC"); err != nil || !createdPolicy {
		t.Fatalf("EnsureDailyStopSchedule on 404: err=%v createdPolicy=%v", err, createdPolicy)
	}
	if err := c.DeleteInstance(ctx, "missing"); err != nil {
		t.Fatalf("DeleteInstance on 404: err=%v", err)
	}
	if err := c.DeleteDisk(ctx, "missing"); err != nil {
		t.Fatalf("DeleteDisk on 404: err=%v", err)
	}
	if err := c.DeleteSnapshot(ctx, "missing"); err != nil {
		t.Fatalf("DeleteSnapshot on 404: err=%v", err)
	}
	if err := c.DeleteDailyStopSchedule(ctx, "missing"); err != nil {
		t.Fatalf("DeleteDailyStopSchedule on 404: err=%v", err)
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
		if _, _, err := c.RestoreGamesDiskFromSnapshot(ctx, "cloudrig-box", bad, 100, "pd-balanced"); err == nil {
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

func TestCreateInstanceSurfacesScheduleError(t *testing.T) {
	c := newTestWatchdogGCPClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/resourcePolicies/"):
			w.WriteHeader(http.StatusNotFound)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/resourcePolicies"):
			http.Error(w, `{"error":{"message":"permission denied"}}`, http.StatusForbidden)
		default:
			http.Error(w, "unexpected request: "+r.Method+" "+r.URL.Path, http.StatusBadRequest)
		}
	})

	env := &config.Env{
		Values: map[string]string{
			"GCP_INSTANCE_NAME":      "cloudrig-box",
			"GCP_MACHINE_TYPE":       "g2-standard-4",
			"GCP_GPU_TYPE":           "nvidia-l4",
			"GCP_DISK_GB":            "60",
			"GCP_GAMES_DISK_GB":      "0",
			"GCP_DISK_TYPE":          "pd-balanced",
			"GCP_NETWORK_TIER":       "STANDARD",
			"GCP_SPOT":               "1",
			"VM_OS_MODE":             "linux",
			"GAME_IDLE_MIN":          "15",
			"GAME_MAX_SESSION_HOURS": "6",
			"GCP_DAILY_STOP_CRON":    "0 4 * * *",
			"GCP_TIMEZONE":           "Asia/Kuala_Lumpur",
		},
	}

	err := c.CreateInstance(context.Background(), env)
	if err == nil {
		t.Fatalf("expected CreateInstance to surface schedule creation failure, got nil")
	}
	if !strings.Contains(err.Error(), "configure GCP daily stop schedule") {
		t.Fatalf("unexpected error: %v", err)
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
	winReinstallISO := BuildWindowsReinstallScript(env, true, "")

	envDD := config.Load(emptyEnvPath)
	envDD.Values["WIN_DD_IMAGE_URL"] = "https://example.com/win11.vhd.gz"
	winReinstallDD := BuildWindowsReinstallScript(envDD, true, "")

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
	if !strings.Contains(linuxScript, `chown root:gamer "$LOG"`) || !strings.Contains(linuxScript, `chmod 0640 "$LOG"`) {
		t.Errorf("expected linux startup script to keep bootstrap log readable by gamer (root:gamer 0640)")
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
	assertNoInsecurePatterns(t, "BuildWindowsReinstallScript(legacy)", BuildWindowsReinstallScript(winEnv, true, ""))
	assertNoInsecurePatterns(t, "BuildWindowsBootstrapScript(legacy)", BuildWindowsBootstrapScript(env))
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
	if len(tr.reqs) != 2 {
		t.Fatalf("expected 2 requests (DELETE + global op poll), got %d", len(tr.reqs))
	}
	want := "https://compute.googleapis.com/compute/v1/projects/demo-proj/global/snapshots/cloudrig-box-games-20261212-120000"
	if got := tr.reqs[0].URL.String(); got != want {
		t.Fatalf("DeleteSnapshot URL = %q, want %q", got, want)
	}
	wantOp := "https://compute.googleapis.com/compute/v1/projects/demo-proj/global/operations/op-1?fields=name%2Cstatus%2Cerror%28errors%28code%2Cmessage%29%29"
	if got := tr.reqs[1].URL.String(); got != wantOp {
		t.Fatalf("DeleteSnapshot op poll URL = %q, want %q", got, wantOp)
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
	wantURL := computeBaseURL + "/projects/test-project/zones/us-central1-a/operations/op-1"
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
	opURL := computeBaseURL + "/projects/test-project/zones/us-central1-a/operations/op-multi"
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
	opURL := computeBaseURL + "/projects/test-project/zones/us-central1-a/operations/op-err"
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
	opURL := computeBaseURL + "/projects/test-project/zones/us-central1-a/operations/op-cancel"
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
	wantURL := computeBaseURL + "/projects/test-project/zones/us-central1-a/operations/" + opName + "?" + url.Values{"fields": {fieldsOperation}}.Encode()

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
	wantURL := computeBaseURL + "/projects/test-project/global/operations/" + opName + "?" + url.Values{"fields": {fieldsOperation}}.Encode()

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

func TestOpPollIntervalDefaultsAndOverrides(t *testing.T) {
	tests := []struct {
		name            string
		pollInterval    time.Duration
		defaultInterval time.Duration
		want            time.Duration
	}{
		{
			name:            "zero preserves 3s zonal/regional default",
			pollInterval:    0,
			defaultInterval: 3 * time.Second,
			want:            3 * time.Second,
		},
		{
			name:            "zero preserves 4s global default",
			pollInterval:    0,
			defaultInterval: 4 * time.Second,
			want:            4 * time.Second,
		},
		{
			name:            "negative falls back to 3s default",
			pollInterval:    -10 * time.Millisecond,
			defaultInterval: 3 * time.Second,
			want:            3 * time.Second,
		},
		{
			name:            "negative falls back to 4s default",
			pollInterval:    -time.Second,
			defaultInterval: 4 * time.Second,
			want:            4 * time.Second,
		},
		{
			name:            "positive overrides default",
			pollInterval:    5 * time.Millisecond,
			defaultInterval: 3 * time.Second,
			want:            5 * time.Millisecond,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c := &Client{PollInterval: tc.pollInterval}
			if got := c.opPollInterval(tc.defaultInterval); got != tc.want {
				t.Fatalf("opPollInterval(%v) with PollInterval=%v = %v, want %v", tc.defaultInterval, tc.pollInterval, got, tc.want)
			}
		})
	}
}

func TestWaitRegionalOpHonorsPollInterval(t *testing.T) {
	const (
		region = "us-central1"
		opName = "op-regional-789"
	)
	wantURL := computeBaseURL + "/projects/test-project/regions/" + region + "/operations/" + opName + "?" + url.Values{"fields": {fieldsOperation}}.Encode()

	t.Run("multi-poll honors PollInterval", func(t *testing.T) {
		calls := 0
		c := newTestClient(func(req *http.Request) (*http.Response, error) {
			if req.Method != http.MethodGet || req.URL.String() != wantURL {
				t.Fatalf("unexpected request: %s %s", req.Method, req.URL.String())
			}
			calls++
			if calls < 3 {
				return jsonResponse(http.StatusOK, `{"name":"`+opName+`","status":"RUNNING"}`), nil
			}
			return jsonResponse(http.StatusOK, `{"name":"`+opName+`","status":"DONE"}`), nil
		})
		c.PollInterval = time.Millisecond

		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()

		if err := c.waitRegionalOp(ctx, region, opName); err != nil {
			t.Fatalf("waitRegionalOp returned unexpected error: %v", err)
		}
		if calls != 3 {
			t.Fatalf("expected 3 poll calls, got %d", calls)
		}
	})

	t.Run("operation error prefix", func(t *testing.T) {
		c := newTestClient(func(req *http.Request) (*http.Response, error) {
			return jsonResponse(http.StatusOK, `{"name":"`+opName+`","status":"DONE","error":{"errors":[{"code":"RESOURCE_IN_USE","message":"policy attached"}]}}`), nil
		})
		c.PollInterval = time.Millisecond

		err := c.waitRegionalOp(context.Background(), region, opName)
		const wantErr = "gcp regional operation op-regional-789 failed (RESOURCE_IN_USE): policy attached"
		if err == nil || err.Error() != wantErr {
			t.Fatalf("waitRegionalOp error = %v, want %q", err, wantErr)
		}
	})
}

func TestPostAndWait(t *testing.T) {
	targetURL := computeBaseURL + "/projects/test-project/zones/us-central1-a/instances/vm-1/start"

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

func TestSyncWatchdogMetadataAndStartInstance(t *testing.T) {
	var setCalls int
	var gotFingerprint string
	var gotItems []gceMetadataItem
	var callOrder []string

	c, _ := newMockGCPClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/projects/test-proj/zones/asia-southeast1-b/instances/cloudrig-box":
			callOrder = append(callOrder, "get")
			fp := "fp-1"
			if setCalls > 0 {
				fp = "fp-2"
			}
			writeJSON(w, http.StatusOK, map[string]any{
				"status": "TERMINATED",
				"metadata": map[string]any{
					"fingerprint": fp,
					"items": []map[string]string{
						{"key": "startup-script", "value": "#!/usr/bin/env bash\necho hi"},
						{"key": WatchdogConfigMetadataKey, "value": `{"IDLE_LIMIT":15,"MAX_SESSION_HOURS":6,"BOOT_GRACE":20}`},
					},
				},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/projects/test-proj/zones/asia-southeast1-b/instances/cloudrig-box/setMetadata":
			callOrder = append(callOrder, "setMetadata")
			setCalls++
			var body gceMetadata
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Fatalf("decode setMetadata body: %v", err)
			}
			gotFingerprint = body.Fingerprint
			gotItems = body.Items
			if setCalls == 1 {
				http.Error(w, "stale fingerprint", http.StatusPreconditionFailed)
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"name": "op-meta"})
		case r.Method == http.MethodPost && r.URL.Path == "/projects/test-proj/zones/asia-southeast1-b/instances/cloudrig-box/start":
			callOrder = append(callOrder, "start")
			writeJSON(w, http.StatusOK, map[string]any{"name": "op-start"})
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/operations/"):
			writeJSON(w, http.StatusOK, map[string]any{"name": "op", "status": "DONE"})
		default:
			http.Error(w, "unexpected: "+r.Method+" "+r.URL.Path, http.StatusNotFound)
		}
	})
	c.Zone = "asia-southeast1-b"
	c.Env = &config.Env{
		Values: map[string]string{
			"GAME_IDLE_MIN":          "10",
			"GAME_MAX_SESSION_HOURS": "4",
		},
	}

	if err := c.StartInstance(context.Background(), "cloudrig-box"); err != nil {
		t.Fatalf("StartInstance() error = %v", err)
	}
	if setCalls != 2 {
		t.Fatalf("expected 2 setMetadata calls (1 retry on 412), got %d", setCalls)
	}
	if gotFingerprint != "fp-2" {
		t.Fatalf("expected retried fingerprint fp-2, got %q", gotFingerprint)
	}
	if len(gotItems) != 2 {
		t.Fatalf("expected 2 preserved metadata items, got %+v", gotItems)
	}
	var sawStartup, sawWatchdog bool
	for _, it := range gotItems {
		if it.Key == "startup-script" && strings.Contains(it.Value, "echo hi") {
			sawStartup = true
		}
		if it.Key == WatchdogConfigMetadataKey && it.Value == `{"IDLE_LIMIT":10,"MAX_SESSION_HOURS":4,"BOOT_GRACE":20}` {
			sawWatchdog = true
		}
	}
	if !sawStartup || !sawWatchdog {
		t.Fatalf("expected both startup-script and updated watchdog config, got %+v", gotItems)
	}
	idxSet := slices.Index(callOrder, "setMetadata")
	idxStart := slices.Index(callOrder, "start")
	if idxSet < 0 || idxStart < 0 || idxSet > idxStart {
		t.Fatalf("expected setMetadata before start, got order %v", callOrder)
	}
}

func TestBuildWindowsWatchdogScriptPollsMetadataWithValidation(t *testing.T) {
	script := BuildWindowsWatchdogScript()
	for _, want := range []string{
		"http://169.254.169.254/computeMetadata/v1/instance/attributes/cloudrig-watchdog-config",
		"http://169.254.169.254/latest/api/token",
		"http://169.254.169.254/latest/meta-data/tags/instance/CloudRigIdleMin",
		"http://169.254.169.254/latest/meta-data/tags/instance/CloudRigMaxSessionHours",
		"-TimeoutSec 2",
		`-match '^\d+$'`,
		"Set-Content -Path $confPath -Value $refreshedJson",
	} {
		if !strings.Contains(script, want) {
			t.Errorf("BuildWindowsWatchdogScript() missing expected snippet %q", want)
		}
	}
}

func TestBootstrapRefreshesWatchdogConfBeforeReadyExit(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("bash test runs on Unix")
	}
	script, err := BuildStartupScript(&config.Env{
		Values: map[string]string{
			"GAME_IDLE_MIN":          "10",
			"GAME_MAX_SESSION_HOURS": "3",
		},
	})
	if err != nil {
		t.Fatalf("BuildStartupScript: %v", err)
	}
	startIdx := strings.Index(script, `READY_FILE="/var/lib/cloudrig/cloudrig-ready"`)
	endIdx := strings.Index(script, "export DEBIAN_FRONTEND=noninteractive")
	if startIdx == -1 || endIdx == -1 || startIdx >= endIdx {
		t.Fatalf("failed to locate bootstrap guard section")
	}
	tmpDir := t.TempDir()
	readyFile := filepath.Join(tmpDir, "cloudrig-ready")
	confFile := filepath.Join(tmpDir, "cloudrig-watchdog.conf")
	if err := os.WriteFile(readyFile, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	section := strings.Replace(script[startIdx:endIdx], `READY_FILE="/var/lib/cloudrig/cloudrig-ready"`, `READY_FILE=`+shellSingleQuote(readyFile), 1)
	section = strings.Replace(section, "\n  mount_games_disk\n", "\n  :\n", 1)
	cmd := exec.Command("bash", "-euo", "pipefail", "-c", section+"\necho SHOULD_NOT_RUN\n")
	cmd.Env = append(os.Environ(),
		"CLOUDRIG_WATCHDOG_CONF="+confFile,
		"CLOUDRIG_IDLE_MIN=10",
		"CLOUDRIG_MAX_SESSION_HOURS=3",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("bash guard failed: %v\noutput: %s", err, out)
	}
	if strings.Contains(string(out), "SHOULD_NOT_RUN") {
		t.Fatalf("expected early exit when ready file exists, got:\n%s", out)
	}
	gotConf, err := os.ReadFile(confFile)
	if err != nil {
		t.Fatalf("expected watchdog conf to be written before ready exit: %v", err)
	}
	confStr := string(gotConf)
	if !strings.Contains(confStr, "IDLE_LIMIT='10'") || !strings.Contains(confStr, "MAX_SESSION_HOURS='3'") {
		t.Fatalf("unexpected refreshed watchdog conf:\n%s", confStr)
	}
}

func TestCreateInstancePerVMTailscaleHostnamesAndLabels(t *testing.T) {
	provision := func(t *testing.T, vmName, osMode, customImg string) (labelHost string, metadata map[string]string) {
		t.Helper()
		metadata = map[string]string{}
		c := newTestClient(func(req *http.Request) (*http.Response, error) {
			if req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, "/instances") {
				var body struct {
					Labels   map[string]string `json:"labels"`
					Metadata struct {
						Items []struct {
							Key   string `json:"key"`
							Value string `json:"value"`
						} `json:"items"`
					} `json:"metadata"`
				}
				if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
					t.Fatalf("decode create payload: %v", err)
				}
				labelHost = body.Labels[tailscaleHostnameLabelKey]
				for _, item := range body.Metadata.Items {
					metadata[item.Key] = item.Value
				}
				return jsonResponse(http.StatusOK, `{"name":"op-create","status":"DONE"}`), nil
			}
			if strings.Contains(req.URL.Path, "/acceleratorTypes/") {
				return jsonResponse(http.StatusOK, `{"name":"nvidia-tesla-t4","maximumCardsPerInstance":4}`), nil
			}
			return jsonResponse(http.StatusOK, `{"name":"op-create","status":"DONE"}`), nil
		})
		c.Zone = "us-central1-a"

		env := &config.Env{
			Values: map[string]string{
				"GCP_PROJECT":            "demo-proj",
				"GCP_ZONE":               "us-central1-a",
				"GCP_INSTANCE_NAME":      vmName,
				"GCP_MACHINE_TYPE":       "g2-standard-4",
				"GCP_DISK_GB":            "60",
				"GCP_GAMES_DISK_GB":      "0",
				"GCP_DISK_TYPE":          "pd-balanced",
				"GCP_NETWORK_TIER":       "STANDARD",
				"GCP_SPOT":               "1",
				"VM_OS_MODE":             osMode,
				"GCP_CUSTOM_IMAGE":       customImg,
				"TAILSCALE_AUTH_KEY":     "tskey-auth-test",
				"TAILSCALE_HOSTNAME":     "cloudrig-box",
				"SUNSHINE_USER":          "cloudrig",
				"SUNSHINE_PASS":          "StrongPass123!@#",
				"WIN_PASSWORD":           "StrongWin123!@#",
				"GAME_IDLE_MIN":          "15",
				"GAME_MAX_SESSION_HOURS": "6",
				"GAME_RES":               "1920x1080",
				"GAME_FPS":               "60",
			},
		}
		if err := c.CreateInstanceWithOptions(context.Background(), env, CreateOptions{}); err != nil {
			t.Fatalf("CreateInstanceWithOptions(%s, %s) failed: %v", vmName, osMode, err)
		}
		return labelHost, metadata
	}

	// Linux VMs get distinct labels and startup-script CLOUDRIG_TS_HOSTNAME values.
	l1, m1 := provision(t, "rig-one", "linux", "")
	l2, m2 := provision(t, "rig-two", "linux", "")
	if l1 != "cloudrig-box-rig-one" || l2 != "cloudrig-box-rig-two" {
		t.Fatalf("unexpected Linux labels: (%q, %q)", l1, l2)
	}
	if !strings.Contains(m1["startup-script"], "export CLOUDRIG_TS_HOSTNAME='cloudrig-box-rig-one'") {
		t.Fatalf("Linux VM1 startup-script missing derived hostname")
	}
	if !strings.Contains(m2["startup-script"], "export CLOUDRIG_TS_HOSTNAME='cloudrig-box-rig-two'") {
		t.Fatalf("Linux VM2 startup-script missing derived hostname")
	}

	// Windows reinstall VMs get distinct labels and base64-encoded hostnames in windows-startup-script-ps1.
	w1, wm1 := provision(t, "win-one", "windows", "")
	w2, wm2 := provision(t, "win-two", "windows", "")
	if w1 != "cloudrig-box-win-one" || w2 != "cloudrig-box-win-two" {
		t.Fatalf("unexpected Windows reinstall labels: (%q, %q)", w1, w2)
	}
	if !strings.Contains(wm1["windows-startup-script-ps1"], base64.StdEncoding.EncodeToString([]byte("cloudrig-box-win-one"))) {
		t.Fatalf("Windows VM1 bootstrap script missing derived hostname")
	}
	if !strings.Contains(wm2["windows-startup-script-ps1"], base64.StdEncoding.EncodeToString([]byte("cloudrig-box-win-two"))) {
		t.Fatalf("Windows VM2 bootstrap script missing derived hostname")
	}

	// Windows custom image VMs also get distinct labels and boot script hostnames.
	cw1, cwm1 := provision(t, "win-baked", "windows", "my-custom-win11")
	if cw1 != "cloudrig-box-win-baked" {
		t.Fatalf("unexpected custom image label: %q", cw1)
	}
	if !strings.Contains(cwm1["windows-startup-script-ps1"], base64.StdEncoding.EncodeToString([]byte("cloudrig-box-win-baked"))) {
		t.Fatalf("Windows custom image boot script missing derived hostname")
	}
}

func TestGetStatusTailscaleHostnameLabelAndLegacyFallback(t *testing.T) {
	t.Run("reads tailscale-hostname label", func(t *testing.T) {
		c := newTestClient(func(req *http.Request) (*http.Response, error) {
			return jsonResponse(http.StatusOK, `{
				"name": "rig-two",
				"status": "RUNNING",
				"machineType": "zones/us-central1-a/machineTypes/g2-standard-4",
				"labels": {"managed-by": "cloudrig-slint", "tailscale-hostname": "cloudrig-box-rig-two"},
				"networkInterfaces": [{"networkIP": "10.0.0.2", "accessConfigs": [{"natIP": "34.1.2.3"}]}]
			}`), nil
		})
		c.Zone = "us-central1-a"
		c.DefaultTailscaleHostname = "cloudrig-box"

		st, err := c.GetStatus(context.Background(), "rig-two")
		if err != nil {
			t.Fatalf("GetStatus failed: %v", err)
		}
		if st.TailscaleHostname != "cloudrig-box-rig-two" {
			t.Fatalf("TailscaleHostname = %q, want %q", st.TailscaleHostname, "cloudrig-box-rig-two")
		}
	})

	t.Run("falls back to DefaultTailscaleHostname when label is absent", func(t *testing.T) {
		c := newTestClient(func(req *http.Request) (*http.Response, error) {
			return jsonResponse(http.StatusOK, `{
				"name": "legacy-rig",
				"status": "RUNNING",
				"machineType": "zones/us-central1-a/machineTypes/g2-standard-4",
				"labels": {"managed-by": "cloudrig-slint"},
				"networkInterfaces": [{"networkIP": "10.0.0.3", "accessConfigs": [{"natIP": "34.1.2.4"}]}]
			}`), nil
		})
		c.Zone = "us-central1-a"
		c.DefaultTailscaleHostname = "legacy-global-ts"

		st, err := c.GetStatus(context.Background(), "legacy-rig")
		if err != nil {
			t.Fatalf("GetStatus failed: %v", err)
		}
		if st.TailscaleHostname != "legacy-global-ts" {
			t.Fatalf("TailscaleHostname = %q, want %q", st.TailscaleHostname, "legacy-global-ts")
		}
	})
}

func TestRestoreGamesDiskFromSnapshotPreflight(t *testing.T) {
	t.Run("missing snapshot fails before disk creation", func(t *testing.T) {
		var postCalled bool
		c, _ := newMockGCPClient(t, func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/projects/test-proj/global/snapshots/missing-snap":
				w.WriteHeader(http.StatusNotFound)
			case r.Method == http.MethodPost:
				postCalled = true
				w.WriteHeader(http.StatusInternalServerError)
			default:
				http.Error(w, "unexpected: "+r.Method+" "+r.URL.Path, http.StatusBadRequest)
			}
		})
		_, _, err := c.RestoreGamesDiskFromSnapshot(context.Background(), "cloudrig-box", "missing-snap", 200, "pd-balanced")
		if err == nil || !strings.Contains(err.Error(), `snapshot "missing-snap" not found`) {
			t.Fatalf("expected missing snapshot error, got %v", err)
		}
		if postCalled {
			t.Fatalf("expected no POST disks.insert when snapshot is missing")
		}
	})

	t.Run("preserves non-404 snapshot GET API error", func(t *testing.T) {
		c, _ := newMockGCPClient(t, func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "backend unavailable", http.StatusInternalServerError)
		})
		_, _, err := c.RestoreGamesDiskFromSnapshot(context.Background(), "cloudrig-box", "snap-1", 200, "pd-balanced")
		var apiErr *APIError
		if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusInternalServerError {
			t.Fatalf("expected 500 APIError, got %v", err)
		}
	})

	t.Run("rejects non-READY snapshot before disk creation", func(t *testing.T) {
		var postCalled bool
		c, _ := newMockGCPClient(t, func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/projects/test-proj/global/snapshots/snap-creating":
				writeJSON(w, http.StatusOK, map[string]any{
					"name":       "snap-creating",
					"status":     "CREATING",
					"diskSizeGb": "150",
				})
			case r.Method == http.MethodPost:
				postCalled = true
				w.WriteHeader(http.StatusInternalServerError)
			default:
				http.Error(w, "unexpected: "+r.Method+" "+r.URL.Path, http.StatusBadRequest)
			}
		})
		_, _, err := c.RestoreGamesDiskFromSnapshot(context.Background(), "cloudrig-box", "snap-creating", 200, "pd-balanced")
		if err == nil || !strings.Contains(err.Error(), "not READY") || !strings.Contains(err.Error(), "CREATING") {
			t.Fatalf("expected non-READY snapshot error, got %v", err)
		}
		if postCalled {
			t.Fatalf("expected no POST disks.insert when snapshot is not READY")
		}
	})

	t.Run("rejects requested size smaller than snapshot size", func(t *testing.T) {
		var postCalled bool
		c, _ := newMockGCPClient(t, func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/projects/test-proj/global/snapshots/snap-200":
				writeJSON(w, http.StatusOK, map[string]any{
					"name":       "snap-200",
					"status":     "READY",
					"diskSizeGb": "200",
				})
			case r.Method == http.MethodPost:
				postCalled = true
				w.WriteHeader(http.StatusInternalServerError)
			default:
				http.Error(w, "unexpected: "+r.Method+" "+r.URL.Path, http.StatusBadRequest)
			}
		})
		_, _, err := c.RestoreGamesDiskFromSnapshot(context.Background(), "cloudrig-box", "snap-200", 150, "pd-balanced")
		if err == nil || !strings.Contains(err.Error(), "smaller than snapshot") || !strings.Contains(err.Error(), "200 GB") {
			t.Fatalf("expected shrink error, got %v", err)
		}
		if postCalled {
			t.Fatalf("expected no POST disks.insert on shrink attempt")
		}
	})

	t.Run("rejects target disk collision", func(t *testing.T) {
		var postCalled bool
		c, _ := newMockGCPClient(t, func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/projects/test-proj/global/snapshots/snap-ready":
				writeJSON(w, http.StatusOK, map[string]any{
					"name":       "snap-ready",
					"status":     "READY",
					"diskSizeGb": "150",
				})
			case r.Method == http.MethodGet && r.URL.Path == "/projects/test-proj/zones/us-central1-a/disks/cloudrig-box-games":
				writeJSON(w, http.StatusOK, map[string]any{"name": "cloudrig-box-games"})
			case r.Method == http.MethodPost:
				postCalled = true
				w.WriteHeader(http.StatusInternalServerError)
			default:
				http.Error(w, "unexpected: "+r.Method+" "+r.URL.Path, http.StatusBadRequest)
			}
		})
		c.Zone = "us-central1-a"
		_, _, err := c.RestoreGamesDiskFromSnapshot(context.Background(), "cloudrig-box", "snap-ready", 200, "pd-balanced")
		if err == nil || !strings.Contains(err.Error(), "already exists") {
			t.Fatalf("expected disk collision error, got %v", err)
		}
		if postCalled {
			t.Fatalf("expected no POST disks.insert on disk collision")
		}
	})

	t.Run("preserves non-404 target disk GET error", func(t *testing.T) {
		var postCalled bool
		c, _ := newMockGCPClient(t, func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/projects/test-proj/global/snapshots/snap-ready":
				writeJSON(w, http.StatusOK, map[string]any{
					"name":       "snap-ready",
					"status":     "READY",
					"diskSizeGb": "150",
				})
			case r.Method == http.MethodGet && r.URL.Path == "/projects/test-proj/zones/us-central1-a/disks/cloudrig-box-games":
				http.Error(w, "forbidden", http.StatusForbidden)
			case r.Method == http.MethodPost:
				postCalled = true
				w.WriteHeader(http.StatusInternalServerError)
			default:
				http.Error(w, "unexpected: "+r.Method+" "+r.URL.Path, http.StatusBadRequest)
			}
		})
		c.Zone = "us-central1-a"
		_, _, err := c.RestoreGamesDiskFromSnapshot(context.Background(), "cloudrig-box", "snap-ready", 200, "pd-balanced")
		var apiErr *APIError
		if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusForbidden {
			t.Fatalf("expected 403 APIError, got %v", err)
		}
		if postCalled {
			t.Fatalf("expected no POST disks.insert when target disk GET fails with 403")
		}
	})

	t.Run("resolves effective size from snapshot when sizeGB is omitted", func(t *testing.T) {
		var (
			snapFields string
			diskFields string
			gotPayload map[string]any
		)
		c, _ := newMockGCPClient(t, func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/projects/test-proj/global/snapshots/snap-250":
				snapFields = r.URL.Query().Get("fields")
				writeJSON(w, http.StatusOK, map[string]any{
					"name":       "snap-250",
					"status":     "READY",
					"diskSizeGb": "250",
				})
			case r.Method == http.MethodGet && r.URL.Path == "/projects/test-proj/zones/us-central1-a/disks/cloudrig-box-games":
				diskFields = r.URL.Query().Get("fields")
				w.WriteHeader(http.StatusNotFound)
			case r.Method == http.MethodPost && r.URL.Path == "/projects/test-proj/zones/us-central1-a/disks":
				_ = json.NewDecoder(r.Body).Decode(&gotPayload)
				writeJSON(w, http.StatusOK, map[string]any{"name": "op-restore"})
			case r.Method == http.MethodGet && r.URL.Path == "/projects/test-proj/zones/us-central1-a/operations/op-restore":
				writeJSON(w, http.StatusOK, map[string]any{"name": "op-restore", "status": "DONE"})
			default:
				http.Error(w, "unexpected: "+r.Method+" "+r.URL.Path, http.StatusBadRequest)
			}
		})
		c.Zone = "us-central1-a"
		ref, effectiveSize, err := c.RestoreGamesDiskFromSnapshot(context.Background(), "cloudrig-box", "snap-250", 0, "pd-balanced")
		if err != nil {
			t.Fatalf("RestoreGamesDiskFromSnapshot failed: %v", err)
		}
		if ref != "zones/us-central1-a/disks/cloudrig-box-games" || effectiveSize != 250 {
			t.Fatalf("got ref=%q size=%d, want zones/us-central1-a/disks/cloudrig-box-games and 250", ref, effectiveSize)
		}
		if snapFields != fieldsSnapshot {
			t.Fatalf("snapshot GET fields = %q, want %q", snapFields, fieldsSnapshot)
		}
		if diskFields != fieldsNameOnly {
			t.Fatalf("disk GET fields = %q, want %q", diskFields, fieldsNameOnly)
		}
		if _, hasSize := gotPayload["sizeGb"]; hasSize {
			t.Fatalf("expected sizeGb omitted from payload when sizeGB=0, got %+v", gotPayload)
		}
	})
}

func TestBuildWindowsReinstallScriptGuardrailsAndPinning(t *testing.T) {
	env := &config.Env{
		Values: map[string]string{
			"TAILSCALE_AUTH_KEY": "tskey-auth-test",
			"TAILSCALE_HOSTNAME": "win-box",
			"SUNSHINE_USER":      "cloudrig",
			"SUNSHINE_PASS":      "secret123",
			"WIN_PASSWORD":       "WinPass123!",
		},
	}
	script := BuildWindowsReinstallScript(env, false, BuildWindowsBootstrapScript(env))

	if len(script) >= 16384 {
		t.Fatalf("reinstall script exceeds EC2 16384-byte limit: %d bytes", len(script))
	}
	if strings.Contains(script, "set -x") || strings.Contains(script, "set -euxo") {
		t.Fatalf("reinstall script must not enable bash xtrace")
	}
	if strings.Contains(script, "/reinstall/main/reinstall.sh") {
		t.Fatalf("reinstall.sh URL must be pinned to a commit SHA, not main")
	}
	if !strings.Contains(script, reinstallScriptURL) {
		t.Fatalf("expected pinned reinstall.sh URL %q", reinstallScriptURL)
	}
	if !strings.Contains(script, reinstallScriptSHA256) || !strings.Contains(script, "sha256sum -c -") {
		t.Fatalf("expected SHA-256 verification with sha256sum -c -")
	}
	if !strings.Contains(script, "LOCK_DIR=/run/cloudrig-reinstall.lock") || !strings.Contains(script, `if ! mkdir "$LOCK_DIR"`) {
		t.Fatalf("expected runtime lock directory under /run")
	}

	reinstallIdx := strings.Index(script, "bash /root/reinstall.sh ")
	stageIdx := strings.Index(script, "\nstage_cloudrig_windows_handoff\n")
	touchIdx := strings.Index(script, "\ntouch /root/.cloudrig-reinstall-started\n")
	syncIdx := strings.Index(script, "\nsync\n")
	rebootIdx := strings.Index(script, "\nreboot\n")
	if reinstallIdx < 0 || stageIdx < 0 || touchIdx < 0 || syncIdx < 0 || rebootIdx < 0 {
		t.Fatalf("missing expected lifecycle markers: reinstall=%d stage=%d touch=%d sync=%d reboot=%d", reinstallIdx, stageIdx, touchIdx, syncIdx, rebootIdx)
	}
	if !(reinstallIdx < stageIdx && stageIdx < touchIdx && touchIdx < syncIdx && syncIdx < rebootIdx) {
		t.Fatalf("expected sentinel touch after reinstall & handoff staging and before sync/reboot: reinstall=%d stage=%d touch=%d sync=%d reboot=%d", reinstallIdx, stageIdx, touchIdx, syncIdx, rebootIdx)
	}
	if strings.Count(script, "touch /root/.cloudrig-reinstall-started") != 1 {
		t.Fatalf("expected exactly one touch /root/.cloudrig-reinstall-started")
	}

	overrideEnv := &config.Env{
		Values: map[string]string{
			"WIN_PASSWORD":            "WinPass123!",
			"REINSTALL_SCRIPT_URL":    "https://example.com/custom-commit/reinstall.sh",
			"REINSTALL_SCRIPT_SHA256": "ABCDEF0123456789ABCDEF0123456789ABCDEF0123456789ABCDEF0123456789",
		},
	}
	overrideScript := BuildWindowsReinstallScript(overrideEnv, true, "")
	if !strings.Contains(overrideScript, "REINSTALL_URL='https://example.com/custom-commit/reinstall.sh'") {
		t.Fatalf("expected REINSTALL_SCRIPT_URL override in script")
	}
	if !strings.Contains(overrideScript, "printf '%s  /root/reinstall.sh\\n' 'abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789'") {
		t.Fatalf("expected lowercased REINSTALL_SCRIPT_SHA256 override in script")
	}
}

func TestCreateInstanceDefersGamesDiskDuringWindowsConversion(t *testing.T) {
	newCaptureServer := func(t *testing.T, existingDiskZone string) (*httptest.Server, *[]map[string]any, *[]string, *[]string) {
		t.Helper()
		var createdDisksPayloads []map[string]any
		var createdZones []string
		var ensuredDisks []string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			p := r.URL.Path
			switch {
			case r.Method == http.MethodGet && p == "/projects/test-proj/zones":
				writeJSON(w, http.StatusOK, map[string]any{
					"items": []map[string]any{
						{"name": "asia-southeast1-a"},
						{"name": "asia-southeast1-b"},
						{"name": "asia-southeast1-c"},
					},
				})
			case r.Method == http.MethodGet && p == "/projects/test-proj/aggregated/machineTypes":
				writeJSON(w, http.StatusOK, map[string]any{
					"items": map[string]any{
						"zones/asia-southeast1-a": map[string]any{"machineTypes": []map[string]any{{"name": "n1-standard-4"}}},
						"zones/asia-southeast1-b": map[string]any{"machineTypes": []map[string]any{{"name": "n1-standard-4"}}},
						"zones/asia-southeast1-c": map[string]any{"machineTypes": []map[string]any{{"name": "n1-standard-4"}}},
					},
				})
			case r.Method == http.MethodGet && p == "/projects/test-proj/aggregated/acceleratorTypes":
				writeJSON(w, http.StatusOK, map[string]any{
					"items": map[string]any{
						"zones/asia-southeast1-a": map[string]any{"acceleratorTypes": []map[string]any{{"name": "nvidia-tesla-t4", "maximumCardsPerInstance": 4}}},
						"zones/asia-southeast1-b": map[string]any{"acceleratorTypes": []map[string]any{{"name": "nvidia-tesla-t4", "maximumCardsPerInstance": 4}}},
						"zones/asia-southeast1-c": map[string]any{"acceleratorTypes": []map[string]any{{"name": "nvidia-tesla-t4", "maximumCardsPerInstance": 4}}},
					},
				})
			case r.Method == http.MethodGet && p == "/projects/test-proj/aggregated/disks":
				items := map[string]any{}
				if existingDiskZone != "" {
					items["zones/"+existingDiskZone] = map[string]any{
						"disks": []map[string]any{
							{"name": "cloudrig-box-games", "sizeGb": "100", "status": "READY"},
						},
					}
				}
				writeJSON(w, http.StatusOK, map[string]any{"items": items})
			case r.Method == http.MethodGet && strings.Contains(p, "/disks/"):
				parts := strings.Split(p, "/")
				zone, diskName := parts[4], parts[6]
				if existingDiskZone == zone && diskName == "cloudrig-box-games" {
					ensuredDisks = append(ensuredDisks, zone+"/"+diskName)
					writeJSON(w, http.StatusOK, map[string]any{"name": diskName, "sizeGb": "100", "status": "READY"})
					return
				}
				http.Error(w, "not found", http.StatusNotFound)
			case r.Method == http.MethodPost && strings.HasSuffix(p, "/disks"):
				parts := strings.Split(p, "/")
				ensuredDisks = append(ensuredDisks, parts[4]+"/created")
				writeJSON(w, http.StatusOK, map[string]any{"name": "op-disk", "status": "DONE"})
			case r.Method == http.MethodPost && strings.HasSuffix(p, "/instances"):
				parts := strings.Split(p, "/")
				createdZones = append(createdZones, parts[4])
				var body map[string]any
				_ = json.NewDecoder(r.Body).Decode(&body)
				if rawDisks, ok := body["disks"].([]any); ok {
					for _, d := range rawDisks {
						if dm, ok := d.(map[string]any); ok {
							createdDisksPayloads = append(createdDisksPayloads, dm)
						}
					}
				}
				writeJSON(w, http.StatusOK, map[string]any{"name": "op-inst", "status": "DONE"})
			case r.Method == http.MethodGet && strings.Contains(p, "/operations/"):
				writeJSON(w, http.StatusOK, map[string]any{"name": "op-done", "status": "DONE"})
			default:
				http.Error(w, "unexpected path "+p, http.StatusNotFound)
			}
		}))
		return srv, &createdDisksPayloads, &createdZones, &ensuredDisks
	}

	t.Run("windows conversion defers games disk but preserves zone affinity", func(t *testing.T) {
		srv, disksPayloads, createdZones, ensuredDisks := newCaptureServer(t, "asia-southeast1-c")
		defer srv.Close()

		env := &config.Env{Values: map[string]string{
			"VM_OS_MODE":        "windows",
			"GCP_CUSTOM_IMAGE":  "",
			"GCP_INSTANCE_NAME": "cloudrig-box",
			"GCP_MACHINE_TYPE":  "n1-standard-4",
			"GCP_GPU_TYPE":      "nvidia-tesla-t4",
			"GCP_DISK_GB":       "60",
			"GCP_GAMES_DISK_GB": "100",
			"GCP_DISK_TYPE":     "pd-balanced",
			"GCP_NETWORK_TIER":  "STANDARD",
			"GCP_SPOT":          "1",
			"WIN_PASSWORD":      "WinPass123!",
		}}
		var progress []string
		c := newFakeGCPClient(srv, "asia-southeast1", "asia-southeast1-b")
		if err := c.CreateInstanceWithOptions(context.Background(), env, CreateOptions{
			OnProgress: func(msg string) { progress = append(progress, msg) },
		}); err != nil {
			t.Fatalf("CreateInstanceWithOptions failed: %v", err)
		}
		if len(*createdZones) != 1 || (*createdZones)[0] != "asia-southeast1-c" {
			t.Fatalf("expected VM in existing games disk zone asia-southeast1-c, got %v", *createdZones)
		}
		if len(*disksPayloads) != 1 {
			t.Fatalf("expected only boot disk during Windows conversion, got %d disks: %+v", len(*disksPayloads), *disksPayloads)
		}
		if len(*ensuredDisks) != 0 {
			t.Fatalf("expected no games disk ensure/attach calls during conversion, got %v", *ensuredDisks)
		}
		joinedProgress := strings.Join(progress, "\n")
		if !strings.Contains(joinedProgress, "cloudrig-games") || !strings.Contains(joinedProgress, "cloudrig gcp disk attach") {
			t.Fatalf("expected post-create deferral notice mentioning cloudrig-games and `cloudrig gcp disk attach`, got %v", progress)
		}
	})

	t.Run("windows custom image still attaches games disk", func(t *testing.T) {
		srv, disksPayloads, _, _ := newCaptureServer(t, "asia-southeast1-c")
		defer srv.Close()

		env := &config.Env{Values: map[string]string{
			"VM_OS_MODE":        "windows",
			"GCP_CUSTOM_IMAGE":  "win11-baked",
			"GCP_INSTANCE_NAME": "cloudrig-box",
			"GCP_MACHINE_TYPE":  "n1-standard-4",
			"GCP_GPU_TYPE":      "nvidia-tesla-t4",
			"GCP_DISK_GB":       "60",
			"GCP_GAMES_DISK_GB": "100",
			"GCP_DISK_TYPE":     "pd-balanced",
			"GCP_NETWORK_TIER":  "STANDARD",
			"GCP_SPOT":          "1",
			"WIN_PASSWORD":      "WinPass123!",
		}}
		c := newFakeGCPClient(srv, "asia-southeast1", "asia-southeast1-b")
		if err := c.CreateInstanceWithOptions(context.Background(), env, CreateOptions{}); err != nil {
			t.Fatalf("CreateInstanceWithOptions failed: %v", err)
		}
		if len(*disksPayloads) != 2 {
			t.Fatalf("expected boot + cloudrig-games disks for custom image Windows VM, got %d", len(*disksPayloads))
		}
		if (*disksPayloads)[1]["deviceName"] != "cloudrig-games" {
			t.Fatalf("expected second disk deviceName=cloudrig-games, got %+v", (*disksPayloads)[1])
		}
	})

	t.Run("linux still attaches games disk", func(t *testing.T) {
		srv, disksPayloads, _, _ := newCaptureServer(t, "asia-southeast1-c")
		defer srv.Close()

		env := &config.Env{Values: map[string]string{
			"VM_OS_MODE":        "linux",
			"GCP_INSTANCE_NAME": "cloudrig-box",
			"GCP_MACHINE_TYPE":  "n1-standard-4",
			"GCP_GPU_TYPE":      "nvidia-tesla-t4",
			"GCP_DISK_GB":       "60",
			"GCP_GAMES_DISK_GB": "100",
			"GCP_DISK_TYPE":     "pd-balanced",
			"GCP_NETWORK_TIER":  "STANDARD",
			"GCP_SPOT":          "1",
		}}
		c := newFakeGCPClient(srv, "asia-southeast1", "asia-southeast1-b")
		if err := c.CreateInstanceWithOptions(context.Background(), env, CreateOptions{}); err != nil {
			t.Fatalf("CreateInstanceWithOptions failed: %v", err)
		}
		if len(*disksPayloads) != 2 || (*disksPayloads)[1]["deviceName"] != "cloudrig-games" {
			t.Fatalf("expected boot + cloudrig-games disks for Linux VM, got %+v", *disksPayloads)
		}
	})
}

func TestAttachGamesDisk(t *testing.T) {
	t.Run("attaches existing games disk via instances.attachDisk", func(t *testing.T) {
		var attachedBody map[string]any
		c, _ := newMockGCPClient(t, func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/projects/test-proj/zones/us-central1-a/instances/box":
				writeJSON(w, http.StatusOK, map[string]any{
					"disks": []map[string]any{
						{"boot": true, "source": "projects/test-proj/zones/us-central1-a/disks/box", "deviceName": "persistent-disk-0"},
					},
				})
			case r.Method == http.MethodGet && r.URL.Path == "/projects/test-proj/zones/us-central1-a/disks/box-games":
				writeJSON(w, http.StatusOK, map[string]any{"name": "box-games", "status": "READY", "sizeGb": "100"})
			case r.Method == http.MethodPost && r.URL.Path == "/projects/test-proj/zones/us-central1-a/instances/box/attachDisk":
				_ = json.NewDecoder(r.Body).Decode(&attachedBody)
				writeJSON(w, http.StatusOK, map[string]any{"name": "op-attach", "status": "DONE"})
			case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/operations/"):
				writeJSON(w, http.StatusOK, map[string]any{"name": "op-attach", "status": "DONE"})
			default:
				http.Error(w, "unexpected "+r.Method+" "+r.URL.Path, http.StatusNotFound)
			}
		})
		c.Zone = "us-central1-a"

		if err := c.AttachGamesDisk(context.Background(), "box", 100, "pd-balanced"); err != nil {
			t.Fatalf("AttachGamesDisk failed: %v", err)
		}
		if attachedBody["deviceName"] != "cloudrig-games" || attachedBody["mode"] != "READ_WRITE" || attachedBody["autoDelete"] != false {
			t.Fatalf("unexpected attachDisk payload: %+v", attachedBody)
		}
		if attachedBody["source"] != "zones/us-central1-a/disks/box-games" {
			t.Fatalf("unexpected attachDisk source: %+v", attachedBody["source"])
		}
	})

	t.Run("no-op when already attached", func(t *testing.T) {
		attachCalls := 0
		c, _ := newMockGCPClient(t, func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/projects/test-proj/zones/us-central1-a/instances/box":
				writeJSON(w, http.StatusOK, map[string]any{
					"disks": []map[string]any{
						{"boot": true, "source": "projects/test-proj/zones/us-central1-a/disks/box", "deviceName": "persistent-disk-0"},
						{"boot": false, "source": "projects/test-proj/zones/us-central1-a/disks/box-games", "deviceName": "cloudrig-games"},
					},
				})
			case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/attachDisk"):
				attachCalls++
				writeJSON(w, http.StatusOK, map[string]any{"name": "op-attach", "status": "DONE"})
			default:
				http.Error(w, "unexpected "+r.Method+" "+r.URL.Path, http.StatusNotFound)
			}
		})
		c.Zone = "us-central1-a"

		if err := c.AttachGamesDisk(context.Background(), "box", 100, "pd-balanced"); err != nil {
			t.Fatalf("AttachGamesDisk failed: %v", err)
		}
		if attachCalls != 0 {
			t.Fatalf("expected 0 attachDisk calls when already attached, got %d", attachCalls)
		}
	})
}

func TestCreateImageFromBootDiskPreStopChecks(t *testing.T) {
	type mockState struct {
		imageExists     bool
		instanceStatus  string
		disks           []map[string]any
		serialOutput    string
		stopCalls       int
		serialCalls     int
		createImageBody map[string]any
		fieldsSeen      []string
	}

	newImageClient := func(t *testing.T, st *mockState) *Client {
		t.Helper()
		c, _ := newMockGCPClient(t, func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/projects/test-proj/global/images/"):
				if r.URL.Query().Get("fields") != fieldsNameOnly {
					t.Errorf("expected fields=%q on image collision check, got %q", fieldsNameOnly, r.URL.Query().Get("fields"))
				}
				if st.imageExists {
					writeJSON(w, http.StatusOK, map[string]any{"name": shortName(r.URL.Path)})
					return
				}
				http.Error(w, "not found", http.StatusNotFound)
			case r.Method == http.MethodGet && r.URL.Path == "/projects/test-proj/zones/us-central1-a/instances/box":
				fields := r.URL.Query().Get("fields")
				st.fieldsSeen = append(st.fieldsSeen, fields)
				if fields == fieldsInstanceDisks {
					writeJSON(w, http.StatusOK, map[string]any{"disks": st.disks})
					return
				}
				writeJSON(w, http.StatusOK, map[string]any{
					"name":   "box",
					"status": st.instanceStatus,
				})
			case r.Method == http.MethodGet && r.URL.Path == "/projects/test-proj/zones/us-central1-a/instances/box/serialPort":
				st.serialCalls++
				writeJSON(w, http.StatusOK, map[string]any{"contents": st.serialOutput})
			case r.Method == http.MethodPost && r.URL.Path == "/projects/test-proj/zones/us-central1-a/instances/box/stop":
				st.stopCalls++
				writeJSON(w, http.StatusOK, map[string]any{"name": "op-stop", "status": "DONE"})
			case r.Method == http.MethodPost && r.URL.Path == "/projects/test-proj/global/images":
				_ = json.NewDecoder(r.Body).Decode(&st.createImageBody)
				writeJSON(w, http.StatusOK, map[string]any{"name": "op-img", "status": "DONE"})
			case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/operations/"):
				writeJSON(w, http.StatusOK, map[string]any{"name": "op-done", "status": "DONE"})
			default:
				http.Error(w, "unexpected "+r.Method+" "+r.URL.Path, http.StatusNotFound)
			}
		})
		c.Zone = "us-central1-a"
		return c
	}

	defaultBootDisk := []map[string]any{
		{
			"boot":       true,
			"source":     "https://www.googleapis.com/compute/v1/projects/test-proj/zones/us-central1-a/disks/custom-boot-disk-1",
			"deviceName": "persistent-disk-0",
		},
	}

	t.Run("rejects invalid image name before stopping", func(t *testing.T) {
		st := &mockState{instanceStatus: "RUNNING", disks: defaultBootDisk, serialOutput: "[cloudrig] Bootstrap complete\n"}
		c := newImageClient(t, st)
		if _, err := c.CreateImageFromBootDisk(context.Background(), "box", "INVALID_NAME!"); err == nil {
			t.Fatalf("expected error for invalid image name")
		}
		if st.stopCalls != 0 {
			t.Fatalf("expected StopInstance not to be called, got %d", st.stopCalls)
		}
	})

	t.Run("rejects existing image collision before stopping", func(t *testing.T) {
		st := &mockState{imageExists: true, instanceStatus: "RUNNING", disks: defaultBootDisk, serialOutput: "[cloudrig] Bootstrap complete\n"}
		c := newImageClient(t, st)
		if _, err := c.CreateImageFromBootDisk(context.Background(), "box", "win11-baked"); err == nil || !strings.Contains(err.Error(), "already exists") {
			t.Fatalf("expected already exists error, got %v", err)
		}
		if st.stopCalls != 0 {
			t.Fatalf("expected StopInstance not to be called on image collision, got %d", st.stopCalls)
		}
	})

	t.Run("rejects missing boot disk metadata before stopping", func(t *testing.T) {
		st := &mockState{instanceStatus: "RUNNING", disks: nil, serialOutput: "[cloudrig] Bootstrap complete\n"}
		c := newImageClient(t, st)
		if _, err := c.CreateImageFromBootDisk(context.Background(), "box", "win11-baked"); err == nil || !strings.Contains(err.Error(), "boot disk") {
			t.Fatalf("expected missing boot disk error, got %v", err)
		}
		if st.stopCalls != 0 {
			t.Fatalf("expected StopInstance not to be called when boot disk metadata is missing, got %d", st.stopCalls)
		}
	})

	t.Run("rejects empty serial output before stopping with actionable hint", func(t *testing.T) {
		st := &mockState{instanceStatus: "RUNNING", disks: defaultBootDisk, serialOutput: ""}
		c := newImageClient(t, st)
		_, err := c.CreateImageFromBootDisk(context.Background(), "box", "win11-baked")
		if err == nil || !strings.Contains(err.Error(), `C:\cloudrig-ready`) || !strings.Contains(err.Error(), "--force") {
			t.Fatalf("expected error mentioning C:\\cloudrig-ready and --force, got %v", err)
		}
		if st.stopCalls != 0 {
			t.Fatalf("expected StopInstance not to be called on empty serial output, got %d", st.stopCalls)
		}
	})

	t.Run("rejects missing completion marker before stopping", func(t *testing.T) {
		st := &mockState{instanceStatus: "RUNNING", disks: defaultBootDisk, serialOutput: "[cloudrig] Installing NVIDIA driver...\n"}
		c := newImageClient(t, st)
		_, err := c.CreateImageFromBootDisk(context.Background(), "box", "win11-baked")
		if err == nil || !strings.Contains(err.Error(), "[cloudrig] Bootstrap complete") {
			t.Fatalf("expected missing completion marker error, got %v", err)
		}
		if st.stopCalls != 0 {
			t.Fatalf("expected StopInstance not to be called, got %d", st.stopCalls)
		}
	})

	t.Run("rejects bootstrap failed after completion before stopping", func(t *testing.T) {
		st := &mockState{
			instanceStatus: "RUNNING",
			disks:          defaultBootDisk,
			serialOutput:   "[cloudrig] Bootstrap complete\n[cloudrig] Bootstrap failed: step=sunshine exit_code=1\n",
		}
		c := newImageClient(t, st)
		_, err := c.CreateImageFromBootDisk(context.Background(), "box", "win11-baked")
		if err == nil || !strings.Contains(err.Error(), "[cloudrig] Bootstrap failed") {
			t.Fatalf("expected bootstrap failed error, got %v", err)
		}
		if st.stopCalls != 0 {
			t.Fatalf("expected StopInstance not to be called, got %d", st.stopCalls)
		}
	})

	t.Run("uses actual boot disk source when bootstrap completed after earlier failure", func(t *testing.T) {
		st := &mockState{
			instanceStatus: "RUNNING",
			disks:          defaultBootDisk,
			serialOutput:   "[cloudrig] Bootstrap failed: step=nvidia\n[cloudrig] Bootstrap complete\n",
		}
		c := newImageClient(t, st)
		got, err := c.CreateImageFromBootDisk(context.Background(), "box", "win11-baked")
		if err != nil {
			t.Fatalf("CreateImageFromBootDisk failed: %v", err)
		}
		if got != "win11-baked" {
			t.Fatalf("got image name %q, want win11-baked", got)
		}
		if st.stopCalls != 1 {
			t.Fatalf("expected 1 StopInstance call, got %d", st.stopCalls)
		}
		wantSource := "https://www.googleapis.com/compute/v1/projects/test-proj/zones/us-central1-a/disks/custom-boot-disk-1"
		if st.createImageBody["sourceDisk"] != wantSource {
			t.Fatalf("sourceDisk = %v, want %q", st.createImageBody["sourceDisk"], wantSource)
		}
	})

	t.Run("force bypasses serial check but enforces validation collision and boot disk lookup", func(t *testing.T) {
		st := &mockState{instanceStatus: "RUNNING", disks: defaultBootDisk, serialOutput: ""}
		c := newImageClient(t, st)
		got, err := c.CreateImageFromBootDiskWithOptions(context.Background(), "box", "win11-forced", CreateImageOptions{Force: true})
		if err != nil {
			t.Fatalf("CreateImageFromBootDiskWithOptions(Force: true) failed: %v", err)
		}
		if got != "win11-forced" {
			t.Fatalf("got %q, want win11-forced", got)
		}
		if st.serialCalls != 0 {
			t.Fatalf("expected 0 serialPort calls when Force is true, got %d", st.serialCalls)
		}
		if st.stopCalls != 1 {
			t.Fatalf("expected 1 StopInstance call, got %d", st.stopCalls)
		}

		// Force still rejects collisions without stopping.
		stCollision := &mockState{imageExists: true, instanceStatus: "RUNNING", disks: defaultBootDisk}
		cCollision := newImageClient(t, stCollision)
		if _, err := cCollision.CreateImageFromBootDiskWithOptions(context.Background(), "box", "win11-forced", CreateImageOptions{Force: true}); err == nil {
			t.Fatalf("expected Force: true to still reject image name collision")
		}
		if stCollision.stopCalls != 0 {
			t.Fatalf("expected 0 StopInstance calls on collision even with Force: true")
		}
	})
}

func TestAggregatedLookupPaginationAndDisambiguation(t *testing.T) {
	ctx := context.Background()

	t.Run("match on second nextPageToken page resolves GetStatus and ResizeDisk without zonal GET", func(t *testing.T) {
		var instPages, diskPages, zonalGETs int
		c, _ := newMockGCPClient(t, func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/projects/test-proj/aggregated/instances":
				instPages++
				if r.URL.Query().Get("filter") != `name="rig-page2"` {
					t.Errorf("unexpected instance filter: %q", r.URL.Query().Get("filter"))
				}
				switch r.URL.Query().Get("pageToken") {
				case "":
					// Page 1 has a regions/ scope and a non-matching name (defensive check) plus nextPageToken.
					writeJSON(w, http.StatusOK, map[string]any{
						"items": map[string]any{
							"regions/us-central1": map[string]any{
								"instances": []map[string]any{{"name": "rig-page2", "status": "RUNNING"}},
							},
							"zones/us-central1-a": map[string]any{
								"instances": []map[string]any{{"name": "rig-page2-other", "status": "RUNNING"}},
							},
						},
						"nextPageToken": "inst-p2",
					})
				case "inst-p2":
					writeJSON(w, http.StatusOK, map[string]any{
						"items": map[string]any{
							"zones/asia-southeast1-b": map[string]any{
								"instances": []map[string]any{{
									"name":        "rig-page2",
									"status":      "RUNNING",
									"machineType": "zones/asia-southeast1-b/machineTypes/g2-standard-4",
								}},
							},
						},
					})
				default:
					http.Error(w, "unexpected token", http.StatusBadRequest)
				}
			case r.Method == http.MethodGet && r.URL.Path == "/projects/test-proj/aggregated/disks":
				diskPages++
				if r.URL.Query().Get("filter") != `name="rig-page2-games"` {
					t.Errorf("unexpected disk filter: %q", r.URL.Query().Get("filter"))
				}
				switch r.URL.Query().Get("pageToken") {
				case "":
					writeJSON(w, http.StatusOK, map[string]any{
						"items": map[string]any{
							"regions/asia-southeast1": map[string]any{
								"disks": []map[string]any{{"name": "rig-page2-games", "sizeGb": "500"}},
							},
							"zones/us-central1-a": map[string]any{
								"disks": []map[string]any{{"name": "rig-page2-games-other", "sizeGb": "500"}},
							},
						},
						"nextPageToken": "disk-p2",
					})
				case "disk-p2":
					writeJSON(w, http.StatusOK, map[string]any{
						"items": map[string]any{
							"zones/asia-southeast1-c": map[string]any{
								"disks": []map[string]any{{"name": "rig-page2-games", "sizeGb": "150", "status": "READY"}},
							},
						},
					})
				default:
					http.Error(w, "unexpected token", http.StatusBadRequest)
				}
			case r.Method == http.MethodGet && (strings.Contains(r.URL.Path, "/instances/") || strings.Contains(r.URL.Path, "/disks/")):
				zonalGETs++
				http.Error(w, "unexpected zonal GET", http.StatusInternalServerError)
			case r.Method == http.MethodPost && r.URL.Path == "/projects/test-proj/zones/asia-southeast1-c/disks/rig-page2-games/resize":
				writeJSON(w, http.StatusOK, map[string]any{"name": "op-resize"})
			case r.Method == http.MethodGet && r.URL.Path == "/projects/test-proj/zones/asia-southeast1-c/operations/op-resize":
				writeJSON(w, http.StatusOK, map[string]any{"name": "op-resize", "status": "DONE"})
			default:
				http.Error(w, "unexpected: "+r.Method+" "+r.URL.Path, http.StatusNotFound)
			}
		})

		c.Zone = ""
		c.Region = ""
		st, err := c.GetStatus(ctx, "rig-page2")
		if err != nil {
			t.Fatalf("GetStatus page2: %v", err)
		}
		if !st.Exists || st.Zone != "asia-southeast1-b" || st.MachineType != "g2-standard-4" || c.Zone != "asia-southeast1-b" {
			t.Fatalf("unexpected GetStatus page2 result: st=%+v c.Zone=%q", st, c.Zone)
		}
		if instPages != 2 || zonalGETs != 0 {
			t.Fatalf("expected 2 instance pages and 0 zonal GETs, got pages=%d zonal=%d", instPages, zonalGETs)
		}

		c.Zone = ""
		if err := c.ResizeDisk(ctx, "rig-page2-games", 250); err != nil {
			t.Fatalf("ResizeDisk page2: %v", err)
		}
		if c.Zone != "asia-southeast1-c" || diskPages != 2 || zonalGETs != 0 {
			t.Fatalf("ResizeDisk page2: zone=%q diskPages=%d zonalGETs=%d", c.Zone, diskPages, zonalGETs)
		}
	})

	t.Run("duplicate matches across pages respect regional preference and return ambiguity error", func(t *testing.T) {
		c, _ := newMockGCPClient(t, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/projects/test-proj/aggregated/instances" {
				http.Error(w, "unexpected: "+r.URL.Path, http.StatusNotFound)
				return
			}
			switch r.URL.Query().Get("pageToken") {
			case "":
				writeJSON(w, http.StatusOK, map[string]any{
					"items": map[string]any{
						"zones/us-central1-a": map[string]any{
							"instances": []map[string]any{{"name": "dup-paged", "status": "TERMINATED"}},
						},
					},
					"nextPageToken": "p2",
				})
			case "p2":
				writeJSON(w, http.StatusOK, map[string]any{
					"items": map[string]any{
						"zones/asia-southeast1-b": map[string]any{
							"instances": []map[string]any{{"name": "dup-paged", "status": "RUNNING"}},
						},
					},
				})
			default:
				http.Error(w, "unexpected token", http.StatusBadRequest)
			}
		})

		// Regional preference selects page 2 match and reuses its RUNNING status.
		c.Zone = ""
		c.Region = "asia-southeast1"
		st, err := c.GetStatus(ctx, "dup-paged")
		if err != nil {
			t.Fatalf("GetStatus regional preference across pages: %v", err)
		}
		if !st.Exists || st.Zone != "asia-southeast1-b" || st.Status != "RUNNING" || c.Zone != "asia-southeast1-b" {
			t.Fatalf("expected asia-southeast1-b RUNNING, got st=%+v c.Zone=%q", st, c.Zone)
		}

		// Without region, duplicate across pages returns ambiguity error listing both zones.
		c.Zone = ""
		c.Region = ""
		if _, err := c.GetStatus(ctx, "dup-paged"); err == nil {
			t.Fatalf("expected ambiguity error across pages")
		} else if !strings.Contains(err.Error(), "asia-southeast1-b") || !strings.Contains(err.Error(), "us-central1-a") {
			t.Fatalf("ambiguity error missing both zones: %v", err)
		}
	})

	t.Run("pagination loop is bounded on repeating or endless nextPageToken", func(t *testing.T) {
		var endlessCalls int
		c, _ := newMockGCPClient(t, func(w http.ResponseWriter, r *http.Request) {
			endlessCalls++
			writeJSON(w, http.StatusOK, map[string]any{
				"items":         map[string]any{},
				"nextPageToken": fmt.Sprintf("tok-%d", endlessCalls),
			})
		})
		c.Zone = ""
		st, err := c.GetStatus(ctx, "never-found")
		if err != nil {
			t.Fatalf("GetStatus endless pagination error: %v", err)
		}
		if st.Exists || st.Status != "NOT_FOUND" {
			t.Fatalf("expected NOT_FOUND, got %+v", st)
		}
		if endlessCalls != maxAggregatedLookupPages {
			t.Fatalf("expected pagination capped at %d pages, got %d", maxAggregatedLookupPages, endlessCalls)
		}

		var repeatCalls int
		c2, _ := newMockGCPClient(t, func(w http.ResponseWriter, r *http.Request) {
			repeatCalls++
			writeJSON(w, http.StatusOK, map[string]any{
				"items":         map[string]any{},
				"nextPageToken": "same-token",
			})
		})
		c2.Zone = ""
		if _, err := c2.GetStatus(ctx, "never-found"); err != nil {
			t.Fatalf("GetStatus repeating token error: %v", err)
		}
		if repeatCalls != 2 {
			t.Fatalf("expected repeating token to stop after 2 requests, got %d", repeatCalls)
		}
	})
}

func assertWindowsDiskSetupScript(t *testing.T, name, script string) {
	t.Helper()
	required := []string{
		`Get-Disk | Where-Object { $_.Number -gt 0 }`,
		`Set-Disk -Number $_.Number -IsOffline $false`,
		`Set-Disk -Number $_.Number -IsReadOnly $false`,
		`Update-HostStorageCache`,
		`[System.IO.FileStream]::new("\\.\PhysicalDrive$diskNum"`,
		`New-Object byte[] 2048`,
		`$buf[0x438] -eq 0x53 -and $buf[0x439] -eq 0xEF`,
		`C:\cloudrig-disk.log`,
		`Resize-Partition -DiskNumber $diskNum -PartitionNumber $part.PartitionNumber -Size $max -ErrorAction Stop`,
	}
	for _, want := range required {
		if !strings.Contains(script, want) {
			t.Errorf("%s missing expected disk setup snippet %q", name, want)
		}
	}
	if strings.Contains(script, "Resize-Partition") && strings.Contains(script, "-Size $max -ErrorAction SilentlyContinue") {
		t.Errorf("%s must not swallow Resize-Partition errors with -ErrorAction SilentlyContinue", name)
	}

	ext4Idx := strings.Index(script, `$buf[0x438] -eq 0x53 -and $buf[0x439] -eq 0xEF`)
	initIdx := strings.Index(script, `Initialize-Disk`)
	if ext4Idx == -1 || initIdx == -1 || ext4Idx >= initIdx {
		t.Errorf("%s must check ext4 magic bytes (idx %d) before Initialize-Disk (idx %d)", name, ext4Idx, initIdx)
	}
	cacheIdx := strings.Index(script, `Update-HostStorageCache`)
	sizeIdx := strings.Index(script, `Get-PartitionSupportedSize`)
	if cacheIdx == -1 || sizeIdx == -1 || cacheIdx >= sizeIdx {
		t.Errorf("%s must call Update-HostStorageCache (idx %d) before Get-PartitionSupportedSize (idx %d)", name, cacheIdx, sizeIdx)
	}
}

func TestBuildWindowsBootScriptDiskSetup(t *testing.T) {
	env := &config.Env{
		Values: map[string]string{
			"TAILSCALE_AUTH_KEY": "tskey-auth-test",
			"TAILSCALE_HOSTNAME": "cloudrig-win",
		},
	}
	script := BuildWindowsBootScript(env)
	assertWindowsDiskSetupScript(t, "BuildWindowsBootScript", script)
}

func TestBuildWindowsBootstrapScriptDiskSetup(t *testing.T) {
	env := &config.Env{
		Values: map[string]string{
			"TAILSCALE_AUTH_KEY": "tskey-auth-test",
			"TAILSCALE_HOSTNAME": "cloudrig-win",
			"SUNSHINE_USER":      "cloudrig",
			"SUNSHINE_PASS":      "StrongPass123!",
		},
	}
	script := BuildWindowsBootstrapScript(env)
	assertWindowsDiskSetupScript(t, "BuildWindowsBootstrapScript", script)
	if !strings.Contains(script, `resize failed: $($_.Exception.Message)`) {
		t.Errorf("BuildWindowsBootstrapScript must log Resize-Partition failures with error message to C:\\cloudrig-disk.log")
	}
}

func TestCreateInstanceWindowsCustomImageDiskWiring(t *testing.T) {
	var (
		diskCreatePayload     map[string]any
		instanceCreatePayload map[string]any
	)
	c := newTestClient(func(req *http.Request) (*http.Response, error) {
		switch {
		case req.Method == http.MethodGet && strings.Contains(req.URL.Path, "/aggregated/disks"):
			return jsonResponse(http.StatusOK, `{"items":{}}`), nil
		case req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/zones"):
			return jsonResponse(http.StatusOK, `{"items":[{"name":"us-central1-a","status":"UP"}]}`), nil
		case req.Method == http.MethodGet && strings.Contains(req.URL.Path, "/aggregated/machineTypes"):
			return jsonResponse(http.StatusOK, `{"items":{"zones/us-central1-a":{"machineTypes":[{"name":"g2-standard-4"}]}}}`), nil
		case req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/disks/win-rig-games"):
			return jsonResponse(http.StatusNotFound, `{"error":{"code":404,"message":"not found"}}`), nil
		case req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, "/zones/us-central1-a/disks"):
			if err := json.NewDecoder(req.Body).Decode(&diskCreatePayload); err != nil {
				t.Errorf("decode disk create payload: %v", err)
			}
			return jsonResponse(http.StatusOK, `{"name":"op-disk","status":"DONE"}`), nil
		case req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, "/zones/us-central1-a/instances"):
			if err := json.NewDecoder(req.Body).Decode(&instanceCreatePayload); err != nil {
				t.Errorf("decode instance create payload: %v", err)
			}
			return jsonResponse(http.StatusOK, `{"name":"op-inst","status":"DONE"}`), nil
		case req.Method == http.MethodGet && strings.Contains(req.URL.Path, "/operations/"):
			return jsonResponse(http.StatusOK, `{"name":"op","status":"DONE"}`), nil
		default:
			return jsonResponse(http.StatusNotFound, `{"error":{"code":404,"message":"unexpected `+req.Method+` `+req.URL.Path+`"}}`), nil
		}
	})

	env := &config.Env{
		Values: map[string]string{
			"VM_OS_MODE":         "windows",
			"GCP_CUSTOM_IMAGE":   "my-win11-baked",
			"GCP_INSTANCE_NAME":  "win-rig",
			"GCP_MACHINE_TYPE":   "g2-standard-4",
			"GCP_GPU_TYPE":       "nvidia-l4",
			"GCP_DISK_GB":        "60",
			"GCP_GAMES_DISK_GB":  "150",
			"GCP_DISK_TYPE":      "pd-balanced",
			"GCP_NETWORK_TIER":   "STANDARD",
			"GCP_SPOT":           "1",
			"TAILSCALE_AUTH_KEY": "tskey-auth-win",
			"TAILSCALE_HOSTNAME": "win-rig",
			"SUNSHINE_PASS":      "StrongPass123!",
			"WIN_PASSWORD":       "StrongWinPass123!",
		},
	}

	if err := c.CreateInstance(context.Background(), env); err != nil {
		t.Fatalf("CreateInstance failed: %v", err)
	}

	if diskCreatePayload == nil {
		t.Fatalf("expected games disk creation request")
	}
	labels, ok := diskCreatePayload["labels"].(map[string]any)
	if !ok {
		t.Fatalf("expected labels object on created disk, got %T %#v", diskCreatePayload["labels"], diskCreatePayload["labels"])
	}
	if labels["os-mode"] != "windows" {
		t.Fatalf("created games disk labels[os-mode] = %v, want %q", labels["os-mode"], "windows")
	}

	if instanceCreatePayload == nil {
		t.Fatalf("expected instance creation request")
	}
	meta, _ := instanceCreatePayload["metadata"].(map[string]any)
	items, _ := meta["items"].([]any)
	wantBoot := BuildWindowsBootScript(env)
	var gotWinScript string
	for _, raw := range items {
		it, _ := raw.(map[string]any)
		if it["key"] == "windows-startup-script-ps1" {
			gotWinScript, _ = it["value"].(string)
		}
	}
	if gotWinScript != wantBoot {
		t.Fatalf("windows-startup-script-ps1 metadata did not match BuildWindowsBootScript")
	}
	assertWindowsDiskSetupScript(t, "CreateInstance(custom Windows image)", gotWinScript)
}

func TestBuildWindowsBootstrapScriptReadyGuardAndSunshinePreservation(t *testing.T) {
	env := &config.Env{
		Values: map[string]string{
			"TAILSCALE_AUTH_KEY": "tskey-auth-single-use",
			"TAILSCALE_HOSTNAME": "cloudrig-win",
			"SUNSHINE_USER":      "cloudrig",
			"SUNSHINE_PASS":      "Str0ng!Pass#123456",
		},
	}

	script := BuildWindowsBootstrapScript(env)

	readyGuard := strings.Join([]string{
		"if (Test-Path 'C:\\cloudrig-ready') {",
		"  Start-Service -Name 'Tailscale' -ErrorAction SilentlyContinue",
		"  Start-Service -Name 'SunshineService' -ErrorAction SilentlyContinue",
		"  return",
		"}",
	}, "\n")
	guardIdx := strings.Index(script, readyGuard)
	if guardIdx < 0 {
		t.Fatalf("expected early C:\\cloudrig-ready return guard in BuildWindowsBootstrapScript")
	}
	transcriptIdx := strings.Index(script, "Start-Transcript -Path 'C:\\cloudrig-bootstrap.log'")
	tryIdx := strings.Index(script, "\ntry {\n")
	tsUpIdx := strings.Index(script, "tailscale.exe' up")
	if transcriptIdx < 0 || tryIdx < 0 || tsUpIdx < 0 {
		t.Fatalf("expected Start-Transcript (%d), try (%d), and tailscale.exe up (%d) in bootstrap script", transcriptIdx, tryIdx, tsUpIdx)
	}
	if guardIdx >= transcriptIdx || guardIdx >= tryIdx || guardIdx >= tsUpIdx {
		t.Fatalf("expected C:\\cloudrig-ready guard (idx %d) before Start-Transcript (%d), try (%d), and tailscale.exe up (%d)",
			guardIdx, transcriptIdx, tryIdx, tsUpIdx)
	}

	// Ensure sunshine.conf is only written when not already present.
	wantSunGuard := "  if (-not (Test-Path (Join-Path $sunConfDir 'sunshine.conf'))) {\n    Set-Content -Path (Join-Path $sunConfDir 'sunshine.conf')"
	if !strings.Contains(script, wantSunGuard) {
		t.Fatalf("expected sunshine.conf Set-Content to be guarded by Test-Path check")
	}
}

func TestBuildWindowsBootstrapScriptOneTimeDriverRebootOrdering(t *testing.T) {
	env := &config.Env{
		Values: map[string]string{
			"TAILSCALE_AUTH_KEY": "tskey-auth-single-use",
			"TAILSCALE_HOSTNAME": "cloudrig-win",
			"SUNSHINE_USER":      "cloudrig",
			"SUNSHINE_PASS":      "Str0ng!Pass#123456",
		},
	}

	script := BuildWindowsBootstrapScript(env)

	// Verify $script:NeedsReboot tracking on exit code 3010, NVIDIA GRID, and Virtual Display Driver.
	for _, want := range []string{
		"$script:NeedsReboot = $false",
		"  if ($code -eq 3010) {\n    $script:NeedsReboot = $true\n  }",
		"Invoke-CloudRigInstaller -Step 'nvidia-driver' -FilePath $nvExe -ArgumentList '-s -noreboot'\n    $script:NeedsReboot = $true",
		"Invoke-CloudRigInstaller -Step 'virtual-display-driver' -FilePath $vddExe -ArgumentList '/VERYSILENT /NORESTART'\n    $script:NeedsReboot = $true",
		"$rebootMarker = Join-Path $crDir 'driver-reboot-done'",
		"if ($script:NeedsReboot -and -not (Test-Path $rebootMarker)) {",
		"Set-Content -Path $rebootMarker -Value (Get-Date -Format o) -Encoding UTF8",
		"Restart-Computer -Force\n    return",
	} {
		if !strings.Contains(script, want) {
			t.Fatalf("BuildWindowsBootstrapScript missing driver reboot snippet %q", want)
		}
	}

	// Verify ordering: CloudRigBoot registration -> driver-reboot-done + Restart-Computer -> Tailscale auth -> Sunshine -> C:\cloudrig-ready.
	bootTaskIdx := strings.Index(script, "schtasks /Create /TN 'CloudRigBoot'")
	rebootMarkerIdx := strings.Index(script, "Set-Content -Path $rebootMarker")
	restartIdx := strings.Index(script, "Restart-Computer -Force")
	tailscaleAuthIdx := strings.Index(script, "$script:CurrentStep = 'tailscale-auth'")
	sunshineSetupIdx := strings.Index(script, "$script:CurrentStep = 'sunshine-config'")
	readyWriteIdx := strings.Index(script, "Set-Content -Path 'C:\\cloudrig-ready'")

	if bootTaskIdx < 0 || rebootMarkerIdx < 0 || restartIdx < 0 || tailscaleAuthIdx < 0 || sunshineSetupIdx < 0 || readyWriteIdx < 0 {
		t.Fatalf("missing expected lifecycle stages: bootTask=%d rebootMarker=%d restart=%d tailscaleAuth=%d sunshineSetup=%d ready=%d",
			bootTaskIdx, rebootMarkerIdx, restartIdx, tailscaleAuthIdx, sunshineSetupIdx, readyWriteIdx)
	}
	if !(bootTaskIdx < rebootMarkerIdx && rebootMarkerIdx < restartIdx && restartIdx < tailscaleAuthIdx && tailscaleAuthIdx < sunshineSetupIdx && sunshineSetupIdx < readyWriteIdx) {
		t.Fatalf("unexpected stage ordering: bootTask=%d rebootMarker=%d restart=%d tailscaleAuth=%d sunshineSetup=%d ready=%d",
			bootTaskIdx, rebootMarkerIdx, restartIdx, tailscaleAuthIdx, sunshineSetupIdx, readyWriteIdx)
	}

	// Keep full reinstall script under EC2 16384-byte user-data limit.
	reinstall := BuildWindowsReinstallScript(env, false, script)
	if len(reinstall) > 16384 {
		t.Fatalf("BuildWindowsReinstallScript size %d exceeds 16384-byte EC2 user-data limit", len(reinstall))
	}
}

func TestBuildWindowsBootTaskScriptReadyAwareAndAWSResume(t *testing.T) {
	bootTask := BuildWindowsBootTaskScript()

	for _, want := range []string{
		"$isReady = Test-Path 'C:\\cloudrig-ready'",
		"if ($isReady -and ($meta -like '*Invoke-CloudRigInstaller*'))",
		"if ($isReady -and ($Matches[1] -like '*Invoke-CloudRigInstaller*'))",
		"if (-not $ranMeta -and -not $isReady -and (Test-Path 'C:\\ProgramData\\CloudRig\\bootstrap.ps1'))",
		"& 'C:\\ProgramData\\CloudRig\\bootstrap.ps1'",
		"Start-Service -Name 'Tailscale' -ErrorAction SilentlyContinue",
		"Start-Service -Name 'SunshineService' -ErrorAction SilentlyContinue",
	} {
		if !strings.Contains(bootTask, want) {
			t.Fatalf("BuildWindowsBootTaskScript missing %q:\n%s", want, bootTask)
		}
	}

	// Verify the discriminator holds: full bootstrap contains Invoke-CloudRigInstaller,
	// while custom-image BuildWindowsBootScript does not (so custom images still run on every boot).
	env := &config.Env{
		Values: map[string]string{
			"TAILSCALE_AUTH_KEY":     "tskey-auth-test",
			"TAILSCALE_HOSTNAME":     "cloudrig-custom",
			"GAME_IDLE_MIN":          "20",
			"GAME_MAX_SESSION_HOURS": "6",
		},
	}
	fullBootstrap := BuildWindowsBootstrapScript(env)
	customBoot := BuildWindowsBootScript(env)
	if !strings.Contains(fullBootstrap, "Invoke-CloudRigInstaller") {
		t.Fatalf("expected BuildWindowsBootstrapScript to contain Invoke-CloudRigInstaller marker")
	}
	if strings.Contains(customBoot, "Invoke-CloudRigInstaller") {
		t.Fatalf("custom-image BuildWindowsBootScript must not contain Invoke-CloudRigInstaller marker")
	}
	if !strings.Contains(customBoot, "watchdog.json") {
		t.Fatalf("expected custom-image BuildWindowsBootScript to refresh watchdog.json")
	}
}

func TestCreateInstancePerRegionScheduleAutoZoneAndCaching(t *testing.T) {
	type insertRecord struct {
		zone             string
		resourcePolicies []string
	}

	newRegionalScheduleServer := func(t *testing.T, zones []string, stockoutZones map[string]bool, failPolicyRegions map[string]bool) (*httptest.Server, *sync.Mutex, *[]string, *[]insertRecord) {
		t.Helper()
		var (
			mu            sync.Mutex
			policyCreates []string
			inserts       []insertRecord
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			p := r.URL.Path
			mu.Lock()
			defer mu.Unlock()

			switch {
			case r.Method == http.MethodGet && p == "/projects/test-proj/zones":
				items := make([]map[string]string, 0, len(zones))
				for _, z := range zones {
					items = append(items, map[string]string{"name": z, "status": "UP"})
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"items": items})
				return
			case r.Method == http.MethodGet && p == "/projects/test-proj/aggregated/machineTypes":
				items := map[string]any{}
				for _, z := range zones {
					items["zones/"+z] = map[string]any{
						"machineTypes": []map[string]any{{"name": "n1-standard-4"}},
					}
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"items": items})
				return
			case r.Method == http.MethodGet && p == "/projects/test-proj/aggregated/acceleratorTypes":
				items := map[string]any{}
				for _, z := range zones {
					items["zones/"+z] = map[string]any{
						"acceleratorTypes": []map[string]any{{"name": "nvidia-tesla-t4", "maximumCardsPerInstance": 4}},
					}
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"items": items})
				return
			case strings.Contains(p, "/resourcePolicies"):
				parts := strings.Split(p, "/")
				region := parts[4]
				if failPolicyRegions[region] {
					w.WriteHeader(http.StatusForbidden)
					_ = json.NewEncoder(w).Encode(map[string]any{
						"error": map[string]any{"code": 403, "message": "permission denied"},
					})
					return
				}
				if r.Method == http.MethodGet {
					w.WriteHeader(http.StatusNotFound)
					return
				}
				if r.Method == http.MethodPost {
					policyCreates = append(policyCreates, region)
					_ = json.NewEncoder(w).Encode(map[string]any{"name": "op-policy-" + region, "status": "DONE"})
					return
				}
			case r.Method == http.MethodPost && strings.HasSuffix(p, "/instances"):
				parts := strings.Split(p, "/")
				zone := parts[4]
				var body map[string]any
				_ = json.NewDecoder(r.Body).Decode(&body)
				var policies []string
				if raw, ok := body["resourcePolicies"].([]any); ok {
					for _, item := range raw {
						if s, ok := item.(string); ok {
							policies = append(policies, s)
						}
					}
				}
				inserts = append(inserts, insertRecord{zone: zone, resourcePolicies: policies})
				if stockoutZones[zone] {
					_ = json.NewEncoder(w).Encode(map[string]any{"name": "op-stockout-" + zone, "status": "RUNNING"})
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"name": "op-ok-" + zone, "status": "DONE"})
				return
			case r.Method == http.MethodGet && strings.Contains(p, "/operations/"):
				opName := p[strings.LastIndex(p, "/")+1:]
				if strings.HasPrefix(opName, "op-stockout-") {
					_ = json.NewEncoder(w).Encode(map[string]any{
						"name":   opName,
						"status": "DONE",
						"error": map[string]any{
							"errors": []map[string]string{{
								"code":    "ZONE_RESOURCE_POOL_EXHAUSTED",
								"message": "zone out of capacity",
							}},
						},
					})
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"name": opName, "status": "DONE"})
				return
			}
			w.WriteHeader(http.StatusNotFound)
		}))
		t.Cleanup(srv.Close)
		return srv, &mu, &policyCreates, &inserts
	}

	t.Run("default empty region and zone creates policy in candidate region and persists both", func(t *testing.T) {
		srv, mu, policyCreates, inserts := newRegionalScheduleServer(
			t,
			[]string{"asia-southeast1-a", "us-central1-a"},
			nil,
			nil,
		)
		envPath := filepath.Join(t.TempDir(), ".env")
		env := &config.Env{
			Path: envPath,
			Values: map[string]string{
				"GCP_PROJECT":         "test-proj",
				"GCP_REGION":          "",
				"GCP_ZONE":            "",
				"GCP_INSTANCE_NAME":   "cloudrig-box",
				"GCP_MACHINE_TYPE":    "n1-standard-4",
				"GCP_GPU_TYPE":        "nvidia-tesla-t4",
				"GCP_DISK_GB":         "60",
				"GCP_GAMES_DISK_GB":   "0",
				"GCP_DISK_TYPE":       "pd-balanced",
				"GCP_NETWORK_TIER":    "STANDARD",
				"GCP_SPOT":            "1",
				"GCP_DAILY_STOP_CRON": "0 4 * * *",
				"GCP_TIMEZONE":        "Asia/Kuala_Lumpur",
			},
		}

		c := newFakeGCPClient(srv, "", "")
		if err := c.CreateInstanceWithOptions(context.Background(), env, CreateOptions{}); err != nil {
			t.Fatalf("CreateInstanceWithOptions failed: %v", err)
		}

		if c.Zone != "asia-southeast1-a" || c.Region != "asia-southeast1" {
			t.Fatalf("got zone=%q region=%q, want asia-southeast1-a / asia-southeast1", c.Zone, c.Region)
		}

		mu.Lock()
		defer mu.Unlock()
		if len(*policyCreates) != 1 || (*policyCreates)[0] != "asia-southeast1" {
			t.Fatalf("policyCreates = %v, want [asia-southeast1]", *policyCreates)
		}
		wantRef := "projects/test-proj/regions/asia-southeast1/resourcePolicies/cloudrig-box-daily-stop"
		if len(*inserts) != 1 || len((*inserts)[0].resourcePolicies) != 1 || (*inserts)[0].resourcePolicies[0] != wantRef {
			t.Fatalf("unexpected inserts: %+v", *inserts)
		}

		reloaded := config.Load(envPath)
		if reloaded.Get("GCP_ZONE") != "asia-southeast1-a" || reloaded.Get("GCP_REGION") != "asia-southeast1" {
			t.Fatalf("expected persisted GCP_ZONE=asia-southeast1-a and GCP_REGION=asia-southeast1, got zone=%q region=%q",
				reloaded.Get("GCP_ZONE"), reloaded.Get("GCP_REGION"))
		}
	})

	t.Run("same-region retry reuses cached policy and cross-region retry creates regional policy", func(t *testing.T) {
		srv, mu, policyCreates, inserts := newRegionalScheduleServer(
			t,
			[]string{"asia-southeast1-a", "asia-southeast1-b", "us-central1-a"},
			map[string]bool{
				"asia-southeast1-a": true,
				"asia-southeast1-b": true,
			},
			nil,
		)
		env := &config.Env{
			Values: map[string]string{
				"GCP_PROJECT":         "test-proj",
				"GCP_REGION":          "",
				"GCP_ZONE":            "",
				"GCP_INSTANCE_NAME":   "cloudrig-box",
				"GCP_MACHINE_TYPE":    "n1-standard-4",
				"GCP_GPU_TYPE":        "nvidia-tesla-t4",
				"GCP_DISK_GB":         "60",
				"GCP_GAMES_DISK_GB":   "0",
				"GCP_DISK_TYPE":       "pd-balanced",
				"GCP_NETWORK_TIER":    "STANDARD",
				"GCP_SPOT":            "1",
				"GCP_DAILY_STOP_CRON": "0 4 * * *",
				"GCP_TIMEZONE":        "",
			},
		}

		c := newFakeGCPClient(srv, "", "")
		if err := c.CreateInstanceWithOptions(context.Background(), env, CreateOptions{}); err != nil {
			t.Fatalf("CreateInstanceWithOptions failed: %v", err)
		}
		if c.Zone != "us-central1-a" || c.Region != "us-central1" {
			t.Fatalf("got zone=%q region=%q, want us-central1-a / us-central1", c.Zone, c.Region)
		}

		mu.Lock()
		defer mu.Unlock()
		// asia-southeast1-a and asia-southeast1-b share one policy create; us-central1-a creates a second.
		if len(*policyCreates) != 2 || (*policyCreates)[0] != "asia-southeast1" || (*policyCreates)[1] != "us-central1" {
			t.Fatalf("policyCreates = %v, want [asia-southeast1 us-central1]", *policyCreates)
		}
		if len(*inserts) != 3 {
			t.Fatalf("expected 3 insert attempts, got %d", len(*inserts))
		}
		asiaRef := "projects/test-proj/regions/asia-southeast1/resourcePolicies/cloudrig-box-daily-stop"
		usRef := "projects/test-proj/regions/us-central1/resourcePolicies/cloudrig-box-daily-stop"
		if (*inserts)[0].resourcePolicies[0] != asiaRef || (*inserts)[1].resourcePolicies[0] != asiaRef || (*inserts)[2].resourcePolicies[0] != usRef {
			t.Fatalf("unexpected attached policies across retries: %+v", *inserts)
		}
	})

	t.Run("error and cancellation restore both origZone and origRegion", func(t *testing.T) {
		srv, _, _, _ := newRegionalScheduleServer(
			t,
			[]string{"asia-southeast1-a"},
			nil,
			map[string]bool{"asia-southeast1": true},
		)
		env := &config.Env{
			Values: map[string]string{
				"GCP_PROJECT":         "test-proj",
				"GCP_INSTANCE_NAME":   "cloudrig-box",
				"GCP_MACHINE_TYPE":    "n1-standard-4",
				"GCP_GPU_TYPE":        "nvidia-tesla-t4",
				"GCP_DISK_GB":         "60",
				"GCP_GAMES_DISK_GB":   "0",
				"GCP_DISK_TYPE":       "pd-balanced",
				"GCP_NETWORK_TIER":    "STANDARD",
				"GCP_SPOT":            "1",
				"GCP_DAILY_STOP_CRON": "0 4 * * *",
				"GCP_TIMEZONE":        "UTC",
			},
		}

		c := newFakeGCPClient(srv, "", "")
		if err := c.CreateInstanceWithOptions(context.Background(), env, CreateOptions{}); err == nil {
			t.Fatalf("expected schedule API error")
		}
		if c.Zone != "" || c.Region != "" {
			t.Fatalf("expected origZone/origRegion restored to empty, got zone=%q region=%q", c.Zone, c.Region)
		}
	})
}

func TestBuildWindowsBootstrapAndSetupCompleteACLsAndCleanup(t *testing.T) {
	t.Run("SetupComplete_restricts_ACLs_and_deletes_bootstrap_when_ready", func(t *testing.T) {
		cmd := BuildWindowsSetupCompleteCmd()

		mkdirSnippet := `if not exist "%CLOUDRIG_DIR%" mkdir "%CLOUDRIG_DIR%"`
		dirACL := `icacls "%CLOUDRIG_DIR%" /inheritance:r /grant:r "*S-1-5-18:(OI)(CI)F" "*S-1-5-32-544:(OI)(CI)F"`
		stagedACL := `if exist "%CLOUDRIG_DIR%\bootstrap.ps1" icacls "%CLOUDRIG_DIR%\bootstrap.ps1" /inheritance:r /grant:r "*S-1-5-18:F" "*S-1-5-32-544:F"`
		setupDirACL := `if exist "%~dp0bootstrap.ps1" icacls "%~dp0bootstrap.ps1" /inheritance:r /grant:r "*S-1-5-18:F" "*S-1-5-32-544:F"`
		runPS := `powershell.exe -NoProfile -ExecutionPolicy Bypass -File "%CLOUDRIG_DIR%\bootstrap.ps1"`
		readyCheck := `if exist "C:\cloudrig-ready" (`
		delStaged := `if exist "%CLOUDRIG_DIR%\bootstrap.ps1" del /F /Q "%CLOUDRIG_DIR%\bootstrap.ps1"`
		delSetupDir := `if exist "%~dp0bootstrap.ps1" del /F /Q "%~dp0bootstrap.ps1"`

		for _, want := range []string{mkdirSnippet, dirACL, stagedACL, setupDirACL, runPS, readyCheck, delStaged, delSetupDir} {
			if !strings.Contains(cmd, want) {
				t.Fatalf("SetupComplete.cmd missing %q:\n%s", want, cmd)
			}
		}

		mkdirIdx := strings.Index(cmd, mkdirSnippet)
		dirACLIdx := strings.Index(cmd, dirACL)
		stagedACLIdx := strings.Index(cmd, stagedACL)
		setupDirACLIdx := strings.Index(cmd, setupDirACL)
		runPSIdx := strings.Index(cmd, runPS)
		readyIdx := strings.Index(cmd, readyCheck)
		delStagedIdx := strings.Index(cmd, delStaged)
		delSetupDirIdx := strings.Index(cmd, delSetupDir)

		if !(mkdirIdx < dirACLIdx && dirACLIdx < stagedACLIdx && stagedACLIdx < runPSIdx && setupDirACLIdx < runPSIdx) {
			t.Fatalf("expected icacls ACL restrictions after mkdir and before powershell.exe:\n%s", cmd)
		}
		if !(runPSIdx < readyIdx && readyIdx < delStagedIdx && readyIdx < delSetupDirIdx) {
			t.Fatalf("expected bootstrap.ps1 deletion only inside if exist C:\\cloudrig-ready after powershell.exe:\n%s", cmd)
		}
	})

	t.Run("BootstrapScript_restricts_dir_ACL_and_deletes_bootstrap_only_after_ready", func(t *testing.T) {
		env := &config.Env{
			Values: map[string]string{
				"TAILSCALE_AUTH_KEY": "tskey-auth-secret-acl",
				"TAILSCALE_HOSTNAME": "cloudrig-win",
				"SUNSHINE_USER":      "cloudrig",
				"SUNSHINE_PASS":      "sunshine-secret-acl",
			},
		}
		script := BuildWindowsBootstrapScript(env)

		mkdirLine := "New-Item -ItemType Directory -Force -Path $crDir | Out-Null"
		dirACL := "icacls $crDir /inheritance:r /grant:r '*S-1-5-18:(OI)(CI)F' '*S-1-5-32-544:(OI)(CI)F' | Out-Null"
		readyLine := "Set-Content -Path 'C:\\cloudrig-ready' -Value (Get-Date -Format o) -Encoding UTF8"
		rmProgramData := "Remove-Item -LiteralPath 'C:\\ProgramData\\CloudRig\\bootstrap.ps1' -Force -ErrorAction SilentlyContinue"
		rmSetupScripts := "Remove-Item -LiteralPath 'C:\\Windows\\Setup\\Scripts\\bootstrap.ps1' -Force -ErrorAction SilentlyContinue"
		catchLine := "\n} catch {\n"

		for _, want := range []string{mkdirLine, dirACL, readyLine, rmProgramData, rmSetupScripts, catchLine} {
			if !strings.Contains(script, want) {
				t.Fatalf("BuildWindowsBootstrapScript missing %q", want)
			}
		}

		mkdirIdx := strings.Index(script, mkdirLine)
		dirACLIdx := strings.Index(script, dirACL)
		readyIdx := strings.Index(script, readyLine)
		rmPDIdx := strings.Index(script, rmProgramData)
		rmSSIdx := strings.Index(script, rmSetupScripts)
		catchIdx := strings.LastIndex(script, catchLine)

		if !(mkdirIdx < dirACLIdx && dirACLIdx < readyIdx) {
			t.Fatalf("expected icacls on $crDir right after directory creation and before ready marker")
		}
		if !(readyIdx < rmPDIdx && rmPDIdx < catchIdx && readyIdx < rmSSIdx && rmSSIdx < catchIdx) {
			t.Fatalf("expected bootstrap.ps1 cleanup right after writing C:\\cloudrig-ready and before catch block")
		}
		catchBlock := script[catchIdx:]
		if strings.Contains(catchBlock, "bootstrap.ps1") {
			t.Fatalf("catch block must not delete bootstrap.ps1 so failed first-boot setup can retry:\n%s", catchBlock)
		}
	})

	t.Run("ReinstallScript_heredocs_enforce_ACLs_and_cleanup", func(t *testing.T) {
		env := &config.Env{
			Values: map[string]string{
				"WIN_PASSWORD":       "WinPass123!",
				"TAILSCALE_AUTH_KEY": "tskey-auth-secret-reinstall",
				"TAILSCALE_HOSTNAME": "cloudrig-win",
				"SUNSHINE_USER":      "cloudrig",
				"SUNSHINE_PASS":      "sunshine-secret-reinstall",
			},
		}
		reinstallScript := BuildWindowsReinstallScript(env, true, "")
		bootstrap := extractHeredocB64(t, reinstallScript, "CLOUDRIG_BOOTSTRAP_B64")
		setupComplete := extractHeredocB64(t, reinstallScript, "CLOUDRIG_SETUPCOMPLETE_B64")

		for name, content := range map[string]string{
			"CLOUDRIG_BOOTSTRAP_B64":     bootstrap,
			"CLOUDRIG_SETUPCOMPLETE_B64": setupComplete,
		} {
			if !strings.Contains(content, "icacls") || !strings.Contains(content, "*S-1-5-18") || !strings.Contains(content, "*S-1-5-32-544") {
				t.Fatalf("%s must restrict ACLs to SYSTEM (*S-1-5-18) and Administrators (*S-1-5-32-544)", name)
			}
		}
		if !strings.Contains(bootstrap, `Remove-Item -LiteralPath 'C:\ProgramData\CloudRig\bootstrap.ps1'`) ||
			!strings.Contains(bootstrap, `Remove-Item -LiteralPath 'C:\Windows\Setup\Scripts\bootstrap.ps1'`) {
			t.Fatalf("CLOUDRIG_BOOTSTRAP_B64 must delete bootstrap.ps1 from both staged locations")
		}
		if !strings.Contains(setupComplete, `del /F /Q "%CLOUDRIG_DIR%\bootstrap.ps1"`) ||
			!strings.Contains(setupComplete, `del /F /Q "%~dp0bootstrap.ps1"`) {
			t.Fatalf("CLOUDRIG_SETUPCOMPLETE_B64 must delete bootstrap.ps1 from both staged locations when ready")
		}
	})
}

func TestCreateGamesSnapshotPreflightAndPolling(t *testing.T) {
	t.Run("missing source disk fails even when Zone is already set", func(t *testing.T) {
		var postCalled bool
		c, _ := newMockGCPClient(t, func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/projects/test-proj/zones/us-central1-a/disks/cloudrig-box-games":
				w.WriteHeader(http.StatusNotFound)
			case r.Method == http.MethodPost:
				postCalled = true
				w.WriteHeader(http.StatusInternalServerError)
			default:
				http.Error(w, "unexpected: "+r.Method+" "+r.URL.Path, http.StatusBadRequest)
			}
		})
		c.Zone = "us-central1-a"
		if _, err := c.CreateGamesSnapshot(context.Background(), "cloudrig-box"); err == nil || !strings.Contains(err.Error(), `disk "cloudrig-box-games" not found`) {
			t.Fatalf("expected missing disk error, got %v", err)
		}
		if postCalled {
			t.Fatalf("expected no createSnapshot POST when source disk is missing")
		}
	})

	t.Run("preserves non-404 source disk GET error", func(t *testing.T) {
		c, _ := newMockGCPClient(t, func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "internal error", http.StatusInternalServerError)
		})
		c.Zone = "us-central1-a"
		_, err := c.CreateGamesSnapshot(context.Background(), "cloudrig-box")
		var apiErr *APIError
		if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusInternalServerError {
			t.Fatalf("expected 500 APIError, got %v", err)
		}
	})

	t.Run("rejects non-READY source disk", func(t *testing.T) {
		var postCalled bool
		c, _ := newMockGCPClient(t, func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/projects/test-proj/zones/us-central1-a/disks/cloudrig-box-games":
				writeJSON(w, http.StatusOK, map[string]any{"name": "cloudrig-box-games", "status": "CREATING"})
			case r.Method == http.MethodPost:
				postCalled = true
				w.WriteHeader(http.StatusInternalServerError)
			default:
				http.Error(w, "unexpected: "+r.Method+" "+r.URL.Path, http.StatusBadRequest)
			}
		})
		c.Zone = "us-central1-a"
		if _, err := c.CreateGamesSnapshot(context.Background(), "cloudrig-box"); err == nil || !strings.Contains(err.Error(), "not READY") || !strings.Contains(err.Error(), "CREATING") {
			t.Fatalf("expected non-READY disk error, got %v", err)
		}
		if postCalled {
			t.Fatalf("expected no createSnapshot POST when source disk is not READY")
		}
	})

	t.Run("polls global snapshot until READY", func(t *testing.T) {
		var (
			mu         sync.Mutex
			pollCount  int
			diskFields string
			snapFields string
		)
		statuses := []string{"CREATING", "UPLOADING", "READY"}
		c, _ := newMockGCPClient(t, func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/projects/test-proj/zones/us-central1-a/disks/cloudrig-box-games":
				diskFields = r.URL.Query().Get("fields")
				writeJSON(w, http.StatusOK, map[string]any{"name": "cloudrig-box-games", "status": "READY"})
			case r.Method == http.MethodPost && r.URL.Path == "/projects/test-proj/zones/us-central1-a/disks/cloudrig-box-games/createSnapshot":
				writeJSON(w, http.StatusOK, map[string]any{"name": "op-snap"})
			case r.Method == http.MethodGet && r.URL.Path == "/projects/test-proj/zones/us-central1-a/operations/op-snap":
				writeJSON(w, http.StatusOK, map[string]any{"name": "op-snap", "status": "DONE"})
			case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/projects/test-proj/global/snapshots/cloudrig-box-games-"):
				mu.Lock()
				idx := pollCount
				if idx >= len(statuses) {
					idx = len(statuses) - 1
				}
				pollCount++
				snapFields = r.URL.Query().Get("fields")
				mu.Unlock()
				writeJSON(w, http.StatusOK, map[string]any{"name": "snap", "status": statuses[idx], "diskSizeGb": "100"})
			default:
				http.Error(w, "unexpected: "+r.Method+" "+r.URL.Path, http.StatusBadRequest)
			}
		})
		c.Zone = "us-central1-a"
		c.PollInterval = time.Millisecond

		snapName, err := c.CreateGamesSnapshot(context.Background(), "cloudrig-box")
		if err != nil {
			t.Fatalf("CreateGamesSnapshot failed: %v", err)
		}
		if !strings.HasPrefix(snapName, "cloudrig-box-games-") {
			t.Fatalf("unexpected snapshot name: %q", snapName)
		}
		if pollCount != 3 {
			t.Fatalf("expected 3 snapshot status polls, got %d", pollCount)
		}
		if diskFields != fieldsDiskStatus {
			t.Fatalf("disk GET fields = %q, want %q", diskFields, fieldsDiskStatus)
		}
		if snapFields != fieldsSnapshot {
			t.Fatalf("snapshot GET fields = %q, want %q", snapFields, fieldsSnapshot)
		}
	})

	t.Run("fails when global snapshot transitions to FAILED", func(t *testing.T) {
		c, _ := newMockGCPClient(t, func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/projects/test-proj/zones/us-central1-a/disks/cloudrig-box-games":
				writeJSON(w, http.StatusOK, map[string]any{"name": "cloudrig-box-games", "status": "READY"})
			case r.Method == http.MethodPost && r.URL.Path == "/projects/test-proj/zones/us-central1-a/disks/cloudrig-box-games/createSnapshot":
				writeJSON(w, http.StatusOK, map[string]any{"name": "op-snap"})
			case r.Method == http.MethodGet && r.URL.Path == "/projects/test-proj/zones/us-central1-a/operations/op-snap":
				writeJSON(w, http.StatusOK, map[string]any{"name": "op-snap", "status": "DONE"})
			case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/projects/test-proj/global/snapshots/"):
				writeJSON(w, http.StatusOK, map[string]any{"name": "snap", "status": "FAILED"})
			default:
				http.Error(w, "unexpected: "+r.Method+" "+r.URL.Path, http.StatusBadRequest)
			}
		})
		c.Zone = "us-central1-a"
		c.PollInterval = time.Millisecond

		if _, err := c.CreateGamesSnapshot(context.Background(), "cloudrig-box"); err == nil || !strings.Contains(err.Error(), "FAILED") {
			t.Fatalf("expected FAILED snapshot error, got %v", err)
		}
	})

	t.Run("respects context deadline while polling snapshot readiness", func(t *testing.T) {
		c, _ := newMockGCPClient(t, func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/projects/test-proj/zones/us-central1-a/disks/cloudrig-box-games":
				writeJSON(w, http.StatusOK, map[string]any{"name": "cloudrig-box-games", "status": "READY"})
			case r.Method == http.MethodPost && r.URL.Path == "/projects/test-proj/zones/us-central1-a/disks/cloudrig-box-games/createSnapshot":
				writeJSON(w, http.StatusOK, map[string]any{"name": "op-snap"})
			case r.Method == http.MethodGet && r.URL.Path == "/projects/test-proj/zones/us-central1-a/operations/op-snap":
				writeJSON(w, http.StatusOK, map[string]any{"name": "op-snap", "status": "DONE"})
			case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/projects/test-proj/global/snapshots/"):
				writeJSON(w, http.StatusOK, map[string]any{"name": "snap", "status": "CREATING"})
			default:
				http.Error(w, "unexpected: "+r.Method+" "+r.URL.Path, http.StatusBadRequest)
			}
		})
		c.Zone = "us-central1-a"
		c.PollInterval = 5 * time.Millisecond

		ctx, cancel := context.WithTimeout(context.Background(), 25*time.Millisecond)
		defer cancel()
		_, err := c.CreateGamesSnapshot(ctx, "cloudrig-box")
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected DeadlineExceeded error, got %v", err)
		}
	})
}

func TestBootstrapDownloadsPinnedAndVerified(t *testing.T) {
	env := &config.Env{
		Values: map[string]string{
			"TAILSCALE_AUTH_KEY":     "tskey-auth-test",
			"TAILSCALE_HOSTNAME":     "cloudrig-box",
			"SUNSHINE_USER":          "cloudrig",
			"SUNSHINE_PASS":          "secret-pass-123",
			"WIN_PASSWORD":           "WinPass123!",
			"GAME_RES":               "1920x1080",
			"GAME_IDLE_MIN":          "15",
			"GAME_MAX_SESSION_HOURS": "6",
		},
	}

	linuxScript, err := BuildStartupScript(env)
	if err != nil {
		t.Fatalf("BuildStartupScript failed: %v", err)
	}
	winBootstrap := BuildWindowsBootstrapScript(env)
	winReinstall := BuildWindowsReinstallScript(env, true, winBootstrap)

	// 1. Reinstall script: pinned 40-char commit SHA + SHA-256 verification before execution.
	if strings.Contains(winReinstall, "raw.githubusercontent.com/bin456789/reinstall/main/reinstall.sh") {
		t.Fatalf("BuildWindowsReinstallScript must not fetch reinstall.sh from floating main branch")
	}
	reinstallCommitRE := regexp.MustCompile(`https://raw\.githubusercontent\.com/bin456789/reinstall/[0-9a-f]{40}/reinstall\.sh`)
	if !reinstallCommitRE.MatchString(winReinstall) {
		t.Fatalf("BuildWindowsReinstallScript must pin reinstall.sh to a 40-char commit SHA URL")
	}
	shaIdx := strings.Index(winReinstall, "sha256sum -c -")
	runIdx := strings.Index(winReinstall, "bash /root/reinstall.sh ")
	if shaIdx == -1 || runIdx == -1 || shaIdx >= runIdx {
		t.Fatalf("BuildWindowsReinstallScript must verify reinstall.sh with sha256sum -c - (idx %d) before running bash /root/reinstall.sh (idx %d)", shaIdx, runIdx)
	}
	if !strings.Contains(winReinstall, "rm -f /root/reinstall.sh") {
		t.Fatalf("BuildWindowsReinstallScript must remove unverified /root/reinstall.sh on checksum failure")
	}

	// 2. Windows bootstrap script: no floating URLs, mandatory integrity checks in Invoke-CloudRigDownload.
	for _, forbidden := range []string{
		"releases/latest/download/",
		"tailscale-setup-latest-amd64.msi",
		"aka.ms/vs/17/release/vc_redist.x64.exe",
	} {
		if strings.Contains(winBootstrap, forbidden) {
			t.Fatalf("BuildWindowsBootstrapScript must not contain floating URL %q", forbidden)
		}
	}
	for _, required := range []string{
		"[string]$ExpectedSha256 = ''",
		"[switch]$RequireAuthenticode",
		"[string]$ExpectedSignerSubject = ''",
		"Get-FileHash -Algorithm SHA256 -Path $OutFile",
		"Get-AuthenticodeSignature -FilePath $OutFile",
		"$sig.Status -ne 'Valid'",
		"Remove-Item -LiteralPath $OutFile -Force -ErrorAction SilentlyContinue",
	} {
		if !strings.Contains(winBootstrap, required) {
			t.Fatalf("BuildWindowsBootstrapScript missing integrity verification logic %q", required)
		}
	}

	// Every Invoke-CloudRigDownload invocation must specify either a 64-hex -ExpectedSha256
	// or -RequireAuthenticode with -ExpectedSignerSubject.
	sha256ArgRE := regexp.MustCompile(`-ExpectedSha256 '[0-9a-f]{64}'`)
	signerArgRE := regexp.MustCompile(`-RequireAuthenticode -ExpectedSignerSubject '[^']+'`)
	downloadCalls := 0
	for _, line := range strings.Split(winBootstrap, "\n") {
		trimmed := strings.TrimSpace(line)
		if !strings.HasPrefix(trimmed, "Invoke-CloudRigDownload ") {
			continue
		}
		downloadCalls++
		if !sha256ArgRE.MatchString(trimmed) && !signerArgRE.MatchString(trimmed) {
			t.Errorf("unverified Invoke-CloudRigDownload call: %s", trimmed)
		}
	}
	if downloadCalls < 8 {
		t.Fatalf("expected at least 8 Invoke-CloudRigDownload calls in BuildWindowsBootstrapScript, found %d", downloadCalls)
	}

	// 3. Linux bootstrap script: signed Tailscale APT repo + pinned/verified Sunshine .deb.
	pipeShRE := regexp.MustCompile(`curl\b[^|\n]*\|\s*(ba)?sh\b`)
	if pipeShRE.MatchString(linuxScript) {
		t.Fatalf("BuildStartupScript must not pipe curl directly into sh/bash")
	}
	if strings.Contains(linuxScript, "tailscale.com/install.sh") {
		t.Fatalf("BuildStartupScript must not reference tailscale.com/install.sh")
	}
	if strings.Contains(linuxScript, "releases/latest/download/") {
		t.Fatalf("BuildStartupScript must not use floating releases/latest/download/ URLs")
	}
	for _, required := range []string{
		"https://pkgs.tailscale.com/stable/ubuntu/jammy.noarmor.gpg",
		"signed-by=/usr/share/keyrings/tailscale-archive-keyring.gpg",
		"apt-get install -y --no-install-recommends tailscale",
		"https://github.com/LizardByte/Sunshine/releases/download/",
	} {
		if !strings.Contains(linuxScript, required) {
			t.Fatalf("BuildStartupScript missing expected pinned/signed package snippet %q", required)
		}
	}
	sunHashIdx := strings.Index(linuxScript, `printf '%s  %s\n' "$SUNSHINE_DEB_SHA256" "$SUNSHINE_DEB" | sha256sum -c -`)
	sunInstallIdx := strings.Index(linuxScript, `apt-get install -y "$SUNSHINE_DEB"`)
	if sunHashIdx == -1 || sunInstallIdx == -1 || sunHashIdx >= sunInstallIdx {
		t.Fatalf("BuildStartupScript must verify Sunshine .deb SHA-256 (idx %d) before apt-get install (idx %d)", sunHashIdx, sunInstallIdx)
	}

	// 4. Behavioral bash test: tampered reinstall.sh fails closed and is deleted before execution.
	if runtime.GOOS != "windows" {
		if _, bashErr := exec.LookPath("bash"); bashErr == nil {
			if _, shaErr := exec.LookPath("sha256sum"); shaErr == nil {
				tmpDir := t.TempDir()
				fakeScript := filepath.Join(tmpDir, "reinstall.sh")
				if err := os.WriteFile(fakeScript, []byte("#!/usr/bin/env bash\necho PWNED\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				verifyStart := strings.Index(winReinstall, "printf '%s  /root/reinstall.sh\\n'")
				verifyEnd := strings.Index(winReinstall, "chmod +x /root/reinstall.sh")
				if verifyStart == -1 || verifyEnd == -1 || verifyStart >= verifyEnd {
					t.Fatalf("could not extract reinstall.sh verification block")
				}
				snippet := strings.ReplaceAll(winReinstall[verifyStart:verifyEnd], "/root/reinstall.sh", fakeScript)
				probe := "set -euo pipefail\n" + snippet + "\necho SHOULD_NOT_REACH\n"
				out, runErr := exec.Command("bash", "-c", probe).CombinedOutput()
				if runErr == nil {
					t.Fatalf("expected checksum mismatch to exit non-zero, output:\n%s", out)
				}
				if strings.Contains(string(out), "SHOULD_NOT_REACH") {
					t.Fatalf("verification block did not abort before execution:\n%s", out)
				}
				if _, statErr := os.Stat(fakeScript); !os.IsNotExist(statErr) {
					t.Fatalf("expected tampered reinstall.sh to be deleted on mismatch")
				}
			}
		}
	}
}

func TestEnsureGamesDiskPreFlightGuards(t *testing.T) {
	t.Run("rejects non-READY disk status", func(t *testing.T) {
		for _, tc := range []struct {
			name       string
			status     string
			wantStatus string
		}{
			{name: "creating", status: "CREATING", wantStatus: "CREATING"},
			{name: "restoring", status: "RESTORING", wantStatus: "RESTORING"},
			{name: "empty", status: "", wantStatus: "UNKNOWN"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var postCalled bool
				c, _ := newMockGCPClient(t, func(w http.ResponseWriter, r *http.Request) {
					if r.Method == http.MethodPost {
						postCalled = true
					}
					if r.Method == http.MethodGet && r.URL.Path == "/projects/test-proj/zones/us-central1-a/disks/rig-1-games" {
						writeJSON(w, http.StatusOK, map[string]any{
							"sizeGb": "200",
							"status": tc.status,
						})
						return
					}
					http.Error(w, "unexpected request", http.StatusNotFound)
				})
				c.Zone = "us-central1-a"

				_, err := c.EnsureGamesDisk(context.Background(), "rig-1", 200, "pd-balanced", "linux")
				if err == nil {
					t.Fatalf("expected error for status %q, got nil", tc.status)
				}
				if postCalled {
					t.Fatalf("expected fail-fast without POST when status is %q", tc.status)
				}
				for _, want := range []string{"rig-1-games", "us-central1-a", tc.wantStatus} {
					if !strings.Contains(err.Error(), want) {
						t.Fatalf("error %q missing expected %q", err.Error(), want)
					}
				}
			})
		}
	})

	t.Run("rejects already-attached disk and lists short instance names", func(t *testing.T) {
		var postCalled bool
		c, _ := newMockGCPClient(t, func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodPost {
				postCalled = true
			}
			if r.Method == http.MethodGet && r.URL.Path == "/projects/test-proj/zones/us-central1-a/disks/rig-1-games" {
				writeJSON(w, http.StatusOK, map[string]any{
					"sizeGb": "200",
					"status": "READY",
					"users": []string{
						"https://www.googleapis.com/compute/v1/projects/test-proj/zones/us-central1-a/instances/other-vm",
						"zones/us-central1-a/instances/backup-vm",
					},
				})
				return
			}
			http.Error(w, "unexpected request", http.StatusNotFound)
		})
		c.Zone = "us-central1-a"

		_, err := c.EnsureGamesDisk(context.Background(), "rig-1", 200, "pd-balanced", "linux")
		if err == nil {
			t.Fatalf("expected error for attached disk, got nil")
		}
		if postCalled {
			t.Fatalf("expected fail-fast without POST when disk is attached")
		}
		for _, want := range []string{"rig-1-games", "us-central1-a", "other-vm", "backup-vm"} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("error %q missing expected %q", err.Error(), want)
			}
		}
		if strings.Contains(err.Error(), "https://www.googleapis.com") {
			t.Fatalf("expected short instance names in error, got %q", err.Error())
		}
	})

	t.Run("rejects disk shrink request with grow-only error", func(t *testing.T) {
		var postCalled bool
		c, _ := newMockGCPClient(t, func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodPost {
				postCalled = true
			}
			if r.Method == http.MethodGet && r.URL.Path == "/projects/test-proj/zones/us-central1-a/disks/rig-1-games" {
				writeJSON(w, http.StatusOK, map[string]any{
					"sizeGb": "250",
					"status": "READY",
				})
				return
			}
			http.Error(w, "unexpected request", http.StatusNotFound)
		})
		c.Zone = "us-central1-a"

		_, err := c.EnsureGamesDisk(context.Background(), "rig-1", 100, "pd-balanced", "linux")
		if err == nil {
			t.Fatalf("expected grow-only error for shrink request, got nil")
		}
		if postCalled {
			t.Fatalf("expected fail-fast without POST on shrink request")
		}
		for _, want := range []string{"rig-1-games", "us-central1-a", "250", "100"} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("error %q missing expected %q", err.Error(), want)
			}
		}
	})
}

func TestCreateInstanceRollbackOnCanceledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var (
		mu          sync.Mutex
		createdDisk bool
		deletedDisk bool
	)
	c, _ := newMockGCPClient(t, func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Path
		switch {
		case r.Method == http.MethodGet && p == "/projects/test-proj/aggregated/disks":
			writeJSON(w, http.StatusOK, map[string]any{"items": map[string]any{}})
		case r.Method == http.MethodGet && p == "/projects/test-proj/zones":
			writeJSON(w, http.StatusOK, map[string]any{"items": []map[string]any{{"name": "us-central1-a", "status": "UP"}}})
		case r.Method == http.MethodGet && p == "/projects/test-proj/zones/us-central1-a/disks/cloudrig-box-games":
			if r.URL.Query().Get("fields") == fieldsDiskUsers {
				writeJSON(w, http.StatusOK, map[string]any{})
				return
			}
			w.WriteHeader(http.StatusNotFound)
		case r.Method == http.MethodPost && p == "/projects/test-proj/zones/us-central1-a/disks":
			mu.Lock()
			createdDisk = true
			mu.Unlock()
			writeJSON(w, http.StatusOK, map[string]any{"name": "op-disk-create", "status": "DONE"})
		case r.Method == http.MethodPost && p == "/projects/test-proj/zones/us-central1-a/instances":
			// Simulate caller canceling context right as VM creation runs.
			cancel()
			writeJSON(w, http.StatusOK, map[string]any{"name": "op-inst-create", "status": "RUNNING"})
		case r.Method == http.MethodDelete && p == "/projects/test-proj/zones/us-central1-a/disks/cloudrig-box-games":
			mu.Lock()
			deletedDisk = true
			mu.Unlock()
			writeJSON(w, http.StatusOK, map[string]any{"name": "op-disk-delete", "status": "DONE"})
		case r.Method == http.MethodGet && strings.Contains(p, "/operations/"):
			writeJSON(w, http.StatusOK, map[string]any{"name": "op", "status": "DONE"})
		default:
			http.Error(w, "unexpected request: "+r.Method+" "+p, http.StatusNotFound)
		}
	})
	c.Region = "us-central1"
	c.Zone = "us-central1-a"

	env := &config.Env{
		Values: map[string]string{
			"GCP_INSTANCE_NAME": "cloudrig-box",
			"GCP_MACHINE_TYPE":  "g2-standard-4",
			"GCP_DISK_GB":       "60",
			"GCP_GAMES_DISK_GB": "100",
			"GCP_DISK_TYPE":     "pd-balanced",
			"GCP_NETWORK_TIER":  "STANDARD",
			"GCP_SPOT":          "1",
		},
	}

	err := c.CreateInstanceWithOptions(ctx, env, CreateOptions{})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled error, got %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if !createdDisk {
		t.Fatalf("expected newly created games disk before cancellation")
	}
	if !deletedDisk {
		t.Fatalf("expected detached rollback DeleteDisk to run even after caller context canceled")
	}
}

func TestCreateInstanceRollbackFailureReporting(t *testing.T) {
	t.Run("warns via OnWarn on zone fallback after stockout", func(t *testing.T) {
		var (
			mu           sync.Mutex
			deleteCalled bool
		)
		c, _ := newMockGCPClient(t, func(w http.ResponseWriter, r *http.Request) {
			p := r.URL.Path
			switch {
			case r.Method == http.MethodGet && p == "/projects/test-proj/aggregated/disks":
				writeJSON(w, http.StatusOK, map[string]any{"items": map[string]any{}})
			case r.Method == http.MethodGet && p == "/projects/test-proj/zones":
				writeJSON(w, http.StatusOK, map[string]any{
					"items": []map[string]any{
						{"name": "us-central1-a", "status": "UP"},
						{"name": "us-central1-b", "status": "UP"},
					},
				})
			case r.Method == http.MethodGet && p == "/projects/test-proj/aggregated/machineTypes":
				writeJSON(w, http.StatusOK, map[string]any{
					"items": map[string]any{
						"zones/us-central1-a": map[string]any{"machineTypes": []map[string]any{{"name": "g2-standard-4"}}},
						"zones/us-central1-b": map[string]any{"machineTypes": []map[string]any{{"name": "g2-standard-4"}}},
					},
				})
			case r.Method == http.MethodGet && strings.Contains(p, "/disks/cloudrig-box-games"):
				if r.URL.Query().Get("fields") == fieldsDiskUsers {
					writeJSON(w, http.StatusOK, map[string]any{})
					return
				}
				w.WriteHeader(http.StatusNotFound)
			case r.Method == http.MethodPost && strings.HasSuffix(p, "/disks"):
				writeJSON(w, http.StatusOK, map[string]any{"name": "op-disk-create", "status": "DONE"})
			case r.Method == http.MethodDelete && p == "/projects/test-proj/zones/us-central1-a/disks/cloudrig-box-games":
				mu.Lock()
				deleteCalled = true
				mu.Unlock()
				http.Error(w, "disk busy during rollback", http.StatusConflict)
			case r.Method == http.MethodPost && p == "/projects/test-proj/zones/us-central1-a/instances":
				writeJSON(w, http.StatusOK, map[string]any{"name": "op-stockout-a", "status": "RUNNING"})
			case r.Method == http.MethodPost && p == "/projects/test-proj/zones/us-central1-b/instances":
				writeJSON(w, http.StatusOK, map[string]any{"name": "op-ok-b", "status": "DONE"})
			case r.Method == http.MethodGet && p == "/projects/test-proj/zones/us-central1-a/operations/op-stockout-a":
				writeJSON(w, http.StatusOK, map[string]any{
					"name":   "op-stockout-a",
					"status": "DONE",
					"error": map[string]any{
						"errors": []map[string]string{{
							"code":    "ZONE_RESOURCE_POOL_EXHAUSTED",
							"message": "out of stock",
						}},
					},
				})
			case r.Method == http.MethodGet && strings.Contains(p, "/operations/"):
				writeJSON(w, http.StatusOK, map[string]any{"name": "op", "status": "DONE"})
			default:
				http.Error(w, "unexpected request: "+r.Method+" "+p, http.StatusNotFound)
			}
		})
		c.Region = "us-central1"
		c.Zone = ""

		env := &config.Env{
			Values: map[string]string{
				"GCP_INSTANCE_NAME": "cloudrig-box",
				"GCP_MACHINE_TYPE":  "g2-standard-4",
				"GCP_DISK_GB":       "60",
				"GCP_GAMES_DISK_GB": "100",
				"GCP_DISK_TYPE":     "pd-balanced",
				"GCP_NETWORK_TIER":  "STANDARD",
				"GCP_SPOT":          "1",
			},
		}

		var warnings []string
		err := c.CreateInstanceWithOptions(context.Background(), env, CreateOptions{
			OnWarn: func(msg string) { warnings = append(warnings, msg) },
		})
		if err != nil {
			t.Fatalf("expected fallback zone to succeed, got %v", err)
		}
		if c.Zone != "us-central1-b" {
			t.Fatalf("expected winning zone us-central1-b, got %q", c.Zone)
		}
		mu.Lock()
		gotDelete := deleteCalled
		mu.Unlock()
		if !gotDelete {
			t.Fatalf("expected DeleteDisk rollback call in us-central1-a")
		}
		if len(warnings) == 0 {
			t.Fatalf("expected rollback failure warning via OnWarn, got none")
		}
		joinedWarn := strings.Join(warnings, "\n")
		for _, want := range []string{"cloudrig-box-games", "us-central1-a", "disk busy during rollback"} {
			if !strings.Contains(joinedWarn, want) {
				t.Fatalf("OnWarn %q missing expected %q", joinedWarn, want)
			}
		}
	})

	t.Run("joins rollback error with terminal build error", func(t *testing.T) {
		c, _ := newMockGCPClient(t, func(w http.ResponseWriter, r *http.Request) {
			p := r.URL.Path
			switch {
			case r.Method == http.MethodGet && p == "/projects/test-proj/aggregated/disks":
				writeJSON(w, http.StatusOK, map[string]any{"items": map[string]any{}})
			case r.Method == http.MethodGet && p == "/projects/test-proj/zones":
				writeJSON(w, http.StatusOK, map[string]any{"items": []map[string]any{{"name": "us-central1-a", "status": "UP"}}})
			case r.Method == http.MethodGet && p == "/projects/test-proj/zones/us-central1-a/disks/cloudrig-box-games":
				if r.URL.Query().Get("fields") == fieldsDiskUsers {
					writeJSON(w, http.StatusOK, map[string]any{})
					return
				}
				w.WriteHeader(http.StatusNotFound)
			case r.Method == http.MethodPost && p == "/projects/test-proj/zones/us-central1-a/disks":
				writeJSON(w, http.StatusOK, map[string]any{"name": "op-disk-create", "status": "DONE"})
			case r.Method == http.MethodPost && p == "/projects/test-proj/zones/us-central1-a/instances":
				http.Error(w, "quota exceeded", http.StatusForbidden)
			case r.Method == http.MethodDelete && p == "/projects/test-proj/zones/us-central1-a/disks/cloudrig-box-games":
				http.Error(w, "delete permission denied", http.StatusForbidden)
			case r.Method == http.MethodGet && strings.Contains(p, "/operations/"):
				writeJSON(w, http.StatusOK, map[string]any{"name": "op", "status": "DONE"})
			default:
				http.Error(w, "unexpected request: "+r.Method+" "+p, http.StatusNotFound)
			}
		})
		c.Region = "us-central1"
		c.Zone = "us-central1-a"

		env := &config.Env{
			Values: map[string]string{
				"GCP_INSTANCE_NAME": "cloudrig-box",
				"GCP_MACHINE_TYPE":  "g2-standard-4",
				"GCP_DISK_GB":       "60",
				"GCP_GAMES_DISK_GB": "100",
				"GCP_DISK_TYPE":     "pd-balanced",
				"GCP_NETWORK_TIER":  "STANDARD",
				"GCP_SPOT":          "1",
			},
		}

		err := c.CreateInstanceWithOptions(context.Background(), env, CreateOptions{})
		if err == nil {
			t.Fatalf("expected error, got nil")
		}
		for _, want := range []string{"quota exceeded", "cloudrig-box-games", "us-central1-a", "delete permission denied"} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("returned error %q missing expected %q", err.Error(), want)
			}
		}
	})

	t.Run("joins rollback error on terminal all-zones-exhausted stockout", func(t *testing.T) {
		c, _ := newMockGCPClient(t, func(w http.ResponseWriter, r *http.Request) {
			p := r.URL.Path
			switch {
			case r.Method == http.MethodGet && p == "/projects/test-proj/aggregated/disks":
				writeJSON(w, http.StatusOK, map[string]any{"items": map[string]any{}})
			case r.Method == http.MethodGet && p == "/projects/test-proj/zones":
				writeJSON(w, http.StatusOK, map[string]any{"items": []map[string]any{{"name": "us-central1-a", "status": "UP"}}})
			case r.Method == http.MethodGet && p == "/projects/test-proj/aggregated/machineTypes":
				writeJSON(w, http.StatusOK, map[string]any{
					"items": map[string]any{
						"zones/us-central1-a": map[string]any{"machineTypes": []map[string]any{{"name": "g2-standard-4"}}},
					},
				})
			case r.Method == http.MethodGet && p == "/projects/test-proj/zones/us-central1-a/disks/cloudrig-box-games":
				if r.URL.Query().Get("fields") == fieldsDiskUsers {
					writeJSON(w, http.StatusOK, map[string]any{})
					return
				}
				w.WriteHeader(http.StatusNotFound)
			case r.Method == http.MethodPost && p == "/projects/test-proj/zones/us-central1-a/disks":
				writeJSON(w, http.StatusOK, map[string]any{"name": "op-disk-create", "status": "DONE"})
			case r.Method == http.MethodPost && p == "/projects/test-proj/zones/us-central1-a/instances":
				writeJSON(w, http.StatusOK, map[string]any{"name": "op-stockout-a", "status": "RUNNING"})
			case r.Method == http.MethodDelete && p == "/projects/test-proj/zones/us-central1-a/disks/cloudrig-box-games":
				http.Error(w, "disk cleanup failed", http.StatusInternalServerError)
			case r.Method == http.MethodGet && p == "/projects/test-proj/zones/us-central1-a/operations/op-stockout-a":
				writeJSON(w, http.StatusOK, map[string]any{
					"name":   "op-stockout-a",
					"status": "DONE",
					"error": map[string]any{
						"errors": []map[string]string{{
							"code":    "ZONE_RESOURCE_POOL_EXHAUSTED",
							"message": "out of stock",
						}},
					},
				})
			case r.Method == http.MethodGet && strings.Contains(p, "/operations/"):
				writeJSON(w, http.StatusOK, map[string]any{"name": "op", "status": "DONE"})
			default:
				http.Error(w, "unexpected request: "+r.Method+" "+p, http.StatusNotFound)
			}
		})
		c.Region = "us-central1"
		c.Zone = "us-central1-a"

		env := &config.Env{
			Values: map[string]string{
				"GCP_INSTANCE_NAME": "cloudrig-box",
				"GCP_MACHINE_TYPE":  "g2-standard-4",
				"GCP_DISK_GB":       "60",
				"GCP_GAMES_DISK_GB": "100",
				"GCP_DISK_TYPE":     "pd-balanced",
				"GCP_NETWORK_TIER":  "STANDARD",
				"GCP_SPOT":          "1",
			},
		}

		err := c.CreateInstanceWithOptions(context.Background(), env, CreateOptions{})
		if err == nil {
			t.Fatalf("expected error, got nil")
		}
		if !IsStockoutError(err) {
			t.Fatalf("expected stockout error to remain detectable, got %v", err)
		}
		for _, want := range []string{"cloudrig-box-games", "us-central1-a", "disk cleanup failed"} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("returned error %q missing expected %q", err.Error(), want)
			}
		}
	})
}

func TestDeleteDiskUsersPreflight(t *testing.T) {
	t.Run("blocks deletion when users is non-empty", func(t *testing.T) {
		var sawDelete bool
		c, _ := newMockGCPClient(t, func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/projects/test-proj/zones/us-central1-a/disks/cloudrig-box-games":
				if got := r.URL.Query().Get("fields"); got != fieldsDiskUsers {
					t.Errorf("preflight fields = %q, want %q", got, fieldsDiskUsers)
				}
				writeJSON(w, http.StatusOK, map[string]any{
					"users": []string{
						"https://www.googleapis.com/compute/v1/projects/test-proj/zones/us-central1-a/instances/cloudrig-box",
					},
				})
			case r.Method == http.MethodDelete:
				sawDelete = true
				writeJSON(w, http.StatusOK, map[string]any{"name": "op-should-not-run"})
			default:
				http.Error(w, "unexpected: "+r.Method+" "+r.URL.Path, http.StatusInternalServerError)
			}
		})
		c.Zone = "us-central1-a"

		err := c.DeleteDisk(context.Background(), "cloudrig-box-games")
		if err == nil {
			t.Fatalf("expected DeleteDisk to fail when disk has active users")
		}
		if !strings.Contains(err.Error(), "still attached") || !strings.Contains(err.Error(), "cloudrig-box") {
			t.Fatalf("unexpected error: %v", err)
		}
		if sawDelete {
			t.Fatalf("expected no HTTP DELETE when disk users is non-empty")
		}
	})

	t.Run("succeeds when users is empty", func(t *testing.T) {
		var sawGet, sawDelete, sawOp bool
		c, _ := newMockGCPClient(t, func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/projects/test-proj/zones/us-central1-a/disks/cloudrig-box-games":
				sawGet = true
				writeJSON(w, http.StatusOK, map[string]any{"users": []string{}})
			case r.Method == http.MethodDelete && r.URL.Path == "/projects/test-proj/zones/us-central1-a/disks/cloudrig-box-games":
				sawDelete = true
				writeJSON(w, http.StatusOK, map[string]any{"name": "op-del-disk"})
			case r.Method == http.MethodGet && r.URL.Path == "/projects/test-proj/zones/us-central1-a/operations/op-del-disk":
				sawOp = true
				writeJSON(w, http.StatusOK, map[string]any{"name": "op-del-disk", "status": "DONE"})
			default:
				http.Error(w, "unexpected: "+r.Method+" "+r.URL.Path, http.StatusInternalServerError)
			}
		})
		c.Zone = "us-central1-a"

		if err := c.DeleteDisk(context.Background(), "cloudrig-box-games"); err != nil {
			t.Fatalf("DeleteDisk failed when users is empty: %v", err)
		}
		if !sawGet || !sawDelete || !sawOp {
			t.Fatalf("expected preflight GET, DELETE, and op poll; got get=%v delete=%v op=%v", sawGet, sawDelete, sawOp)
		}
	})

	t.Run("returns nil on 404 from DELETE after preflight GET", func(t *testing.T) {
		c, _ := newMockGCPClient(t, func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/projects/test-proj/zones/us-central1-a/disks/cloudrig-box-games":
				writeJSON(w, http.StatusOK, map[string]any{"users": []string{}})
			case r.Method == http.MethodDelete && r.URL.Path == "/projects/test-proj/zones/us-central1-a/disks/cloudrig-box-games":
				http.Error(w, "not found", http.StatusNotFound)
			default:
				http.Error(w, "unexpected: "+r.Method+" "+r.URL.Path, http.StatusInternalServerError)
			}
		})
		c.Zone = "us-central1-a"

		if err := c.DeleteDisk(context.Background(), "cloudrig-box-games"); err != nil {
			t.Fatalf("DeleteDisk on 404 from DELETE: %v", err)
		}
	})
}

func TestListSnapshotsPreservesSourceZoneAndURL(t *testing.T) {
	c, _ := newMockGCPClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == "/projects/test-proj/global/snapshots" {
			writeJSON(w, http.StatusOK, map[string]any{
				"items": []map[string]any{
					{
						"name":              "cloudrig-box-games-20261215-010000",
						"status":            "READY",
						"diskSizeGb":        "200",
						"storageBytes":      "209715200",
						"creationTimestamp": "2026-12-15T01:00:00Z",
						"sourceDisk":        "https://www.googleapis.com/compute/v1/projects/test-proj/zones/asia-southeast1-b/disks/cloudrig-box-games",
					},
					{
						"name":              "cloudrig-box-games-20261215-020000",
						"status":            "READY",
						"diskSizeGb":        "200",
						"storageBytes":      "104857600",
						"creationTimestamp": "2026-12-15T02:00:00Z",
						"sourceDisk":        "projects/test-proj/zones/us-central1-a/disks/cloudrig-box-games",
					},
				},
			})
			return
		}
		http.Error(w, "unexpected: "+r.Method+" "+r.URL.Path, http.StatusInternalServerError)
	})

	snaps, err := c.ListSnapshots(context.Background())
	if err != nil {
		t.Fatalf("ListSnapshots failed: %v", err)
	}
	if len(snaps) != 2 {
		t.Fatalf("got %d snapshots, want 2", len(snaps))
	}

	if snaps[0].SourceDisk != "cloudrig-box-games" {
		t.Errorf("snaps[0].SourceDisk = %q, want cloudrig-box-games", snaps[0].SourceDisk)
	}
	if snaps[0].SourceZone != "asia-southeast1-b" {
		t.Errorf("snaps[0].SourceZone = %q, want asia-southeast1-b", snaps[0].SourceZone)
	}
	wantURL0 := "https://www.googleapis.com/compute/v1/projects/test-proj/zones/asia-southeast1-b/disks/cloudrig-box-games"
	if snaps[0].SourceDiskURL != wantURL0 {
		t.Errorf("snaps[0].SourceDiskURL = %q, want %q", snaps[0].SourceDiskURL, wantURL0)
	}
	if !snaps[0].MatchesSourceDisk("test-proj", "asia-southeast1-b", "cloudrig-box-games") {
		t.Errorf("expected snaps[0] to match asia-southeast1-b/cloudrig-box-games")
	}
	if snaps[0].MatchesSourceDisk("test-proj", "us-central1-a", "cloudrig-box-games") {
		t.Errorf("expected snaps[0] NOT to match different zone us-central1-a")
	}
	if snaps[0].MatchesSourceDisk("other-proj", "asia-southeast1-b", "cloudrig-box-games") {
		t.Errorf("expected snaps[0] NOT to match different project")
	}

	if snaps[1].SourceZone != "us-central1-a" {
		t.Errorf("snaps[1].SourceZone = %q, want us-central1-a", snaps[1].SourceZone)
	}
	if !snaps[1].MatchesSourceDisk("test-proj", "us-central1-a", "cloudrig-box-games") {
		t.Errorf("expected snaps[1] relative path to match us-central1-a/cloudrig-box-games")
	}
}

func TestDeleteSnapshotPollsGlobalOperation(t *testing.T) {
	t.Run("polls until DONE", func(t *testing.T) {
		polls := 0
		c, _ := newMockGCPClient(t, func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodDelete && r.URL.Path == "/projects/test-proj/global/snapshots/snap-1":
				writeJSON(w, http.StatusOK, map[string]any{"name": "gop-del-snap-1", "status": "RUNNING"})
			case r.Method == http.MethodGet && r.URL.Path == "/projects/test-proj/global/operations/gop-del-snap-1":
				polls++
				status := "RUNNING"
				if polls >= 2 {
					status = "DONE"
				}
				writeJSON(w, http.StatusOK, map[string]any{"name": "gop-del-snap-1", "status": status})
			default:
				http.Error(w, "unexpected: "+r.Method+" "+r.URL.Path, http.StatusInternalServerError)
			}
		})

		if err := c.DeleteSnapshot(context.Background(), "snap-1"); err != nil {
			t.Fatalf("DeleteSnapshot failed: %v", err)
		}
		if polls != 2 {
			t.Fatalf("expected 2 global operation polls, got %d", polls)
		}
	})

	t.Run("returns error when global operation fails", func(t *testing.T) {
		c, _ := newMockGCPClient(t, func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodDelete && r.URL.Path == "/projects/test-proj/global/snapshots/snap-fail":
				writeJSON(w, http.StatusOK, map[string]any{"name": "gop-del-snap-fail", "status": "RUNNING"})
			case r.Method == http.MethodGet && r.URL.Path == "/projects/test-proj/global/operations/gop-del-snap-fail":
				writeJSON(w, http.StatusOK, map[string]any{
					"name":   "gop-del-snap-fail",
					"status": "DONE",
					"error": map[string]any{
						"errors": []map[string]any{
							{"code": "RESOURCE_IN_USE", "message": "snapshot is in use"},
						},
					},
				})
			default:
				http.Error(w, "unexpected: "+r.Method+" "+r.URL.Path, http.StatusInternalServerError)
			}
		})

		err := c.DeleteSnapshot(context.Background(), "snap-fail")
		if err == nil {
			t.Fatalf("expected DeleteSnapshot to return global operation error")
		}
		if !strings.Contains(err.Error(), "snapshot is in use") {
			t.Fatalf("unexpected error: %v", err)
		}
	})
}

func TestBuildStartupScriptExpectGamesDiskAndEBSFiltering(t *testing.T) {
	awsExpectEnv := &config.Env{
		Values: map[string]string{
			"CLOUD_PROVIDER":    "aws",
			"AWS_GAMES_DISK_GB": "100",
			"SUNSHINE_PASS":     "StrongPass123!",
		},
	}
	script, err := BuildStartupScript(awsExpectEnv)
	if err != nil {
		t.Fatalf("BuildStartupScript(aws expect) error: %v", err)
	}
	for _, want := range []string{
		"export CLOUDRIG_EXPECT_GAMES_DISK='1'",
		"/dev/disk/by-id/google-cloudrig-games",
		"/sys/block/nvme*/device/model",
		"Amazon Elastic Block Store",
		"UUID=${GAMES_UUID} /home/gamer/Games ext4 defaults,noatime,nofail 0 2",
	} {
		if !strings.Contains(script, want) {
			t.Fatalf("BuildStartupScript missing %q", want)
		}
	}
	if strings.Contains(script, `mount -o defaults,noatime "$GAMES_DEV" /home/gamer/Games || true`) {
		t.Fatalf("bootstrap.sh must not swallow mount failures with || true")
	}
	if strings.Contains(script, "/dev/nvme1n1") {
		t.Fatalf("bootstrap.sh must not hardcode /dev/nvme1n1")
	}

	// Verify gzipped Linux user-data stays well under EC2's 16,384-byte limit.
	var gzBuf bytes.Buffer
	gw, err := gzip.NewWriterLevel(&gzBuf, gzip.BestCompression)
	if err != nil {
		t.Fatalf("gzip writer: %v", err)
	}
	_, _ = gw.Write([]byte(script))
	_ = gw.Close()
	if gzBuf.Len() > 16384 {
		t.Fatalf("gzipped Linux startup script is %d bytes, exceeding EC2 16384-byte limit", gzBuf.Len())
	}

	awsNoGamesEnv := &config.Env{
		Values: map[string]string{
			"CLOUD_PROVIDER":    "aws",
			"AWS_GAMES_DISK_GB": "0",
			"SUNSHINE_PASS":     "StrongPass123!",
		},
	}
	noGamesScript, err := BuildStartupScript(awsNoGamesEnv)
	if err != nil {
		t.Fatalf("BuildStartupScript(aws no games) error: %v", err)
	}
	if !strings.Contains(noGamesScript, "export CLOUDRIG_EXPECT_GAMES_DISK='0'") {
		t.Fatalf("expected CLOUDRIG_EXPECT_GAMES_DISK='0' when AWS_GAMES_DISK_GB=0")
	}

	gcpExpectEnv := &config.Env{
		Values: map[string]string{
			"CLOUD_PROVIDER":    "gcp",
			"GCP_GAMES_DISK_GB": "150",
			"SUNSHINE_PASS":     "StrongPass123!",
		},
	}
	gcpScript, err := BuildStartupScript(gcpExpectEnv)
	if err != nil {
		t.Fatalf("BuildStartupScript(gcp expect) error: %v", err)
	}
	if !strings.Contains(gcpScript, "export CLOUDRIG_EXPECT_GAMES_DISK='1'") {
		t.Fatalf("expected CLOUDRIG_EXPECT_GAMES_DISK='1' when GCP_GAMES_DISK_GB=150")
	}

	// Execute the games-disk section of bootstrap.sh under bash on Unix hosts to verify runtime behavior.
	if runtime.GOOS == "windows" {
		return
	}
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash not available")
	}

	startMarker := "# 4. Mount persistent secondary games disk"
	endMarker := "# 5. Install full desktop/graphics NVIDIA driver"
	startIdx := strings.Index(script, startMarker)
	endIdx := strings.Index(script, endMarker)
	if startIdx < 0 || endIdx <= startIdx {
		t.Fatalf("could not locate games disk section in bootstrap.sh")
	}
	diskSection := script[startIdx:endIdx]

	runDiskSection := func(t *testing.T, envVars []string, setup func(root string)) (string, string, error) {
		t.Helper()
		tmp := t.TempDir()
		binDir := filepath.Join(tmp, "bin")
		sysBlock := filepath.Join(tmp, "sys", "block")
		devDir := filepath.Join(tmp, "dev")
		gamesMount := filepath.Join(tmp, "home", "gamer", "Games")
		fstabPath := filepath.Join(tmp, "etc", "fstab")
		for _, d := range []string{binDir, sysBlock, filepath.Join(devDir, "disk", "by-id"), filepath.Dir(fstabPath)} {
			if err := os.MkdirAll(d, 0o755); err != nil {
				t.Fatalf("mkdir %s: %v", d, err)
			}
		}
		if err := os.WriteFile(fstabPath, []byte("# fstab\n"), 0o644); err != nil {
			t.Fatalf("write fstab: %v", err)
		}
		setup(tmp)

		// Rewrite system paths and block-device test (-b -> -e) for unprivileged sandbox execution.
		testScript := "#!/usr/bin/env bash\nset -euo pipefail\n" + diskSection
		replacer := strings.NewReplacer(
			"/dev/disk/by-id/google-cloudrig-games", filepath.Join(devDir, "disk", "by-id", "google-cloudrig-games"),
			"/sys/block/nvme*/device/model", filepath.Join(sysBlock, "nvme*", "device", "model"),
			`"/dev/$dev"`, `"`+devDir+`/$dev"`,
			"/home/gamer/Games", gamesMount,
			"/etc/fstab", fstabPath,
			"[ -b ", "[ -e ",
		)
		testScript = replacer.Replace(testScript)
		scriptPath := filepath.Join(tmp, "disk-test.sh")
		if err := os.WriteFile(scriptPath, []byte(testScript), 0o700); err != nil {
			t.Fatalf("write test script: %v", err)
		}

		cmd := exec.Command("bash", scriptPath)
		cmd.Env = append(os.Environ(), "PATH="+binDir+":"+os.Getenv("PATH"))
		cmd.Env = append(cmd.Env, envVars...)
		out, err := cmd.CombinedOutput()
		fstabBytes, _ := os.ReadFile(fstabPath)
		return string(out), string(fstabBytes), err
	}

	writeStub := func(t *testing.T, binDir, name, body string) {
		t.Helper()
		p := filepath.Join(binDir, name)
		if err := os.WriteFile(p, []byte("#!/usr/bin/env bash\n"+body+"\n"), 0o755); err != nil {
			t.Fatalf("write stub %s: %v", name, err)
		}
	}

	t.Run("AWS skips root EBS and ephemeral NVMe and mounts secondary EBS by UUID", func(t *testing.T) {
		var mountLogPath string
		out, fstab, err := runDiskSection(t, []string{
			"CLOUDRIG_EXPECT_GAMES_DISK=1",
			"CLOUDRIG_GAMES_DISK_TIMEOUT=2",
			"CLOUDRIG_GAMES_DISK_POLL_INTERVAL=1",
		}, func(root string) {
			binDir := filepath.Join(root, "bin")
			mountLogPath = filepath.Join(root, "mount.log")
			// Root disk: nvme0n1 (Amazon Elastic Block Store)
			_ = os.MkdirAll(filepath.Join(root, "sys", "block", "nvme0n1", "device"), 0o755)
			_ = os.WriteFile(filepath.Join(root, "sys", "block", "nvme0n1", "device", "model"), []byte("Amazon Elastic Block Store   \n"), 0o644)
			_ = os.WriteFile(filepath.Join(root, "dev", "nvme0n1"), []byte{}, 0o644)
			// Ephemeral NVMe: nvme1n1 (Amazon EC2 NVMe Instance Storage)
			_ = os.MkdirAll(filepath.Join(root, "sys", "block", "nvme1n1", "device"), 0o755)
			_ = os.WriteFile(filepath.Join(root, "sys", "block", "nvme1n1", "device", "model"), []byte("Amazon EC2 NVMe Instance Storage\n"), 0o644)
			_ = os.WriteFile(filepath.Join(root, "dev", "nvme1n1"), []byte{}, 0o644)
			// Persistent games EBS: nvme2n1 (Amazon Elastic Block Store)
			_ = os.MkdirAll(filepath.Join(root, "sys", "block", "nvme2n1", "device"), 0o755)
			_ = os.WriteFile(filepath.Join(root, "sys", "block", "nvme2n1", "device", "model"), []byte("Amazon Elastic Block Store\n"), 0o644)
			_ = os.WriteFile(filepath.Join(root, "dev", "nvme2n1"), []byte{}, 0o644)

			writeStub(t, binDir, "findmnt", `echo "/dev/nvme0n1p1"`)
			writeStub(t, binDir, "lsblk", `echo "nvme0n1"`)
			writeStub(t, binDir, "mountpoint", `exit 1`)
			writeStub(t, binDir, "blkid", `if [[ "$1" == "-s" ]]; then echo "11111111-2222-3333-4444-555555555555"; else exit 0; fi`)
			writeStub(t, binDir, "mount", fmt.Sprintf(`echo "$@" >> %q`, mountLogPath))
			writeStub(t, binDir, "resize2fs", `exit 0`)
			writeStub(t, binDir, "chown", `exit 0`)
		})
		if err != nil {
			t.Fatalf("expected AWS EBS detection to succeed, err=%v out=%s", err, out)
		}
		mountLog, _ := os.ReadFile(mountLogPath)
		if !strings.Contains(string(mountLog), "/dev/nvme2n1") {
			t.Fatalf("expected nvme2n1 to be mounted, got mount log: %s", string(mountLog))
		}
		if strings.Contains(string(mountLog), "nvme1n1") || strings.Contains(string(mountLog), "nvme0n1") {
			t.Fatalf("must not mount root or ephemeral NVMe disk, got mount log: %s", string(mountLog))
		}
		if !strings.Contains(fstab, "UUID=11111111-2222-3333-4444-555555555555") || strings.Contains(fstab, "nvme2n1") {
			t.Fatalf("expected UUID entry in fstab without device path, got:\n%s", fstab)
		}
	})

	t.Run("GCP google-cloudrig-games is detected first", func(t *testing.T) {
		var mountLogPath string
		out, fstab, err := runDiskSection(t, []string{"CLOUDRIG_EXPECT_GAMES_DISK=1"}, func(root string) {
			binDir := filepath.Join(root, "bin")
			mountLogPath = filepath.Join(root, "mount.log")
			_ = os.WriteFile(filepath.Join(root, "dev", "sdb"), []byte{}, 0o644)
			_ = os.Symlink(filepath.Join(root, "dev", "sdb"), filepath.Join(root, "dev", "disk", "by-id", "google-cloudrig-games"))

			writeStub(t, binDir, "findmnt", `echo "/dev/sda1"`)
			writeStub(t, binDir, "lsblk", `echo "sda"`)
			writeStub(t, binDir, "mountpoint", `exit 1`)
			writeStub(t, binDir, "blkid", `if [[ "$1" == "-s" ]]; then echo "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"; else exit 0; fi`)
			writeStub(t, binDir, "mount", fmt.Sprintf(`echo "$@" >> %q`, mountLogPath))
			writeStub(t, binDir, "resize2fs", `exit 0`)
			writeStub(t, binDir, "chown", `exit 0`)
		})
		if err != nil {
			t.Fatalf("expected GCP disk detection to succeed, err=%v out=%s", err, out)
		}
		mountLog, _ := os.ReadFile(mountLogPath)
		if !strings.Contains(string(mountLog), "google-cloudrig-games") {
			t.Fatalf("expected google-cloudrig-games to be mounted, got: %s", string(mountLog))
		}
		if !strings.Contains(fstab, "UUID=aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee") {
			t.Fatalf("expected UUID entry in fstab, got:\n%s", fstab)
		}
	})

	t.Run("mount failure stops bootstrap instead of succeeding silently", func(t *testing.T) {
		out, _, err := runDiskSection(t, []string{"CLOUDRIG_EXPECT_GAMES_DISK=1"}, func(root string) {
			binDir := filepath.Join(root, "bin")
			_ = os.MkdirAll(filepath.Join(root, "sys", "block", "nvme2n1", "device"), 0o755)
			_ = os.WriteFile(filepath.Join(root, "sys", "block", "nvme2n1", "device", "model"), []byte("Amazon Elastic Block Store\n"), 0o644)
			_ = os.WriteFile(filepath.Join(root, "dev", "nvme2n1"), []byte{}, 0o644)

			writeStub(t, binDir, "findmnt", `echo "/dev/nvme0n1p1"`)
			writeStub(t, binDir, "lsblk", `echo "nvme0n1"`)
			writeStub(t, binDir, "mountpoint", `exit 1`)
			writeStub(t, binDir, "blkid", `exit 0`)
			writeStub(t, binDir, "mount", `echo "mount failed" >&2; exit 32`)
		})
		if err == nil {
			t.Fatalf("expected mount failure to fail bootstrap, got nil (out=%s)", out)
		}
		if !strings.Contains(out, "Failed to mount persistent games disk") {
			t.Fatalf("expected clear mount failure message, got: %s", out)
		}
	})

	t.Run("polling times out when expected games disk is missing", func(t *testing.T) {
		out, _, err := runDiskSection(t, []string{
			"CLOUDRIG_EXPECT_GAMES_DISK=1",
			"CLOUDRIG_GAMES_DISK_TIMEOUT=1",
			"CLOUDRIG_GAMES_DISK_POLL_INTERVAL=1",
		}, func(root string) {
			binDir := filepath.Join(root, "bin")
			// Only ephemeral NVMe present — must not be accepted.
			_ = os.MkdirAll(filepath.Join(root, "sys", "block", "nvme1n1", "device"), 0o755)
			_ = os.WriteFile(filepath.Join(root, "sys", "block", "nvme1n1", "device", "model"), []byte("Amazon EC2 NVMe Instance Storage\n"), 0o644)
			_ = os.WriteFile(filepath.Join(root, "dev", "nvme1n1"), []byte{}, 0o644)

			writeStub(t, binDir, "findmnt", `echo "/dev/nvme0n1p1"`)
			writeStub(t, binDir, "lsblk", `echo "nvme0n1"`)
		})
		if err == nil {
			t.Fatalf("expected timeout failure when only ephemeral NVMe is present, got nil (out=%s)", out)
		}
		if !strings.Contains(out, "Expected persistent games disk was not detected") {
			t.Fatalf("expected timeout error message, got: %s", out)
		}
	})
}

func TestBuildWindowsBootstrapScriptGamesDiskFiltering(t *testing.T) {
	awsEnv := &config.Env{
		Values: map[string]string{
			"CLOUD_PROVIDER":    "aws",
			"AWS_GAMES_DISK_GB": "100",
			"SUNSHINE_PASS":     "StrongPass123!",
			"WIN_PASSWORD":      "StrongWinPass123!",
		},
	}
	awsPS := BuildWindowsBootstrapScript(awsEnv)
	for _, want := range []string{
		"$script:CurrentStep = 'games-disk'",
		"$expectGamesDisk = $true",
		"$isAws = $true",
		"if ($_.Number -le 0) { return $false }",
		"*EC2 NVMe Instance Storage*",
		"*Instance Storage*",
		"*Elastic Block Store*",
		"-like 'vol*'",
		"Expected persistent Games disk was not detected before timeout",
		"Set-Disk -Number $_.Number -IsOffline $false -ErrorAction Stop",
		"Set-Disk -Number $_.Number -IsReadOnly $false -ErrorAction Stop",
		"Format-Volume -FileSystem NTFS -NewFileSystemLabel 'Games' -Confirm:$false -ErrorAction Stop",
		"Resize-Partition -DiskNumber $diskNum -PartitionNumber $part.PartitionNumber -Size $max -ErrorAction Stop",
	} {
		if !strings.Contains(awsPS, want) {
			t.Fatalf("BuildWindowsBootstrapScript(aws) missing %q", want)
		}
	}

	// Ensure AWS Windows reinstall user-data stays within EC2's 16,384-byte limit.
	reinstall := BuildWindowsReinstallScript(awsEnv, false, awsPS)
	if len(reinstall) > 16384 {
		t.Fatalf("AWS Windows reinstall user-data is %d bytes, exceeding EC2 16384-byte limit", len(reinstall))
	}

	// GCP mode keeps GCP secondary disk handling intact while still excluding ephemeral Instance Storage.
	gcpEnv := &config.Env{
		Values: map[string]string{
			"CLOUD_PROVIDER":    "gcp",
			"GCP_GAMES_DISK_GB": "100",
			"SUNSHINE_PASS":     "StrongPass123!",
		},
	}
	gcpPS := BuildWindowsBootstrapScript(gcpEnv)
	if !strings.Contains(gcpPS, "$isAws = $false") || !strings.Contains(gcpPS, "$expectGamesDisk = $true") {
		t.Fatalf("expected GCP Windows bootstrap to set $isAws=$false and $expectGamesDisk=$true")
	}
	if !strings.Contains(gcpPS, "*EC2 NVMe Instance Storage*") {
		t.Fatalf("expected GCP Windows bootstrap to still guard against ephemeral Instance Storage")
	}
}

func TestResolveInstanceAndDiskZoneNormalizeAny(t *testing.T) {
	t.Run("ResolveInstanceZone normalizes case-insensitive any", func(t *testing.T) {
		for _, rawZone := range []string{"any", "ANY", "  Any  "} {
			var seenPaths []string
			c := newTestClient(func(req *http.Request) (*http.Response, error) {
				seenPaths = append(seenPaths, req.URL.Path)
				if strings.Contains(req.URL.Path, "/zones/any") || strings.Contains(req.URL.Path, "/zones/ANY") {
					t.Fatalf("unexpected literal any zone in request path: %s", req.URL.Path)
				}
				if strings.HasSuffix(req.URL.Path, "/aggregated/instances") {
					return jsonResponse(http.StatusOK, `{
						"items": {
							"zones/asia-southeast1-b": {
								"instances": [{"name": "secondary-vm", "zone": "https://www.googleapis.com/compute/v1/projects/test-proj/zones/asia-southeast1-b"}]
							}
						}
					}`), nil
				}
				t.Fatalf("unexpected request: %s %s", req.Method, req.URL.Path)
				return nil, nil
			})
			c.Zone = rawZone
			c.Region = ""

			gotZone, err := c.ResolveInstanceZone(context.Background(), "secondary-vm")
			if err != nil {
				t.Fatalf("ResolveInstanceZone(%q) error: %v", rawZone, err)
			}
			if gotZone != "asia-southeast1-b" || c.Zone != "asia-southeast1-b" {
				t.Fatalf("ResolveInstanceZone(%q) = %q (c.Zone=%q), want asia-southeast1-b", rawZone, gotZone, c.Zone)
			}
			if len(seenPaths) != 1 || !strings.HasSuffix(seenPaths[0], "/aggregated/instances") {
				t.Fatalf("expected aggregated instances lookup, got paths %v", seenPaths)
			}
		}
	})

	t.Run("ResolveDiskZone normalizes case-insensitive any", func(t *testing.T) {
		for _, rawZone := range []string{"any", "ANY", "  Any  "} {
			var seenPaths []string
			c := newTestClient(func(req *http.Request) (*http.Response, error) {
				seenPaths = append(seenPaths, req.URL.Path)
				if strings.Contains(req.URL.Path, "/zones/any") || strings.Contains(req.URL.Path, "/zones/ANY") {
					t.Fatalf("unexpected literal any zone in request path: %s", req.URL.Path)
				}
				if strings.HasSuffix(req.URL.Path, "/aggregated/disks") {
					return jsonResponse(http.StatusOK, `{
						"items": {
							"zones/us-central1-a": {
								"disks": [{"name": "secondary-vm-games", "zone": "https://www.googleapis.com/compute/v1/projects/test-proj/zones/us-central1-a"}]
							}
						}
					}`), nil
				}
				t.Fatalf("unexpected request: %s %s", req.Method, req.URL.Path)
				return nil, nil
			})
			c.Zone = rawZone
			c.Region = ""

			gotZone, err := c.ResolveDiskZone(context.Background(), "secondary-vm-games")
			if err != nil {
				t.Fatalf("ResolveDiskZone(%q) error: %v", rawZone, err)
			}
			if gotZone != "us-central1-a" || c.Zone != "us-central1-a" {
				t.Fatalf("ResolveDiskZone(%q) = %q (c.Zone=%q), want us-central1-a", rawZone, gotZone, c.Zone)
			}
			if len(seenPaths) != 1 || !strings.HasSuffix(seenPaths[0], "/aggregated/disks") {
				t.Fatalf("expected aggregated disks lookup, got paths %v", seenPaths)
			}
		}
	})

	t.Run("GetStatus normalizes literal any zone via resolveInstanceZone", func(t *testing.T) {
		c := newTestClient(func(req *http.Request) (*http.Response, error) {
			if strings.Contains(strings.ToLower(req.URL.Path), "/zones/any") {
				t.Fatalf("unexpected literal any zone in request path: %s", req.URL.Path)
			}
			switch {
			case strings.HasSuffix(req.URL.Path, "/aggregated/instances"):
				return jsonResponse(http.StatusOK, `{
					"items": {
						"zones/asia-southeast1-c": {
							"instances": [{"name": "secondary-vm", "zone": "https://www.googleapis.com/compute/v1/projects/test-proj/zones/asia-southeast1-c"}]
						}
					}
				}`), nil
			case strings.HasSuffix(req.URL.Path, "/zones/asia-southeast1-c/instances/secondary-vm"):
				return jsonResponse(http.StatusOK, `{
					"name": "secondary-vm",
					"status": "RUNNING",
					"machineType": "zones/asia-southeast1-c/machineTypes/g2-standard-4"
				}`), nil
			case strings.Contains(req.URL.Path, "/skus"):
				return jsonResponse(http.StatusOK, `{"skus":[]}`), nil
			default:
				t.Fatalf("unexpected request: %s %s", req.Method, req.URL.Path)
				return nil, nil
			}
		})
		c.Zone = "ANY"
		c.Region = ""

		st, err := c.GetStatus(context.Background(), "secondary-vm")
		if err != nil {
			t.Fatalf("GetStatus() error: %v", err)
		}
		if !st.Exists || st.Zone != "asia-southeast1-c" {
			t.Fatalf("unexpected status: %+v", st)
		}
	})
}

func TestLinuxWatchdogGraceWarningsAndCancellation(t *testing.T) {
	env := &config.Env{
		Values: map[string]string{
			"TAILSCALE_AUTH_KEY":     "tskey-auth-test",
			"TAILSCALE_HOSTNAME":     "cloudrig-box",
			"GAME_IDLE_MIN":          "15",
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

	const startMarker = "cat << 'WATCHDOG_EOF' > /usr/local/bin/cloudrig-idle-watchdog.sh\n"
	const endMarker = "\nWATCHDOG_EOF\n"
	start := strings.Index(script, startMarker)
	end := strings.Index(script, endMarker)
	if start < 0 || end <= start {
		t.Fatalf("failed to extract embedded Linux watchdog script")
	}
	watchdog := script[start+len(startMarker) : end]

	wantSubstrings := []string{
		"DISPLAY=:0",
		"runuser -u gamer",
		"notify-send",
		`wall "CloudRig: $msg"`,
		"/sbin/shutdown -h +2",
		"/sbin/shutdown -c",
		"$STATE/pending_max",
		"$STATE/warned_max",
		"$STATE/pending_idle",
		"$STATE/warned_idle",
		"max_sec - 300",
		"IDLE_LIMIT - 2",
	}
	for _, want := range wantSubstrings {
		if !strings.Contains(watchdog, want) {
			t.Errorf("Linux watchdog script missing expected substring %q", want)
		}
	}
	if strings.Contains(watchdog, "/sbin/shutdown -h now") {
		t.Errorf("Linux watchdog script must not use immediate '/sbin/shutdown -h now'")
	}

	if runtime.GOOS != "windows" {
		if bashPath, err := exec.LookPath("bash"); err == nil {
			cmd := exec.Command(bashPath, "-n")
			cmd.Stdin = strings.NewReader(watchdog)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("bash -n syntax check failed for Linux watchdog: %v\n%s", err, out)
			}
		}
	}
}

func TestWindowsWatchdogGraceWarnings(t *testing.T) {
	body := BuildWindowsWatchdogScript()
	wantSubstrings := []string{
		"function Send-WatchdogWarning",
		`& msg.exe * /TIME:120 "CloudRig: $msg"`,
		`& shutdown.exe /s /t 120 /d p:4:1 /c "cloudrig max session cap"`,
		`& shutdown.exe /s /t 120 /d p:4:1 /c "cloudrig idle watchdog"`,
		`& shutdown.exe /a`,
		"$pendingMaxFile",
		"$warnedMaxFile",
		"$pendingIdleFile",
		"$warnedIdleFile",
		"($maxSec - 300)",
		"($idleLimit - 2)",
	}
	for _, want := range wantSubstrings {
		if !strings.Contains(body, want) {
			t.Errorf("BuildWindowsWatchdogScript missing expected substring %q", want)
		}
	}
	if strings.Contains(body, "/t 0 /f") {
		t.Errorf("BuildWindowsWatchdogScript must not use immediate '/t 0 /f' shutdown")
	}
}

func TestBuildVDDSettingsPayloadAutoAndExpandedPresets(t *testing.T) {
	t.Run("expanded default catalog includes modern laptop, tall, and ultrawide presets", func(t *testing.T) {
		env := &config.Env{Values: map[string]string{
			"GAME_RES": "1920x1080",
			"GAME_FPS": "60",
		}}
		xmlOut, optOut := buildVDDSettingsPayload(env, func() (stream.DisplayMode, error) {
			t.Fatalf("detect should not be called when GAME_RES and GAME_FPS are explicit")
			return stream.DisplayMode{}, errors.New("unavailable")
		})
		for _, want := range []string{
			`<width>2880</width><height>1800</height>`,
			`<width>3024</width><height>1964</height>`,
			`<width>3840</width><height>2400</height>`,
			`<width>5120</width><height>1440</height>`,
			`<width>5120</width><height>2880</height>`,
		} {
			if !strings.Contains(xmlOut, want) {
				t.Errorf("vdd_settings.xml missing expanded preset %q", want)
			}
		}
		if !strings.Contains(optOut, "3024, 1964, 60") || !strings.Contains(optOut, "5120, 2880, 60") {
			t.Errorf("option.txt missing expanded presets")
		}
	})

	t.Run("GAME_RES=auto with explicit GAME_FPS seeds detected resolution without overriding FPS", func(t *testing.T) {
		env := &config.Env{Values: map[string]string{
			"GAME_RES": "auto",
			"GAME_FPS": "60",
		}}
		xmlOut, optOut := buildVDDSettingsPayload(env, func() (stream.DisplayMode, error) {
			return stream.DisplayMode{Width: 2256, Height: 1504, RefreshHz: 75}, nil
		})
		if !strings.Contains(xmlOut, `<width>2256</width><height>1504</height>`) {
			t.Errorf("expected detected 2256x1504 seeded in vdd_settings.xml")
		}
		if !strings.Contains(optOut, "2256, 1504, 60") {
			t.Errorf("expected detected 2256x1504 seeded in option.txt")
		}
		if strings.Contains(xmlOut, `<g_refresh_rate>75</g_refresh_rate>`) {
			t.Errorf("did not expect detected 75 Hz refresh rate when GAME_FPS is explicit 60")
		}
	})

	t.Run("GAME_RES=auto with GAME_FPS=auto seeds both detected resolution and refresh rate", func(t *testing.T) {
		env := &config.Env{Values: map[string]string{
			"GAME_RES": "auto",
			"GAME_FPS": "auto",
		}}
		xmlOut, optOut := buildVDDSettingsPayload(env, func() (stream.DisplayMode, error) {
			return stream.DisplayMode{Width: 2256, Height: 1504, RefreshHz: 75}, nil
		})
		if !strings.Contains(xmlOut, `<width>2256</width><height>1504</height>`) {
			t.Errorf("expected detected 2256x1504 seeded in vdd_settings.xml")
		}
		if !strings.Contains(xmlOut, `<g_refresh_rate>75</g_refresh_rate>`) {
			t.Errorf("expected detected 75 Hz refresh rate seeded in vdd_settings.xml")
		}
		if !strings.Contains(optOut, "2256, 1504, 75") {
			t.Errorf("expected detected 2256x1504@75 seeded in option.txt")
		}
	})
}
