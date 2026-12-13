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

func writeFakeMoonlightScript(t *testing.T, body string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("shell script helper test runs on POSIX systems")
	}
	dir := t.TempDir()
	p := filepath.Join(dir, "moonlight-fake")
	if err := os.WriteFile(p, []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
		t.Fatalf("write fake moonlight: %v", err)
	}
	return p
}

func TestLaunchMoonlightMissingBinaryIsPreLaunchError(t *testing.T) {
	orig := findMoonlightFunc
	t.Cleanup(func() { findMoonlightFunc = orig })
	findMoonlightFunc = func() string { return "" }

	err := LaunchMoonlightWithContext(context.Background(), LaunchOptions{
		Host:        "100.64.0.1",
		WaitForExit: true,
	})
	if err == nil {
		t.Fatal("expected error when moonlight binary is missing")
	}
	var exitErr *MoonlightExitError
	if errors.As(err, &exitErr) {
		t.Fatalf("missing binary must be a pre-launch error, not *MoonlightExitError: %v", err)
	}
	if !strings.Contains(strings.ToLower(err.Error()), "not found") {
		t.Fatalf("expected 'not found' in error message, got %q", err.Error())
	}
}

func TestLaunchMoonlightCleanExit(t *testing.T) {
	script := writeFakeMoonlightScript(t, "exit 0")
	orig := findMoonlightFunc
	t.Cleanup(func() { findMoonlightFunc = orig })
	findMoonlightFunc = func() string { return script }

	err := LaunchMoonlightWithContext(context.Background(), LaunchOptions{
		Host:        "100.64.0.1",
		WaitForExit: true,
	})
	if err != nil {
		t.Fatalf("expected nil on clean exit, got %v", err)
	}
}

func TestLaunchMoonlightNonZeroExitReturnsExitError(t *testing.T) {
	script := writeFakeMoonlightScript(t, "exit 42")
	orig := findMoonlightFunc
	t.Cleanup(func() { findMoonlightFunc = orig })
	findMoonlightFunc = func() string { return script }

	err := LaunchMoonlightWithContext(context.Background(), LaunchOptions{
		Host:        "100.64.0.1",
		WaitForExit: true,
	})
	if err == nil {
		t.Fatal("expected error on non-zero exit")
	}
	var exitErr *MoonlightExitError
	if !errors.As(err, &exitErr) {
		t.Fatalf("expected *MoonlightExitError, got %T (%v)", err, err)
	}
	if exitErr.Cancelled {
		t.Fatal("expected Cancelled=false for non-zero exit without signal")
	}
}

func TestLaunchMoonlightContextCancelReturnsCancelledExitError(t *testing.T) {
	script := writeFakeMoonlightScript(t, "sleep 10")
	orig := findMoonlightFunc
	t.Cleanup(func() { findMoonlightFunc = orig })
	findMoonlightFunc = func() string { return script }

	ctx, cancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
	defer cancel()

	err := LaunchMoonlightWithContext(ctx, LaunchOptions{
		Host:        "100.64.0.1",
		WaitForExit: true,
	})
	if err == nil {
		t.Fatal("expected error when cancelled")
	}
	var exitErr *MoonlightExitError
	if !errors.As(err, &exitErr) {
		t.Fatalf("expected *MoonlightExitError on cancel after start, got %T (%v)", err, err)
	}
	if !exitErr.Cancelled {
		t.Fatal("expected Cancelled=true when context cancelled after start")
	}
}
