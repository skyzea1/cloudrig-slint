package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/skyzea1/cloudrig-slint/internal/config"
	"github.com/skyzea1/cloudrig-slint/internal/output"
	"github.com/skyzea1/cloudrig-slint/internal/stream"
)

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
