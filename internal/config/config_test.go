package config

import (
	"path/filepath"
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

func TestIsSecretKey(t *testing.T) {
	for _, k := range []string{"WIN_PASSWORD", "GITHUB_TOKEN", "TAILSCALE_AUTH_KEY", "SUNSHINE_PASS", "github_token", " sunshine_pass "} {
		if !IsSecretKey(k) {
			t.Fatalf("expected IsSecretKey(%q) = true", k)
		}
	}
	for _, k := range []string{"GCP_PROJECT", "SUNSHINE_USER", "TAILSCALE_HOSTNAME", "UNKNOWN_KEY", ""} {
		if IsSecretKey(k) {
			t.Fatalf("expected IsSecretKey(%q) = false", k)
		}
	}
}
