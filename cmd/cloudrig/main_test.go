package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/skyzea1/cloudrig-slint/internal/aws"
	"github.com/skyzea1/cloudrig-slint/internal/config"
	"github.com/skyzea1/cloudrig-slint/internal/gcp"
	"github.com/skyzea1/cloudrig-slint/internal/output"
	"github.com/skyzea1/cloudrig-slint/internal/stream"
)

func TestParseTargetFlags(t *testing.T) {
	tests := []struct {
		name string
		args []string
		want targetFlags
	}{
		{
			name: "empty args preserve default behavior",
			args: nil,
			want: targetFlags{},
		},
		{
			name: "gcp name and zone",
			args: []string{"--name", "cloudrig-dev-l4", "--zone", "asia-southeast1-b"},
			want: targetFlags{
				Name: "cloudrig-dev-l4",
				Zone: "asia-southeast1-b",
			},
		},
		{
			name: "gcp image create with name zone and image-name",
			args: []string{"--name", "cloudrig-dev-l4", "--zone", "us-central1-a", "--image-name", "win11-baked"},
			want: targetFlags{
				Name:      "cloudrig-dev-l4",
				Zone:      "us-central1-a",
				ImageName: "win11-baked",
			},
		},
		{
			name: "aws instance id and include disks",
			args: []string{"--include-disks", "--instance-id", "i-0123456789abcdef0"},
			want: targetFlags{
				InstanceID: "i-0123456789abcdef0",
				IncludeAll: true,
			},
		},
		{
			name: "trims surrounding whitespace",
			args: []string{"--name", "  vm-2  ", "--zone", "  asia-east1-a  ", "--instance-id", "  i-abc  "},
			want: targetFlags{
				Name:       "vm-2",
				Zone:       "asia-east1-a",
				InstanceID: "i-abc",
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := parseTargetFlags(tc.args)
			if got != tc.want {
				t.Fatalf("parseTargetFlags(%v) = %+v, want %+v", tc.args, got, tc.want)
			}
		})
	}
}

func TestResolveLaunchDisplay(t *testing.T) {
	t.Run("auto uses detected monitor resolution and refresh rate", func(t *testing.T) {
		env := &config.Env{Values: map[string]string{
			"GAME_RES": "auto",
			"GAME_FPS": "60",
		}}
		res, fps := resolveLaunchDisplay(env, func() (stream.DisplayMode, bool) {
			return stream.DisplayMode{Width: 3440, Height: 1440, RefreshHz: 144}, true
		})
		if res != "3440x1440" || fps != 144 {
			t.Fatalf("got %s@%d, want 3440x1440@144", res, fps)
		}
	})

	t.Run("auto falls back cleanly when detection fails", func(t *testing.T) {
		env := &config.Env{Values: map[string]string{
			"GAME_RES": "auto",
			"GAME_FPS": "120",
		}}
		res, fps := resolveLaunchDisplay(env, func() (stream.DisplayMode, bool) {
			return stream.DisplayMode{}, false
		})
		if res != "1920x1080" || fps != 120 {
			t.Fatalf("got %s@%d, want 1920x1080@120", res, fps)
		}
	})

	t.Run("explicit custom resolution keeps configured FPS", func(t *testing.T) {
		env := &config.Env{Values: map[string]string{
			"GAME_RES": "1920x1200",
			"GAME_FPS": "90",
		}}
		called := false
		res, fps := resolveLaunchDisplay(env, func() (stream.DisplayMode, bool) {
			called = true
			return stream.DisplayMode{Width: 3840, Height: 2160, RefreshHz: 60}, true
		})
		if called {
			t.Fatalf("expected detect not to be called for explicit GAME_RES")
		}
		if res != "1920x1200" || fps != 90 {
			t.Fatalf("got %s@%d, want 1920x1200@90", res, fps)
		}
	})
}

func TestBuildFallbackGCPQuotaReport(t *testing.T) {
	env := &config.Env{
		Values: map[string]string{
			"GCP_PROJECT": "demo-project",
			"GCP_ZONE":    "asia-southeast1-b",
		},
	}
	rep := buildFallbackGCPQuotaReport(env, "missing credentials")

	raw, err := json.Marshal(rep)
	if err != nil {
		t.Fatalf("marshal fallback QuotaReport: %v", err)
	}

	var decoded gcp.QuotaReport
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal fallback QuotaReport: %v", err)
	}
	if decoded.Provider != "gcp" {
		t.Fatalf("provider = %q, want gcp", decoded.Provider)
	}
	if decoded.AllOK {
		t.Fatalf("all_ok = true, want false")
	}
	if decoded.Project != "demo-project" || decoded.Region != "asia-southeast1" {
		t.Fatalf("unexpected project/region: %+v", decoded)
	}
	if len(decoded.Quotas) != 3 {
		t.Fatalf("len(quotas) = %d, want 3", len(decoded.Quotas))
	}
	if decoded.Quotas[0].Metric != "GPUS_ALL_REGIONS" || decoded.Quotas[0].Scope != "global" {
		t.Fatalf("unexpected first quota item: %+v", decoded.Quotas[0])
	}
	if decoded.Quotas[1].Scope != "asia-southeast1" {
		t.Fatalf("unexpected regional scope: %+v", decoded.Quotas[1])
	}
	if len(decoded.Warnings) != 1 || decoded.Warnings[0] != "missing credentials" {
		t.Fatalf("unexpected warnings: %+v", decoded.Warnings)
	}
}

func TestExtractSerialBootstrapLinesAWSConsole(t *testing.T) {
	raw := strings.Join([]string{
		"BIOS boot complete",
		"[cloudrig] Starting Windows 11 Pro conversion via bin456789/reinstall...",
		"[cloudrig] Staging Windows gaming bootstrap script for first boot...",
		"EC2Launch: running SetupComplete.cmd",
		"[cloudrig] Bootstrap complete",
	}, "\r\n")

	ready, failed, lines := parseSerialBootstrapStatus(raw)
	if !ready || failed {
		t.Fatalf("expected ready=true failed=false for AWS console output, got ready=%v failed=%v", ready, failed)
	}
	if len(lines) != 4 {
		t.Fatalf("expected 4 relevant lines, got %d: %#v", len(lines), lines)
	}
}

func TestParseSerialBootstrapStatusFailureAndNoFalsePositive(t *testing.T) {
	raw := strings.Join([]string{
		"Remove-Item -Path 'C:\\cloudrig-ready' -Force -ErrorAction SilentlyContinue",
		"[cloudrig] Installing virtual-display-driver...",
		"[cloudrig] Bootstrap failed: step=virtual-display-driver exit_code=1603 error=Installer failed",
	}, "\r\n")

	ready, failed, lines := parseSerialBootstrapStatus(raw)
	if ready {
		t.Fatalf("expected ready=false when bootstrap failed")
	}
	if !failed {
		t.Fatalf("expected failed=true when bootstrap failed marker is present")
	}
	if len(lines) == 0 {
		t.Fatalf("expected non-empty relevant lines")
	}
}

func TestHandleConfigSetStdinKV(t *testing.T) {
	envPath := filepath.Join(t.TempDir(), ".env")
	env := config.Load(envPath)
	var stdout, stderr bytes.Buffer
	out := &output.Out{Stdout: &stdout, Stderr: &stderr, JSON: true}

	payload := strings.Join([]string{
		"# comment line",
		"",
		"SUNSHINE_PASS=super=secret=pass",
		"GITHUB_TOKEN=ghp_example_token_1234",
		"WIN_PASSWORD=WinPass!2026",
		"TAILSCALE_AUTH_KEY=tskey-auth-example-9999",
		"GCP_PROJECT=my-cloud-proj",
	}, "\r\n") + "\r\n"

	rc := handleConfigWithInput(env, []string{"set", "--stdin"}, strings.NewReader(payload), out)
	if rc != 0 {
		t.Fatalf("expected rc=0, got %d; stderr=%s", rc, stderr.String())
	}

	// Verify no secret value leaked to stdout or stderr
	combined := stdout.String() + stderr.String()
	for _, secret := range []string{"super=secret=pass", "ghp_example_token_1234", "WinPass!2026", "tskey-auth-example-9999"} {
		if strings.Contains(combined, secret) {
			t.Fatalf("secret %q leaked into output: %s", secret, combined)
		}
	}

	reloaded := config.Load(envPath)
	if got := reloaded.Get("SUNSHINE_PASS"); got != "super=secret=pass" {
		t.Fatalf("SUNSHINE_PASS = %q, want super=secret=pass", got)
	}
	if got := reloaded.Get("GITHUB_TOKEN"); got != "ghp_example_token_1234" {
		t.Fatalf("GITHUB_TOKEN = %q, want ghp_example_token_1234", got)
	}
	if got := reloaded.Get("WIN_PASSWORD"); got != "WinPass!2026" {
		t.Fatalf("WIN_PASSWORD = %q, want WinPass!2026", got)
	}
	if got := reloaded.Get("TAILSCALE_AUTH_KEY"); got != "tskey-auth-example-9999" {
		t.Fatalf("TAILSCALE_AUTH_KEY = %q, want tskey-auth-example-9999", got)
	}
	if got := reloaded.Get("GCP_PROJECT"); got != "my-cloud-proj" {
		t.Fatalf("GCP_PROJECT = %q, want my-cloud-proj", got)
	}
}

func TestHandleConfigSetStdinJSON(t *testing.T) {
	envPath := filepath.Join(t.TempDir(), ".env")
	env := config.Load(envPath)
	var stdout, stderr bytes.Buffer
	out := &output.Out{Stdout: &stdout, Stderr: &stderr, JSON: true}

	payload := `{"GITHUB_TOKEN":"ghp_json_token","SUNSHINE_PASS":"json-pass","GCP_PROJECT":"json-proj"}`
	rc := handleConfigWithInput(env, []string{"set", "--stdin"}, strings.NewReader(payload), out)
	if rc != 0 {
		t.Fatalf("expected rc=0, got %d; stderr=%s", rc, stderr.String())
	}

	reloaded := config.Load(envPath)
	if got := reloaded.Get("GITHUB_TOKEN"); got != "ghp_json_token" {
		t.Fatalf("GITHUB_TOKEN = %q, want ghp_json_token", got)
	}
	if got := reloaded.Get("SUNSHINE_PASS"); got != "json-pass" {
		t.Fatalf("SUNSHINE_PASS = %q, want json-pass", got)
	}
	if got := reloaded.Get("GCP_PROJECT"); got != "json-proj" {
		t.Fatalf("GCP_PROJECT = %q, want json-proj", got)
	}
}

func TestHandleConfigSetRejectsSecretsOnArgv(t *testing.T) {
	secretKeys := []string{"SUNSHINE_PASS", "GITHUB_TOKEN", "WIN_PASSWORD", "TAILSCALE_AUTH_KEY", "sunshine_pass"}
	for _, key := range secretKeys {
		t.Run("kv_"+key, func(t *testing.T) {
			envPath := filepath.Join(t.TempDir(), ".env")
			env := config.Load(envPath)
			var stdout, stderr bytes.Buffer
			out := &output.Out{Stdout: &stdout, Stderr: &stderr, JSON: true}

			rc := handleConfigWithInput(env, []string{"set", key + "=MARKER_SECRET_VALUE"}, strings.NewReader(""), out)
			if rc == 0 {
				t.Fatalf("expected non-zero exit for secret %s on argv", key)
			}
			if !strings.Contains(stderr.String(), "--stdin") {
				t.Fatalf("expected error directing user to --stdin, got: %s", stderr.String())
			}
			if strings.Contains(stderr.String(), "MARKER_SECRET_VALUE") {
				t.Fatalf("secret value leaked in error output: %s", stderr.String())
			}
			reloaded := config.Load(envPath)
			if reloaded.Get(strings.ToUpper(key)) == "MARKER_SECRET_VALUE" {
				t.Fatalf("secret %s should not have been written to .env", key)
			}
		})

		t.Run("pair_"+key, func(t *testing.T) {
			envPath := filepath.Join(t.TempDir(), ".env")
			env := config.Load(envPath)
			var stdout, stderr bytes.Buffer
			out := &output.Out{Stdout: &stdout, Stderr: &stderr, JSON: true}

			rc := handleConfigWithInput(env, []string{"set", key, "MARKER_SECRET_VALUE"}, strings.NewReader(""), out)
			if rc == 0 {
				t.Fatalf("expected non-zero exit for secret %s on argv", key)
			}
			if !strings.Contains(stderr.String(), "--stdin") {
				t.Fatalf("expected error directing user to --stdin, got: %s", stderr.String())
			}
			if strings.Contains(stderr.String(), "MARKER_SECRET_VALUE") {
				t.Fatalf("secret value leaked in error output: %s", stderr.String())
			}
			reloaded := config.Load(envPath)
			if reloaded.Get(strings.ToUpper(key)) == "MARKER_SECRET_VALUE" {
				t.Fatalf("secret %s should not have been written to .env", key)
			}
		})
	}
}

func TestHandleConfigSetNonSecretArgvBackwardCompat(t *testing.T) {
	envPath := filepath.Join(t.TempDir(), ".env")
	env := config.Load(envPath)
	var stdout, stderr bytes.Buffer
	out := &output.Out{Stdout: &stdout, Stderr: &stderr, JSON: false}

	// Single KEY VALUE mode
	if rc := handleConfigWithInput(env, []string{"set", "GCP_PROJECT", "compat-proj"}, strings.NewReader(""), out); rc != 0 {
		t.Fatalf("single KEY VALUE failed: rc=%d stderr=%s", rc, stderr.String())
	}
	// Batch KEY=VALUE mode
	if rc := handleConfigWithInput(env, []string{"set", "GAME_RES=2560x1440", "GAME_FPS=120"}, strings.NewReader(""), out); rc != 0 {
		t.Fatalf("batch KEY=VALUE failed: rc=%d stderr=%s", rc, stderr.String())
	}

	reloaded := config.Load(envPath)
	if got := reloaded.Get("GCP_PROJECT"); got != "compat-proj" {
		t.Fatalf("GCP_PROJECT = %q, want compat-proj", got)
	}
	if got := reloaded.Get("GAME_RES"); got != "2560x1440" {
		t.Fatalf("GAME_RES = %q, want 2560x1440", got)
	}
	if got := reloaded.Get("GAME_FPS"); got != "120" {
		t.Fatalf("GAME_FPS = %q, want 120", got)
	}
}

func setupTestEnvFile(t *testing.T, initial map[string]string) string {
	t.Helper()
	envPath := filepath.Join(t.TempDir(), ".env")
	t.Setenv("CLOUDRIG_ENV", envPath)
	t.Setenv("CLOUDRIG_JSON", "")
	t.Setenv("AYIS_JSON", "")
	if len(initial) > 0 {
		env := config.Load(envPath)
		entries := make([][2]string, 0, len(initial))
		for k, v := range initial {
			entries = append(entries, [2]string{k, v})
		}
		if err := env.SetBatch(entries); err != nil {
			t.Fatalf("seed test .env: %v", err)
		}
	}
	return envPath
}

func stubCloudHandlers(t *testing.T) (*[][]string, *[][]string) {
	t.Helper()
	var gcpCalls, awsCalls [][]string
	origGCP, origAWS := gcpHandler, awsHandler
	gcpHandler = func(_ context.Context, _ *config.Env, args []string, _ *output.Out) int {
		gcpCalls = append(gcpCalls, slices.Clone(args))
		return 0
	}
	awsHandler = func(_ context.Context, _ *config.Env, args []string, _ *output.Out) int {
		awsCalls = append(awsCalls, slices.Clone(args))
		return 0
	}
	t.Cleanup(func() {
		gcpHandler = origGCP
		awsHandler = origAWS
	})
	return &gcpCalls, &awsCalls
}

func TestRunTopLevelStopAndDestroyForwardFlags(t *testing.T) {
	ctx := context.Background()

	t.Run("gcp stop forwards name and zone flags", func(t *testing.T) {
		setupTestEnvFile(t, map[string]string{"CLOUD_PROVIDER": "gcp"})
		gcpCalls, awsCalls := stubCloudHandlers(t)

		rc := run(ctx, []string{"stop", "--name", "gaming-vm", "--zone", "us-central1-a"})
		if rc != 0 {
			t.Fatalf("expected rc=0, got %d", rc)
		}
		if len(*awsCalls) != 0 {
			t.Fatalf("expected no AWS calls, got %v", *awsCalls)
		}
		want := []string{"stop", "--name", "gaming-vm", "--zone", "us-central1-a"}
		if len(*gcpCalls) != 1 || !slices.Equal((*gcpCalls)[0], want) {
			t.Fatalf("gcp stop args = %v, want %v", *gcpCalls, want)
		}
	})

	t.Run("aws stop forwards instance-id flag", func(t *testing.T) {
		setupTestEnvFile(t, map[string]string{"CLOUD_PROVIDER": "aws"})
		gcpCalls, awsCalls := stubCloudHandlers(t)

		rc := run(ctx, []string{"stop", "--instance-id", "i-0abc1234567890def"})
		if rc != 0 {
			t.Fatalf("expected rc=0, got %d", rc)
		}
		if len(*gcpCalls) != 0 {
			t.Fatalf("expected no GCP calls, got %v", *gcpCalls)
		}
		want := []string{"stop", "--instance-id", "i-0abc1234567890def"}
		if len(*awsCalls) != 1 || !slices.Equal((*awsCalls)[0], want) {
			t.Fatalf("aws stop args = %v, want %v", *awsCalls, want)
		}
	})

	t.Run("gcp destroy forwards include-disks name and zone flags", func(t *testing.T) {
		setupTestEnvFile(t, map[string]string{"CLOUD_PROVIDER": "gcp"})
		gcpCalls, _ := stubCloudHandlers(t)

		rc := run(ctx, []string{"destroy", "--include-disks", "--name", "gaming-vm", "--zone", "asia-southeast1-b"})
		if rc != 0 {
			t.Fatalf("expected rc=0, got %d", rc)
		}
		want := []string{"destroy", "--include-disks", "--name", "gaming-vm", "--zone", "asia-southeast1-b"}
		if len(*gcpCalls) != 1 || !slices.Equal((*gcpCalls)[0], want) {
			t.Fatalf("gcp destroy args = %v, want %v", *gcpCalls, want)
		}
	})

	t.Run("aws destroy forwards purge flag", func(t *testing.T) {
		setupTestEnvFile(t, map[string]string{"CLOUD_PROVIDER": "aws"})
		_, awsCalls := stubCloudHandlers(t)

		rc := run(ctx, []string{"destroy", "--purge"})
		if rc != 0 {
			t.Fatalf("expected rc=0, got %d", rc)
		}
		want := []string{"destroy", "--purge"}
		if len(*awsCalls) != 1 || !slices.Equal((*awsCalls)[0], want) {
			t.Fatalf("aws destroy args = %v, want %v", *awsCalls, want)
		}
	})
}

func TestRunDispatchAndBuiltins(t *testing.T) {
	ctx := context.Background()

	t.Run("version contract and help succeed", func(t *testing.T) {
		setupTestEnvFile(t, nil)
		for _, args := range [][]string{
			{"--version"},
			{"--contract"},
			{},
			{"help"},
			{"-h"},
			{"--help"},
		} {
			if rc := run(ctx, args); rc != 0 {
				t.Fatalf("run(%v) = %d, want 0", args, rc)
			}
		}
	})

	t.Run("unknown command returns 1", func(t *testing.T) {
		setupTestEnvFile(t, nil)
		if rc := run(ctx, []string{"--json", "not-a-command"}); rc != 1 {
			t.Fatalf("expected rc=1 for unknown command, got %d", rc)
		}
	})

	t.Run("explicit gcp aws status and open routing", func(t *testing.T) {
		setupTestEnvFile(t, map[string]string{"CLOUD_PROVIDER": "aws"})
		gcpCalls, awsCalls := stubCloudHandlers(t)

		if rc := run(ctx, []string{"gcp", "quota"}); rc != 0 {
			t.Fatalf("gcp quota rc=%d", rc)
		}
		if rc := run(ctx, []string{"aws", "discover"}); rc != 0 {
			t.Fatalf("aws discover rc=%d", rc)
		}
		if rc := run(ctx, []string{"status"}); rc != 0 {
			t.Fatalf("status rc=%d", rc)
		}
		if rc := run(ctx, []string{"open"}); rc != 0 {
			t.Fatalf("open rc=%d", rc)
		}

		if len(*gcpCalls) != 1 || !slices.Equal((*gcpCalls)[0], []string{"quota"}) {
			t.Fatalf("unexpected gcp calls: %v", *gcpCalls)
		}
		if len(*awsCalls) != 3 ||
			!slices.Equal((*awsCalls)[0], []string{"discover"}) ||
			!slices.Equal((*awsCalls)[1], []string{"status"}) ||
			!slices.Equal((*awsCalls)[2], []string{"open"}) {
			t.Fatalf("unexpected aws calls: %v", *awsCalls)
		}
	})
}

func TestHandleConfig(t *testing.T) {
	envPath := setupTestEnvFile(t, nil)
	env := config.Load(envPath)

	var stdout, stderr bytes.Buffer
	out := &output.Out{Stdout: &stdout, Stderr: &stderr, JSON: true}

	if rc := handleConfig(env, []string{"set", "CLOUD_PROVIDER", "aws"}, out); rc != 0 {
		t.Fatalf("config set single failed: rc=%d stderr=%s", rc, stderr.String())
	}
	if got := env.Get("CLOUD_PROVIDER"); got != "aws" {
		t.Fatalf("CLOUD_PROVIDER = %q, want aws", got)
	}

	if rc := handleConfig(env, []string{"set", "AWS_REGION=us-east-1", "AWS_INSTANCE_NAME=rig1"}, out); rc != 0 {
		t.Fatalf("config set batch failed: rc=%d stderr=%s", rc, stderr.String())
	}
	if env.Get("AWS_REGION") != "us-east-1" || env.Get("AWS_INSTANCE_NAME") != "rig1" {
		t.Fatalf("batch config values not persisted: region=%q name=%q", env.Get("AWS_REGION"), env.Get("AWS_INSTANCE_NAME"))
	}

	stdout.Reset()
	if rc := handleConfig(env, []string{"list"}, out); rc != 0 {
		t.Fatalf("config list JSON failed: rc=%d", rc)
	}
	var listed map[string]string
	if err := json.Unmarshal(stdout.Bytes(), &listed); err != nil {
		t.Fatalf("unmarshal config list JSON: %v", err)
	}
	if listed["AWS_REGION"] != "us-east-1" {
		t.Fatalf("listed AWS_REGION = %q, want us-east-1", listed["AWS_REGION"])
	}

	if rc := handleConfig(env, []string{"get"}, out); rc != 1 {
		t.Fatalf("config get without key should fail with rc=1, got %d", rc)
	}
	if rc := handleConfig(env, []string{"set"}, out); rc != 1 {
		t.Fatalf("config set without args should fail with rc=1, got %d", rc)
	}
	if rc := handleConfig(env, []string{"unknown"}, out); rc != 1 {
		t.Fatalf("config unknown subcommand should fail with rc=1, got %d", rc)
	}
	if !strings.Contains(stderr.String(), `"t":"error"`) {
		t.Fatalf("expected error NDJSON events in stderr, got: %s", stderr.String())
	}
}

func TestHandleConfigListAndGetMaskSecretsByDefault(t *testing.T) {
	envPath := filepath.Join(t.TempDir(), ".env")
	env := config.Load(envPath)
	if err := env.SetBatch([][2]string{
		{"GCP_PROJECT", "my-proj"},
		{"SUNSHINE_PASS", "SunSecret!2026"},
		{"GITHUB_TOKEN", "ghp_secret_tok_1234"},
		{"TAILSCALE_AUTH_KEY", ""},
		{"WIN_PASSWORD", "WinSecret!2026"},
	}); err != nil {
		t.Fatalf("SetBatch: %v", err)
	}

	// 1. config list --json masks non-empty secrets and preserves empty secrets as ""
	var stdout, stderr bytes.Buffer
	outJSON := &output.Out{Stdout: &stdout, Stderr: &stderr, JSON: true}
	if rc := handleConfigWithInput(env, []string{"list"}, strings.NewReader(""), outJSON); rc != 0 {
		t.Fatalf("config list --json failed: rc=%d stderr=%s", rc, stderr.String())
	}
	var masked map[string]string
	if err := json.Unmarshal(stdout.Bytes(), &masked); err != nil {
		t.Fatalf("unmarshal masked config list JSON: %v", err)
	}
	if masked["GCP_PROJECT"] != "my-proj" {
		t.Fatalf("GCP_PROJECT = %q, want my-proj", masked["GCP_PROJECT"])
	}
	if masked["SUNSHINE_PASS"] != "********" {
		t.Fatalf("SUNSHINE_PASS = %q, want ********", masked["SUNSHINE_PASS"])
	}
	if masked["GITHUB_TOKEN"] != "********" {
		t.Fatalf("GITHUB_TOKEN = %q, want ********", masked["GITHUB_TOKEN"])
	}
	if masked["WIN_PASSWORD"] != "********" {
		t.Fatalf("WIN_PASSWORD = %q, want ********", masked["WIN_PASSWORD"])
	}
	if masked["TAILSCALE_AUTH_KEY"] != "" {
		t.Fatalf("empty TAILSCALE_AUTH_KEY = %q, want empty string", masked["TAILSCALE_AUTH_KEY"])
	}
	for _, secret := range []string{"SunSecret!2026", "ghp_secret_tok_1234", "WinSecret!2026"} {
		if strings.Contains(stdout.String(), secret) {
			t.Fatalf("config list --json leaked secret %q: %s", secret, stdout.String())
		}
	}

	// 2. config list --json --reveal-secrets returns real secret values
	stdout.Reset()
	stderr.Reset()
	if rc := handleConfigWithInput(env, []string{"list", "--reveal-secrets"}, strings.NewReader(""), outJSON); rc != 0 {
		t.Fatalf("config list --json --reveal-secrets failed: rc=%d stderr=%s", rc, stderr.String())
	}
	var revealed map[string]string
	if err := json.Unmarshal(stdout.Bytes(), &revealed); err != nil {
		t.Fatalf("unmarshal revealed config list JSON: %v", err)
	}
	if revealed["SUNSHINE_PASS"] != "SunSecret!2026" || revealed["GITHUB_TOKEN"] != "ghp_secret_tok_1234" || revealed["WIN_PASSWORD"] != "WinSecret!2026" {
		t.Fatalf("revealed secrets mismatch: %+v", revealed)
	}

	// 3. config list text mode masks by default and reveals with --reveal-secrets
	stdout.Reset()
	stderr.Reset()
	outText := &output.Out{Stdout: &stdout, Stderr: &stderr, JSON: false}
	if rc := handleConfigWithInput(env, []string{"list"}, strings.NewReader(""), outText); rc != 0 {
		t.Fatalf("config list text failed: rc=%d", rc)
	}
	if strings.Contains(stdout.String(), "SunSecret!2026") || !strings.Contains(stdout.String(), "SUNSHINE_PASS            = ********") {
		t.Fatalf("config list text did not mask SUNSHINE_PASS: %s", stdout.String())
	}
	stdout.Reset()
	if rc := handleConfigWithInput(env, []string{"list", "--reveal-secrets"}, strings.NewReader(""), outText); rc != 0 {
		t.Fatalf("config list --reveal-secrets text failed: rc=%d", rc)
	}
	if !strings.Contains(stdout.String(), "SUNSHINE_PASS            = SunSecret!2026") {
		t.Fatalf("config list --reveal-secrets text did not reveal SUNSHINE_PASS: %s", stdout.String())
	}

	// 4. config get masks non-empty secrets by default, keeps empty secret as "", and reveals with --reveal-secrets
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"non-secret", []string{"get", "GCP_PROJECT"}, "my-proj"},
		{"secret-masked", []string{"get", "SUNSHINE_PASS"}, "********"},
		{"secret-masked-lowercase", []string{"get", "github_token"}, "********"},
		{"empty-secret-stays-empty", []string{"get", "TAILSCALE_AUTH_KEY"}, ""},
		{"secret-revealed-after", []string{"get", "SUNSHINE_PASS", "--reveal-secrets"}, "SunSecret!2026"},
		{"secret-revealed-before", []string{"get", "--reveal-secrets", "GITHUB_TOKEN"}, "ghp_secret_tok_1234"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stdout.Reset()
			stderr.Reset()
			if rc := handleConfigWithInput(env, tc.args, strings.NewReader(""), outText); rc != 0 {
				t.Fatalf("args %v failed: rc=%d stderr=%s", tc.args, rc, stderr.String())
			}
			got := strings.TrimRight(stdout.String(), "\r\n")
			if got != tc.want {
				t.Fatalf("args %v = %q, want %q", tc.args, got, tc.want)
			}
		})
	}
}

func TestExtractSerialBootstrapLinesRedactsSecretsAndPreservesReadiness(t *testing.T) {
	raw := strings.Join([]string{
		"GCEMetadataScripts: startup-script: [cloudrig] Starting Windows 11 Pro conversion...",
		"GCEMetadataScripts: startup-script: + bash /root/reinstall.sh windows --image-name='Windows 11 Pro' --password='MARKER_WIN_PASS_12345' --allow-ping",
		"GCEMetadataScripts: startup-script: & 'C:\\Program Files\\Tailscale\\tailscale.exe' up --authkey='MARKER_TS_KEY_67890' --hostname='cloudrig-box'",
		"GCEMetadataScripts: startup-script: & 'C:\\Program Files\\Sunshine\\sunshine.exe' --creds 'cloudrig' 'MARKER_SUN_PASS_54321' 2>$null",
		"GCEMetadataScripts: startup-script: export CLOUDRIG_TS_AUTH_KEY=\"tskey-auth-k111-abcdef999\"",
		"GCEMetadataScripts: startup-script: export CLOUDRIG_SUNSHINE_PASS=\"SunSecret999\"",
		"GCEMetadataScripts: startup-script: token tskey-auth-k222-zyxwvu888",
		"GCEMetadataScripts: startup-script: [cloudrig] Bootstrap complete",
	}, "\n")

	ready, failed, extracted := parseSerialBootstrapStatus(raw)
	if !ready || failed {
		t.Fatalf("expected ready=true failed=false when [cloudrig] Bootstrap complete is present, got ready=%v failed=%v", ready, failed)
	}

	joined := strings.Join(extracted, "\n")
	for _, secret := range []string{
		"MARKER_WIN_PASS_12345",
		"MARKER_TS_KEY_67890",
		"MARKER_SUN_PASS_54321",
		"tskey-auth-k111-abcdef999",
		"SunSecret999",
		"tskey-auth-k222-zyxwvu888",
	} {
		if strings.Contains(joined, secret) {
			t.Errorf("parseSerialBootstrapStatus leaked secret %q:\n%s", secret, joined)
		}
	}

	if !strings.Contains(joined, "--password=[REDACTED]") {
		t.Errorf("expected redacted password flag, got:\n%s", joined)
	}
	if !strings.Contains(joined, "--authkey=[REDACTED]") {
		t.Errorf("expected redacted authkey flag, got:\n%s", joined)
	}
	if !strings.Contains(joined, "--creds [REDACTED]") {
		t.Errorf("expected redacted creds flag, got:\n%s", joined)
	}
	if !strings.Contains(joined, "[cloudrig] Bootstrap complete") {
		t.Errorf("expected readiness message preserved, got:\n%s", joined)
	}
}

func TestExtractSerialBootstrapLinesCloudrigReadyMarker(t *testing.T) {
	ready, failed, lines := parseSerialBootstrapStatus("Set-Content -Path 'C:\\cloudrig-ready' -Value (Get-Date -Format o)\n")
	if !ready || failed {
		t.Fatalf("expected ready=true failed=false for cloudrig-ready marker, got ready=%v failed=%v", ready, failed)
	}
	if len(lines) == 0 {
		t.Fatalf("expected non-empty extracted lines")
	}
}

func TestRunLatencyBypassesUnrelatedEnvValidation(t *testing.T) {
	envPath := setupTestEnvFile(t, nil)
	if err := os.WriteFile(envPath, []byte("AWS_DISK_TYPE=invalid-disk\n"), 0o600); err != nil {
		t.Fatalf("write invalid .env: %v", err)
	}

	// Operational commands must still fail fast on invalid .env.
	if rc := run(context.Background(), []string{"status"}); rc != 1 {
		t.Fatalf("expected status to fail on invalid .env, got rc=%d", rc)
	}

	// Latency command should bypass unrelated .env errors and reach handleLatency
	// flag validation (e.g., rejecting an unknown flag rather than failing on AWS_DISK_TYPE).
	var stdout, stderr bytes.Buffer
	env := config.Load(envPath)
	out := &output.Out{Stdout: &stdout, Stderr: &stderr, JSON: true}
	if rc := handleLatency(context.Background(), env, []string{"--provider", "invalid"}, out); rc != 1 {
		t.Fatalf("expected handleLatency to reject unsupported provider, got rc=%d", rc)
	}
	if !strings.Contains(stderr.String(), "unsupported provider") {
		t.Fatalf("expected unsupported provider error, got: %s", stderr.String())
	}
	if rc := run(context.Background(), []string{"latency", "--provider", "invalid"}); rc != 1 {
		t.Fatalf("expected latency with invalid provider to return rc=1, got %d", rc)
	}
}

func TestContainsASCIIFold(t *testing.T) {
	tests := []struct {
		s      string
		needle string
		want   bool
	}{
		{"", "", true},
		{"abc", "", true},
		{"", "a", false},
		{"short", "longer-needle", false},
		{"[CloudRig] Starting", "[cloudrig]", true},
		{"[CLOUDRIG] Starting", "[cloudrig]", true},
		{"running Startup-Script now", "startup-script", true},
		{"ReInstall driver", "reinstall", true},
		{"TailScale connected", "tailscale", true},
		{"SUNSHINE service ready", "sunshine", true},
		{"NVIDIA GeForce RTX", "nvidia", true},
		{"GCEMetadataScripts: finished", "gcemetadatascripts", true},
		{"unrelated boot line", "[cloudrig]", false},
		{"partial cloudrig without brackets", "[cloudrig]", false},
		{"utf8 ✓ NVIDIA driver", "nvidia", true},
		{"suffix match tailscale", "tailscale", true},
	}

	for _, tc := range tests {
		got := containsASCIIFold(tc.s, tc.needle)
		if got != tc.want {
			t.Errorf("containsASCIIFold(%q, %q) = %v, want %v", tc.s, tc.needle, got, tc.want)
		}
	}
}

func TestExtractSerialBootstrapLines(t *testing.T) {
	const waitingMsg = "VM is booting — waiting for first-boot startup script output on Serial Port 1..."

	t.Run("installing", func(t *testing.T) {
		raw := "[cloudrig] Downloading nvidia-driver...\n[cloudrig] Installing nvidia-driver...\n"
		ready, failed, lines := parseSerialBootstrapStatus(raw)
		if ready || failed {
			t.Fatalf("expected ready=false failed=false while installing, got ready=%v failed=%v", ready, failed)
		}
		if len(lines) != 2 {
			t.Fatalf("expected 2 relevant lines, got %d: %v", len(lines), lines)
		}
	})

	t.Run("ready", func(t *testing.T) {
		raw := "[cloudrig] Installing steam...\n[cloudrig] Bootstrap complete\n"
		ready, failed, lines := parseSerialBootstrapStatus(raw)
		if !ready || failed {
			t.Fatalf("expected ready=true failed=false, got ready=%v failed=%v", ready, failed)
		}
		if len(lines) != 2 {
			t.Fatalf("expected 2 relevant lines, got %d", len(lines))
		}
	})

	t.Run("failed_marker_prevents_ready", func(t *testing.T) {
		raw := strings.Join([]string{
			"[cloudrig] Downloading virtual-display-driver...",
			"Remove-Item -Path 'C:\\cloudrig-ready' -Force",
			"[cloudrig] Bootstrap failed: step=virtual-display-driver exit_code=404 error=Download failed",
		}, "\n")
		ready, failed, lines := parseSerialBootstrapStatus(raw)
		if ready {
			t.Fatalf("expected ready=false on bootstrap failure")
		}
		if !failed {
			t.Fatalf("expected failed=true on bootstrap failure")
		}
		foundFailure := false
		for _, l := range lines {
			if strings.Contains(l, "Bootstrap failed") {
				foundFailure = true
			}
		}
		if !foundFailure {
			t.Fatalf("expected failure line to be included in extracted lines: %v", lines)
		}
	})

	t.Run("cloudrig_failed_file_prevents_ready", func(t *testing.T) {
		raw := "[cloudrig] Bootstrap complete\nWrote C:\\cloudrig-failed due to installer exit code 1603\n"
		ready, failed, _ := parseSerialBootstrapStatus(raw)
		if ready || !failed {
			t.Fatalf("expected ready=false failed=true when C:\\cloudrig-failed appears after ready, got ready=%v failed=%v", ready, failed)
		}
	})

	t.Run("cleanup_line_does_not_trigger_ready", func(t *testing.T) {
		raw := "if not exist \"C:\\cloudrig-ready\" (\n  powershell.exe -File bootstrap.ps1\n)\n"
		ready, failed, _ := parseSerialBootstrapStatus(raw)
		if ready || failed {
			t.Fatalf("expected ready=false failed=false for SetupComplete.cmd check, got ready=%v failed=%v", ready, failed)
		}
	})

	t.Run("empty and whitespace-only inputs", func(t *testing.T) {
		for _, raw := range []string{"", "   ", "\n\n\r\n  \t \r\n", "\r\r\r"} {
			ready, failed, lines := parseSerialBootstrapStatus(raw)
			if ready || failed {
				t.Errorf("raw=%q: got ready=%v failed=%v, want false/false", raw, ready, failed)
			}
			want := []string{waitingMsg}
			if !slices.Equal(lines, want) {
				t.Errorf("raw=%q: got lines=%q, want %q", raw, lines, want)
			}
		}
	})

	t.Run("readiness markers", func(t *testing.T) {
		cases := []struct {
			name string
			raw  string
			want bool
		}{
			{"bootstrap complete", "[cloudrig] Bootstrap complete\n", true},
			{"windows path ready marker", "Created C:\\cloudrig-ready\n", true},
			{"plain ready marker", "marker: cloudrig-ready\n", true},
			{"not ready", "[cloudrig] Installing drivers...\n", false},
		}
		for _, tc := range cases {
			ready, failed, _ := parseSerialBootstrapStatus(tc.raw)
			if ready != tc.want || failed {
				t.Errorf("%s: got ready=%v failed=%v, want ready=%v failed=false", tc.name, ready, failed, tc.want)
			}
		}
	})

	t.Run("readiness marker earlier than last 40 relevant lines", func(t *testing.T) {
		var b strings.Builder
		b.WriteString("Created C:\\cloudrig-ready\n")
		for i := 1; i <= 50; i++ {
			fmt.Fprintf(&b, "[cloudrig] step %d\n", i)
		}
		ready, failed, lines := parseSerialBootstrapStatus(b.String())
		if !ready || failed {
			t.Fatalf("got ready=%v failed=%v, want true/false when marker precedes last 40 relevant lines", ready, failed)
		}
		if len(lines) != 40 {
			t.Fatalf("got %d lines, want 40", len(lines))
		}
		if lines[0] != "[cloudrig] step 11" || lines[39] != "[cloudrig] step 50" {
			t.Fatalf("got range [%q .. %q], want [[cloudrig] step 11 .. [cloudrig] step 50]", lines[0], lines[39])
		}
	})

	t.Run("mixed-case keywords and filtering", func(t *testing.T) {
		raw := strings.Join([]string{
			"BIOS POST OK",
			"  [CloudRig] init  ",
			"random noise",
			"Running STARTUP-SCRIPT phase 1",
			"Attempting ReInstall of display adapter",
			"TailScale up succeeded",
			"SUNSHINE listening on 47989",
			"NVIDIA SMI OK",
			"GCEMetadataScripts: done",
			"more noise",
		}, "\n")

		ready, failed, lines := parseSerialBootstrapStatus(raw)
		if ready || failed {
			t.Fatalf("got ready=%v failed=%v, want false/false", ready, failed)
		}
		want := []string{
			"[CloudRig] init",
			"Running STARTUP-SCRIPT phase 1",
			"Attempting ReInstall of display adapter",
			"TailScale up succeeded",
			"SUNSHINE listening on 47989",
			"NVIDIA SMI OK",
			"GCEMetadataScripts: done",
		}
		if !slices.Equal(lines, want) {
			t.Fatalf("got lines=%q, want %q", lines, want)
		}
	})

	t.Run("CRLF and interior carriage returns", func(t *testing.T) {
		raw := "  [cloudrig] downloading 10%\r50%\r100%  \r\n" +
			"progress\r\rupdate\r\n" +
			"  NVIDIA\r driver\r installed\r\n\r\n"

		ready, failed, lines := parseSerialBootstrapStatus(raw)
		if ready || failed {
			t.Fatalf("got ready=%v failed=%v, want false/false", ready, failed)
		}
		want := []string{
			"[cloudrig] downloading 10%50%100%",
			"NVIDIA driver installed",
		}
		if !slices.Equal(lines, want) {
			t.Fatalf("got lines=%q, want %q", lines, want)
		}
	})

	t.Run("fallback non-empty lines truncated to last 40 in chronological order", func(t *testing.T) {
		var b strings.Builder
		for i := 1; i <= 55; i++ {
			fmt.Fprintf(&b, "boot message %d\r\n", i)
		}
		b.WriteString("\n  \r\n")

		ready, failed, lines := parseSerialBootstrapStatus(b.String())
		if ready || failed {
			t.Fatalf("got ready=%v failed=%v, want false/false", ready, failed)
		}
		if len(lines) != 40 {
			t.Fatalf("got %d lines, want 40", len(lines))
		}
		if lines[0] != "boot message 16" || lines[39] != "boot message 55" {
			t.Fatalf("got range [%q .. %q], want [boot message 16 .. boot message 55]", lines[0], lines[39])
		}
	})

	t.Run("early relevant line still wins over more than 40 trailing non-empty lines", func(t *testing.T) {
		var b strings.Builder
		b.WriteString("GCEMetadataScripts: starting\n")
		for i := 1; i <= 60; i++ {
			fmt.Fprintf(&b, "generic kernel line %d\n", i)
		}
		ready, failed, lines := parseSerialBootstrapStatus(b.String())
		if ready || failed {
			t.Fatalf("got ready=%v failed=%v, want false/false", ready, failed)
		}
		want := []string{"GCEMetadataScripts: starting"}
		if !slices.Equal(lines, want) {
			t.Fatalf("got lines=%q, want %q", lines, want)
		}
	})
}

func BenchmarkExtractSerialBootstrapLines1MiB(b *testing.B) {
	var sb strings.Builder
	sb.Grow(1024 * 1024)
	for i := 0; sb.Len() < 1024*1024; i++ {
		switch i % 25 {
		case 0:
			fmt.Fprintf(&sb, "2026-01-01T00:00:00Z [CloudRig] Bootstrap step %05d: checking NVIDIA / Tailscale / Sunshine status\r\n", i)
		case 12:
			fmt.Fprintf(&sb, "2026-01-01T00:00:00Z GCEMetadataScripts: windows-startup-script-ps1 progress %05d\r\n", i)
		default:
			fmt.Fprintf(&sb, "2026-01-01T00:00:00Z kernel: pci 0000:00:%02x.0: generic serial console boot line payload %05d\r\n", i%32, i)
		}
	}
	raw := sb.String()

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		ready, failed, lines := parseSerialBootstrapStatus(raw)
		if ready || failed || len(lines) != 40 {
			b.Fatalf("unexpected result: ready=%v failed=%v len=%d", ready, failed, len(lines))
		}
	}
}

func newFakeGCPClient(t *testing.T, srv *httptest.Server, project, region, zone string) *gcp.Client {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate rsa key: %v", err)
	}
	pemBytes := pem.EncodeToMemory(&pem.Block{
		Type:  "RSA PRIVATE KEY",
		Bytes: x509.MarshalPKCS1PrivateKey(key),
	})
	credPath := filepath.Join(t.TempDir(), "sa.json")
	raw, err := json.Marshal(map[string]string{
		"client_email": "test@example.iam.gserviceaccount.com",
		"private_key":  string(pemBytes),
		"token_uri":    srv.URL + "/oauth/token",
	})
	if err != nil {
		t.Fatalf("marshal sa json: %v", err)
	}
	if err := os.WriteFile(credPath, raw, 0o600); err != nil {
		t.Fatalf("write sa json: %v", err)
	}
	return &gcp.Client{
		Project:      project,
		Region:       region,
		Zone:         zone,
		CredFile:     credPath,
		HTTP:         srv.Client(),
		BaseURL:      srv.URL + "/compute/v1",
		PollInterval: time.Millisecond,
	}
}

func TestHandlePairTargetsExplicitGCPVM(t *testing.T) {
	t.Parallel()
	tsCalled := false
	var gotName, gotZone, pairedHost, pairedPin string
	deps := cliDeps{
		ResolveTailscaleIP: func(ctx context.Context, host string) string {
			tsCalled = true
			return "100.64.0.1"
		},
		GetGCPStatus: func(ctx context.Context, env *config.Env, name, zone string) (*gcp.InstanceStatus, error) {
			gotName, gotZone = name, zone
			return &gcp.InstanceStatus{
				Exists:     true,
				Name:       name,
				Zone:       zone,
				Status:     "RUNNING",
				ExternalIP: "34.124.88.19",
			}, nil
		},
		PairSunshine: func(ctx context.Context, host, user, pass, pin string) error {
			pairedHost = host
			pairedPin = pin
			return nil
		},
	}

	env := &config.Env{Values: map[string]string{
		"CLOUD_PROVIDER":     "gcp",
		"GCP_PROJECT":        "demo-project",
		"GCP_INSTANCE_NAME":  "vm-1",
		"GCP_ZONE":           "asia-southeast1-b",
		"TAILSCALE_HOSTNAME": "vm-1-ts",
		"SUNSHINE_USER":      "admin",
		"SUNSHINE_PASS":      "pass",
	}}
	stderr := &bytes.Buffer{}
	out := &output.Out{Stdout: &bytes.Buffer{}, Stderr: stderr, JSON: true}
	rc := handlePair(context.Background(), env, []string{"1234", "--provider", "gcp", "--name", "vm-2", "--zone", "us-central1-a"}, out, deps)
	if rc != 0 {
		t.Fatalf("handlePair failed with rc=%d, stderr=%s", rc, stderr.String())
	}
	if tsCalled {
		t.Fatal("expected default TAILSCALE_HOSTNAME not to be queried for secondary VM vm-2")
	}
	if gotName != "vm-2" || gotZone != "us-central1-a" {
		t.Fatalf("expected GCP status lookup for vm-2 in us-central1-a, got name=%q zone=%q", gotName, gotZone)
	}
	if pairedHost != "34.124.88.19" || pairedPin != "1234" {
		t.Fatalf("expected PairSunshine(34.124.88.19, 1234), got (%q, %q)", pairedHost, pairedPin)
	}
}

func TestHandleGCPWatchdogAndSnapshotCreateTargetSecondaryVM(t *testing.T) {
	origNewGCP := newGCPClientFn
	t.Cleanup(func() { newGCPClientFn = origNewGCP })

	var paths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/oauth/token" {
			_, _ = w.Write([]byte(`{"access_token":"test-token","expires_in":3600}`))
			return
		}
		paths = append(paths, r.Method+" "+r.URL.Path)
		switch {
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/resourcePolicies/"):
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":{"code":404,"message":"not found"}}`))
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/instances/vm-2"):
			_, _ = w.Write([]byte(`{"name":"vm-2","status":"RUNNING"}`))
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/disks/vm-2-games"):
			_, _ = w.Write([]byte(`{"name":"vm-2-games","sizeGb":"100","status":"READY"}`))
		case r.Method == http.MethodPost && strings.Contains(r.URL.Path, "/resourcePolicies"):
			_, _ = w.Write([]byte(`{"name":"op-rp","status":"DONE"}`))
		case r.Method == http.MethodPost && strings.Contains(r.URL.Path, "/instances/vm-2/addResourcePolicies"):
			_, _ = w.Write([]byte(`{"name":"op-add","status":"DONE"}`))
		case r.Method == http.MethodPost && strings.Contains(r.URL.Path, "/disks/vm-2-games/createSnapshot"):
			_, _ = w.Write([]byte(`{"name":"op-snap","status":"DONE"}`))
		case strings.Contains(r.URL.Path, "/operations/"):
			_, _ = w.Write([]byte(`{"name":"op","status":"DONE"}`))
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":{"code":404,"message":"unexpected path"}}`))
		}
	}))
	defer srv.Close()

	newGCPClientFn = func(env *config.Env) (*gcp.Client, error) {
		return newFakeGCPClient(t, srv, "demo-project", "asia-southeast1", "asia-southeast1-b"), nil
	}

	env := &config.Env{Values: map[string]string{
		"GCP_PROJECT":         "demo-project",
		"GCP_INSTANCE_NAME":   "vm-1",
		"GCP_REGION":          "asia-southeast1",
		"GCP_ZONE":            "asia-southeast1-b",
		"GCP_DAILY_STOP_CRON": "0 4 * * *",
		"GCP_TIMEZONE":        "Asia/Kuala_Lumpur",
	}}
	stderr := &bytes.Buffer{}
	out := &output.Out{Stdout: &bytes.Buffer{}, Stderr: stderr, JSON: true}

	if rc := handleGCP(context.Background(), env, []string{"watchdog", "--name", "vm-2", "--zone", "us-central1-a"}, out); rc != 0 {
		t.Fatalf("handleGCP watchdog failed with rc=%d, stderr=%s, paths=%v", rc, stderr.String(), paths)
	}
	foundAttach := false
	foundRegionalPolicy := false
	for _, p := range paths {
		if strings.Contains(p, "POST /compute/v1/projects/demo-project/regions/us-central1/resourcePolicies") {
			foundRegionalPolicy = true
		}
		if strings.Contains(p, "POST /compute/v1/projects/demo-project/zones/us-central1-a/instances/vm-2/addResourcePolicies") {
			foundAttach = true
		}
	}
	if !foundRegionalPolicy || !foundAttach {
		t.Fatalf("expected watchdog to create policy in us-central1 and attach to vm-2 in us-central1-a; paths=%v", paths)
	}

	paths = nil
	stderr.Reset()
	if rc := handleGCP(context.Background(), env, []string{"snapshot", "create", "--name", "vm-2", "--zone", "us-central1-a"}, out); rc != 0 {
		t.Fatalf("handleGCP snapshot create failed with rc=%d, stderr=%s, paths=%v", rc, stderr.String(), paths)
	}
	foundSnap := false
	for _, p := range paths {
		if strings.Contains(p, "POST /compute/v1/projects/demo-project/zones/us-central1-a/disks/vm-2-games/createSnapshot") {
			foundSnap = true
		}
	}
	if !foundSnap {
		t.Fatalf("expected snapshot create on vm-2-games in us-central1-a; paths=%v", paths)
	}
}

func TestHandleAWSWatchdogTargetsExplicitInstanceID(t *testing.T) {
	origAttach := attachAWSDailyStopByIDFn
	t.Cleanup(func() { attachAWSDailyStopByIDFn = origAttach })

	var capturedID string
	attachAWSDailyStopByIDFn = func(ctx context.Context, env *config.Env, instanceID string) error {
		capturedID = instanceID
		return nil
	}

	env := &config.Env{Values: map[string]string{
		"AWS_REGION":          "ap-southeast-1",
		"AWS_DAILY_STOP_CRON": "0 4 * * *",
		"AWS_TIMEZONE":        "Asia/Kuala_Lumpur",
	}}
	out := &output.Out{Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}, JSON: true}
	rc := handleAWS(context.Background(), env, []string{"watchdog", "--instance-id", "i-0abc1234567890def"}, out)
	if rc != 0 {
		t.Fatalf("handleAWS watchdog failed with rc=%d", rc)
	}
	if capturedID != "i-0abc1234567890def" {
		t.Fatalf("expected AttachDailyStopScheduleByID(i-0abc1234567890def), got %q", capturedID)
	}

	// Verify helper treats matching default Name tag as default AWS target and non-matching as secondary.
	env.Values["AWS_INSTANCE_NAME"] = "cloudrig-box"
	if !isDefaultAWSTarget(env, &aws.InstanceStatus{Name: "cloudrig-box"}, "i-0111") {
		t.Fatal("expected matching AWS_INSTANCE_NAME to be treated as default target")
	}
	if isDefaultAWSTarget(env, &aws.InstanceStatus{Name: "vm-2"}, "i-0222") {
		t.Fatal("expected non-matching AWS VM name to be treated as secondary target")
	}
}

func TestLaunchMoonlightForEnv(t *testing.T) {
	t.Parallel()

	t.Run("maps env settings and auto display detection", func(t *testing.T) {
		t.Parallel()
		env := &config.Env{Values: map[string]string{
			"GAME_RES":          "auto",
			"GAME_FPS":          "60",
			"GAME_BITRATE_KBPS": "45000",
			"GAME_DISPLAY_MODE": "borderless",
			"GAME_VIDEO_CODEC":  "AV1",
			"GAME_PERF_OVERLAY": "true",
		}}
		var gotOpts stream.LaunchOptions
		deps := cliDeps{
			DetectPrimaryDisplay: func() (stream.DisplayMode, bool) {
				return stream.DisplayMode{Width: 2560, Height: 1440, RefreshHz: 144}, true
			},
			LaunchMoonlight: func(ctx context.Context, opts stream.LaunchOptions) error {
				gotOpts = opts
				return nil
			},
		}

		if err := launchMoonlightForEnv(context.Background(), env, "100.64.0.10", true, deps); err != nil {
			t.Fatalf("launchMoonlightForEnv() error: %v", err)
		}
		if gotOpts.Host != "100.64.0.10" || gotOpts.Resolution != "2560x1440" || gotOpts.FPS != 144 ||
			gotOpts.BitrateKbps != 45000 || gotOpts.DisplayMode != "borderless" ||
			gotOpts.VideoCodec != "AV1" || !gotOpts.PerfOverlay || !gotOpts.WaitForExit {
			t.Fatalf("unexpected LaunchOptions: %+v", gotOpts)
		}
	})

	t.Run("propagates launch error and parses overlay truthy/falsy values", func(t *testing.T) {
		t.Parallel()
		wantErr := errors.New("moonlight missing")
		env := &config.Env{Values: map[string]string{
			"GAME_RES":          "1920x1080",
			"GAME_FPS":          "120",
			"GAME_PERF_OVERLAY": "0",
		}}
		var gotOpts stream.LaunchOptions
		deps := cliDeps{
			LaunchMoonlight: func(ctx context.Context, opts stream.LaunchOptions) error {
				gotOpts = opts
				return wantErr
			},
		}

		err := launchMoonlightForEnv(context.Background(), env, "192.168.1.50", false, deps)
		if !errors.Is(err, wantErr) {
			t.Fatalf("got %v, want %v", err, wantErr)
		}
		if gotOpts.BitrateKbps != 20000 || gotOpts.PerfOverlay || gotOpts.WaitForExit {
			t.Fatalf("unexpected LaunchOptions: %+v", gotOpts)
		}
	})
}

func TestResolveActiveHost(t *testing.T) {
	t.Parallel()

	t.Run("prefers tailscale IP over cloud provider lookups", func(t *testing.T) {
		t.Parallel()
		env := &config.Env{Values: map[string]string{
			"TAILSCALE_HOSTNAME": "cloudrig-box",
			"CLOUD_PROVIDER":     "aws",
		}}
		deps := cliDeps{
			ResolveTailscaleIP: func(ctx context.Context, hostname string) string {
				if hostname != "cloudrig-box" {
					t.Errorf("hostname = %q, want cloudrig-box", hostname)
				}
				return "100.64.0.9"
			},
			GetAWSStatus: func(ctx context.Context, env *config.Env) (*aws.InstanceStatus, error) {
				t.Fatal("GetAWSStatus should not be called when Tailscale IP resolves")
				return nil, nil
			},
		}
		if got := resolveActiveHost(context.Background(), env, deps); got != "100.64.0.9" {
			t.Fatalf("got %q, want 100.64.0.9", got)
		}
	})

	t.Run("falls back to AWS external IP when provider is aws", func(t *testing.T) {
		t.Parallel()
		env := &config.Env{Values: map[string]string{
			"TAILSCALE_HOSTNAME": "cloudrig-box",
			"CLOUD_PROVIDER":     "aws",
		}}
		deps := cliDeps{
			ResolveTailscaleIP: func(ctx context.Context, hostname string) string { return "" },
			GetAWSStatus: func(ctx context.Context, env *config.Env) (*aws.InstanceStatus, error) {
				return &aws.InstanceStatus{Exists: true, ExternalIP: "54.10.20.30"}, nil
			},
			GetGCPStatus: func(ctx context.Context, env *config.Env, name, zone string) (*gcp.InstanceStatus, error) {
				t.Fatal("GetGCPStatus should not be called for aws provider")
				return nil, nil
			},
		}
		if got := resolveActiveHost(context.Background(), env, deps); got != "54.10.20.30" {
			t.Fatalf("got %q, want 54.10.20.30", got)
		}
	})

	t.Run("returns empty when AWS status fails", func(t *testing.T) {
		t.Parallel()
		env := &config.Env{Values: map[string]string{"CLOUD_PROVIDER": "aws"}}
		deps := cliDeps{
			ResolveTailscaleIP: func(ctx context.Context, hostname string) string { return "" },
			GetAWSStatus: func(ctx context.Context, env *config.Env) (*aws.InstanceStatus, error) {
				return nil, errors.New("aws error")
			},
		}
		if got := resolveActiveHost(context.Background(), env, deps); got != "" {
			t.Fatalf("got %q, want empty", got)
		}
	})

	t.Run("falls back to GCP external IP when provider is gcp or unset", func(t *testing.T) {
		t.Parallel()
		env := &config.Env{Values: map[string]string{
			"CLOUD_PROVIDER":    "gcp",
			"GCP_INSTANCE_NAME": "my-rig",
		}}
		var gotName string
		deps := cliDeps{
			ResolveTailscaleIP: func(ctx context.Context, hostname string) string { return "" },
			GetGCPStatus: func(ctx context.Context, env *config.Env, name, zone string) (*gcp.InstanceStatus, error) {
				gotName = name
				return &gcp.InstanceStatus{Exists: true, ExternalIP: "34.12.34.56"}, nil
			},
		}
		if got := resolveActiveHost(context.Background(), env, deps); got != "34.12.34.56" {
			t.Fatalf("got %q, want 34.12.34.56", got)
		}
		if gotName != "my-rig" {
			t.Fatalf("GCP instance name = %q, want my-rig", gotName)
		}
	})
}

func TestHandleOwn(t *testing.T) {
	t.Parallel()

	t.Run("missing OWN_HOST returns 1", func(t *testing.T) {
		t.Parallel()
		var stdout, stderr bytes.Buffer
		out := &output.Out{Stdout: &stdout, Stderr: &stderr, JSON: true}
		rc := handleOwn(context.Background(), &config.Env{Values: map[string]string{}}, nil, out, cliDeps{})
		if rc != 1 || !strings.Contains(stderr.String(), "OWN_HOST is not set") {
			t.Fatalf("rc=%d stderr=%s", rc, stderr.String())
		}
	})

	t.Run("invalid OWN_HOST returns 1", func(t *testing.T) {
		t.Parallel()
		var stdout, stderr bytes.Buffer
		out := &output.Out{Stdout: &stdout, Stderr: &stderr, JSON: true}
		env := &config.Env{Values: map[string]string{"OWN_HOST": "--bad-host"}}
		rc := handleOwn(context.Background(), env, nil, out, cliDeps{})
		if rc != 1 || !strings.Contains(stderr.String(), "invalid OWN_HOST") {
			t.Fatalf("rc=%d stderr=%s", rc, stderr.String())
		}
	})

	t.Run("status JSON via tailscale", func(t *testing.T) {
		t.Parallel()
		var stdout, stderr bytes.Buffer
		out := &output.Out{Stdout: &stdout, Stderr: &stderr, JSON: true}
		env := &config.Env{Values: map[string]string{
			"OWN_HOST": "home-pc",
			"OWN_MAC":  "AA:BB:CC:DD:EE:FF",
		}}
		deps := cliDeps{
			ResolveTailscaleIP: func(ctx context.Context, hostname string) string { return "100.64.1.2" },
		}
		rc := handleOwn(context.Background(), env, []string{"status"}, out, deps)
		if rc != 0 {
			t.Fatalf("rc=%d stderr=%s", rc, stderr.String())
		}
		var payload map[string]any
		if err := json.Unmarshal(stdout.Bytes(), &payload); err != nil {
			t.Fatalf("unmarshal stdout JSON: %v", err)
		}
		if payload["provider"] != "own" || payload["resolved_ip"] != "100.64.1.2" || payload["via"] != "tailscale" || payload["mac"] != "AA:BB:CC:DD:EE:FF" {
			t.Fatalf("unexpected status JSON: %#v", payload)
		}
	})

	t.Run("status text direct when tailscale returns empty", func(t *testing.T) {
		t.Parallel()
		var stdout, stderr bytes.Buffer
		out := &output.Out{Stdout: &stdout, Stderr: &stderr, JSON: false}
		env := &config.Env{Values: map[string]string{"OWN_HOST": "192.168.1.42"}}
		deps := cliDeps{
			ResolveTailscaleIP: func(ctx context.Context, hostname string) string { return "" },
		}
		rc := handleOwn(context.Background(), env, nil, out, deps)
		if rc != 0 || !strings.Contains(stdout.String(), "Own PC 192.168.1.42 -> 192.168.1.42 (direct)") {
			t.Fatalf("rc=%d stdout=%q", rc, stdout.String())
		}
	})

	t.Run("open launches moonlight detached and emits NDJSON steps", func(t *testing.T) {
		t.Parallel()
		var stdout, stderr bytes.Buffer
		out := &output.Out{Stdout: &stdout, Stderr: &stderr, JSON: true}
		env := &config.Env{Values: map[string]string{"OWN_HOST": "home-pc", "GAME_RES": "1920x1080"}}
		var gotOpts stream.LaunchOptions
		deps := cliDeps{
			ResolveTailscaleIP: func(ctx context.Context, hostname string) string { return "100.64.1.2" },
			LaunchMoonlight: func(ctx context.Context, opts stream.LaunchOptions) error {
				gotOpts = opts
				return nil
			},
		}
		rc := handleOwn(context.Background(), env, []string{"open"}, out, deps)
		if rc != 0 {
			t.Fatalf("rc=%d stderr=%s", rc, stderr.String())
		}
		if gotOpts.Host != "100.64.1.2" || gotOpts.WaitForExit {
			t.Fatalf("unexpected LaunchOptions: %+v", gotOpts)
		}
		if !strings.Contains(stderr.String(), `"id":"own-moonlight"`) || !strings.Contains(stderr.String(), `"state":"ok"`) {
			t.Fatalf("unexpected NDJSON events: %s", stderr.String())
		}
	})

	t.Run("open launch failure returns 1", func(t *testing.T) {
		t.Parallel()
		var stdout, stderr bytes.Buffer
		out := &output.Out{Stdout: &stdout, Stderr: &stderr, JSON: true}
		env := &config.Env{Values: map[string]string{"OWN_HOST": "192.168.1.42"}}
		deps := cliDeps{
			ResolveTailscaleIP: func(ctx context.Context, hostname string) string { return "" },
			LaunchMoonlight: func(ctx context.Context, opts stream.LaunchOptions) error {
				return errors.New("moonlight not found")
			},
		}
		rc := handleOwn(context.Background(), env, []string{"start"}, out, deps)
		if rc != 1 || !strings.Contains(stderr.String(), "moonlight not found") {
			t.Fatalf("rc=%d stderr=%s", rc, stderr.String())
		}
	})

	t.Run("unknown subcommand returns 1", func(t *testing.T) {
		t.Parallel()
		var stdout, stderr bytes.Buffer
		out := &output.Out{Stdout: &stdout, Stderr: &stderr, JSON: true}
		env := &config.Env{Values: map[string]string{"OWN_HOST": "192.168.1.42"}}
		deps := cliDeps{
			ResolveTailscaleIP: func(ctx context.Context, hostname string) string { return "" },
		}
		rc := handleOwn(context.Background(), env, []string{"invalid"}, out, deps)
		if rc != 1 || !strings.Contains(stderr.String(), "usage: cloudrig own") {
			t.Fatalf("rc=%d stderr=%s", rc, stderr.String())
		}
	})
}

func TestHandlePair(t *testing.T) {
	t.Parallel()

	t.Run("missing PIN returns 1", func(t *testing.T) {
		t.Parallel()
		var stdout, stderr bytes.Buffer
		out := &output.Out{Stdout: &stdout, Stderr: &stderr, JSON: true}
		rc := handlePair(context.Background(), &config.Env{Values: map[string]string{}}, nil, out, cliDeps{})
		if rc != 1 || !strings.Contains(stderr.String(), "usage: cloudrig pair") {
			t.Fatalf("rc=%d stderr=%s", rc, stderr.String())
		}
	})

	t.Run("submits PIN to resolved host", func(t *testing.T) {
		t.Parallel()
		var stdout, stderr bytes.Buffer
		out := &output.Out{Stdout: &stdout, Stderr: &stderr, JSON: true}
		env := &config.Env{Values: map[string]string{
			"TAILSCALE_HOSTNAME": "cloudrig-box",
			"SUNSHINE_USER":      "cloudrig",
			"SUNSHINE_PASS":      "secret",
		}}
		var gotHost, gotUser, gotPass, gotPIN string
		deps := cliDeps{
			ResolveTailscaleIP: func(ctx context.Context, hostname string) string { return "100.64.0.77" },
			PairSunshine: func(ctx context.Context, host, user, pass, pin string) error {
				gotHost, gotUser, gotPass, gotPIN = host, user, pass, pin
				return nil
			},
		}
		rc := handlePair(context.Background(), env, []string{"4821"}, out, deps)
		if rc != 0 {
			t.Fatalf("rc=%d stderr=%s", rc, stderr.String())
		}
		if gotHost != "100.64.0.77" || gotUser != "cloudrig" || gotPass != "secret" || gotPIN != "4821" {
			t.Fatalf("unexpected pair args: host=%q user=%q pass=%q pin=%q", gotHost, gotUser, gotPass, gotPIN)
		}
		if !strings.Contains(stderr.String(), `"id":"pair"`) || !strings.Contains(stderr.String(), `"state":"ok"`) {
			t.Fatalf("unexpected NDJSON events: %s", stderr.String())
		}
	})

	t.Run("pair error returns 1", func(t *testing.T) {
		t.Parallel()
		var stdout, stderr bytes.Buffer
		out := &output.Out{Stdout: &stdout, Stderr: &stderr, JSON: true}
		env := &config.Env{Values: map[string]string{"TAILSCALE_HOSTNAME": "cloudrig-box"}}
		deps := cliDeps{
			ResolveTailscaleIP: func(ctx context.Context, hostname string) string { return "100.64.0.77" },
			PairSunshine: func(ctx context.Context, host, user, pass, pin string) error {
				return errors.New("sunshine rejected PIN (401)")
			},
		}
		rc := handlePair(context.Background(), env, []string{"1234"}, out, deps)
		if rc != 1 || !strings.Contains(stderr.String(), "sunshine rejected PIN") {
			t.Fatalf("rc=%d stderr=%s", rc, stderr.String())
		}
	})
}

func TestHandleLogs(t *testing.T) {
	t.Parallel()

	t.Run("tailscale SSH success JSON and text", func(t *testing.T) {
		t.Parallel()
		env := &config.Env{Values: map[string]string{
			"TAILSCALE_HOSTNAME": "cloudrig-box",
			"VM_OS_MODE":         "linux",
		}}
		deps := cliDeps{
			ResolveTailscaleIP: func(ctx context.Context, hostname string) string { return "100.64.0.5" },
			FetchBootstrapLog: func(ctx context.Context, host, osMode string) (*stream.BootstrapStatus, error) {
				if host != "100.64.0.5" || osMode != "linux" {
					t.Errorf("unexpected FetchBootstrapLog args: host=%q osMode=%q", host, osMode)
				}
				return &stream.BootstrapStatus{Host: host, Ready: true, Lines: []string{"[cloudrig] Bootstrap complete"}}, nil
			},
		}

		var jsonOut, jsonErr bytes.Buffer
		rc := handleLogs(context.Background(), env, nil, &output.Out{Stdout: &jsonOut, Stderr: &jsonErr, JSON: true}, deps)
		if rc != 0 {
			t.Fatalf("JSON rc=%d stderr=%s", rc, jsonErr.String())
		}
		var bs stream.BootstrapStatus
		if err := json.Unmarshal(jsonOut.Bytes(), &bs); err != nil {
			t.Fatalf("unmarshal JSON: %v", err)
		}
		if !bs.Ready || bs.Host != "100.64.0.5" {
			t.Fatalf("unexpected JSON status: %+v", bs)
		}

		var textOut, textErr bytes.Buffer
		rc = handleLogs(context.Background(), env, nil, &output.Out{Stdout: &textOut, Stderr: &textErr, JSON: false}, deps)
		if rc != 0 || !strings.Contains(textOut.String(), "Bootstrap status (100.64.0.5): READY") {
			t.Fatalf("text rc=%d stdout=%q", rc, textOut.String())
		}
	})

	t.Run("explicit AWS console output and SSH fallback", func(t *testing.T) {
		t.Parallel()
		env := &config.Env{Values: map[string]string{"AWS_REGION": "us-east-1", "VM_OS_MODE": "windows"}}

		// Console succeeds
		var stdout, stderr bytes.Buffer
		deps := cliDeps{
			GetAWSStatusByID: func(ctx context.Context, region, instanceID string) (*aws.InstanceStatus, error) {
				return &aws.InstanceStatus{Exists: true, Region: region, InstanceID: instanceID, ExternalIP: "54.1.2.3"}, nil
			},
			GetAWSConsoleOutput: func(ctx context.Context, region, instanceID string) (string, error) {
				return "[cloudrig] Bootstrap complete\n", nil
			},
		}
		rc := handleLogs(context.Background(), env, []string{"--instance-id", "i-123"}, &output.Out{Stdout: &stdout, Stderr: &stderr, JSON: true}, deps)
		if rc != 0 || !strings.Contains(stdout.String(), `"ready": true`) {
			t.Fatalf("explicit AWS console rc=%d stdout=%q stderr=%q", rc, stdout.String(), stderr.String())
		}

		// Console fails -> falls back to SSH via ExternalIP
		stdout.Reset()
		stderr.Reset()
		deps.GetAWSConsoleOutput = func(ctx context.Context, region, instanceID string) (string, error) {
			return "", errors.New("console unavailable")
		}
		deps.FetchBootstrapLog = func(ctx context.Context, host, osMode string) (*stream.BootstrapStatus, error) {
			return &stream.BootstrapStatus{Host: host, Failed: true, Lines: []string{"[cloudrig] Bootstrap failed"}}, nil
		}
		rc = handleLogs(context.Background(), env, []string{"--instance-id", "i-123"}, &output.Out{Stdout: &stdout, Stderr: &stderr, JSON: false}, deps)
		if rc != 0 || !strings.Contains(stdout.String(), "Bootstrap status (54.1.2.3): FAILED") {
			t.Fatalf("explicit AWS SSH fallback rc=%d stdout=%q stderr=%q", rc, stdout.String(), stderr.String())
		}

		// Non-existent instance -> rc=1
		stderr.Reset()
		deps.GetAWSStatusByID = func(ctx context.Context, region, instanceID string) (*aws.InstanceStatus, error) {
			return &aws.InstanceStatus{Exists: false}, nil
		}
		rc = handleLogs(context.Background(), env, []string{"--instance-id", "i-missing"}, &output.Out{Stdout: &stdout, Stderr: &stderr, JSON: true}, deps)
		if rc != 1 || !strings.Contains(stderr.String(), "does not exist") {
			t.Fatalf("missing AWS instance rc=%d stderr=%q", rc, stderr.String())
		}
	})

	t.Run("GCP serial console fallback and explicit zone/name override", func(t *testing.T) {
		t.Parallel()
		env := &config.Env{Values: map[string]string{
			"CLOUD_PROVIDER":    "gcp",
			"GCP_INSTANCE_NAME": "default-vm",
		}}
		var gotName, gotZone string
		deps := cliDeps{
			ResolveTailscaleIP: func(ctx context.Context, hostname string) string { return "" },
			GetGCPStatus: func(ctx context.Context, env *config.Env, name, zone string) (*gcp.InstanceStatus, error) {
				gotName, gotZone = name, zone
				return &gcp.InstanceStatus{Exists: true, ExternalIP: "34.10.20.30"}, nil
			},
			GetGCPSerialPortOutput: func(ctx context.Context, env *config.Env, name, zone string) (string, error) {
				return "[cloudrig] Installing drivers...\n", nil
			},
		}
		var stdout, stderr bytes.Buffer
		rc := handleLogs(context.Background(), env, []string{"--name", "custom-vm", "--zone", "us-central1-a"}, &output.Out{Stdout: &stdout, Stderr: &stderr, JSON: false}, deps)
		if rc != 0 {
			t.Fatalf("GCP serial rc=%d stderr=%s", rc, stderr.String())
		}
		if gotName != "custom-vm" || gotZone != "us-central1-a" {
			t.Fatalf("got name=%q zone=%q, want custom-vm / us-central1-a", gotName, gotZone)
		}
		if !strings.Contains(stdout.String(), "INSTALLING (GCP Serial Console)") {
			t.Fatalf("unexpected stdout: %q", stdout.String())
		}

		// Missing GCP VM -> rc=1
		stderr.Reset()
		deps.GetGCPStatus = func(ctx context.Context, env *config.Env, name, zone string) (*gcp.InstanceStatus, error) {
			return &gcp.InstanceStatus{Exists: false}, nil
		}
		rc = handleLogs(context.Background(), env, nil, &output.Out{Stdout: &stdout, Stderr: &stderr, JSON: true}, deps)
		if rc != 1 || !strings.Contains(stderr.String(), "does not exist yet") {
			t.Fatalf("missing GCP VM rc=%d stderr=%q", rc, stderr.String())
		}
	})

	t.Run("default AWS console and SSH fallback", func(t *testing.T) {
		t.Parallel()
		env := &config.Env{Values: map[string]string{
			"CLOUD_PROVIDER":    "aws",
			"AWS_INSTANCE_NAME": "aws-rig",
		}}
		deps := cliDeps{
			ResolveTailscaleIP: func(ctx context.Context, hostname string) string { return "" },
			GetAWSStatus: func(ctx context.Context, env *config.Env) (*aws.InstanceStatus, error) {
				return &aws.InstanceStatus{Exists: true, Region: "us-west-2", InstanceID: "i-abc", ExternalIP: "52.1.2.3"}, nil
			},
			GetAWSConsoleOutput: func(ctx context.Context, region, instanceID string) (string, error) {
				return "", errors.New("no console yet")
			},
			FetchBootstrapLog: func(ctx context.Context, host, osMode string) (*stream.BootstrapStatus, error) {
				return &stream.BootstrapStatus{Host: host, Ready: true, Lines: []string{"ok"}}, nil
			},
		}
		var stdout, stderr bytes.Buffer
		rc := handleLogs(context.Background(), env, nil, &output.Out{Stdout: &stdout, Stderr: &stderr, JSON: false}, deps)
		if rc != 0 || !strings.Contains(stdout.String(), "Bootstrap status (52.1.2.3): READY") {
			t.Fatalf("default AWS SSH fallback rc=%d stdout=%q stderr=%q", rc, stdout.String(), stderr.String())
		}
	})
}

func TestHandleSSHAndHandleDeps(t *testing.T) {
	t.Parallel()

	t.Run("handleSSH passes resolved host and propagates error", func(t *testing.T) {
		t.Parallel()
		env := &config.Env{Values: map[string]string{"TAILSCALE_HOSTNAME": "cloudrig-box"}}
		var gotHost string
		deps := cliDeps{
			ResolveTailscaleIP: func(ctx context.Context, hostname string) string { return "100.64.0.22" },
			OpenSSH: func(ctx context.Context, host string) error {
				gotHost = host
				return nil
			},
		}
		var stdout, stderr bytes.Buffer
		out := &output.Out{Stdout: &stdout, Stderr: &stderr, JSON: true}
		if rc := handleSSH(context.Background(), env, out, deps); rc != 0 || gotHost != "100.64.0.22" {
			t.Fatalf("rc=%d host=%q stderr=%s", rc, gotHost, stderr.String())
		}

		deps.OpenSSH = func(ctx context.Context, host string) error { return errors.New("ssh failed") }
		if rc := handleSSH(context.Background(), env, out, deps); rc != 1 || !strings.Contains(stderr.String(), "ssh failed") {
			t.Fatalf("rc=%d stderr=%s", rc, stderr.String())
		}
	})

	t.Run("handleDeps formats JSON and text statuses", func(t *testing.T) {
		t.Parallel()
		deps := cliDeps{
			CheckDeps: func(ctx context.Context) []stream.DepStatus {
				return []stream.DepStatus{
					{Name: "moonlight", Installed: true, Required: "Streaming"},
					{Name: "aws", Installed: true, Broken: true, Error: "Broken Python awscli shim", Required: "AWS"},
					{Name: "gcloud", Installed: false, Required: "GCP"},
				}
			},
		}

		var jsonOut, jsonErr bytes.Buffer
		if rc := handleDeps(context.Background(), &output.Out{Stdout: &jsonOut, Stderr: &jsonErr, JSON: true}, deps); rc != 0 {
			t.Fatalf("JSON rc=%d stderr=%s", rc, jsonErr.String())
		}
		if !strings.Contains(jsonOut.String(), `"moonlight"`) || !strings.Contains(jsonOut.String(), `"Broken Python awscli shim"`) {
			t.Fatalf("unexpected JSON output: %s", jsonOut.String())
		}

		var textOut, textErr bytes.Buffer
		if rc := handleDeps(context.Background(), &output.Out{Stdout: &textOut, Stderr: &textErr, JSON: false}, deps); rc != 0 {
			t.Fatalf("text rc=%d stderr=%s", rc, textErr.String())
		}
		txt := textOut.String()
		if !strings.Contains(txt, "OK") || !strings.Contains(txt, "BROKEN") || !strings.Contains(txt, "MISSING") {
			t.Fatalf("unexpected text output:\n%s", txt)
		}
	})
}
