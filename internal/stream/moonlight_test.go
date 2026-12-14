package stream

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

const (
	moonlightHelperModeEnv  = "CLOUDRIG_MOONLIGHT_TEST_HELPER"
	moonlightHelperReadyEnv = "CLOUDRIG_MOONLIGHT_TEST_READY_FILE"
)

func TestMain(m *testing.M) {
	switch os.Getenv(moonlightHelperModeEnv) {
	case "exit0":
		os.Exit(0)
	case "exit1":
		os.Exit(1)
	case "sleep":
		if readyFile := os.Getenv(moonlightHelperReadyEnv); readyFile != "" {
			_ = os.WriteFile(readyFile, []byte("ready"), 0o600)
		}
		time.Sleep(30 * time.Second)
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func TestLaunchMoonlightPreLaunchFailureNotMoonlightExitError(t *testing.T) {
	orig := findMoonlightFunc
	t.Cleanup(func() { findMoonlightFunc = orig })
	findMoonlightFunc = func() string { return "" }

	err := LaunchMoonlightWithContext(context.Background(), LaunchOptions{
		Host:        "100.88.14.9",
		WaitForExit: true,
	})
	if err == nil {
		t.Fatal("expected error when moonlight binary is missing")
	}
	var exitErr *MoonlightExitError
	if errors.As(err, &exitErr) {
		t.Fatalf("missing binary should be a pre-launch error, not *MoonlightExitError: %v", err)
	}
	if !strings.Contains(strings.ToLower(err.Error()), "not found") {
		t.Fatalf("expected 'not found' in error message, got %q", err.Error())
	}
}

func TestLaunchMoonlightCleanExit(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable() failed: %v", err)
	}
	t.Setenv(moonlightHelperModeEnv, "exit0")

	orig := findMoonlightFunc
	t.Cleanup(func() { findMoonlightFunc = orig })
	findMoonlightFunc = func() string { return exe }

	err = LaunchMoonlightWithContext(context.Background(), LaunchOptions{
		Host:        "100.88.14.9",
		WaitForExit: true,
	})
	if err != nil {
		t.Fatalf("expected nil on clean exit, got %v", err)
	}
}

func TestLaunchMoonlightPostLaunchExitClassified(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable() failed: %v", err)
	}
	t.Setenv(moonlightHelperModeEnv, "exit1")

	orig := findMoonlightFunc
	t.Cleanup(func() { findMoonlightFunc = orig })
	findMoonlightFunc = func() string { return exe }

	err = LaunchMoonlightWithContext(context.Background(), LaunchOptions{
		Host:        "100.88.14.9",
		WaitForExit: true,
	})
	if err == nil {
		t.Fatal("expected error when moonlight exits non-zero")
	}
	var exitErr *MoonlightExitError
	if !errors.As(err, &exitErr) {
		t.Fatalf("expected *MoonlightExitError, got %T: %v", err, err)
	}
	if exitErr.Cancelled {
		t.Fatalf("expected Cancelled=false for non-zero exit")
	}
}

func TestLaunchMoonlightCancelledClassified(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable() failed: %v", err)
	}
	readyFile := filepath.Join(t.TempDir(), "ready")
	t.Setenv(moonlightHelperModeEnv, "sleep")
	t.Setenv(moonlightHelperReadyEnv, readyFile)

	orig := findMoonlightFunc
	t.Cleanup(func() { findMoonlightFunc = orig })
	findMoonlightFunc = func() string { return exe }

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	go func() {
		deadline := time.Now().Add(10 * time.Second)
		for time.Now().Before(deadline) {
			if _, statErr := os.Stat(readyFile); statErr == nil {
				cancel()
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		cancel()
	}()

	err = LaunchMoonlightWithContext(ctx, LaunchOptions{
		Host:        "100.88.14.9",
		WaitForExit: true,
	})
	if err == nil {
		t.Fatal("expected error on cancelled context")
	}
	var exitErr *MoonlightExitError
	if !errors.As(err, &exitErr) {
		t.Fatalf("expected *MoonlightExitError, got %T: %v", err, err)
	}
	if !exitErr.Cancelled {
		t.Fatalf("expected Cancelled=true when context is cancelled during wait, got %+v", exitErr)
	}
}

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
