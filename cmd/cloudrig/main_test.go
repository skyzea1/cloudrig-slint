package main

import (
	"bytes"
	"path/filepath"
	"strings"
	"testing"

	"github.com/skyzea1/cloudrig-slint/internal/config"
	"github.com/skyzea1/cloudrig-slint/internal/output"
)

func TestHandleConfigSetStdinJSON(t *testing.T) {
	envPath := filepath.Join(t.TempDir(), ".env")
	env := config.Load(envPath)

	var stdout, stderr bytes.Buffer
	out := &output.Out{Stdout: &stdout, Stderr: &stderr, JSON: true}

	stdin := strings.NewReader(`{"TAILSCALE_AUTH_KEY":"tskey-auth-from-stdin","SUNSHINE_PASS":"p@ss=with=equals","GCP_PROJECT":"my-proj"}`)
	rc := handleConfigWithStdin(env, []string{"set", "--stdin"}, stdin, out)
	if rc != 0 {
		t.Fatalf("expected rc=0, got %d (stderr=%s)", rc, stderr.String())
	}

	reloaded := config.Load(envPath)
	if got := reloaded.Get("TAILSCALE_AUTH_KEY"); got != "tskey-auth-from-stdin" {
		t.Fatalf("TAILSCALE_AUTH_KEY = %q, want tskey-auth-from-stdin", got)
	}
	if got := reloaded.Get("SUNSHINE_PASS"); got != "p@ss=with=equals" {
		t.Fatalf("SUNSHINE_PASS = %q, want p@ss=with=equals", got)
	}
	if got := reloaded.Get("GCP_PROJECT"); got != "my-proj" {
		t.Fatalf("GCP_PROJECT = %q, want my-proj", got)
	}
}

func TestHandleConfigSetStdinKVLinesAndAtomicReject(t *testing.T) {
	envPath := filepath.Join(t.TempDir(), ".env")
	env := config.Load(envPath)

	var stdout, stderr bytes.Buffer
	out := &output.Out{Stdout: &stdout, Stderr: &stderr, JSON: true}

	kvInput := "# comment\nGITHUB_TOKEN=github_pat_abc123\nGAME_FPS=120\n"
	rc := handleConfigWithStdin(env, []string{"set", "--stdin"}, strings.NewReader(kvInput), out)
	if rc != 0 {
		t.Fatalf("expected rc=0 for KV lines, got %d (stderr=%s)", rc, stderr.String())
	}

	// Atomic rejection: invalid GAME_IDLE_MIN must prevent GITHUB_TOKEN from changing
	badInput := `{"GITHUB_TOKEN":"should-not-persist","GAME_IDLE_MIN":"1"}`
	rc = handleConfigWithStdin(env, []string{"set", "--stdin"}, strings.NewReader(badInput), out)
	if rc == 0 {
		t.Fatal("expected non-zero rc when batch contains invalid setting")
	}

	reloaded := config.Load(envPath)
	if got := reloaded.Get("GITHUB_TOKEN"); got != "github_pat_abc123" {
		t.Fatalf("GITHUB_TOKEN = %q, want github_pat_abc123 (atomic rollback failed)", got)
	}
	if got := reloaded.Get("GAME_FPS"); got != "120" {
		t.Fatalf("GAME_FPS = %q, want 120", got)
	}
}
