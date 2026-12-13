package config

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestValidateAndSave(t *testing.T) {
	if msg := Validate("GCP_NETWORK_TIER", "STANDARD"); msg != "" {
		t.Fatalf("expected STANDARD valid, got %q", msg)
	}
	if msg := Validate("GCP_NETWORK_TIER", "INVALID"); msg == "" {
		t.Fatalf("expected INVALID rejected")
	}
	if msg := Validate("GAME_IDLE_MIN", "3"); msg == "" {
		t.Fatalf("expected idle < 5 rejected")
	}
	if msg := Validate("GAME_AUTO_STOP_ON_EXIT", "1"); msg != "" {
		t.Fatalf("expected GAME_AUTO_STOP_ON_EXIT=1 valid, got %q", msg)
	}
	if msg := Validate("GAME_AUTO_STOP_ON_EXIT", "2"); msg == "" {
		t.Fatalf("expected GAME_AUTO_STOP_ON_EXIT=2 rejected")
	}
	if msg := Validate("GAME_DISPLAY_MODE", "borderless"); msg != "" {
		t.Fatalf("expected borderless valid, got %q", msg)
	}
	if msg := Validate("GAME_VIDEO_CODEC", "AV1"); msg != "" {
		t.Fatalf("expected AV1 valid, got %q", msg)
	}
	if msg := Validate("GAME_PERF_OVERLAY", "1"); msg != "" {
		t.Fatalf("expected GAME_PERF_OVERLAY=1 valid, got %q", msg)
	}
	if msg := Validate("GCP_PROJECT", "demo\nEVIL=1"); msg == "" {
		t.Fatalf("expected newline injection rejected")
	}

	tmp := filepath.Join(t.TempDir(), ".env")
	env := Load(tmp)
	if err := env.Set("GCP_PROJECT", "demo-proj"); err != nil {
		t.Fatalf("set GCP_PROJECT: %v", err)
	}
	if err := env.Set("OWN_HOST", "home-rig"); err != nil {
		t.Fatalf("set OWN_HOST: %v", err)
	}
	if err := env.Set("GCP_PROJECT", "bad\r\nvalue"); err == nil {
		t.Fatalf("expected Set to reject newline value")
	}
	reloaded := Load(tmp)
	if got := reloaded.Get("GCP_PROJECT"); got != "demo-proj" {
		t.Fatalf("got %q, want demo-proj", got)
	}
	if got := reloaded.Get("OWN_HOST"); got != "home-rig" {
		t.Fatalf("got %q, want home-rig", got)
	}
	if got := reloaded.Get("GAME_AUTO_STOP_ON_EXIT"); got != "1" {
		t.Fatalf("expected default GAME_AUTO_STOP_ON_EXIT=1, got %q", got)
	}
}

func TestSetBatchAndRepeatedSave(t *testing.T) {
	tmp := filepath.Join(t.TempDir(), ".env")
	env := Load(tmp)

	// First batch write (creates .env)
	err := env.SetBatch([][2]string{
		{"GCP_PROJECT", "cloudrig-test-1"},
		{"VM_OS_MODE", "windows"},
		{"GAME_RES", "2560x1440"},
		{"GAME_FPS", "120"},
		{"GAME_BITRATE_KBPS", "30000"},
	})
	if err != nil {
		t.Fatalf("first SetBatch failed: %v", err)
	}

	// Second batch write (overwrites existing .env — exercises Windows rename/chmod path)
	err = env.SetBatch([][2]string{
		{"GCP_PROJECT", "cloudrig-test-2"},
		{"GAME_VIDEO_CODEC", "AV1"},
		{"GITHUB_TOKEN", "github_pat_example123"},
	})
	if err != nil {
		t.Fatalf("second SetBatch overwrite failed: %v", err)
	}

	// Reject batch atomically if any key is invalid
	if err := env.SetBatch([][2]string{
		{"GCP_PROJECT", "should-not-persist"},
		{"GAME_IDLE_MIN", "1"},
	}); err == nil {
		t.Fatalf("expected SetBatch with invalid GAME_IDLE_MIN to fail")
	}

	reloaded := Load(tmp)
	if got := reloaded.Get("GCP_PROJECT"); got != "cloudrig-test-2" {
		t.Fatalf("GCP_PROJECT = %q, want cloudrig-test-2", got)
	}
	if got := reloaded.Get("VM_OS_MODE"); got != "windows" {
		t.Fatalf("VM_OS_MODE = %q, want windows", got)
	}
	if got := reloaded.Get("GAME_VIDEO_CODEC"); got != "AV1" {
		t.Fatalf("GAME_VIDEO_CODEC = %q, want AV1", got)
	}
	if got := reloaded.Get("GITHUB_TOKEN"); got != "github_pat_example123" {
		t.Fatalf("GITHUB_TOKEN = %q, want github_pat_example123", got)
	}
}

func TestNoHardcodedPasswordDefaultAndEnsureProvisioningSecrets(t *testing.T) {
	tmp := filepath.Join(t.TempDir(), ".env")
	env := Load(tmp)
	if got := env.Get("SUNSHINE_PASS"); got != "" {
		t.Fatalf("expected empty default SUNSHINE_PASS, got %q", got)
	}
	if got := env.Get("WIN_PASSWORD"); got != "" {
		t.Fatalf("expected empty default WIN_PASSWORD, got %q", got)
	}

	// Linux VM creation generates SUNSHINE_PASS and persists with 0600 permissions
	if err := env.EnsureProvisioningSecrets(false); err != nil {
		t.Fatalf("EnsureProvisioningSecrets(false): %v", err)
	}
	sunPass := env.Get("SUNSHINE_PASS")
	if len(sunPass) < 16 || sunPass == "cloudrig-pass" {
		t.Fatalf("expected strong random SUNSHINE_PASS, got %q", sunPass)
	}
	if env.Get("WIN_PASSWORD") != "" {
		t.Fatalf("did not expect WIN_PASSWORD generated for Linux VM, got %q", env.Get("WIN_PASSWORD"))
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(tmp)
		if err != nil {
			t.Fatalf("stat .env: %v", err)
		}
		if info.Mode().Perm() != 0o600 {
			t.Fatalf("expected .env mode 0600, got %04o", info.Mode().Perm())
		}
	}

	// Windows VM creation preserves existing SUNSHINE_PASS and generates WIN_PASSWORD
	if err := env.EnsureProvisioningSecrets(true); err != nil {
		t.Fatalf("EnsureProvisioningSecrets(true): %v", err)
	}
	if env.Get("SUNSHINE_PASS") != sunPass {
		t.Fatalf("expected existing SUNSHINE_PASS preserved")
	}
	winPass := env.Get("WIN_PASSWORD")
	if len(winPass) < 16 || winPass == "CloudRig2026!" || winPass == "cloudrig-pass" {
		t.Fatalf("expected strong random WIN_PASSWORD, got %q", winPass)
	}

	// Reloading from disk preserves both custom/generated passwords
	reloaded := Load(tmp)
	if reloaded.Get("SUNSHINE_PASS") != sunPass || reloaded.Get("WIN_PASSWORD") != winPass {
		t.Fatalf("reloaded passwords did not match persisted values")
	}
	if strings.ContainsAny(sunPass+winPass, " \t\r\n'\"") {
		t.Fatalf("generated passwords must not contain whitespace or quotes")
	}
}
