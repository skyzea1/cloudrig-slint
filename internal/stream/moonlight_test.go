package stream

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

const (
	moonlightHelperModeEnv  = "CLOUDRIG_MOONLIGHT_TEST_HELPER"
	moonlightHelperReadyEnv = "CLOUDRIG_MOONLIGHT_TEST_READY_FILE"
)

func TestMain(m *testing.M) {
	switch os.Getenv(moonlightHelperModeEnv) {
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
