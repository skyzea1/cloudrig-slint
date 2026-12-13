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

	payload := `{"GITHUB_TOKEN":"ghp_secret123","WIN_PASSWORD":"my-win-pass","GAME_FPS":"120"}`
	rc := handleConfigWithStdin(env, []string{"set", "--stdin-json"}, strings.NewReader(payload), out)
	if rc != 0 {
		t.Fatalf("expected rc=0, got %d (stderr=%s)", rc, stderr.String())
	}

	reloaded := config.Load(envPath)
	if got := reloaded.Get("GITHUB_TOKEN"); got != "ghp_secret123" {
		t.Fatalf("GITHUB_TOKEN = %q, want %q", got, "ghp_secret123")
	}
	if got := reloaded.Get("WIN_PASSWORD"); got != "my-win-pass" {
		t.Fatalf("WIN_PASSWORD = %q, want %q", got, "my-win-pass")
	}
	if got := reloaded.Get("GAME_FPS"); got != "120" {
		t.Fatalf("GAME_FPS = %q, want %q", got, "120")
	}
}

func TestHandleConfigSetStdinJSONErrors(t *testing.T) {
	cases := []struct {
		name    string
		args    []string
		payload string
	}{
		{name: "invalid_json", args: []string{"set", "--stdin-json"}, payload: `{not json`},
		{name: "null_json", args: []string{"set", "--stdin-json"}, payload: `null`},
		{name: "array_json", args: []string{"set", "--stdin-json"}, payload: `["a","b"]`},
		{name: "empty_key", args: []string{"set", "--stdin-json"}, payload: `{"   ":"val"}`},
		{name: "validation_error", args: []string{"set", "--stdin-json"}, payload: `{"GAME_FPS":"not-a-number"}`},
		{name: "extra_args", args: []string{"set", "--stdin-json", "FOO=bar"}, payload: `{"GAME_FPS":"60"}`},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			envPath := filepath.Join(t.TempDir(), ".env")
			env := config.Load(envPath)
			var stdout, stderr bytes.Buffer
			out := &output.Out{Stdout: &stdout, Stderr: &stderr, JSON: true}

			rc := handleConfigWithStdin(env, tc.args, strings.NewReader(tc.payload), out)
			if rc == 0 {
				t.Fatalf("expected non-zero rc for %s, got 0", tc.name)
			}
		})
	}
}

func TestHandleConfigSetLegacyCLISyntax(t *testing.T) {
	envPath := filepath.Join(t.TempDir(), ".env")
	env := config.Load(envPath)
	var stdout, stderr bytes.Buffer
	out := &output.Out{Stdout: &stdout, Stderr: &stderr, JSON: false}

	// Single KEY VALUE syntax
	if rc := handleConfigWithStdin(env, []string{"set", "GAME_FPS", "90"}, strings.NewReader(""), out); rc != 0 {
		t.Fatalf("KEY VALUE syntax failed: rc=%d stderr=%s", rc, stderr.String())
	}
	// Batch KEY=VALUE syntax
	if rc := handleConfigWithStdin(env, []string{"set", "GAME_RES=2560x1440", "CLOUD_PROVIDER=aws"}, strings.NewReader(""), out); rc != 0 {
		t.Fatalf("KEY=VALUE syntax failed: rc=%d stderr=%s", rc, stderr.String())
	}

	reloaded := config.Load(envPath)
	if got := reloaded.Get("GAME_FPS"); got != "90" {
		t.Fatalf("GAME_FPS = %q, want 90", got)
	}
	if got := reloaded.Get("GAME_RES"); got != "2560x1440" {
		t.Fatalf("GAME_RES = %q, want 2560x1440", got)
	}
	if got := reloaded.Get("CLOUD_PROVIDER"); got != "aws" {
		t.Fatalf("CLOUD_PROVIDER = %q, want aws", got)
	}
}
