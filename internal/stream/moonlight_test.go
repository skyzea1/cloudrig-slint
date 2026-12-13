package stream

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestValidateHost(t *testing.T) {
	valid := []string{
		"cloudrig-box",
		"home-rig",
		"cloudrig-box.tailnet.ts.net",
		"gaming-pc.local",
		"192.168.1.42",
		"100.64.0.5",
		"127.0.0.1",
		"::1",
		"[::1]",
		"fd7a:115c:a1e0::1",
		"[fd7a:115c:a1e0::1]",
	}
	for _, h := range valid {
		if err := ValidateHost(h); err != nil {
			t.Errorf("ValidateHost(%q) = %v, want nil", h, err)
		}
	}

	invalid := []string{
		"",
		"--help",
		"-4",
		"-",
		"host with spaces",
		"host;rm -rf /",
		"host\n--help",
		"host\x00name",
		"[not-an-ip]",
		"-leading.dash",
	}
	for _, h := range invalid {
		if err := ValidateHost(h); err == nil {
			t.Errorf("ValidateHost(%q) = nil, want error", h)
		}
	}
}

func TestResolveTailscaleIPUsesOptionDelimiterAndRejectsFlags(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell mock used in Linux/macOS test environment")
	}
	dir := t.TempDir()
	logPath := filepath.Join(dir, "tailscale.log")
	mockBin := filepath.Join(dir, "tailscale")
	script := `#!/bin/sh
printf 'CALL:' >> "$MOCK_TS_LOG"
for arg in "$@"; do
  printf ' [%s]' "$arg" >> "$MOCK_TS_LOG"
done
printf '\n' >> "$MOCK_TS_LOG"
echo "100.64.0.42"
`
	if err := os.WriteFile(mockBin, []byte(script), 0o755); err != nil {
		t.Fatalf("write mock tailscale: %v", err)
	}
	t.Setenv("MOCK_TS_LOG", logPath)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))

	// Leading-dash value must be rejected before invoking tailscale.
	if got := ResolveTailscaleIP(context.Background(), "--help"); got != "" {
		t.Fatalf("expected empty result for --help, got %q", got)
	}
	if data, err := os.ReadFile(logPath); err == nil && len(data) > 0 {
		t.Fatalf("expected tailscale not to run for --help, got:\n%s", string(data))
	}

	// Valid hostname must pass '--' before hostname.
	got := ResolveTailscaleIP(context.Background(), "cloudrig-box")
	if got != "100.64.0.42" {
		t.Fatalf("ResolveTailscaleIP(cloudrig-box) = %q, want 100.64.0.42", got)
	}
	rawLog, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("read mock tailscale log: %v", err)
	}
	if !strings.Contains(string(rawLog), "[ip] [-4] [--] [cloudrig-box]") {
		t.Fatalf("expected option delimiter '--' before hostname, got:\n%s", string(rawLog))
	}
}

func TestLaunchMoonlightRejectsInvalidHostAndAllowsValidHost(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell mock used in Linux/macOS test environment")
	}
	dir := t.TempDir()
	logPath := filepath.Join(dir, "moonlight.log")
	mockBin := filepath.Join(dir, "moonlight")
	script := `#!/bin/sh
printf 'CALL:' >> "$MOCK_ML_LOG"
for arg in "$@"; do
  printf ' [%s]' "$arg" >> "$MOCK_ML_LOG"
done
printf '\n' >> "$MOCK_ML_LOG"
`
	if err := os.WriteFile(mockBin, []byte(script), 0o755); err != nil {
		t.Fatalf("write mock moonlight: %v", err)
	}
	t.Setenv("MOCK_ML_LOG", logPath)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))

	for _, badHost := range []string{"", "--help", "-fullscreen", "bad host"} {
		err := LaunchMoonlightWithContext(context.Background(), LaunchOptions{
			Host:        badHost,
			WaitForExit: true,
		})
		if err == nil {
			t.Errorf("expected LaunchMoonlightWithContext to reject host %q", badHost)
		}
	}
	if data, err := os.ReadFile(logPath); err == nil && len(data) > 0 {
		t.Fatalf("expected moonlight not to run for invalid hosts, got:\n%s", string(data))
	}

	if err := LaunchMoonlightWithContext(context.Background(), LaunchOptions{
		Host:        "100.64.0.42",
		Resolution:  "1920x1080",
		FPS:         60,
		BitrateKbps: 20000,
		WaitForExit: true,
	}); err != nil {
		t.Fatalf("expected valid host to launch moonlight, got: %v", err)
	}
	rawLog, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("read mock moonlight log: %v", err)
	}
	if !strings.Contains(string(rawLog), "[stream] [100.64.0.42] [Desktop]") {
		t.Fatalf("unexpected moonlight argv log:\n%s", string(rawLog))
	}
}
