package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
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
		name    string
		args    []string
		want    targetFlags
		wantErr string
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
				Name:    "cloudrig-dev-l4",
				Zone:    "asia-southeast1-b",
				ZoneSet: true,
			},
		},
		{
			name: "gcp image create with name zone and image-name",
			args: []string{"--name", "cloudrig-dev-l4", "--zone", "us-central1-a", "--image-name", "win11-baked"},
			want: targetFlags{
				Name:      "cloudrig-dev-l4",
				Zone:      "us-central1-a",
				ZoneSet:   true,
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
			name: "supports equals-delimited flags and tailscale-host",
			args: []string{
				"--name=vm-secondary",
				"--zone=us-central1-b",
				"--instance-id=i-0123456789abcdef0",
				"--image-name=img-v2",
				"--tailscale-host=secondary-rig.tailnet.ts.net",
				"--purge",
			},
			want: targetFlags{
				Name:          "vm-secondary",
				Zone:          "us-central1-b",
				ZoneSet:       true,
				InstanceID:    "i-0123456789abcdef0",
				ImageName:     "img-v2",
				TailscaleHost: "secondary-rig.tailnet.ts.net",
				IncludeAll:    true,
			},
		},
		{
			name: "normalizes case-insensitive zone any to empty string",
			args: []string{"--name", "vm-2", "--zone", "AnY"},
			want: targetFlags{
				Name:    "vm-2",
				Zone:    "",
				ZoneSet: true,
			},
		},
		{
			name: "normalizes equals-delimited zone any",
			args: []string{"--zone=ANY"},
			want: targetFlags{
				Zone:    "",
				ZoneSet: true,
			},
		},
		{
			name: "trims surrounding whitespace",
			args: []string{"--name", "  vm-2  ", "--zone", "  asia-east1-a  ", "--instance-id", "  i-0123456789abcdef0  "},
			want: targetFlags{
				Name:       "vm-2",
				Zone:       "asia-east1-a",
				ZoneSet:    true,
				InstanceID: "i-0123456789abcdef0",
			},
		},
		{
			name:    "rejects missing instance-id value",
			args:    []string{"--instance-id"},
			wantErr: "--instance-id requires a valid EC2 instance ID",
		},
		{
			name:    "rejects dangling instance-id followed by another flag",
			args:    []string{"--instance-id", "--include-disks"},
			wantErr: "--instance-id requires a valid EC2 instance ID",
		},
		{
			name:    "rejects invalid instance-id value",
			args:    []string{"--instance-id=i-abc"},
			wantErr: "invalid EC2 instance ID",
		},
		{
			name:    "rejects empty equals value",
			args:    []string{"--name="},
			wantErr: "--name requires a non-empty value",
		},
		{
			name:    "rejects missing zone value",
			args:    []string{"--zone"},
			wantErr: "--zone requires a value",
		},
		{
			name:    "rejects unknown flag",
			args:    []string{"--bogus"},
			wantErr: "unknown flag",
		},
		{
			name:    "rejects invalid tailscale-host",
			args:    []string{"--tailscale-host", "bad host!"},
			wantErr: "invalid --tailscale-host",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseTargetFlags(tc.args)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("parseTargetFlags(%v) err = %v, want substring %q", tc.args, err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("parseTargetFlags(%v) unexpected error: %v", tc.args, err)
			}
			if got != tc.want {
				t.Fatalf("parseTargetFlags(%v) = %+v, want %+v", tc.args, got, tc.want)
			}
		})
	}
}

func TestParseGCPCreateFlags(t *testing.T) {
	tests := []struct {
		name             string
		args             []string
		wantOnDemand     bool
		wantAllowNewDisk bool
	}{
		{
			name:             "defaults false",
			args:             nil,
			wantOnDemand:     false,
			wantAllowNewDisk: false,
		},
		{
			name:             "on-demand only",
			args:             []string{"--on-demand"},
			wantOnDemand:     true,
			wantAllowNewDisk: false,
		},
		{
			name:             "allow-new-games-disk only",
			args:             []string{"--allow-new-games-disk"},
			wantOnDemand:     false,
			wantAllowNewDisk: true,
		},
		{
			name:             "both flags",
			args:             []string{"--allow-new-games-disk", "--on-demand"},
			wantOnDemand:     true,
			wantAllowNewDisk: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			gotOnDemand, gotAllowNewDisk := parseGCPCreateFlags(tc.args)
			if gotOnDemand != tc.wantOnDemand || gotAllowNewDisk != tc.wantAllowNewDisk {
				t.Fatalf("parseGCPCreateFlags(%v) = (%v, %v), want (%v, %v)",
					tc.args, gotOnDemand, gotAllowNewDisk, tc.wantOnDemand, tc.wantAllowNewDisk)
			}
		})
	}
}

func TestRenderBootstrapStatus(t *testing.T) {
	tests := []struct {
		name        string
		bs          *stream.BootstrapStatus
		sourceLabel string
		jsonMode    bool
		wantHeader  string
	}{
		{
			name:       "installing plain",
			bs:         &stream.BootstrapStatus{Host: "100.64.0.1", Lines: []string{"step 1"}},
			wantHeader: "Bootstrap status (100.64.0.1): INSTALLING",
		},
		{
			name:        "installing with GCP source suffix",
			bs:          &stream.BootstrapStatus{Host: "34.1.2.3", Lines: []string{"booting"}},
			sourceLabel: "GCP Serial Console",
			wantHeader:  "Bootstrap status (34.1.2.3): INSTALLING (GCP Serial Console)",
		},
		{
			name:        "ready omits source suffix",
			bs:          &stream.BootstrapStatus{Host: "34.1.2.3", Ready: true, Lines: []string{"done"}},
			sourceLabel: "AWS EC2 Console",
			wantHeader:  "Bootstrap status (34.1.2.3): READY",
		},
		{
			name:        "failed takes precedence over ready with suffix",
			bs:          &stream.BootstrapStatus{Host: "i-123", Ready: true, Failed: true, Lines: []string{"err"}},
			sourceLabel: "AWS EC2 Console",
			wantHeader:  "Bootstrap status (i-123): FAILED (AWS EC2 Console)",
		},
		{
			name:       "failed on ssh fallback",
			bs:         &stream.BootstrapStatus{Host: "100.64.0.1", Failed: true, Lines: []string{"boom"}},
			wantHeader: "Bootstrap status (100.64.0.1): FAILED",
		},
		{
			name:     "json mode",
			bs:       &stream.BootstrapStatus{Host: "100.64.0.1", Ready: false, Failed: true, Lines: []string{"boom"}},
			jsonMode: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			out := &output.Out{Stdout: &stdout, Stderr: &stderr, JSON: tc.jsonMode}
			if rc := renderBootstrapStatus(out, tc.bs, tc.sourceLabel); rc != 0 {
				t.Fatalf("renderBootstrapStatus() rc = %d, want 0", rc)
			}
			if tc.jsonMode {
				var decoded stream.BootstrapStatus
				if err := json.Unmarshal(stdout.Bytes(), &decoded); err != nil {
					t.Fatalf("unmarshal JSON: %v", err)
				}
				if decoded.Host != tc.bs.Host || decoded.Failed != tc.bs.Failed || decoded.Ready != tc.bs.Ready {
					t.Fatalf("decoded = %+v, want %+v", decoded, *tc.bs)
				}
				return
			}
			got := stdout.String()
			if !strings.HasPrefix(got, tc.wantHeader+"\n") {
				t.Fatalf("stdout = %q, want prefix %q", got, tc.wantHeader)
			}
			for _, line := range tc.bs.Lines {
				if !strings.Contains(got, line+"\n") {
					t.Fatalf("stdout %q missing line %q", got, line)
				}
			}
		})
	}
}

func TestResolveLaunchDisplay(t *testing.T) {
	t.Run("auto resolution preserves explicit numeric FPS without warning", func(t *testing.T) {
		env := &config.Env{Values: map[string]string{
			"GAME_RES": "auto",
			"GAME_FPS": "60",
		}}
		res, fps, warn := resolveLaunchDisplay(env, func() (stream.DisplayMode, error) {
			return stream.DisplayMode{Width: 2560, Height: 1440, RefreshHz: 144}, nil
		})
		if res != "2560x1440" || fps != 60 || warn != "" {
			t.Fatalf("got (%s@%d, warn=%q), want (2560x1440@60, empty)", res, fps, warn)
		}
	})

	t.Run("auto resolution with auto FPS matches both", func(t *testing.T) {
		env := &config.Env{Values: map[string]string{
			"GAME_RES": "auto",
			"GAME_FPS": "auto",
		}}
		res, fps, warn := resolveLaunchDisplay(env, func() (stream.DisplayMode, error) {
			return stream.DisplayMode{Width: 3440, Height: 1440, RefreshHz: 144}, nil
		})
		if res != "3440x1440" || fps != 144 || warn != "" {
			t.Fatalf("got (%s@%d, warn=%q), want (3440x1440@144, empty)", res, fps, warn)
		}
	})

	t.Run("explicit resolution with auto FPS matches only refresh rate", func(t *testing.T) {
		env := &config.Env{Values: map[string]string{
			"GAME_RES": "2560x1440",
			"GAME_FPS": "auto",
		}}
		res, fps, warn := resolveLaunchDisplay(env, func() (stream.DisplayMode, error) {
			return stream.DisplayMode{Width: 3440, Height: 1440, RefreshHz: 144}, nil
		})
		if res != "2560x1440" || fps != 144 || warn != "" {
			t.Fatalf("got (%s@%d, warn=%q), want (2560x1440@144, empty)", res, fps, warn)
		}
	})

	t.Run("auto falls back with warning when detection fails or refresh is zero", func(t *testing.T) {
		env := &config.Env{Values: map[string]string{
			"GAME_RES": "auto",
			"GAME_FPS": "auto",
		}}
		res, fps, warn := resolveLaunchDisplay(env, func() (stream.DisplayMode, error) {
			return stream.DisplayMode{}, errors.New("xrandr failed")
		})
		if res != "1920x1080" || fps != 60 || !strings.Contains(warn, "xrandr failed") {
			t.Fatalf("got (%s@%d, warn=%q), want 1920x1080@60 with error warning", res, fps, warn)
		}
		res, fps, warn = resolveLaunchDisplay(env, func() (stream.DisplayMode, error) {
			return stream.DisplayMode{Width: 3024, Height: 1964, RefreshHz: 0}, nil
		})
		if res != "3024x1964" || fps != 60 || warn == "" {
			t.Fatalf("got (%s@%d, warn=%q), want 3024x1964@60 with refresh warning", res, fps, warn)
		}
	})

	t.Run("explicit custom resolution keeps configured FPS without invoking detect", func(t *testing.T) {
		called := false
		env := &config.Env{Values: map[string]string{
			"GAME_RES": "2560x1440",
			"GAME_FPS": "120",
		}}
		res, fps, warn := resolveLaunchDisplay(env, func() (stream.DisplayMode, error) {
			called = true
			return stream.DisplayMode{Width: 3840, Height: 2160, RefreshHz: 144}, nil
		})
		if called {
			t.Fatalf("expected detect not to be called when GAME_RES and GAME_FPS are explicit")
		}
		if res != "2560x1440" || fps != 120 || warn != "" {
			t.Fatalf("got (%s@%d, warn=%q), want (2560x1440@120, empty)", res, fps, warn)
		}
	})
}

func TestLaunchMoonlightForEnvSanitization(t *testing.T) {
	cases := []struct {
		name        string
		values      map[string]string
		waitForExit bool
		wantOpts    stream.LaunchOptions
	}{
		{
			name: "valid settings trimmed and forwarded",
			values: map[string]string{
				"GAME_RES":          "2560x1440",
				"GAME_FPS":          "120",
				"GAME_BITRATE_KBPS": " 50000 ",
				"GAME_DISPLAY_MODE": " borderless ",
				"GAME_VIDEO_CODEC":  " HEVC ",
				"GAME_PERF_OVERLAY": "1",
			},
			waitForExit: true,
			wantOpts: stream.LaunchOptions{
				Host:        "100.64.0.10",
				Resolution:  "2560x1440",
				FPS:         120,
				BitrateKbps: 50000,
				DisplayMode: "borderless",
				VideoCodec:  "HEVC",
				PerfOverlay: true,
				WaitForExit: true,
			},
		},
		{
			name: "bitrate above max falls back to default",
			values: map[string]string{
				"GAME_RES":          "1920x1080",
				"GAME_FPS":          "60",
				"GAME_BITRATE_KBPS": "150001",
				"GAME_DISPLAY_MODE": "  windowed  ",
				"GAME_VIDEO_CODEC":  "  AV1  ",
				"GAME_PERF_OVERLAY": "0",
			},
			waitForExit: false,
			wantOpts: stream.LaunchOptions{
				Host:        "100.64.0.10",
				Resolution:  "1920x1080",
				FPS:         60,
				BitrateKbps: config.DefaultGameBitrateKbps,
				DisplayMode: "windowed",
				VideoCodec:  "AV1",
				PerfOverlay: false,
				WaitForExit: false,
			},
		},
		{
			name: "bitrate below min or malformed falls back to default",
			values: map[string]string{
				"GAME_RES":          "1920x1080",
				"GAME_FPS":          "60",
				"GAME_BITRATE_KBPS": "499",
				"GAME_DISPLAY_MODE": "\tfullscreen\t",
				"GAME_VIDEO_CODEC":  "\tauto\t",
				"GAME_PERF_OVERLAY": "true",
			},
			waitForExit: true,
			wantOpts: stream.LaunchOptions{
				Host:        "100.64.0.10",
				Resolution:  "1920x1080",
				FPS:         60,
				BitrateKbps: config.DefaultGameBitrateKbps,
				DisplayMode: "fullscreen",
				VideoCodec:  "auto",
				PerfOverlay: true,
				WaitForExit: true,
			},
		},
		{
			name: "malformed bitrate string falls back to default",
			values: map[string]string{
				"GAME_RES":          "1920x1080",
				"GAME_FPS":          "60",
				"GAME_BITRATE_KBPS": "not-a-number",
				"GAME_DISPLAY_MODE": "borderless",
				"GAME_VIDEO_CODEC":  "H.264",
				"GAME_PERF_OVERLAY": "0",
			},
			waitForExit: false,
			wantOpts: stream.LaunchOptions{
				Host:        "100.64.0.10",
				Resolution:  "1920x1080",
				FPS:         60,
				BitrateKbps: config.DefaultGameBitrateKbps,
				DisplayMode: "borderless",
				VideoCodec:  "H.264",
				PerfOverlay: false,
				WaitForExit: false,
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var got stream.LaunchOptions
			deps := cliDeps{
				LaunchMoonlight: func(_ context.Context, opts stream.LaunchOptions) error {
					got = opts
					return nil
				},
			}

			env := &config.Env{Values: tc.values}
			if err := launchMoonlightForEnv(context.Background(), env, nil, tc.wantOpts.Host, tc.waitForExit, deps); err != nil {
				t.Fatalf("launchMoonlightForEnv failed: %v", err)
			}
			if got != tc.wantOpts {
				t.Fatalf("launchMoonlightForEnv passed %+v, want %+v", got, tc.wantOpts)
			}
		})
	}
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

	t.Run("gcp status forwards name and zone flags", func(t *testing.T) {
		setupTestEnvFile(t, map[string]string{"CLOUD_PROVIDER": "gcp"})
		gcpCalls, awsCalls := stubCloudHandlers(t)

		rc := run(ctx, []string{"status", "--name", "gaming-vm", "--zone", "asia-southeast1-b"})
		if rc != 0 {
			t.Fatalf("expected rc=0, got %d", rc)
		}
		if len(*awsCalls) != 0 {
			t.Fatalf("expected no AWS calls, got %v", *awsCalls)
		}
		want := []string{"status", "--name", "gaming-vm", "--zone", "asia-southeast1-b"}
		if len(*gcpCalls) != 1 || !slices.Equal((*gcpCalls)[0], want) {
			t.Fatalf("gcp status args = %v, want %v", *gcpCalls, want)
		}
	})

	t.Run("aws status forwards instance-id flag", func(t *testing.T) {
		setupTestEnvFile(t, map[string]string{"CLOUD_PROVIDER": "aws"})
		gcpCalls, awsCalls := stubCloudHandlers(t)

		rc := run(ctx, []string{"status", "--instance-id", "i-0abc1234567890def"})
		if rc != 0 {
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
		gcpCalls, awsCalls := stubCloudHandlers(t)

		rc := run(ctx, []string{"open", "--name", "gaming-vm", "--zone", "us-central1-a"})
		if rc != 0 {
			t.Fatalf("expected rc=0, got %d", rc)
		}
		if len(*awsCalls) != 0 {
			t.Fatalf("expected no AWS calls, got %v", *awsCalls)
		}
		want := []string{"open", "--name", "gaming-vm", "--zone", "us-central1-a"}
		if len(*gcpCalls) != 1 || !slices.Equal((*gcpCalls)[0], want) {
			t.Fatalf("gcp open args = %v, want %v", *gcpCalls, want)
		}
	})

	t.Run("aws open forwards instance-id flag", func(t *testing.T) {
		setupTestEnvFile(t, map[string]string{"CLOUD_PROVIDER": "aws"})
		gcpCalls, awsCalls := stubCloudHandlers(t)

		rc := run(ctx, []string{"open", "--instance-id", "i-0abc1234567890def"})
		if rc != 0 {
			t.Fatalf("expected rc=0, got %d", rc)
		}
		if len(*gcpCalls) != 0 {
			t.Fatalf("expected no GCP calls, got %v", *gcpCalls)
		}
		want := []string{"open", "--instance-id", "i-0abc1234567890def"}
		if len(*awsCalls) != 1 || !slices.Equal((*awsCalls)[0], want) {
			t.Fatalf("aws open args = %v, want %v", *awsCalls, want)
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

func TestBootstrapStatusLabel(t *testing.T) {
	tests := []struct {
		name   string
		bs     *stream.BootstrapStatus
		source string
		want   string
	}{
		{
			name:   "failed over SSH prints FAILED",
			bs:     &stream.BootstrapStatus{Host: "100.64.0.10", Ready: false, Failed: true},
			source: "",
			want:   "FAILED",
		},
		{
			name:   "failed takes precedence over ready",
			bs:     &stream.BootstrapStatus{Host: "100.64.0.10", Ready: true, Failed: true},
			source: "",
			want:   "FAILED",
		},
		{
			name:   "failed with console source includes source",
			bs:     &stream.BootstrapStatus{Host: "i-123", Ready: false, Failed: true},
			source: "AWS EC2 Console",
			want:   "FAILED (AWS EC2 Console)",
		},
		{
			name:   "ready prints READY",
			bs:     &stream.BootstrapStatus{Host: "100.64.0.10", Ready: true, Failed: false},
			source: "",
			want:   "READY",
		},
		{
			name:   "installing prints INSTALLING",
			bs:     &stream.BootstrapStatus{Host: "100.64.0.10", Ready: false, Failed: false},
			source: "",
			want:   "INSTALLING",
		},
		{
			name:   "installing with console source includes source",
			bs:     &stream.BootstrapStatus{Host: "i-123", Ready: false, Failed: false},
			source: "AWS EC2 Console",
			want:   "INSTALLING (AWS EC2 Console)",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := bootstrapStatusLabel(tc.bs, tc.source); got != tc.want {
				t.Fatalf("bootstrapStatusLabel(%+v, %q) = %q, want %q", tc.bs, tc.source, got, tc.want)
			}
		})
	}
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

func TestParseTargetFlagsWithPositionalsProviderAndEquals(t *testing.T) {
	t.Parallel()

	flags, pos, err := parseTargetFlagsWithPositionals([]string{
		"1234", "--provider", "AWS", "--instance-id=i-0123456789abcdef0",
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if flags.Provider != "aws" || flags.InstanceID != "i-0123456789abcdef0" {
		t.Fatalf("got flags %+v", flags)
	}
	if !slices.Equal(pos, []string{"1234"}) {
		t.Fatalf("got positionals %v, want [1234]", pos)
	}

	if _, _, err := parseTargetFlagsWithPositionals([]string{"--provider", "azure"}); err == nil {
		t.Fatalf("expected error for unsupported provider")
	}
}

func TestPopulateStreamingReadinessUsesPerVMHostnameAndLegacyFallback(t *testing.T) {
	t.Parallel()

	var resolvedHosts []string
	var probedTargets []string
	deps := cliDeps{
		ResolveTailscaleIP: func(_ context.Context, host string) string {
			resolvedHosts = append(resolvedHosts, host)
			switch host {
			case "cloudrig-box-vm2":
				return "100.64.0.22"
			case "cloudrig-box":
				return "100.64.0.11"
			default:
				return ""
			}
		},
		ProbeTCP: func(_ context.Context, host, port string, _ time.Duration) bool {
			probedTargets = append(probedTargets, host+":"+port)
			return host == "100.64.0.22" && port == "47989"
		},
	}

	env := &config.Env{Values: map[string]string{"TAILSCALE_HOSTNAME": "cloudrig-box"}}

	ip, ready := populateStreamingReadiness(context.Background(), env, streamingTarget{VMName: "vm2", TailscaleHost: "cloudrig-box-vm2", ExternalIP: "34.1.2.2"}, deps)
	if ip != "100.64.0.22" || !ready {
		t.Fatalf("got (ip=%q, ready=%v), want (100.64.0.22, true)", ip, ready)
	}

	// Legacy fallback when per-VM hostname is empty
	ipLegacy, readyLegacy := populateStreamingReadiness(context.Background(), env, streamingTarget{IsDefault: true, ExternalIP: "34.1.2.1"}, deps)
	if ipLegacy != "100.64.0.11" || readyLegacy {
		t.Fatalf("legacy got (ip=%q, ready=%v), want (100.64.0.11, false)", ipLegacy, readyLegacy)
	}

	if !slices.Equal(resolvedHosts, []string{"cloudrig-box-vm2", "cloudrig-box"}) {
		t.Fatalf("resolvedHosts = %v", resolvedHosts)
	}
	if !slices.Equal(probedTargets, []string{"100.64.0.22:47989", "100.64.0.11:47989"}) {
		t.Fatalf("probedTargets = %v", probedTargets)
	}
}

func TestHandlePairSSHLogsMultiVMTargetFlags(t *testing.T) {
	t.Parallel()

	baseDeps := func() cliDeps {
		return cliDeps{
			ProbeTCP: func(_ context.Context, _, port string, _ time.Duration) bool {
				return port == "47990"
			},
			GetGCPStatus: func(_ context.Context, _ *config.Env, name, zone string) (*gcp.InstanceStatus, error) {
				if name == "vm2" && zone == "us-central1-b" {
					return &gcp.InstanceStatus{
						Exists:            true,
						Name:              "vm2",
						Zone:              "us-central1-b",
						ExternalIP:        "34.10.0.2",
						TailscaleHostname: "cloudrig-box-vm2",
					}, nil
				}
				if name == "legacy-vm" {
					return &gcp.InstanceStatus{
						Exists:     true,
						Name:       "legacy-vm",
						Zone:       "us-central1-a",
						ExternalIP: "34.10.0.1",
					}, nil
				}
				return &gcp.InstanceStatus{Exists: false}, nil
			},
			GetAWSStatusByID: func(_ context.Context, _ string, instanceID string) (*aws.InstanceStatus, error) {
				if instanceID == "i-0123456789abcdef2" {
					return &aws.InstanceStatus{
						Exists:            true,
						InstanceID:        instanceID,
						Name:              "aws-vm2",
						Region:            "ap-southeast-1",
						ExternalIP:        "52.10.0.2",
						TailscaleHostname: "cloudrig-box-aws-vm2",
					}, nil
				}
				return &aws.InstanceStatus{Exists: false}, nil
			},
			ResolveTailscaleIP: func(_ context.Context, host string) string {
				switch host {
				case "cloudrig-box-vm2":
					return "100.64.0.2"
				case "cloudrig-box-aws-vm2":
					return "100.64.0.4"
				case "cloudrig-box":
					return "100.64.0.1"
				default:
					return ""
				}
			},
		}
	}

	env := &config.Env{Values: map[string]string{
		"CLOUD_PROVIDER":     "gcp",
		"GCP_INSTANCE_NAME":  "vm1",
		"TAILSCALE_HOSTNAME": "cloudrig-box",
		"SUNSHINE_USER":      "cloudrig",
		"SUNSHINE_PASS":      "StrongPass123!",
		"VM_OS_MODE":         "linux",
	}}

	t.Run("pair targets GCP vm2 via --provider --name --zone", func(t *testing.T) {
		t.Parallel()
		var gotHost, gotPin string
		deps := baseDeps()
		deps.PairSunshine = func(_ context.Context, host, _, _, pin string) error {
			gotHost = host
			gotPin = pin
			return nil
		}
		var stdout, stderr bytes.Buffer
		out := &output.Out{Stdout: &stdout, Stderr: &stderr, JSON: true}
		rc := handlePair(context.Background(), env, []string{"4321", "--provider", "gcp", "--name", "vm2", "--zone", "us-central1-b"}, out, deps)
		if rc != 0 {
			t.Fatalf("handlePair rc=%d stderr=%s", rc, stderr.String())
		}
		if gotHost != "100.64.0.2" || gotPin != "4321" {
			t.Fatalf("pairSunshine called with host=%q pin=%q, want (100.64.0.2, 4321)", gotHost, gotPin)
		}
	})

	t.Run("pair targets AWS vm2 via --provider --instance-id", func(t *testing.T) {
		t.Parallel()
		var gotHost string
		deps := baseDeps()
		deps.PairSunshine = func(_ context.Context, host, _, _, _ string) error {
			gotHost = host
			return nil
		}
		var stdout, stderr bytes.Buffer
		out := &output.Out{Stdout: &stdout, Stderr: &stderr, JSON: true}
		rc := handlePair(context.Background(), env, []string{"9876", "--provider", "aws", "--instance-id", "i-0123456789abcdef2"}, out, deps)
		if rc != 0 {
			t.Fatalf("handlePair AWS rc=%d stderr=%s", rc, stderr.String())
		}
		if gotHost != "100.64.0.4" {
			t.Fatalf("pairSunshine AWS host=%q, want 100.64.0.4", gotHost)
		}
	})

	t.Run("pair falls back to global TAILSCALE_HOSTNAME for legacy VM without label", func(t *testing.T) {
		t.Parallel()
		var gotHost string
		deps := baseDeps()
		deps.PairSunshine = func(_ context.Context, host, _, _, _ string) error {
			gotHost = host
			return nil
		}
		var stdout, stderr bytes.Buffer
		out := &output.Out{Stdout: &stdout, Stderr: &stderr, JSON: true}
		legacyEnv := &config.Env{Values: map[string]string{"CLOUD_PROVIDER": "gcp", "GCP_INSTANCE_NAME": "legacy-vm", "TAILSCALE_HOSTNAME": "cloudrig-box", "SUNSHINE_USER": "cloudrig", "SUNSHINE_PASS": "StrongPass123!", "VM_OS_MODE": "linux"}}
		rc := handlePair(context.Background(), legacyEnv, []string{"1111", "--provider", "gcp", "--name", "legacy-vm"}, out, deps)
		if rc != 0 {
			t.Fatalf("handlePair legacy rc=%d stderr=%s", rc, stderr.String())
		}
		if gotHost != "100.64.0.1" {
			t.Fatalf("pairSunshine legacy host=%q, want 100.64.0.1", gotHost)
		}
	})

	t.Run("ssh targets selected VM via target flags", func(t *testing.T) {
		t.Parallel()
		var gotHost string
		deps := baseDeps()
		deps.OpenSSH = func(_ context.Context, host, _ string) error {
			gotHost = host
			return nil
		}
		var stdout, stderr bytes.Buffer
		out := &output.Out{Stdout: &stdout, Stderr: &stderr}
		rc := handleSSH(context.Background(), env, []string{"--provider", "aws", "--instance-id", "i-0123456789abcdef2"}, out, deps)
		if rc != 0 {
			t.Fatalf("handleSSH rc=%d stderr=%s", rc, stderr.String())
		}
		if gotHost != "100.64.0.4" {
			t.Fatalf("openSSH host=%q, want 100.64.0.4", gotHost)
		}
	})

	t.Run("logs resolves targeted VM Tailscale hostname before console fallback", func(t *testing.T) {
		t.Parallel()
		var gotHost string
		deps := baseDeps()
		deps.FetchBootstrapLog = func(_ context.Context, host, _ string) (*stream.BootstrapStatus, error) {
			gotHost = host
			return &stream.BootstrapStatus{Host: host, Ready: true, Lines: []string{"[cloudrig] Bootstrap complete"}}, nil
		}
		var stdout, stderr bytes.Buffer
		out := &output.Out{Stdout: &stdout, Stderr: &stderr, JSON: true}
		rc := handleLogs(context.Background(), env, []string{"--provider", "gcp", "--name", "vm2", "--zone", "us-central1-b"}, out, deps)
		if rc != 0 {
			t.Fatalf("handleLogs rc=%d stderr=%s", rc, stderr.String())
		}
		if gotHost != "100.64.0.2" {
			t.Fatalf("fetchBootstrapLog host=%q, want 100.64.0.2", gotHost)
		}
	})
}

func newFakeGCPClient(t *testing.T, srv *httptest.Server, project, region, zone string) *gcp.Client {
	t.Helper()
	c := &gcp.Client{
		Project:      project,
		Region:       region,
		Zone:         zone,
		HTTP:         srv.Client(),
		BaseURL:      srv.URL + "/compute/v1",
		PollInterval: time.Millisecond,
	}
	c.SetToken("test-token", time.Now().Add(time.Hour))
	return c
}

func TestHandlePairTargetsExplicitGCPVM(t *testing.T) {
	t.Parallel()
	tsCalled := false
	var gotName, gotZone, pairedHost, pairedPin string
	deps := cliDeps{
		ProbeTCP: func(_ context.Context, _, port string, _ time.Duration) bool { return port == "47990" },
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
	origNewGCP := newGCPClient
	t.Cleanup(func() { newGCPClient = origNewGCP })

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
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/global/snapshots/"):
			_, _ = w.Write([]byte(`{"name":"vm-2-games-snap","status":"READY","diskSizeGb":"100"}`))
		case strings.Contains(r.URL.Path, "/operations/"):
			_, _ = w.Write([]byte(`{"name":"op","status":"DONE"}`))
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":{"code":404,"message":"unexpected path"}}`))
		}
	}))
	defer srv.Close()

	newGCPClient = func(env *config.Env) (*gcp.Client, error) {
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
	if !isDefaultAWSTarget(env, targetFlags{InstanceID: "i-0111"}, &aws.InstanceStatus{Name: "cloudrig-box"}) {
		t.Fatal("expected matching AWS_INSTANCE_NAME to be treated as default target")
	}
	if isDefaultAWSTarget(env, targetFlags{InstanceID: "i-0222"}, &aws.InstanceStatus{Name: "vm-2"}) {
		t.Fatal("expected non-matching AWS VM name to be treated as secondary target")
	}
}

func TestParseDiskRestoreSizeFlag(t *testing.T) {
	valid := []struct {
		name string
		args []string
		want int
	}{
		{name: "omitted", args: nil, want: 0},
		{name: "separate arg", args: []string{"--size", "250"}, want: 250},
		{name: "equals syntax", args: []string{"--size=300"}, want: 300},
		{name: "trimmed whitespace", args: []string{"--size", "  400  "}, want: 400},
	}
	for _, tc := range valid {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseDiskRestoreSizeFlag(tc.args)
			if err != nil {
				t.Fatalf("parseDiskRestoreSizeFlag(%v) unexpected error: %v", tc.args, err)
			}
			if got != tc.want {
				t.Fatalf("parseDiskRestoreSizeFlag(%v) = %d, want %d", tc.args, got, tc.want)
			}
		})
	}

	invalid := []struct {
		name string
		args []string
	}{
		{name: "missing value", args: []string{"--size"}},
		{name: "non-numeric", args: []string{"--size", "abc"}},
		{name: "equals non-numeric", args: []string{"--size=abc"}},
		{name: "zero", args: []string{"--size", "0"}},
		{name: "negative", args: []string{"--size", "-50"}},
		{name: "equals empty", args: []string{"--size="}},
	}
	for _, tc := range invalid {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := parseDiskRestoreSizeFlag(tc.args); err == nil {
				t.Fatalf("parseDiskRestoreSizeFlag(%v): expected error, got nil", tc.args)
			}
		})
	}
}

func TestRunGCPDiskRestoreValidationAndEnvSync(t *testing.T) {
	loadTempEnv := func(t *testing.T, initial string) (*config.Env, string) {
		t.Helper()
		p := filepath.Join(t.TempDir(), ".env")
		if err := os.WriteFile(p, []byte(initial), 0o600); err != nil {
			t.Fatalf("write temp .env: %v", err)
		}
		return config.Load(p), p
	}

	t.Run("rejects invalid --size without modifying .env", func(t *testing.T) {
		env, envPath := loadTempEnv(t, "GCP_GAMES_DISK_GB=100\n")
		var stdout, stderr bytes.Buffer
		out := &output.Out{Stdout: &stdout, Stderr: &stderr}
		c := &gcp.Client{Project: "demo-proj", Zone: "asia-southeast1-a"}
		called := false
		restoreFn := func(context.Context, string, string, int, string) (string, int, error) {
			called = true
			return "", 0, nil
		}

		for _, badArgs := range [][]string{
			{"disk", "restore", "snap-1", "--size"},
			{"disk", "restore", "snap-1", "--size", "notanint"},
			{"disk", "restore", "snap-1", "--size", "0"},
			{"disk", "restore", "snap-1", "--size", "-20"},
		} {
			stderr.Reset()
			rc := runGCPDiskRestore(context.Background(), c, env, out, "cloudrig-box", badArgs, restoreFn)
			if rc != 1 {
				t.Fatalf("args %v: got rc=%d, want 1", badArgs, rc)
			}
			if !strings.Contains(stderr.String(), "--size") {
				t.Fatalf("args %v: expected --size error in stderr, got %q", badArgs, stderr.String())
			}
		}
		if called {
			t.Fatalf("expected restoreFn not to be called for invalid --size")
		}

		reloaded := config.Load(envPath)
		if got := reloaded.Get("GCP_GAMES_DISK_GB"); got != "100" {
			t.Fatalf("GCP_GAMES_DISK_GB = %q, want 100", got)
		}
	})

	t.Run("syncs GCP_GAMES_DISK_GB from snapshot size when --size is omitted", func(t *testing.T) {
		env, envPath := loadTempEnv(t, "GCP_GAMES_DISK_GB=100\nGCP_DISK_TYPE=pd-balanced\n")
		var stdout, stderr bytes.Buffer
		out := &output.Out{Stdout: &stdout, Stderr: &stderr}
		c := &gcp.Client{Project: "demo-proj", Zone: "asia-southeast1-a"}
		var gotSizeArg int
		restoreFn := func(_ context.Context, instanceName, snapName string, sizeGB int, diskType string) (string, int, error) {
			gotSizeArg = sizeGB
			return "zones/asia-southeast1-a/disks/cloudrig-box-games", 250, nil
		}

		rc := runGCPDiskRestore(context.Background(), c, env, out, "cloudrig-box", []string{"disk", "restore", "snap-1"}, restoreFn)
		if rc != 0 {
			t.Fatalf("expected rc=0, got %d (stderr: %s)", rc, stderr.String())
		}
		if gotSizeArg != 0 {
			t.Fatalf("got sizeGB arg %d, want 0 when --size omitted", gotSizeArg)
		}
		reloaded := config.Load(envPath)
		if got := reloaded.Get("GCP_GAMES_DISK_GB"); got != "250" {
			t.Fatalf("GCP_GAMES_DISK_GB = %q, want 250", got)
		}
	})

	t.Run("syncs GCP_GAMES_DISK_GB to explicit --size when larger than snapshot", func(t *testing.T) {
		env, envPath := loadTempEnv(t, "GCP_GAMES_DISK_GB=100\nGCP_DISK_TYPE=pd-balanced\n")
		var stdout, stderr bytes.Buffer
		out := &output.Out{Stdout: &stdout, Stderr: &stderr}
		c := &gcp.Client{Project: "demo-proj", Zone: "asia-southeast1-a"}
		var gotSizeArg int
		restoreFn := func(_ context.Context, instanceName, snapName string, sizeGB int, diskType string) (string, int, error) {
			gotSizeArg = sizeGB
			return "zones/asia-southeast1-a/disks/cloudrig-box-games", sizeGB, nil
		}

		rc := runGCPDiskRestore(context.Background(), c, env, out, "cloudrig-box", []string{"disk", "restore", "snap-1", "--size", "400"}, restoreFn)
		if rc != 0 {
			t.Fatalf("expected rc=0, got %d (stderr: %s)", rc, stderr.String())
		}
		if gotSizeArg != 400 {
			t.Fatalf("got sizeGB arg %d, want 400", gotSizeArg)
		}
		reloaded := config.Load(envPath)
		if got := reloaded.Get("GCP_GAMES_DISK_GB"); got != "400" {
			t.Fatalf("GCP_GAMES_DISK_GB = %q, want 400", got)
		}
	})

	t.Run("does not mutate .env when restore pre-flight fails", func(t *testing.T) {
		env, envPath := loadTempEnv(t, "GCP_GAMES_DISK_GB=100\nGCP_DISK_TYPE=pd-balanced\n")
		var stdout, stderr bytes.Buffer
		out := &output.Out{Stdout: &stdout, Stderr: &stderr}
		c := &gcp.Client{Project: "demo-proj", Zone: "asia-southeast1-a"}
		restoreFn := func(_ context.Context, instanceName, snapName string, sizeGB int, diskType string) (string, int, error) {
			return "", 0, fmt.Errorf("requested disk size %d GB is smaller than snapshot %q size (250 GB)", sizeGB, snapName)
		}

		rc := runGCPDiskRestore(context.Background(), c, env, out, "cloudrig-box", []string{"disk", "restore", "snap-1", "--size", "200"}, restoreFn)
		if rc != 1 {
			t.Fatalf("expected rc=1 on shrink error, got %d", rc)
		}
		if !strings.Contains(stderr.String(), "smaller than snapshot") {
			t.Fatalf("expected shrink error in stderr, got %q", stderr.String())
		}
		reloaded := config.Load(envPath)
		if got := reloaded.Get("GCP_GAMES_DISK_GB"); got != "100" {
			t.Fatalf("GCP_GAMES_DISK_GB = %q, want 100", got)
		}
	})
}

func TestRunScopedValidationEmergencyAndReadOnlyCommands(t *testing.T) {
	ctx := context.Background()

	t.Run("gcp stop destroy and status succeed with malformed unrelated AWS and Own PC keys", func(t *testing.T) {
		envPath := setupTestEnvFile(t, nil)
		content := strings.Join([]string{
			"CLOUD_PROVIDER=gcp",
			"GCP_PROJECT=demo-proj",
			"GCP_INSTANCE_NAME=cloudrig-box",
			"AWS_REGION=INVALID_REGION",
			"AWS_DAILY_STOP_CRON=not-a-cron",
			"OWN_HOST=--invalid-host",
			"GCP_DAILY_STOP_CRON=",
			"GCP_TIMEZONE=",
		}, "\n") + "\n"
		if err := os.WriteFile(envPath, []byte(content), 0o600); err != nil {
			t.Fatalf("write .env: %v", err)
		}

		gcpCalls, awsCalls := stubCloudHandlers(t)
		for _, args := range [][]string{
			{"stop"},
			{"destroy"},
			{"status"},
			{"gcp", "stop"},
			{"gcp", "destroy"},
			{"gcp", "status"},
			{"gcp", "discover"},
			{"gcp", "init"},
		} {
			if rc := run(ctx, args); rc != 0 {
				t.Fatalf("run(%v) = %d, want 0", args, rc)
			}
		}
		if len(*gcpCalls) != 8 {
			t.Fatalf("expected 8 GCP calls, got %d (%v)", len(*gcpCalls), *gcpCalls)
		}
		if len(*awsCalls) != 0 {
			t.Fatalf("expected 0 AWS calls, got %v", *awsCalls)
		}
	})

	t.Run("aws stop and destroy succeed with malformed unrelated GCP and Own PC keys", func(t *testing.T) {
		envPath := setupTestEnvFile(t, nil)
		content := strings.Join([]string{
			"CLOUD_PROVIDER=aws",
			"AWS_REGION=ap-southeast-1",
			"AWS_INSTANCE_NAME=cloudrig-box",
			"GCP_PROJECT=../../evil",
			"GCP_DAILY_STOP_CRON=bad",
			"OWN_HOST=host with spaces",
			"AWS_DAILY_STOP_CRON=",
			"AWS_TIMEZONE=",
		}, "\n") + "\n"
		if err := os.WriteFile(envPath, []byte(content), 0o600); err != nil {
			t.Fatalf("write .env: %v", err)
		}

		gcpCalls, awsCalls := stubCloudHandlers(t)
		for _, args := range [][]string{
			{"stop"},
			{"destroy"},
			{"status"},
			{"aws", "stop"},
			{"aws", "destroy"},
			{"aws", "init"},
		} {
			if rc := run(ctx, args); rc != 0 {
				t.Fatalf("run(%v) = %d, want 0", args, rc)
			}
		}
		if len(*awsCalls) != 6 {
			t.Fatalf("expected 6 AWS calls, got %d (%v)", len(*awsCalls), *awsCalls)
		}
		if len(*gcpCalls) != 0 {
			t.Fatalf("expected 0 GCP calls, got %v", *gcpCalls)
		}
	})

	t.Run("malformed non-empty cron and timezone fail on config set and provisioning", func(t *testing.T) {
		envPath := setupTestEnvFile(t, nil)
		content := strings.Join([]string{
			"CLOUD_PROVIDER=gcp",
			"GCP_PROJECT=demo-proj",
			"GCP_DAILY_STOP_CRON=0 4 * *",
			"GCP_TIMEZONE=Not/A_Zone",
		}, "\n") + "\n"
		if err := os.WriteFile(envPath, []byte(content), 0o600); err != nil {
			t.Fatalf("write .env: %v", err)
		}

		gcpCalls, _ := stubCloudHandlers(t)

		// Emergency stop still works even when cron/timezone are malformed.
		if rc := run(ctx, []string{"stop"}); rc != 0 {
			t.Fatalf("expected emergency stop to succeed, got rc=%d", rc)
		}
		// Provisioning command must fail on malformed non-empty cron/timezone.
		if rc := run(ctx, []string{"gcp", "init"}); rc != 1 {
			t.Fatalf("expected gcp init to fail on malformed cron/timezone, got rc=%d", rc)
		}
		if len(*gcpCalls) != 1 {
			t.Fatalf("expected only stop to reach gcpHandler, got %v", *gcpCalls)
		}

		// config set must also reject malformed non-empty cron and timezone.
		env := config.Load(envPath)
		var stdout, stderr bytes.Buffer
		out := &output.Out{Stdout: &stdout, Stderr: &stderr, JSON: true}
		if rc := handleConfigWithInput(env, []string{"set", "GCP_DAILY_STOP_CRON", "0 4 * *"}, strings.NewReader(""), out); rc != 1 {
			t.Fatalf("expected config set to reject malformed cron, got rc=%d", rc)
		}
		if rc := handleConfigWithInput(env, []string{"set", "GCP_TIMEZONE", "Not/A_Zone"}, strings.NewReader(""), out); rc != 1 {
			t.Fatalf("expected config set to reject invalid timezone, got rc=%d", rc)
		}
	})

	t.Run("explicit watchdog commands keep cron and timezone strict", func(t *testing.T) {
		envPath := setupTestEnvFile(t, nil)
		content := strings.Join([]string{
			"CLOUD_PROVIDER=gcp",
			"GCP_PROJECT=demo-proj",
			"GCP_DAILY_STOP_CRON=",
			"GCP_TIMEZONE=",
			"AWS_REGION=ap-southeast-1",
			"AWS_DAILY_STOP_CRON=",
			"AWS_TIMEZONE=",
		}, "\n") + "\n"
		if err := os.WriteFile(envPath, []byte(content), 0o600); err != nil {
			t.Fatalf("write .env: %v", err)
		}

		gcpCalls, awsCalls := stubCloudHandlers(t)
		if rc := run(ctx, []string{"gcp", "watchdog"}); rc != 1 {
			t.Fatalf("expected gcp watchdog with empty cron/tz to fail, got rc=%d", rc)
		}
		if rc := run(ctx, []string{"aws", "watchdog"}); rc != 1 {
			t.Fatalf("expected aws watchdog with empty cron/tz to fail, got rc=%d", rc)
		}
		if len(*gcpCalls) != 0 || len(*awsCalls) != 0 {
			t.Fatalf("expected handlers not to run when watchdog validation fails")
		}
	})

	t.Run("provisioning emits non-blocking warning for unrelated LoadErrors without leaking secrets", func(t *testing.T) {
		envPath := setupTestEnvFile(t, nil)
		content := strings.Join([]string{
			"CLOUD_PROVIDER=gcp",
			"GCP_PROJECT=demo-proj",
			"AWS_REGION=BAD_REGION",
			"OWN_HOST=--evil",
		}, "\n") + "\n"
		if err := os.WriteFile(envPath, []byte(content), 0o600); err != nil {
			t.Fatalf("write .env: %v", err)
		}

		env := config.Load(envPath)
		var stdout, stderr bytes.Buffer
		out := &output.Out{Stdout: &stdout, Stderr: &stderr, JSON: true}

		if err := validateCommandConfig(env, "gcp", []string{"init"}, out); err != nil {
			t.Fatalf("expected validateCommandConfig(gcp init) to pass, got: %v", err)
		}
		warnOut := stderr.String()
		if !strings.Contains(warnOut, `"t":"warn"`) || !strings.Contains(warnOut, "AWS_REGION") || !strings.Contains(warnOut, "OWN_HOST") {
			t.Fatalf("expected non-blocking warning mentioning AWS_REGION and OWN_HOST, got: %s", warnOut)
		}
	})

	t.Run("security checks still reject bad target keys used by invoked command", func(t *testing.T) {
		envPath := setupTestEnvFile(t, nil)
		content := strings.Join([]string{
			"CLOUD_PROVIDER=gcp",
			"GCP_PROJECT=demo-proj",
			"GCP_INSTANCE_NAME=../../zones/us-central1-a/instances/target-vm",
		}, "\n") + "\n"
		if err := os.WriteFile(envPath, []byte(content), 0o600); err != nil {
			t.Fatalf("write .env: %v", err)
		}

		gcpCalls, _ := stubCloudHandlers(t)
		if rc := run(ctx, []string{"gcp", "stop"}); rc != 1 {
			t.Fatalf("expected gcp stop to reject path traversal in GCP_INSTANCE_NAME, got rc=%d", rc)
		}
		if len(*gcpCalls) != 0 {
			t.Fatalf("expected gcpHandler not to run on invalid GCP_INSTANCE_NAME")
		}
	})
}

func TestHandleGCPDiskResize(t *testing.T) {
	t.Run("env.Set failure returns exit 1 and reports disk resized but .env persistence failed", func(t *testing.T) {
		blockingFile := filepath.Join(t.TempDir(), "not-a-dir")
		if err := os.WriteFile(blockingFile, []byte("block"), 0o600); err != nil {
			t.Fatal(err)
		}
		env := config.Load(filepath.Join(blockingFile, ".env"))
		zone := "asia-southeast1-b"
		var stdout, stderr bytes.Buffer
		out := &output.Out{Stdout: &stdout, Stderr: &stderr}

		var gotDisk string
		var gotSize int
		rc := handleGCPDiskResize(context.Background(), &zone, func(_ context.Context, disk string, size int) error {
			gotDisk = disk
			gotSize = size
			return nil
		}, env, "cloudrig-box", []string{"250"}, out)

		if rc != 1 {
			t.Fatalf("rc = %d, want 1; stdout=%s stderr=%s", rc, stdout.String(), stderr.String())
		}
		if gotDisk != "cloudrig-box-games" || gotSize != 250 {
			t.Fatalf("resize called with (%q, %d), want (cloudrig-box-games, 250)", gotDisk, gotSize)
		}
		combined := stdout.String() + stderr.String()
		if !strings.Contains(combined, "resized") || !strings.Contains(combined, ".env") {
			t.Fatalf("expected error explaining GCP disk resized but .env persistence failed, got:\n%s", combined)
		}
		if strings.Contains(combined, "auto-expanded on next boot") {
			t.Fatalf("should not report success when .env write fails, got:\n%s", combined)
		}
	})

	t.Run("persists GCP_GAMES_DISK_GB and GCP_DISK_GB on success", func(t *testing.T) {
		envPath := filepath.Join(t.TempDir(), ".env")
		env := config.Load(envPath)
		zone := "us-central1-a"
		var stdout, stderr bytes.Buffer
		out := &output.Out{Stdout: &stdout, Stderr: &stderr}

		rc := handleGCPDiskResize(context.Background(), &zone, func(_ context.Context, disk string, size int) error {
			if disk != "cloudrig-box-games" || size != 300 {
				t.Fatalf("unexpected games resize args: %s %d", disk, size)
			}
			return nil
		}, env, "cloudrig-box", []string{"300"}, out)
		if rc != 0 {
			t.Fatalf("games resize rc = %d, want 0; stderr=%s", rc, stderr.String())
		}
		if got := config.Load(envPath).Get("GCP_GAMES_DISK_GB"); got != "300" {
			t.Fatalf("GCP_GAMES_DISK_GB = %q, want 300", got)
		}

		rc = handleGCPDiskResize(context.Background(), &zone, func(_ context.Context, disk string, size int) error {
			if disk != "cloudrig-box" || size != 100 {
				t.Fatalf("unexpected boot resize args: %s %d", disk, size)
			}
			return nil
		}, env, "cloudrig-box", []string{"100", "--boot"}, out)
		if rc != 0 {
			t.Fatalf("boot resize rc = %d, want 0; stderr=%s", rc, stderr.String())
		}
		if got := config.Load(envPath).Get("GCP_DISK_GB"); got != "100" {
			t.Fatalf("GCP_DISK_GB = %q, want 100", got)
		}
	})

	t.Run("custom --name skips .env write", func(t *testing.T) {
		blockingFile := filepath.Join(t.TempDir(), "not-a-dir")
		if err := os.WriteFile(blockingFile, []byte("block"), 0o600); err != nil {
			t.Fatal(err)
		}
		env := config.Load(filepath.Join(blockingFile, ".env"))
		zone := "us-central1-a"
		var stdout, stderr bytes.Buffer
		out := &output.Out{Stdout: &stdout, Stderr: &stderr}

		rc := handleGCPDiskResize(context.Background(), &zone, func(_ context.Context, disk string, size int) error {
			if disk != "custom-disk" || size != 400 {
				t.Fatalf("unexpected custom resize args: %s %d", disk, size)
			}
			return nil
		}, env, "cloudrig-box", []string{"400", "--name", "custom-disk"}, out)
		if rc != 0 {
			t.Fatalf("custom --name rc = %d, want 0; stderr=%s", rc, stderr.String())
		}
	})
}

func stubMockGCPDestroyClient(t *testing.T, zone string, handler http.HandlerFunc) {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)

	origNewClient := newGCPClient
	newGCPClient = func(env *config.Env) (*gcp.Client, error) {
		c := &gcp.Client{
			Project:      "test-proj",
			Zone:         zone,
			Region:       gcp.RegionFromZone(zone),
			HTTP:         srv.Client(),
			BaseURL:      srv.URL,
			PollInterval: time.Millisecond,
		}
		c.SetToken("test-token", time.Now().Add(time.Hour))
		return c, nil
	}
	t.Cleanup(func() {
		newGCPClient = origNewClient
	})
}

func TestHandleGCPDestroySnapshotPolicyAndStrictErrors(t *testing.T) {
	ctx := context.Background()
	writeJSON := func(w http.ResponseWriter, v any) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(v)
	}

	t.Run("include-disks preserves snapshots and succeeds when disk and schedule delete cleanly", func(t *testing.T) {
		var mu sync.Mutex
		var sawSnapshotList, sawSnapshotDelete, sawDiskDelete, sawScheduleDelete bool

		stubMockGCPDestroyClient(t, "us-central1-a", func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			defer mu.Unlock()
			switch {
			case r.Method == http.MethodDelete && r.URL.Path == "/projects/test-proj/zones/us-central1-a/instances/gaming-vm":
				writeJSON(w, map[string]any{"name": "op-vm"})
			case r.Method == http.MethodGet && r.URL.Path == "/projects/test-proj/zones/us-central1-a/operations/op-vm":
				writeJSON(w, map[string]any{"name": "op-vm", "status": "DONE"})
			case r.Method == http.MethodGet && r.URL.Path == "/projects/test-proj/zones/us-central1-a/disks/gaming-vm-games":
				writeJSON(w, map[string]any{"users": []string{}})
			case r.Method == http.MethodDelete && r.URL.Path == "/projects/test-proj/zones/us-central1-a/disks/gaming-vm-games":
				sawDiskDelete = true
				writeJSON(w, map[string]any{"name": "op-disk"})
			case r.Method == http.MethodGet && r.URL.Path == "/projects/test-proj/zones/us-central1-a/operations/op-disk":
				writeJSON(w, map[string]any{"name": "op-disk", "status": "DONE"})
			case r.Method == http.MethodDelete && r.URL.Path == "/projects/test-proj/regions/us-central1/resourcePolicies/gaming-vm-daily-stop":
				sawScheduleDelete = true
				writeJSON(w, map[string]any{"name": "op-sched"})
			case r.Method == http.MethodGet && r.URL.Path == "/projects/test-proj/regions/us-central1/operations/op-sched":
				writeJSON(w, map[string]any{"name": "op-sched", "status": "DONE"})
			case r.Method == http.MethodGet && r.URL.Path == "/projects/test-proj/global/snapshots":
				sawSnapshotList = true
				writeJSON(w, map[string]any{"items": []any{}})
			case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/projects/test-proj/global/snapshots/"):
				sawSnapshotDelete = true
				writeJSON(w, map[string]any{"name": "op-snap"})
			default:
				http.Error(w, "unexpected: "+r.Method+" "+r.URL.Path, http.StatusInternalServerError)
			}
		})

		env := &config.Env{Values: map[string]string{"GCP_INSTANCE_NAME": "gaming-vm"}}
		var buf bytes.Buffer
		out := &output.Out{JSON: true, Stderr: &buf}

		rc := handleGCP(ctx, env, []string{"destroy", "--include-disks"}, out)
		if rc != 0 {
			t.Fatalf("expected rc=0, got %d (output=%s)", rc, buf.String())
		}
		if !sawDiskDelete || !sawScheduleDelete {
			t.Fatalf("expected disk and schedule delete, got disk=%v schedule=%v", sawDiskDelete, sawScheduleDelete)
		}
		if sawSnapshotList || sawSnapshotDelete {
			t.Fatalf("expected snapshots to be preserved without --include-snapshots, got list=%v delete=%v", sawSnapshotList, sawSnapshotDelete)
		}
	})

	t.Run("include-disks exits non-zero when disk is still attached", func(t *testing.T) {
		stubMockGCPDestroyClient(t, "us-central1-a", func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodDelete && r.URL.Path == "/projects/test-proj/zones/us-central1-a/instances/gaming-vm":
				writeJSON(w, map[string]any{"name": "op-vm"})
			case r.Method == http.MethodGet && r.URL.Path == "/projects/test-proj/zones/us-central1-a/operations/op-vm":
				writeJSON(w, map[string]any{"name": "op-vm", "status": "DONE"})
			case r.Method == http.MethodGet && r.URL.Path == "/projects/test-proj/zones/us-central1-a/disks/gaming-vm-games":
				writeJSON(w, map[string]any{"users": []string{"projects/test-proj/zones/us-central1-a/instances/other-vm"}})
			case r.Method == http.MethodDelete && r.URL.Path == "/projects/test-proj/regions/us-central1/resourcePolicies/gaming-vm-daily-stop":
				http.Error(w, "not found", http.StatusNotFound)
			default:
				http.Error(w, "unexpected: "+r.Method+" "+r.URL.Path, http.StatusInternalServerError)
			}
		})

		env := &config.Env{Values: map[string]string{"GCP_INSTANCE_NAME": "gaming-vm"}}
		var buf bytes.Buffer
		out := &output.Out{JSON: true, Stderr: &buf}

		rc := handleGCP(ctx, env, []string{"destroy", "--include-disks"}, out)
		if rc != 1 {
			t.Fatalf("expected rc=1 when disk deletion fails, got %d (output=%s)", rc, buf.String())
		}
		if !strings.Contains(buf.String(), `"t":"error"`) || !strings.Contains(buf.String(), "still attached") {
			t.Fatalf("expected fail event mentioning attachment, got %s", buf.String())
		}
	})

	t.Run("include-disks exits non-zero when schedule deletion fails", func(t *testing.T) {
		stubMockGCPDestroyClient(t, "us-central1-a", func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodDelete && r.URL.Path == "/projects/test-proj/zones/us-central1-a/instances/gaming-vm":
				writeJSON(w, map[string]any{"name": "op-vm"})
			case r.Method == http.MethodGet && r.URL.Path == "/projects/test-proj/zones/us-central1-a/operations/op-vm":
				writeJSON(w, map[string]any{"name": "op-vm", "status": "DONE"})
			case r.Method == http.MethodGet && r.URL.Path == "/projects/test-proj/zones/us-central1-a/disks/gaming-vm-games":
				http.Error(w, "not found", http.StatusNotFound)
			case r.Method == http.MethodDelete && r.URL.Path == "/projects/test-proj/regions/us-central1/resourcePolicies/gaming-vm-daily-stop":
				http.Error(w, "schedule delete permission denied", http.StatusForbidden)
			default:
				http.Error(w, "unexpected: "+r.Method+" "+r.URL.Path, http.StatusInternalServerError)
			}
		})

		env := &config.Env{Values: map[string]string{"GCP_INSTANCE_NAME": "gaming-vm"}}
		var buf bytes.Buffer
		out := &output.Out{JSON: true, Stderr: &buf}

		rc := handleGCP(ctx, env, []string{"destroy", "--include-disks"}, out)
		if rc != 1 {
			t.Fatalf("expected rc=1 when schedule deletion fails, got %d (output=%s)", rc, buf.String())
		}
		if !strings.Contains(buf.String(), `"t":"error"`) || !strings.Contains(buf.String(), "daily stop schedule") {
			t.Fatalf("expected fail event mentioning schedule, got %s", buf.String())
		}
	})

	t.Run("include-snapshots deletes only snapshots matching exact zone and disk URL", func(t *testing.T) {
		var mu sync.Mutex
		var deletedSnaps []string

		stubMockGCPDestroyClient(t, "asia-southeast1-b", func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			defer mu.Unlock()
			switch {
			case r.Method == http.MethodDelete && r.URL.Path == "/projects/test-proj/zones/asia-southeast1-b/instances/gaming-vm":
				writeJSON(w, map[string]any{"name": "op-vm"})
			case r.Method == http.MethodGet && r.URL.Path == "/projects/test-proj/zones/asia-southeast1-b/operations/op-vm":
				writeJSON(w, map[string]any{"name": "op-vm", "status": "DONE"})
			case r.Method == http.MethodGet && r.URL.Path == "/projects/test-proj/zones/asia-southeast1-b/disks/gaming-vm-games":
				writeJSON(w, map[string]any{"users": []string{}})
			case r.Method == http.MethodDelete && r.URL.Path == "/projects/test-proj/zones/asia-southeast1-b/disks/gaming-vm-games":
				writeJSON(w, map[string]any{"name": "op-disk"})
			case r.Method == http.MethodGet && r.URL.Path == "/projects/test-proj/zones/asia-southeast1-b/operations/op-disk":
				writeJSON(w, map[string]any{"name": "op-disk", "status": "DONE"})
			case r.Method == http.MethodGet && r.URL.Path == "/projects/test-proj/global/snapshots":
				writeJSON(w, map[string]any{
					"items": []map[string]any{
						{
							"name":       "gaming-vm-games-match",
							"status":     "READY",
							"sourceDisk": "https://www.googleapis.com/compute/v1/projects/test-proj/zones/asia-southeast1-b/disks/gaming-vm-games",
						},
						{
							"name":       "gaming-vm-games-other-zone",
							"status":     "READY",
							"sourceDisk": "https://www.googleapis.com/compute/v1/projects/test-proj/zones/us-central1-a/disks/gaming-vm-games",
						},
						{
							"name":       "gaming-vm-games-prefix-only",
							"status":     "READY",
							"sourceDisk": "",
						},
						{
							"name":       "gaming-vm-games-other-disk",
							"status":     "READY",
							"sourceDisk": "https://www.googleapis.com/compute/v1/projects/test-proj/zones/asia-southeast1-b/disks/gaming-vm-games-extra",
						},
					},
				})
			case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/projects/test-proj/global/snapshots/"):
				snapName := strings.TrimPrefix(r.URL.Path, "/projects/test-proj/global/snapshots/")
				deletedSnaps = append(deletedSnaps, snapName)
				writeJSON(w, map[string]any{"name": "gop-" + snapName})
			case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/projects/test-proj/global/operations/"):
				writeJSON(w, map[string]any{"name": "gop", "status": "DONE"})
			case r.Method == http.MethodDelete && r.URL.Path == "/projects/test-proj/regions/asia-southeast1/resourcePolicies/gaming-vm-daily-stop":
				http.Error(w, "not found", http.StatusNotFound)
			default:
				http.Error(w, "unexpected: "+r.Method+" "+r.URL.Path, http.StatusInternalServerError)
			}
		})

		env := &config.Env{Values: map[string]string{"GCP_INSTANCE_NAME": "gaming-vm"}}
		var buf bytes.Buffer
		out := &output.Out{JSON: true, Stderr: &buf}

		rc := handleGCP(ctx, env, []string{"destroy", "--include-disks", "--include-snapshots"}, out)
		if rc != 0 {
			t.Fatalf("expected rc=0, got %d (output=%s)", rc, buf.String())
		}
		want := []string{"gaming-vm-games-match"}
		if !slices.Equal(deletedSnaps, want) {
			t.Fatalf("deleted snapshots = %v, want %v", deletedSnaps, want)
		}
	})

	t.Run("include-snapshots exits non-zero on ListSnapshots error", func(t *testing.T) {
		stubMockGCPDestroyClient(t, "us-central1-a", func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodDelete && r.URL.Path == "/projects/test-proj/zones/us-central1-a/instances/gaming-vm":
				http.Error(w, "not found", http.StatusNotFound)
			case r.Method == http.MethodGet && r.URL.Path == "/projects/test-proj/zones/us-central1-a/disks/gaming-vm-games":
				http.Error(w, "not found", http.StatusNotFound)
			case r.Method == http.MethodGet && r.URL.Path == "/projects/test-proj/global/snapshots":
				http.Error(w, "snapshots list failed", http.StatusInternalServerError)
			case r.Method == http.MethodDelete && r.URL.Path == "/projects/test-proj/regions/us-central1/resourcePolicies/gaming-vm-daily-stop":
				http.Error(w, "not found", http.StatusNotFound)
			default:
				http.Error(w, "unexpected: "+r.Method+" "+r.URL.Path, http.StatusInternalServerError)
			}
		})

		env := &config.Env{Values: map[string]string{"GCP_INSTANCE_NAME": "gaming-vm"}}
		var buf bytes.Buffer
		out := &output.Out{JSON: true, Stderr: &buf}

		rc := handleGCP(ctx, env, []string{"destroy", "--include-disks", "--include-snapshots"}, out)
		if rc != 1 {
			t.Fatalf("expected rc=1 on ListSnapshots failure, got %d (output=%s)", rc, buf.String())
		}
		if !strings.Contains(buf.String(), `"t":"error"`) || !strings.Contains(buf.String(), "list snapshots") {
			t.Fatalf("expected fail event mentioning list snapshots, got %s", buf.String())
		}
	})

	t.Run("include-snapshots exits non-zero on DeleteSnapshot error", func(t *testing.T) {
		stubMockGCPDestroyClient(t, "us-central1-a", func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodDelete && r.URL.Path == "/projects/test-proj/zones/us-central1-a/instances/gaming-vm":
				http.Error(w, "not found", http.StatusNotFound)
			case r.Method == http.MethodGet && r.URL.Path == "/projects/test-proj/zones/us-central1-a/disks/gaming-vm-games":
				http.Error(w, "not found", http.StatusNotFound)
			case r.Method == http.MethodGet && r.URL.Path == "/projects/test-proj/global/snapshots":
				writeJSON(w, map[string]any{
					"items": []map[string]any{
						{
							"name":       "gaming-vm-games-fail",
							"status":     "READY",
							"sourceDisk": "projects/test-proj/zones/us-central1-a/disks/gaming-vm-games",
						},
					},
				})
			case r.Method == http.MethodDelete && r.URL.Path == "/projects/test-proj/global/snapshots/gaming-vm-games-fail":
				writeJSON(w, map[string]any{"name": "gop-fail"})
			case r.Method == http.MethodGet && r.URL.Path == "/projects/test-proj/global/operations/gop-fail":
				writeJSON(w, map[string]any{
					"name":   "gop-fail",
					"status": "DONE",
					"error": map[string]any{
						"errors": []map[string]any{
							{"code": "INTERNAL_ERROR", "message": "snapshot delete failed"},
						},
					},
				})
			case r.Method == http.MethodDelete && r.URL.Path == "/projects/test-proj/regions/us-central1/resourcePolicies/gaming-vm-daily-stop":
				http.Error(w, "not found", http.StatusNotFound)
			default:
				http.Error(w, "unexpected: "+r.Method+" "+r.URL.Path, http.StatusInternalServerError)
			}
		})

		env := &config.Env{Values: map[string]string{"GCP_INSTANCE_NAME": "gaming-vm"}}
		var buf bytes.Buffer
		out := &output.Out{JSON: true, Stderr: &buf}

		rc := handleGCP(ctx, env, []string{"destroy", "--include-disks", "--include-snapshots"}, out)
		if rc != 1 {
			t.Fatalf("expected rc=1 on DeleteSnapshot failure, got %d (output=%s)", rc, buf.String())
		}
		if !strings.Contains(buf.String(), `"t":"error"`) || !strings.Contains(buf.String(), "delete snapshot gaming-vm-games-fail") {
			t.Fatalf("expected fail event mentioning delete snapshot, got %s", buf.String())
		}
	})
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
			DetectPrimaryDisplay: func() (stream.DisplayMode, error) {
				return stream.DisplayMode{Width: 2560, Height: 1440, RefreshHz: 144}, nil
			},
			LaunchMoonlight: func(ctx context.Context, opts stream.LaunchOptions) error {
				gotOpts = opts
				return nil
			},
		}

		if err := launchMoonlightForEnv(context.Background(), env, nil, "100.64.0.10", true, deps); err != nil {
			t.Fatalf("launchMoonlightForEnv() error: %v", err)
		}
		if gotOpts.Host != "100.64.0.10" || gotOpts.Resolution != "2560x1440" || gotOpts.FPS != 60 ||
			gotOpts.BitrateKbps != 45000 || gotOpts.DisplayMode != "borderless" ||
			gotOpts.VideoCodec != "AV1" || !gotOpts.PerfOverlay || !gotOpts.WaitForExit {
			t.Fatalf("unexpected LaunchOptions: %+v", gotOpts)
		}
	})

	t.Run("resolves auto FPS from detected display refresh rate", func(t *testing.T) {
		t.Parallel()
		env := &config.Env{Values: map[string]string{
			"GAME_RES":          "auto",
			"GAME_FPS":          "auto",
			"GAME_BITRATE_KBPS": "45000",
		}}
		var gotOpts stream.LaunchOptions
		deps := cliDeps{
			DetectPrimaryDisplay: func() (stream.DisplayMode, error) {
				return stream.DisplayMode{Width: 2560, Height: 1440, RefreshHz: 144}, nil
			},
			LaunchMoonlight: func(ctx context.Context, opts stream.LaunchOptions) error {
				gotOpts = opts
				return nil
			},
		}

		if err := launchMoonlightForEnv(context.Background(), env, nil, "100.64.0.10", false, deps); err != nil {
			t.Fatalf("launchMoonlightForEnv() error: %v", err)
		}
		if gotOpts.Resolution != "2560x1440" || gotOpts.FPS != 144 {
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

		err := launchMoonlightForEnv(context.Background(), env, nil, "192.168.1.50", false, deps)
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
		if got := resolveActiveHost(context.Background(), env, "", deps); got != "100.64.0.9" {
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
		if got := resolveActiveHost(context.Background(), env, "", deps); got != "54.10.20.30" {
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
		if got := resolveActiveHost(context.Background(), env, "", deps); got != "" {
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
		if got := resolveActiveHost(context.Background(), env, "", deps); got != "34.12.34.56" {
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
			ProbeTCP:           func(ctx context.Context, host, port string, timeout time.Duration) bool { return true },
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
			ProbeTCP:           func(ctx context.Context, host, port string, timeout time.Duration) bool { return true },
		}
		rc := handleOwn(context.Background(), env, nil, out, deps)
		if rc != 0 || !strings.Contains(stdout.String(), "Own PC 192.168.1.42 -> 192.168.1.42 (LAN)") {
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
			ProbeTCP:           func(ctx context.Context, host, port string, timeout time.Duration) bool { return true },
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
			ProbeTCP:           func(ctx context.Context, host, port string, timeout time.Duration) bool { return true },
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

	t.Run("rejects non-digit PIN before any Tailscale or TCP probe", func(t *testing.T) {
		t.Parallel()
		var stdout, stderr bytes.Buffer
		out := &output.Out{Stdout: &stdout, Stderr: &stderr}
		env := &config.Env{Values: map[string]string{
			"CLOUD_PROVIDER":     "gcp",
			"TAILSCALE_HOSTNAME": "cloudrig-box",
		}}
		tsCalled := false
		probeCalled := false
		pairCalled := false

		rc := handlePair(context.Background(), env, []string{"12a4"}, out, cliDeps{
			ResolveTailscaleIP: func(ctx context.Context, host string) string {
				tsCalled = true
				return "100.64.0.10"
			},
			ProbeTCP: func(ctx context.Context, host, port string, timeout time.Duration) bool {
				probeCalled = true
				return true
			},
			PairSunshine: func(ctx context.Context, host, user, pass, pin string) error {
				pairCalled = true
				return nil
			},
		})
		if rc != 1 {
			t.Fatalf("rc = %d, want 1", rc)
		}
		if tsCalled || probeCalled || pairCalled {
			t.Fatalf("expected zero network calls for invalid PIN (ts=%v probe=%v pair=%v)", tsCalled, probeCalled, pairCalled)
		}
		if !strings.Contains(stderr.String(), "4 digits") {
			t.Fatalf("expected 4-digit PIN error, got stderr=%q", stderr.String())
		}
	})

	t.Run("offline Tailscale peer fails with Tailscale/bootstrap message instead of public host error", func(t *testing.T) {
		t.Parallel()
		var stdout, stderr bytes.Buffer
		out := &output.Out{Stdout: &stdout, Stderr: &stderr}
		env := &config.Env{Values: map[string]string{
			"CLOUD_PROVIDER":     "gcp",
			"TAILSCALE_HOSTNAME": "cloudrig-box",
			"TAILSCALE_AUTH_KEY": "tskey-auth-example",
		}}
		probeCalled := false
		pairCalled := false

		rc := handlePair(context.Background(), env, []string{"1234"}, out, cliDeps{
			ResolveTailscaleIP: func(ctx context.Context, host string) string {
				return ""
			},
			ProbeTCP: func(ctx context.Context, host, port string, timeout time.Duration) bool {
				probeCalled = true
				return true
			},
			PairSunshine: func(ctx context.Context, host, user, pass, pin string) error {
				pairCalled = true
				return nil
			},
		})
		if rc != 1 {
			t.Fatalf("rc = %d, want 1", rc)
		}
		if probeCalled || pairCalled {
			t.Fatalf("expected no probe or pairing call when Tailscale is offline")
		}
		msg := stderr.String()
		if !strings.Contains(msg, "not online yet") || !strings.Contains(msg, "Check Bootstrap") {
			t.Fatalf("expected Tailscale/bootstrap diagnostic, got %q", msg)
		}
		if strings.Contains(msg, "public host") {
			t.Fatalf("must not fall back to public host error, got %q", msg)
		}
	})

	t.Run("closed port 47990 fails fast with port 47990 bootstrap message", func(t *testing.T) {
		t.Parallel()
		var stdout, stderr bytes.Buffer
		out := &output.Out{Stdout: &stdout, Stderr: &stderr}
		env := &config.Env{Values: map[string]string{
			"CLOUD_PROVIDER":     "gcp",
			"TAILSCALE_HOSTNAME": "cloudrig-box",
		}}
		var probedHost, probedPort string
		var probedTimeout time.Duration
		pairCalled := false

		rc := handlePair(context.Background(), env, []string{"1234"}, out, cliDeps{
			ResolveTailscaleIP: func(ctx context.Context, host string) string {
				return "100.64.0.10"
			},
			ProbeTCP: func(ctx context.Context, host, port string, timeout time.Duration) bool {
				probedHost = host
				probedPort = port
				probedTimeout = timeout
				return false
			},
			PairSunshine: func(ctx context.Context, host, user, pass, pin string) error {
				pairCalled = true
				return nil
			},
		})
		if rc != 1 {
			t.Fatalf("rc = %d, want 1", rc)
		}
		if probedHost != "100.64.0.10" || probedPort != "47990" || probedTimeout != defaultTCPProbeTimeout {
			t.Fatalf("unexpected probe args: host=%q port=%q timeout=%v", probedHost, probedPort, probedTimeout)
		}
		if pairCalled {
			t.Fatal("expected PairSunshine not to be called when port 47990 is closed")
		}
		msg := stderr.String()
		if !strings.Contains(msg, "port 47990") || !strings.Contains(msg, "Check Bootstrap") {
			t.Fatalf("expected port 47990 bootstrap message, got %q", msg)
		}
	})

	t.Run("submits PIN to resolved host when port 47990 is reachable", func(t *testing.T) {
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
			ProbeTCP: func(ctx context.Context, host, port string, timeout time.Duration) bool {
				return host == "100.64.0.77" && port == "47990"
			},
			PairSunshine: func(ctx context.Context, host, user, pass, pin string) error {
				gotHost, gotUser, gotPass, gotPIN = host, user, pass, pin
				return nil
			},
		}
		rc := handlePair(context.Background(), env, []string{" 4821 "}, out, deps)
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
			ProbeTCP: func(ctx context.Context, host, port string, timeout time.Duration) bool {
				return host == "100.64.0.77" && port == "47990"
			},
			PairSunshine: func(ctx context.Context, host, user, pass, pin string) error {
				return errors.New("sunshine authentication failed (HTTP 401)")
			},
		}
		rc := handlePair(context.Background(), env, []string{"1234"}, out, deps)
		if rc != 1 || !strings.Contains(stderr.String(), "sunshine authentication failed") {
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
		rc := handleLogs(context.Background(), env, []string{"--instance-id", "i-0123456789abcdef0"}, &output.Out{Stdout: &stdout, Stderr: &stderr, JSON: true}, deps)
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
		rc = handleLogs(context.Background(), env, []string{"--instance-id", "i-0123456789abcdef0"}, &output.Out{Stdout: &stdout, Stderr: &stderr, JSON: false}, deps)
		if rc != 0 || !strings.Contains(stdout.String(), "Bootstrap status (54.1.2.3): FAILED") {
			t.Fatalf("explicit AWS SSH fallback rc=%d stdout=%q stderr=%q", rc, stdout.String(), stderr.String())
		}

		// Non-existent instance -> rc=1
		stderr.Reset()
		deps.GetAWSStatusByID = func(ctx context.Context, region, instanceID string) (*aws.InstanceStatus, error) {
			return &aws.InstanceStatus{Exists: false}, nil
		}
		rc = handleLogs(context.Background(), env, []string{"--instance-id", "i-00000000000000000"}, &output.Out{Stdout: &stdout, Stderr: &stderr, JSON: true}, deps)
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

	t.Run("handleSSH passes resolved host and osMode and propagates error", func(t *testing.T) {
		t.Parallel()
		env := &config.Env{Values: map[string]string{
			"TAILSCALE_HOSTNAME": "cloudrig-box",
			"VM_OS_MODE":         "windows",
		}}
		var gotHost, gotOSMode string
		deps := cliDeps{
			ResolveTailscaleIP: func(ctx context.Context, hostname string) string { return "100.64.0.22" },
			OpenSSH: func(ctx context.Context, host, osMode string) error {
				gotHost = host
				gotOSMode = osMode
				return nil
			},
		}
		var stdout, stderr bytes.Buffer
		out := &output.Out{Stdout: &stdout, Stderr: &stderr, JSON: true}
		if rc := handleSSH(context.Background(), env, nil, out, deps); rc != 0 || gotHost != "100.64.0.22" || gotOSMode != "windows" {
			t.Fatalf("rc=%d host=%q osMode=%q stderr=%s", rc, gotHost, gotOSMode, stderr.String())
		}

		deps.OpenSSH = func(ctx context.Context, host, osMode string) error { return errors.New("ssh failed") }
		if rc := handleSSH(context.Background(), env, nil, out, deps); rc != 1 || !strings.Contains(stderr.String(), "ssh failed") {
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

func TestRunTopLevelStatusAndOpenForwardFlags(t *testing.T) {
	ctx := context.Background()

	t.Run("gcp status forwards targeting flags", func(t *testing.T) {
		setupTestEnvFile(t, map[string]string{"CLOUD_PROVIDER": "gcp"})
		gcpCalls, awsCalls := stubCloudHandlers(t)

		rc := run(ctx, []string{"status", "--name", "vm-sec", "--zone", "any", "--tailscale-host", "vm-sec-ts"})
		if rc != 0 {
			t.Fatalf("expected rc=0, got %d", rc)
		}
		if len(*awsCalls) != 0 {
			t.Fatalf("expected no AWS calls, got %v", *awsCalls)
		}
		want := []string{"status", "--name", "vm-sec", "--zone", "any", "--tailscale-host", "vm-sec-ts"}
		if len(*gcpCalls) != 1 || !slices.Equal((*gcpCalls)[0], want) {
			t.Fatalf("gcp status args = %v, want %v", *gcpCalls, want)
		}
	})

	t.Run("aws status forwards instance-id and tailscale-host", func(t *testing.T) {
		setupTestEnvFile(t, map[string]string{"CLOUD_PROVIDER": "aws"})
		gcpCalls, awsCalls := stubCloudHandlers(t)

		rc := run(ctx, []string{"status", "--instance-id=i-0123456789abcdef0", "--tailscale-host=sec-aws"})
		if rc != 0 {
			t.Fatalf("expected rc=0, got %d", rc)
		}
		if len(*gcpCalls) != 0 {
			t.Fatalf("expected no GCP calls, got %v", *gcpCalls)
		}
		want := []string{"status", "--instance-id=i-0123456789abcdef0", "--tailscale-host=sec-aws"}
		if len(*awsCalls) != 1 || !slices.Equal((*awsCalls)[0], want) {
			t.Fatalf("aws status args = %v, want %v", *awsCalls, want)
		}
	})

	t.Run("gcp open forwards targeting flags", func(t *testing.T) {
		setupTestEnvFile(t, map[string]string{"CLOUD_PROVIDER": "gcp"})
		gcpCalls, _ := stubCloudHandlers(t)

		rc := run(ctx, []string{"open", "--name", "vm-sec", "--zone", "us-central1-a", "--tailscale-host", "vm-sec-ts"})
		if rc != 0 {
			t.Fatalf("expected rc=0, got %d", rc)
		}
		want := []string{"open", "--name", "vm-sec", "--zone", "us-central1-a", "--tailscale-host", "vm-sec-ts"}
		if len(*gcpCalls) != 1 || !slices.Equal((*gcpCalls)[0], want) {
			t.Fatalf("gcp open args = %v, want %v", *gcpCalls, want)
		}
	})

	t.Run("aws open forwards instance-id and tailscale-host", func(t *testing.T) {
		setupTestEnvFile(t, map[string]string{"CLOUD_PROVIDER": "aws"})
		_, awsCalls := stubCloudHandlers(t)

		rc := run(ctx, []string{"open", "--instance-id", "i-0123456789abcdef0", "--tailscale-host", "sec-aws"})
		if rc != 0 {
			t.Fatalf("expected rc=0, got %d", rc)
		}
		want := []string{"open", "--instance-id", "i-0123456789abcdef0", "--tailscale-host", "sec-aws"}
		if len(*awsCalls) != 1 || !slices.Equal((*awsCalls)[0], want) {
			t.Fatalf("aws open args = %v, want %v", *awsCalls, want)
		}
	})
}

func TestHandleAWSDestroyRejectsMalformedInstanceIDWithoutCallingDelete(t *testing.T) {
	origDel := awsDeleteInstanceFunc
	origDelByID := awsDeleteInstanceByIDFn
	t.Cleanup(func() {
		awsDeleteInstanceFunc = origDel
		awsDeleteInstanceByIDFn = origDelByID
	})

	calledDefault := false
	calledByID := false
	awsDeleteInstanceFunc = func(_ context.Context, _ *config.Env, _ bool) error {
		calledDefault = true
		return nil
	}
	awsDeleteInstanceByIDFn = func(_ context.Context, _, _ string, _ bool) error {
		calledByID = true
		return nil
	}

	env := &config.Env{Values: map[string]string{
		"AWS_REGION":        "ap-southeast-1",
		"AWS_INSTANCE_NAME": "cloudrig-box",
	}}

	for _, args := range [][]string{
		{"destroy", "--instance-id=bad"},
		{"destroy", "--instance-id"},
		{"destroy", "--instance-id", "--include-disks"},
		{"destroy", "--unknown-flag"},
	} {
		var stdout, stderr bytes.Buffer
		out := &output.Out{Stdout: &stdout, Stderr: &stderr, JSON: true}
		rc := handleAWS(context.Background(), env, args, out)
		if rc == 0 {
			t.Fatalf("handleAWS(%v) returned 0, want non-zero", args)
		}
		if calledDefault || calledByID {
			t.Fatalf("handleAWS(%v) must not call aws delete (default=%v, byID=%v)", args, calledDefault, calledByID)
		}
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestGCPCommandsAndLogsNormalizeZoneAnyBeforeAPI(t *testing.T) {
	t.Parallel()

	env := &config.Env{Values: map[string]string{
		"CLOUD_PROVIDER":         "gcp",
		"GCP_PROJECT":            "demo-proj",
		"GCP_ZONE":               "us-central1-a",
		"GCP_INSTANCE_NAME":      "primary-vm",
		"GAME_AUTO_STOP_ON_EXIT": "0",
	}}

	makeMockGCPClient := func(t *testing.T, onReq func(req *http.Request) (*http.Response, error)) *gcp.Client {
		t.Helper()
		return &gcp.Client{
			Project:       "demo-proj",
			Zone:          "us-central1-a",
			Region:        "us-central1",
			PollInterval:  time.Millisecond,
			TokenProvider: func(context.Context) (string, error) { return "test-token", nil },
			HTTP: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				if strings.Contains(strings.ToLower(req.URL.Path), "/zones/any") {
					t.Fatalf("literal 'any' zone leaked into GCE API request: %s %s", req.Method, req.URL.Path)
				}
				return onReq(req)
			})},
		}
	}

	jsonResp := func(body string) *http.Response {
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(body)),
		}
	}

	aggregatedResp := `{"items":{"zones/asia-southeast1-b":{"instances":[{"name":"secondary-vm","status":"RUNNING","machineType":"zones/asia-southeast1-b/machineTypes/g2-standard-4","networkInterfaces":[{"accessConfigs":[{"natIP":"34.124.10.20"}]}],"zone":"https://www.googleapis.com/compute/v1/projects/demo-proj/zones/asia-southeast1-b"}]}}}`
	instanceResp := `{"name":"secondary-vm","status":"RUNNING","machineType":"zones/asia-southeast1-b/machineTypes/g2-standard-4","disks":[{"boot":true,"source":"zones/asia-southeast1-b/disks/secondary-vm"}],"networkInterfaces":[{"accessConfigs":[{"natIP":"34.124.10.20"}]}]}`

	cases := []struct {
		name string
		run  func(out *output.Out, deps cliDeps) int
	}{
		{
			name: "gcp status --zone any",
			run: func(out *output.Out, deps cliDeps) int {
				return handleGCPWithDeps(context.Background(), env, []string{"status", "--name", "secondary-vm", "--zone", "any"}, out, deps)
			},
		},
		{
			name: "gcp start --zone=ANY",
			run: func(out *output.Out, deps cliDeps) int {
				return handleGCPWithDeps(context.Background(), env, []string{"start", "--name", "secondary-vm", "--zone=ANY"}, out, deps)
			},
		},
		{
			name: "gcp open --zone any",
			run: func(out *output.Out, deps cliDeps) int {
				return handleGCPWithDeps(context.Background(), env, []string{"open", "--skip-preflight", "--name", "secondary-vm", "--zone", "any"}, out, deps)
			},
		},
		{
			name: "gcp image create --zone any",
			run: func(out *output.Out, deps cliDeps) int {
				return handleGCPWithDeps(context.Background(), env, []string{"image", "create", "--name", "secondary-vm", "--zone", "any", "--image-name", "sec-img"}, out, deps)
			},
		},
		{
			name: "logs --zone any",
			run: func(out *output.Out, deps cliDeps) int {
				return handleLogs(context.Background(), env, []string{"--name", "secondary-vm", "--zone", "any"}, out, deps)
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sawAggregated := false
			deps := cliDeps{
				ResolveTailscaleIP: func(_ context.Context, _ string) string { return "" },
				ProbeTCP:           func(_ context.Context, _, _ string, _ time.Duration) bool { return true },
				LaunchMoonlight:    func(_ context.Context, _ stream.LaunchOptions) error { return nil },
				NewGCPClient: func(_ *config.Env) (*gcp.Client, error) {
					return makeMockGCPClient(t, func(req *http.Request) (*http.Response, error) {
						switch {
						case strings.HasSuffix(req.URL.Path, "/aggregated/instances"):
							sawAggregated = true
							return jsonResp(aggregatedResp), nil
						case strings.HasSuffix(req.URL.Path, "/zones/asia-southeast1-b/instances/secondary-vm"):
							return jsonResp(instanceResp), nil
						case strings.HasSuffix(req.URL.Path, "/zones/asia-southeast1-b/instances/secondary-vm/serialPort"):
							return jsonResp(`{"contents":"[cloudrig] Bootstrap complete\n"}`), nil
						case strings.HasSuffix(req.URL.Path, "/zones/asia-southeast1-b/instances/secondary-vm/stop"):
							return jsonResp(`{"name":"op-stop","status":"DONE"}`), nil
						case strings.HasSuffix(req.URL.Path, "/global/images") && req.Method == http.MethodPost:
							return jsonResp(`{"name":"op-img","status":"DONE"}`), nil
						default:
							if req.Method == http.MethodGet && strings.Contains(req.URL.Path, "/global/images/") {
								return &http.Response{
									StatusCode: http.StatusNotFound,
									Header:     http.Header{"Content-Type": []string{"application/json"}},
									Body:       io.NopCloser(strings.NewReader(`{"error":{"code":404,"message":"not found"}}`)),
								}, nil
							}
							return jsonResp(`{"name":"op-1","status":"DONE"}`), nil
						}
					}), nil
				},
			}

			var stdout, stderr bytes.Buffer
			out := &output.Out{Stdout: &stdout, Stderr: &stderr, JSON: true}
			rc := tc.run(out, deps)
			if rc != 0 {
				t.Fatalf("%s returned rc=%d, stderr=%s", tc.name, rc, stderr.String())
			}
			if !sawAggregated {
				t.Fatalf("%s did not query /aggregated/instances after normalizing --zone any", tc.name)
			}
		})
	}
}

func TestParseProviderFlag(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name         string
		envProvider  string
		args         []string
		wantProvider string
		wantExplicit bool
		wantRest     []string
		wantErr      string
	}{
		{
			name:         "defaults to gcp when env empty and no flag",
			envProvider:  "",
			args:         []string{"1234"},
			wantProvider: "gcp",
			wantExplicit: false,
			wantRest:     []string{"1234"},
		},
		{
			name:         "falls back to aws from env",
			envProvider:  "AWS",
			args:         []string{"1234"},
			wantProvider: "aws",
			wantExplicit: false,
			wantRest:     []string{"1234"},
		},
		{
			name:         "explicit --provider aws overrides gcp env",
			envProvider:  "gcp",
			args:         []string{"--provider", "aws", "1234"},
			wantProvider: "aws",
			wantExplicit: true,
			wantRest:     []string{"1234"},
		},
		{
			name:         "explicit --provider=gcp overrides aws env",
			envProvider:  "aws",
			args:         []string{"--provider=GCP", "--name", "rig-1"},
			wantProvider: "gcp",
			wantExplicit: true,
			wantRest:     []string{"--name", "rig-1"},
		},
		{
			name:         "short -p flag works",
			envProvider:  "gcp",
			args:         []string{"-p", "aws"},
			wantProvider: "aws",
			wantExplicit: true,
			wantRest:     []string{},
		},
		{
			name:        "invalid provider returns clear error naming gcp and aws",
			envProvider: "gcp",
			args:        []string{"--provider", "azure", "1234"},
			wantErr:     "expected gcp or aws",
		},
		{
			name:        "missing value returns error naming gcp and aws",
			envProvider: "gcp",
			args:        []string{"--provider"},
			wantErr:     "expected gcp or aws",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			env := &config.Env{Values: map[string]string{"CLOUD_PROVIDER": tc.envProvider}}
			gotProvider, gotExplicit, gotRest, err := parseProviderFlag(env, tc.args)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("parseProviderFlag(%v) err = %v, want substring %q", tc.args, err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("parseProviderFlag(%v) unexpected error: %v", tc.args, err)
			}
			if gotProvider != tc.wantProvider || gotExplicit != tc.wantExplicit || !slices.Equal(gotRest, tc.wantRest) {
				t.Fatalf("parseProviderFlag(%v) = (%q, %v, %v), want (%q, %v, %v)",
					tc.args, gotProvider, gotExplicit, gotRest, tc.wantProvider, tc.wantExplicit, tc.wantRest)
			}
		})
	}
}

func newProviderTestOut() (*output.Out, *bytes.Buffer, *bytes.Buffer) {
	var stdout, stderr bytes.Buffer
	return &output.Out{Stdout: &stdout, Stderr: &stderr, JSON: true}, &stdout, &stderr
}

func TestHandleLogsProviderRoutingAndFallback(t *testing.T) {
	t.Parallel()

	t.Run("explicit --provider aws routes fallback to AWS even when env is gcp", func(t *testing.T) {
		t.Parallel()
		awsCalled := false
		gcpCalled := false
		deps := cliDeps{
			ResolveTailscaleIP: func(context.Context, string) string { return "" },
			GetAWSStatus: func(context.Context, *config.Env) (*aws.InstanceStatus, error) {
				awsCalled = true
				return &aws.InstanceStatus{Exists: true, Region: "ap-southeast-1", InstanceID: "i-aws123", ExternalIP: "54.1.2.3"}, nil
			},
			GetAWSConsoleOutput: func(context.Context, string, string) (string, error) {
				return "[CloudRig] Bootstrap complete!\n", nil
			},
			GetGCPStatus: func(context.Context, *config.Env, string, string) (*gcp.InstanceStatus, error) {
				gcpCalled = true
				return nil, fmt.Errorf("gcp should not be called")
			},
		}

		env := &config.Env{Values: map[string]string{"CLOUD_PROVIDER": "gcp"}}
		out, _, _ := newProviderTestOut()
		if rc := handleLogs(context.Background(), env, []string{"--provider", "aws"}, out, deps); rc != 0 {
			t.Fatalf("handleLogs(--provider aws) rc = %d, want 0", rc)
		}
		if !awsCalled || gcpCalled {
			t.Fatalf("expected AWS fallback only (awsCalled=%v, gcpCalled=%v)", awsCalled, gcpCalled)
		}
	})

	t.Run("default env fallback routes to aws when CLOUD_PROVIDER=aws", func(t *testing.T) {
		t.Parallel()
		awsCalled := false
		deps := cliDeps{
			ResolveTailscaleIP: func(context.Context, string) string { return "" },
			GetAWSStatus: func(context.Context, *config.Env) (*aws.InstanceStatus, error) {
				awsCalled = true
				return &aws.InstanceStatus{Exists: true, Region: "ap-southeast-1", InstanceID: "i-aws999", ExternalIP: "54.9.9.9"}, nil
			},
			GetAWSConsoleOutput: func(context.Context, string, string) (string, error) {
				return "[CloudRig] Bootstrap complete!\n", nil
			},
			GetGCPStatus: func(context.Context, *config.Env, string, string) (*gcp.InstanceStatus, error) {
				t.Fatalf("gcp should not be called when CLOUD_PROVIDER=aws")
				return nil, nil
			},
		}

		env := &config.Env{Values: map[string]string{"CLOUD_PROVIDER": "aws"}}
		out, _, _ := newProviderTestOut()
		if rc := handleLogs(context.Background(), env, nil, out, deps); rc != 0 {
			t.Fatalf("handleLogs(nil) with CLOUD_PROVIDER=aws rc = %d, want 0", rc)
		}
		if !awsCalled {
			t.Fatalf("expected AWS fallback to be called")
		}
	})

	t.Run("default env fallback routes to gcp when CLOUD_PROVIDER=gcp", func(t *testing.T) {
		t.Parallel()
		gcpCalled := false
		deps := cliDeps{
			ResolveTailscaleIP: func(context.Context, string) string { return "" },
			GetGCPStatus: func(context.Context, *config.Env, string, string) (*gcp.InstanceStatus, error) {
				gcpCalled = true
				return &gcp.InstanceStatus{Exists: true, ExternalIP: "34.1.2.3"}, nil
			},
			GetGCPSerialPortOutput: func(context.Context, *config.Env, string, string) (string, error) {
				return "[CloudRig] Bootstrap complete!\n", nil
			},
			GetAWSStatus: func(context.Context, *config.Env) (*aws.InstanceStatus, error) {
				t.Fatalf("aws should not be called when CLOUD_PROVIDER=gcp")
				return nil, nil
			},
		}

		env := &config.Env{Values: map[string]string{"CLOUD_PROVIDER": "gcp", "GCP_INSTANCE_NAME": "cloudrig-box"}}
		out, _, _ := newProviderTestOut()
		if rc := handleLogs(context.Background(), env, nil, out, deps); rc != 0 {
			t.Fatalf("handleLogs(nil) with CLOUD_PROVIDER=gcp rc = %d, want 0", rc)
		}
		if !gcpCalled {
			t.Fatalf("expected GCP fallback to be called")
		}
	})

	t.Run("invalid --provider exits with status 1 and names gcp and aws", func(t *testing.T) {
		t.Parallel()
		env := &config.Env{Values: map[string]string{"CLOUD_PROVIDER": "gcp"}}
		out, _, stderr := newProviderTestOut()
		if rc := handleLogs(context.Background(), env, []string{"--provider", "invalid"}, out, cliDeps{}); rc != 1 {
			t.Fatalf("handleLogs(--provider invalid) rc = %d, want 1", rc)
		}
		if !strings.Contains(stderr.String(), "gcp") || !strings.Contains(stderr.String(), "aws") {
			t.Fatalf("expected error naming gcp and aws, got: %s", stderr.String())
		}
	})
}

func TestHandlePairProviderRoutingAndFallback(t *testing.T) {
	t.Parallel()

	t.Run("pair --provider aws <PIN> pairs over Tailscale and probes port 47990", func(t *testing.T) {
		t.Parallel()
		var pairedHost, pairedPIN string
		deps := cliDeps{
			ResolveTailscaleIP: func(_ context.Context, host string) string {
				if host == "cloudrig-box" {
					return "100.64.20.40"
				}
				return ""
			},
			ProbeTCP: func(_ context.Context, host, port string, _ time.Duration) bool {
				return host == "100.64.20.40" && port == "47990"
			},
			PairSunshine: func(_ context.Context, host, _, _, pin string) error {
				pairedHost = host
				pairedPIN = pin
				return nil
			},
		}

		env := &config.Env{Values: map[string]string{
			"CLOUD_PROVIDER":     "gcp",
			"TAILSCALE_HOSTNAME": "cloudrig-box",
		}}
		out, _, _ := newProviderTestOut()
		if rc := handlePair(context.Background(), env, []string{"--provider", "aws", "4321"}, out, deps); rc != 0 {
			t.Fatalf("handlePair(--provider aws 4321) rc = %d, want 0", rc)
		}
		if pairedHost != "100.64.20.40" || pairedPIN != "4321" {
			t.Fatalf("paired (%q, %q), want (100.64.20.40, 4321)", pairedHost, pairedPIN)
		}
	})

	t.Run("pair without --provider falls back to env CLOUD_PROVIDER", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			envProvider string
			envVals     map[string]string
			wantHost    string
		}{
			{
				envProvider: "aws",
				envVals:     map[string]string{"CLOUD_PROVIDER": "aws", "TAILSCALE_HOSTNAME": "cloudrig-aws"},
				wantHost:    "100.64.50.70",
			},
			{
				envProvider: "gcp",
				envVals:     map[string]string{"CLOUD_PROVIDER": "gcp", "TAILSCALE_HOSTNAME": "cloudrig-gcp"},
				wantHost:    "100.64.50.71",
			},
			{
				envProvider: "own",
				envVals:     map[string]string{"CLOUD_PROVIDER": "own", "OWN_HOST": "192.168.1.50"},
				wantHost:    "192.168.1.50",
			},
		} {
			t.Run(tc.envProvider, func(t *testing.T) {
				t.Parallel()
				var pairedHost, pairedPIN string
				deps := cliDeps{
					ResolveTailscaleIP: func(_ context.Context, host string) string {
						switch host {
						case "cloudrig-aws":
							return "100.64.50.70"
						case "cloudrig-gcp":
							return "100.64.50.71"
						default:
							return ""
						}
					},
					ProbeTCP: func(_ context.Context, host, port string, _ time.Duration) bool {
						return host == tc.wantHost && port == "47990"
					},
					PairSunshine: func(_ context.Context, host, _, _, pin string) error {
						pairedHost = host
						pairedPIN = pin
						return nil
					},
				}

				env := &config.Env{Values: tc.envVals}
				out, _, _ := newProviderTestOut()
				if rc := handlePair(context.Background(), env, []string{"9876"}, out, deps); rc != 0 {
					t.Fatalf("handlePair(9876) rc = %d, want 0", rc)
				}
				if pairedHost != tc.wantHost || pairedPIN != "9876" {
					t.Fatalf("paired (%q, %q), want (%q, 9876)", pairedHost, pairedPIN, tc.wantHost)
				}
			})
		}
	})
}

func TestHandleAWSStorageValidation(t *testing.T) {
	env := &config.Env{Values: map[string]string{
		"AWS_REGION": "ap-southeast-1",
	}}
	tests := []struct {
		name string
		args []string
	}{
		{name: "disk missing action", args: []string{"disk"}},
		{name: "disk resize missing size", args: []string{"disk", "resize", "vol-0123456789abcdef0"}},
		{name: "disk resize non-positive size", args: []string{"disk", "resize", "vol-0123456789abcdef0", "0"}},
		{name: "disk resize invalid volume id", args: []string{"disk", "resize", "bad-vol", "200"}},
		{name: "disk delete missing volume id", args: []string{"disk", "delete"}},
		{name: "disk delete invalid volume id", args: []string{"disk", "delete", "bad-vol"}},
		{name: "snapshot create missing volume id", args: []string{"snapshot", "create"}},
		{name: "snapshot create invalid volume id", args: []string{"snapshot", "create", "bad-vol"}},
		{name: "snapshot delete missing snapshot id", args: []string{"snapshot", "delete"}},
		{name: "snapshot delete invalid snapshot id", args: []string{"snapshot", "delete", "bad-snap"}},
		{name: "snapshot unknown action", args: []string{"snapshot", "unknown"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			out := &output.Out{Stdout: &stdout, Stderr: &stderr, JSON: true}
			code := handleAWS(context.Background(), env, tc.args, out)
			if code == 0 {
				t.Fatalf("handleAWS(%v) returned 0, want non-zero error exit code", tc.args)
			}
		})
	}
}
