package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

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

	ready, lines := extractSerialBootstrapLines(raw)
	if !ready {
		t.Fatalf("expected ready=true for AWS console output")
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

	ready, extracted := extractSerialBootstrapLines(raw)
	if !ready {
		t.Fatalf("expected ready=true when [cloudrig] Bootstrap complete is present")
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
			t.Errorf("extractSerialBootstrapLines leaked secret %q:\n%s", secret, joined)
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
	ready, lines := extractSerialBootstrapLines("Set-Content -Path 'C:\\cloudrig-ready' -Value (Get-Date -Format o)\n")
	if !ready {
		t.Fatalf("expected ready=true for cloudrig-ready marker")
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
		ready, lines := extractSerialBootstrapLines(raw)
		if ready {
			t.Fatalf("expected ready=false while installing")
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
		gotReady, _ := extractSerialBootstrapLines(raw)
		if gotReady {
			t.Fatalf("extractSerialBootstrapLines must return ready=false when bootstrap failed")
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
			ready, lines := extractSerialBootstrapLines(raw)
			if ready {
				t.Errorf("raw=%q: got ready=true, want false", raw)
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
			ready, _ := extractSerialBootstrapLines(tc.raw)
			if ready != tc.want {
				t.Errorf("%s: got ready=%v, want %v", tc.name, ready, tc.want)
			}
		}
	})

	t.Run("readiness marker earlier than last 40 relevant lines", func(t *testing.T) {
		var b strings.Builder
		b.WriteString("Created C:\\cloudrig-ready\n")
		for i := 1; i <= 50; i++ {
			fmt.Fprintf(&b, "[cloudrig] step %d\n", i)
		}
		ready, lines := extractSerialBootstrapLines(b.String())
		if !ready {
			t.Fatalf("got ready=false, want true when marker precedes last 40 relevant lines")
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

		ready, lines := extractSerialBootstrapLines(raw)
		if ready {
			t.Fatalf("got ready=true, want false")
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

		ready, lines := extractSerialBootstrapLines(raw)
		if ready {
			t.Fatalf("got ready=true, want false")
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

		ready, lines := extractSerialBootstrapLines(b.String())
		if ready {
			t.Fatalf("got ready=true, want false")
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
		ready, lines := extractSerialBootstrapLines(b.String())
		if ready {
			t.Fatalf("got ready=true, want false")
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
		ready, lines := extractSerialBootstrapLines(raw)
		if ready || len(lines) != 40 {
			b.Fatalf("unexpected result: ready=%v len=%d", ready, len(lines))
		}
	}
}

func TestRunTopLevelStatusAndOpenForwardFlags(t *testing.T) {
	ctx := context.Background()

	t.Run("gcp status forwards name and zone flags", func(t *testing.T) {
		setupTestEnvFile(t, map[string]string{"CLOUD_PROVIDER": "gcp"})
		gcpCalls, awsCalls := stubCloudHandlers(t)

		if rc := run(ctx, []string{"status", "--name", "secondary-vm", "--zone", "asia-southeast1-b"}); rc != 0 {
			t.Fatalf("expected rc=0, got %d", rc)
		}
		if len(*awsCalls) != 0 {
			t.Fatalf("expected no AWS calls, got %v", *awsCalls)
		}
		want := []string{"status", "--name", "secondary-vm", "--zone", "asia-southeast1-b"}
		if len(*gcpCalls) != 1 || !slices.Equal((*gcpCalls)[0], want) {
			t.Fatalf("gcp status args = %v, want %v", *gcpCalls, want)
		}
	})

	t.Run("aws status forwards instance-id flag", func(t *testing.T) {
		setupTestEnvFile(t, map[string]string{"CLOUD_PROVIDER": "aws"})
		gcpCalls, awsCalls := stubCloudHandlers(t)

		if rc := run(ctx, []string{"status", "--instance-id", "i-0abc1234567890def"}); rc != 0 {
			t.Fatalf("expected rc=0, got %d", rc)
		}
		if len(*gcpCalls) != 0 {
			t.Fatalf("expected no GCP calls, got %v", *gcpCalls)
		}
		want := []string{"status", "--instance-id", "i-0abc1234567890def"}
		if len(*awsCalls) != 1 || !slices.Equal((*awsCalls)[0], want) {
			t.Fatalf("aws status args = %v, want %v", *awsCalls, want)
		}
	})

	t.Run("gcp open forwards name and zone flags", func(t *testing.T) {
		setupTestEnvFile(t, map[string]string{"CLOUD_PROVIDER": "gcp"})
		gcpCalls, _ := stubCloudHandlers(t)

		if rc := run(ctx, []string{"open", "--name", "secondary-vm", "--zone", "us-central1-a"}); rc != 0 {
			t.Fatalf("expected rc=0, got %d", rc)
		}
		want := []string{"open", "--name", "secondary-vm", "--zone", "us-central1-a"}
		if len(*gcpCalls) != 1 || !slices.Equal((*gcpCalls)[0], want) {
			t.Fatalf("gcp open args = %v, want %v", *gcpCalls, want)
		}
	})

	t.Run("aws open forwards instance-id flag", func(t *testing.T) {
		setupTestEnvFile(t, map[string]string{"CLOUD_PROVIDER": "aws"})
		_, awsCalls := stubCloudHandlers(t)

		if rc := run(ctx, []string{"open", "--instance-id", "i-0fedcba9876543210"}); rc != 0 {
			t.Fatalf("expected rc=0, got %d", rc)
		}
		want := []string{"open", "--instance-id", "i-0fedcba9876543210"}
		if len(*awsCalls) != 1 || !slices.Equal((*awsCalls)[0], want) {
			t.Fatalf("aws open args = %v, want %v", *awsCalls, want)
		}
	})
}

func TestIsExplicitSecondaryTargets(t *testing.T) {
	gcpEnv := &config.Env{Values: map[string]string{
		"GCP_INSTANCE_NAME": "cloudrig-box",
		"GCP_ZONE":          "asia-southeast1-a",
	}}
	if isExplicitSecondaryGCPTarget(gcpEnv, targetFlags{}) {
		t.Fatal("empty flags must not be secondary")
	}
	if isExplicitSecondaryGCPTarget(gcpEnv, targetFlags{Name: "cloudrig-box", Zone: "asia-southeast1-a"}) {
		t.Fatal("default name and zone must not be secondary")
	}
	if !isExplicitSecondaryGCPTarget(gcpEnv, targetFlags{Name: "cloudrig-l4", Zone: "asia-southeast1-a"}) {
		t.Fatal("different GCP name must be secondary")
	}
	if !isExplicitSecondaryGCPTarget(gcpEnv, targetFlags{Name: "cloudrig-box", Zone: "us-central1-a"}) {
		t.Fatal("different concrete GCP zone must be secondary")
	}

	gcpAnyZoneEnv := &config.Env{Values: map[string]string{
		"GCP_INSTANCE_NAME": "cloudrig-box",
		"GCP_ZONE":          "any",
	}}
	if isExplicitSecondaryGCPTarget(gcpAnyZoneEnv, targetFlags{Name: "cloudrig-box", Zone: "asia-southeast1-b"}) {
		t.Fatal("default GCP name with GCP_ZONE=any must not be secondary")
	}

	awsEnv := &config.Env{Values: map[string]string{
		"AWS_INSTANCE_NAME": "cloudrig-box",
	}}
	if isExplicitSecondaryAWSTarget(awsEnv, targetFlags{}, "cloudrig-box") {
		t.Fatal("empty AWS flags must not be secondary")
	}
	if isExplicitSecondaryAWSTarget(awsEnv, targetFlags{InstanceID: "i-111"}, "cloudrig-box") {
		t.Fatal("matching AWS_INSTANCE_NAME must not be secondary")
	}
	if !isExplicitSecondaryAWSTarget(awsEnv, targetFlags{InstanceID: "i-222"}, "cloudrig-secondary") {
		t.Fatal("different AWS instance name must be secondary")
	}
}

func stubHostResolverDeps(t *testing.T) {
	t.Helper()
	origTS := resolveTailscaleIP
	origAWS := awsGetStatus
	origAWSByID := awsGetStatusByID
	origGCP := gcpGetStatus
	origPair := pairSunshine
	origSSH := openSSH
	t.Cleanup(func() {
		resolveTailscaleIP = origTS
		awsGetStatus = origAWS
		awsGetStatusByID = origAWSByID
		gcpGetStatus = origGCP
		pairSunshine = origPair
		openSSH = origSSH
	})
}

func TestResolveTargetHost(t *testing.T) {
	ctx := context.Background()

	t.Run("secondary GCP VM bypasses global TAILSCALE_HOSTNAME", func(t *testing.T) {
		stubHostResolverDeps(t)
		tsCalled := false
		resolveTailscaleIP = func(_ context.Context, _ string) string {
			tsCalled = true
			return "100.64.0.10"
		}
		var gotName, gotZone string
		gcpGetStatus = func(_ context.Context, _ *config.Env, name, zone string) (*gcp.InstanceStatus, error) {
			gotName, gotZone = name, zone
			return &gcp.InstanceStatus{Exists: true, Status: "RUNNING", ExternalIP: "34.124.55.66"}, nil
		}

		env := &config.Env{Values: map[string]string{
			"CLOUD_PROVIDER":     "gcp",
			"GCP_INSTANCE_NAME":  "cloudrig-box",
			"GCP_ZONE":           "asia-southeast1-a",
			"TAILSCALE_HOSTNAME": "cloudrig-default",
		}}
		host, err := resolveTargetHost(ctx, env, targetFlags{Name: "cloudrig-l4", Zone: "asia-southeast1-b"})
		if err != nil {
			t.Fatalf("resolveTargetHost error: %v", err)
		}
		if tsCalled {
			t.Fatal("expected global TAILSCALE_HOSTNAME lookup to be bypassed for secondary GCP VM")
		}
		if gotName != "cloudrig-l4" || gotZone != "asia-southeast1-b" {
			t.Fatalf("gcpGetStatus called with (%q, %q), want (cloudrig-l4, asia-southeast1-b)", gotName, gotZone)
		}
		if host != "34.124.55.66" {
			t.Fatalf("host = %q, want 34.124.55.66", host)
		}
	})

	t.Run("secondary AWS VM bypasses global TAILSCALE_HOSTNAME", func(t *testing.T) {
		stubHostResolverDeps(t)
		tsCalled := false
		resolveTailscaleIP = func(_ context.Context, _ string) string {
			tsCalled = true
			return "100.64.0.10"
		}
		var gotRegion, gotID string
		awsGetStatusByID = func(_ context.Context, region, id string) (*aws.InstanceStatus, error) {
			gotRegion, gotID = region, id
			return &aws.InstanceStatus{
				Exists:     true,
				Name:       "aws-secondary",
				Status:     "RUNNING",
				ExternalIP: "54.169.88.77",
			}, nil
		}

		env := &config.Env{Values: map[string]string{
			"CLOUD_PROVIDER":     "aws",
			"AWS_REGION":         "ap-southeast-1",
			"AWS_INSTANCE_NAME":  "cloudrig-box",
			"TAILSCALE_HOSTNAME": "cloudrig-default",
		}}
		host, err := resolveTargetHost(ctx, env, targetFlags{InstanceID: "i-0secondary123456"})
		if err != nil {
			t.Fatalf("resolveTargetHost error: %v", err)
		}
		if tsCalled {
			t.Fatal("expected global TAILSCALE_HOSTNAME lookup to be bypassed for secondary AWS VM")
		}
		if gotRegion != "ap-southeast-1" || gotID != "i-0secondary123456" {
			t.Fatalf("awsGetStatusByID called with (%q, %q)", gotRegion, gotID)
		}
		if host != "54.169.88.77" {
			t.Fatalf("host = %q, want 54.169.88.77", host)
		}
	})

	t.Run("default VM preserves Tailscale-first resolution with external IP fallback", func(t *testing.T) {
		stubHostResolverDeps(t)
		resolveTailscaleIP = func(_ context.Context, hostname string) string {
			if hostname == "cloudrig-default" {
				return "100.64.0.10"
			}
			return ""
		}
		gcpGetStatus = func(_ context.Context, _ *config.Env, _, _ string) (*gcp.InstanceStatus, error) {
			return &gcp.InstanceStatus{Exists: true, Status: "RUNNING", ExternalIP: "34.124.1.2"}, nil
		}

		env := &config.Env{Values: map[string]string{
			"CLOUD_PROVIDER":     "gcp",
			"GCP_INSTANCE_NAME":  "cloudrig-box",
			"GCP_ZONE":           "asia-southeast1-a",
			"TAILSCALE_HOSTNAME": "cloudrig-default",
		}}
		host, err := resolveTargetHost(ctx, env, targetFlags{})
		if err != nil || host != "100.64.0.10" {
			t.Fatalf("default Tailscale host = (%q, %v), want (100.64.0.10, nil)", host, err)
		}

		// When Tailscale is offline, fall back to external IP.
		resolveTailscaleIP = func(_ context.Context, _ string) string { return "" }
		host, err = resolveTargetHost(ctx, env, targetFlags{})
		if err != nil || host != "34.124.1.2" {
			t.Fatalf("default fallback host = (%q, %v), want (34.124.1.2, nil)", host, err)
		}
	})
}

func TestHandlePairParsesTargetFlagsInAnyOrderAndRejectsStoppedVM(t *testing.T) {
	ctx := context.Background()

	t.Run("pin before flags and flags before pin both target secondary VM", func(t *testing.T) {
		for _, args := range [][]string{
			{"1234", "--name", "cloudrig-l4", "--zone", "asia-southeast1-b"},
			{"--name", "cloudrig-l4", "--zone", "asia-southeast1-b", "1234"},
			{"--name=cloudrig-l4", "1234", "--zone=asia-southeast1-b"},
		} {
			stubHostResolverDeps(t)
			resolveTailscaleIP = func(_ context.Context, _ string) string { return "100.64.0.10" }
			gcpGetStatus = func(_ context.Context, _ *config.Env, name, zone string) (*gcp.InstanceStatus, error) {
				if name != "cloudrig-l4" || zone != "asia-southeast1-b" {
					t.Errorf("unexpected gcp target (%q, %q)", name, zone)
				}
				return &gcp.InstanceStatus{Exists: true, Status: "RUNNING", ExternalIP: "34.124.55.66"}, nil
			}
			var gotHost, gotPin string
			pairSunshine = func(_ context.Context, host, _, _, pin string) error {
				gotHost, gotPin = host, pin
				return nil
			}

			env := &config.Env{Values: map[string]string{
				"CLOUD_PROVIDER":     "gcp",
				"GCP_INSTANCE_NAME":  "cloudrig-box",
				"GCP_ZONE":           "asia-southeast1-a",
				"TAILSCALE_HOSTNAME": "cloudrig-default",
				"SUNSHINE_USER":      "cloudrig",
				"SUNSHINE_PASS":      "secret",
			}}
			out, stderr := newTestOut()
			if rc := handlePair(ctx, env, args, out); rc != 0 {
				t.Fatalf("handlePair(%v) = %d, stderr=%s", args, rc, stderr.String())
			}
			if gotHost != "34.124.55.66" || gotPin != "1234" {
				t.Fatalf("pairSunshine called with host=%q pin=%q, want 34.124.55.66 / 1234", gotHost, gotPin)
			}
		}
	})

	t.Run("stopped targeted VM returns clear error without calling PairSunshine", func(t *testing.T) {
		stubHostResolverDeps(t)
		awsGetStatusByID = func(_ context.Context, _, _ string) (*aws.InstanceStatus, error) {
			return &aws.InstanceStatus{Exists: true, Name: "aws-secondary", Status: "STOPPED", ExternalIP: ""}, nil
		}
		pairCalled := false
		pairSunshine = func(_ context.Context, _, _, _, _ string) error {
			pairCalled = true
			return nil
		}

		env := &config.Env{Values: map[string]string{
			"CLOUD_PROVIDER":    "aws",
			"AWS_REGION":        "ap-southeast-1",
			"AWS_INSTANCE_NAME": "cloudrig-box",
		}}
		out, stderr := newTestOut()
		if rc := handlePair(ctx, env, []string{"1234", "--instance-id", "i-0stopped123"}, out); rc != 1 {
			t.Fatalf("expected rc=1 for stopped VM, got %d", rc)
		}
		if pairCalled {
			t.Fatal("PairSunshine must not be called when VM is stopped")
		}
		if !strings.Contains(stderr.String(), "STOPPED") {
			t.Fatalf("expected clear stopped error, got: %s", stderr.String())
		}
	})
}

func TestHandleSSHResolvesTargetHostAndPassesOSMode(t *testing.T) {
	ctx := context.Background()

	t.Run("top-level ssh parses AWS instance-id and passes windows VM_OS_MODE", func(t *testing.T) {
		stubHostResolverDeps(t)
		setupTestEnvFile(t, map[string]string{
			"CLOUD_PROVIDER":     "aws",
			"AWS_REGION":         "ap-southeast-1",
			"AWS_INSTANCE_NAME":  "cloudrig-box",
			"TAILSCALE_HOSTNAME": "cloudrig-default",
			"VM_OS_MODE":         "windows",
		})
		tsCalled := false
		resolveTailscaleIP = func(_ context.Context, _ string) string {
			tsCalled = true
			return "100.64.0.10"
		}
		awsGetStatusByID = func(_ context.Context, region, id string) (*aws.InstanceStatus, error) {
			if region != "ap-southeast-1" || id != "i-0win999" {
				t.Errorf("unexpected aws lookup (%q, %q)", region, id)
			}
			return &aws.InstanceStatus{Exists: true, Name: "win-rig-2", Status: "RUNNING", ExternalIP: "54.169.99.1"}, nil
		}
		var gotHost, gotOS string
		openSSH = func(_ context.Context, host, osMode string) error {
			gotHost, gotOS = host, osMode
			return nil
		}

		if rc := run(ctx, []string{"ssh", "--instance-id", "i-0win999"}); rc != 0 {
			t.Fatalf("expected rc=0, got %d", rc)
		}
		if tsCalled {
			t.Fatal("expected Tailscale lookup to be bypassed for secondary AWS VM")
		}
		if gotHost != "54.169.99.1" || gotOS != "windows" {
			t.Fatalf("openSSH called with (%q, %q), want (54.169.99.1, windows)", gotHost, gotOS)
		}
	})

	t.Run("top-level ssh parses GCP name and zone and passes linux VM_OS_MODE", func(t *testing.T) {
		stubHostResolverDeps(t)
		setupTestEnvFile(t, map[string]string{
			"CLOUD_PROVIDER":     "gcp",
			"GCP_INSTANCE_NAME":  "cloudrig-box",
			"GCP_ZONE":           "asia-southeast1-a",
			"TAILSCALE_HOSTNAME": "cloudrig-default",
			"VM_OS_MODE":         "linux",
		})
		gcpGetStatus = func(_ context.Context, _ *config.Env, name, zone string) (*gcp.InstanceStatus, error) {
			if name != "linux-rig-2" || zone != "us-central1-a" {
				t.Errorf("unexpected gcp lookup (%q, %q)", name, zone)
			}
			return &gcp.InstanceStatus{Exists: true, Status: "RUNNING", ExternalIP: "35.200.1.9"}, nil
		}
		var gotHost, gotOS string
		openSSH = func(_ context.Context, host, osMode string) error {
			gotHost, gotOS = host, osMode
			return nil
		}

		if rc := run(ctx, []string{"ssh", "--name", "linux-rig-2", "--zone", "us-central1-a"}); rc != 0 {
			t.Fatalf("expected rc=0, got %d", rc)
		}
		if gotHost != "35.200.1.9" || gotOS != "linux" {
			t.Fatalf("openSSH called with (%q, %q), want (35.200.1.9, linux)", gotHost, gotOS)
		}
	})
}
