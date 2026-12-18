package stream

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestLaunchMoonlightWithContextResolutionArgs(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell shim test runs on unix")
	}

	tmpDir := t.TempDir()
	argsFile := filepath.Join(tmpDir, "captured-args.txt")
	fakeBin := filepath.Join(tmpDir, "moonlight")
	script := "#!/bin/sh\nprintf '%s\\n' \"$@\" > \"" + argsFile + "\"\n"
	if err := os.WriteFile(fakeBin, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake moonlight: %v", err)
	}
	t.Setenv("PATH", tmpDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	cases := []struct {
		name        string
		res         string
		fps         int
		wantResFlag bool
		wantResVal  string
	}{
		{name: "16:9 1080p", res: "1920x1080", fps: 60, wantResFlag: true, wantResVal: "1920x1080"},
		{name: "16:10 WUXGA", res: "1920x1200", fps: 60, wantResFlag: true, wantResVal: "1920x1200"},
		{name: "21:9 ultrawide 1080p", res: "2560x1080", fps: 144, wantResFlag: true, wantResVal: "2560x1080"},
		{name: "21:9 UWQHD", res: "3440x1440", fps: 120, wantResFlag: true, wantResVal: "3440x1440"},
		{name: "custom resolution", res: "2880x1800", fps: 90, wantResFlag: true, wantResVal: "2880x1800"},
		{name: "uppercase X normalized", res: "2560X1600", fps: 120, wantResFlag: true, wantResVal: "2560x1600"},
		{name: "malformed resolution ignored", res: "1920x1080;id", fps: 60, wantResFlag: false},
		{name: "unresolved auto ignored", res: "auto", fps: 60, wantResFlag: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_ = os.Remove(argsFile)
			err := LaunchMoonlightWithContext(context.Background(), LaunchOptions{
				Host:        "100.64.0.10",
				Resolution:  tc.res,
				FPS:         tc.fps,
				BitrateKbps: 25000,
				DisplayMode: "fullscreen",
				VideoCodec:  "HEVC",
				WaitForExit: true,
			})
			if err != nil {
				t.Fatalf("LaunchMoonlightWithContext failed: %v", err)
			}
			raw, err := os.ReadFile(argsFile)
			if err != nil {
				t.Fatalf("read captured args: %v", err)
			}
			args := strings.Split(strings.TrimSpace(string(raw)), "\n")

			// Must never emit legacy 16:9-only flags.
			for _, legacy := range []string{"--720", "--1080", "--1440", "--4k"} {
				if slices.Contains(args, legacy) {
					t.Errorf("unexpected legacy flag %s in args: %v", legacy, args)
				}
			}

			idx := slices.Index(args, "--resolution")
			if tc.wantResFlag {
				if idx == -1 || idx+1 >= len(args) {
					t.Fatalf("expected --resolution %s in args: %v", tc.wantResVal, args)
				}
				if args[idx+1] != tc.wantResVal {
					t.Errorf("got --resolution %q, want %q", args[idx+1], tc.wantResVal)
				}
			} else if idx != -1 {
				t.Errorf("expected no --resolution flag for %q, got args: %v", tc.res, args)
			}
		})
	}
}

func TestParseXrandrOutput(t *testing.T) {
	sample := `Screen 0: minimum 320 x 200, current 5360 x 1440, maximum 16384 x 16384
HDMI-1 connected 1920x1080+0+0
   1920x1080     60.00*+  50.00
DP-1 connected primary 3440x1440+1920+0
   3440x1440    144.00*+ 120.00   60.00
   2560x1440     60.00
`
	mode, err := parseXrandrOutput(sample)
	if err != nil {
		t.Fatalf("expected primary display detected, got error: %v", err)
	}
	if mode.Width != 3440 || mode.Height != 1440 || mode.RefreshHz != 144 {
		t.Fatalf("got %+v, want 3440x1440@144", mode)
	}

	// Falls back to first connected display when none is marked primary.
	noPrimary := `Screen 0: minimum 320 x 200, current 1920 x 1200, maximum 16384 x 16384
eDP-1 connected 1920x1200+0+0
   1920x1200     59.95*+
`
	mode, err = parseXrandrOutput(noPrimary)
	if err != nil {
		t.Fatalf("expected fallback connected display detected, got error: %v", err)
	}
	if mode.Width != 1920 || mode.Height != 1200 || mode.RefreshHz != 60 {
		t.Fatalf("got %+v, want 1920x1200@60", mode)
	}
}

const (
	moonlightHelperModeEnv   = "CLOUDRIG_MOONLIGHT_TEST_HELPER"
	moonlightHelperReadyEnv  = "CLOUDRIG_MOONLIGHT_TEST_READY_FILE"
	moonlightHelperOutputEnv = "CLOUDRIG_MOONLIGHT_TEST_OUTPUT"
)

func TestMain(m *testing.M) {
	switch os.Getenv(moonlightHelperModeEnv) {
	case "exit0":
		os.Exit(0)
	case "exit1":
		os.Exit(1)
	case "exit1_output":
		_, _ = os.Stderr.WriteString(os.Getenv(moonlightHelperOutputEnv))
		os.Exit(1)
	case "sleep":
		if readyFile := os.Getenv(moonlightHelperReadyEnv); readyFile != "" {
			_ = os.WriteFile(readyFile, []byte("ready"), 0o600)
		}
		time.Sleep(30 * time.Second)
		os.Exit(0)
	case "dep-awscli-broken":
		fmt.Fprintln(os.Stderr, "Traceback (most recent call last):")
		fmt.Fprintln(os.Stderr, "  File \"aws\", line 5, in <module>")
		fmt.Fprintln(os.Stderr, "ModuleNotFoundError: No module named 'awscli'")
		os.Exit(1)
	case "dep-stderr":
		fmt.Fprintln(os.Stdout, "initializing cli...")
		fmt.Fprintln(os.Stderr, "fatal: corrupted binary shim")
		fmt.Fprintln(os.Stderr, "")
		os.Exit(2)
	case "dep-matrix":
		tool := strings.TrimSuffix(strings.ToLower(filepath.Base(os.Args[0])), ".exe")
		switch tool {
		case "tailscale":
			if len(os.Args) >= 2 && os.Args[1] == "status" {
				fmt.Fprintln(os.Stdout, `{"BackendState":"Running"}`)
				os.Exit(0)
			}
			fmt.Fprintln(os.Stdout, "1.82.0")
			os.Exit(0)
		case "gcloud":
			fmt.Fprintln(os.Stderr, "ERROR: Python runtime missing")
			os.Exit(1)
		case "aws":
			fmt.Fprintln(os.Stderr, "ModuleNotFoundError: No module named 'awscli'")
			os.Exit(1)
		default:
			os.Exit(0)
		}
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
	if !strings.Contains(strings.ToLower(err.Error()), "not found") {
		t.Fatalf("expected 'not found' in error message, got %q", err.Error())
	}
}

func TestLaunchMoonlightCleanExit(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable() failed: %v", err)
	}
	t.Setenv(moonlightHelperModeEnv, "exit0")

	orig := findMoonlightFunc
	t.Cleanup(func() { findMoonlightFunc = orig })
	findMoonlightFunc = func() string { return exe }

	err = LaunchMoonlightWithContext(context.Background(), LaunchOptions{
		Host:        "100.88.14.9",
		WaitForExit: true,
	})
	if err != nil {
		t.Fatalf("expected nil on clean exit, got %v", err)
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

func TestValidateHost(t *testing.T) {
	valid := []string{
		"cloudrig-box",
		"home-rig",
		"cloudrig-box.tailnet.ts.net",
		"gaming-pc.local",
		"192.168.1.42",
		"100.64.0.5",
		"127.0.0.1",
		"::1",
		"[::1]",
		"fd7a:115c:a1e0::1",
		"[fd7a:115c:a1e0::1]",
	}
	for _, h := range valid {
		if err := ValidateHost(h); err != nil {
			t.Errorf("ValidateHost(%q) = %v, want nil", h, err)
		}
	}

	invalid := []string{
		"",
		"--help",
		"-4",
		"-",
		"host with spaces",
		"host;rm -rf /",
		"host\n--help",
		"host\x00name",
		"[not-an-ip]",
		"-leading.dash",
	}
	for _, h := range invalid {
		if err := ValidateHost(h); err == nil {
			t.Errorf("ValidateHost(%q) = nil, want error", h)
		}
	}
}

func TestResolveTailscaleIPUsesOptionDelimiterAndRejectsFlags(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell mock used in Linux/macOS test environment")
	}
	dir := t.TempDir()
	logPath := filepath.Join(dir, "tailscale.log")
	mockBin := filepath.Join(dir, "tailscale")
	script := `#!/bin/sh
printf 'CALL:' >> "$MOCK_TS_LOG"
for arg in "$@"; do
  printf ' [%s]' "$arg" >> "$MOCK_TS_LOG"
done
printf '\n' >> "$MOCK_TS_LOG"
echo "100.64.0.42"
`
	if err := os.WriteFile(mockBin, []byte(script), 0o755); err != nil {
		t.Fatalf("write mock tailscale: %v", err)
	}
	t.Setenv("MOCK_TS_LOG", logPath)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))

	// Leading-dash value must be rejected before invoking tailscale.
	if got := ResolveTailscaleIP(context.Background(), "--help"); got != "" {
		t.Fatalf("expected empty result for --help, got %q", got)
	}
	if data, err := os.ReadFile(logPath); err == nil && len(data) > 0 {
		t.Fatalf("expected tailscale not to run for --help, got:\n%s", string(data))
	}

	// Valid hostname must pass '--' before hostname.
	got := ResolveTailscaleIP(context.Background(), "cloudrig-box")
	if got != "100.64.0.42" {
		t.Fatalf("ResolveTailscaleIP(cloudrig-box) = %q, want 100.64.0.42", got)
	}
	rawLog, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("read mock tailscale log: %v", err)
	}
	if !strings.Contains(string(rawLog), "[ip] [-4] [--] [cloudrig-box]") {
		t.Fatalf("expected option delimiter '--' before hostname, got:\n%s", string(rawLog))
	}
}

func TestLaunchMoonlightRejectsInvalidHostAndAllowsValidHost(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell mock used in Linux/macOS test environment")
	}
	dir := t.TempDir()
	logPath := filepath.Join(dir, "moonlight.log")
	mockBin := filepath.Join(dir, "moonlight")
	script := `#!/bin/sh
printf 'CALL:' >> "$MOCK_ML_LOG"
for arg in "$@"; do
  printf ' [%s]' "$arg" >> "$MOCK_ML_LOG"
done
printf '\n' >> "$MOCK_ML_LOG"
`
	if err := os.WriteFile(mockBin, []byte(script), 0o755); err != nil {
		t.Fatalf("write mock moonlight: %v", err)
	}
	t.Setenv("MOCK_ML_LOG", logPath)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))

	for _, badHost := range []string{"", "--help", "-fullscreen", "bad host"} {
		err := LaunchMoonlightWithContext(context.Background(), LaunchOptions{
			Host:        badHost,
			WaitForExit: true,
		})
		if err == nil {
			t.Errorf("expected LaunchMoonlightWithContext to reject host %q", badHost)
		}
	}
	if data, err := os.ReadFile(logPath); err == nil && len(data) > 0 {
		t.Fatalf("expected moonlight not to run for invalid hosts, got:\n%s", string(data))
	}

	if err := LaunchMoonlightWithContext(context.Background(), LaunchOptions{
		Host:        "100.64.0.42",
		Resolution:  "1920x1080",
		FPS:         60,
		BitrateKbps: 20000,
		WaitForExit: true,
	}); err != nil {
		t.Fatalf("expected valid host to launch moonlight, got: %v", err)
	}
	rawLog, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("read mock moonlight log: %v", err)
	}
	if !strings.Contains(string(rawLog), "[stream] [100.64.0.42] [Desktop]") {
		t.Fatalf("unexpected moonlight argv log:\n%s", string(rawLog))
	}
}

func TestLaunchMoonlightGUIMissingBinary(t *testing.T) {
	orig := findMoonlightFunc
	t.Cleanup(func() { findMoonlightFunc = orig })
	findMoonlightFunc = func() string { return "" }

	err := LaunchMoonlightGUI()
	if err == nil {
		t.Fatal("expected error when moonlight binary is missing")
	}
	if !strings.Contains(strings.ToLower(err.Error()), "not found") {
		t.Fatalf("expected 'not found' error, got %q", err.Error())
	}
}

func TestLaunchMoonlightGUIStartsWithoutStreamArgs(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell mock used in Linux/macOS test environment")
	}
	dir := t.TempDir()
	outPath := filepath.Join(dir, "gui-args.txt")
	mockBin := filepath.Join(dir, "moonlight")
	script := "#!/bin/sh\nprintf 'ARGC=%d\\n' \"$#\" > \"" + outPath + "\"\n"
	if err := os.WriteFile(mockBin, []byte(script), 0o755); err != nil {
		t.Fatalf("write mock moonlight: %v", err)
	}
	orig := findMoonlightFunc
	t.Cleanup(func() { findMoonlightFunc = orig })
	findMoonlightFunc = func() string { return mockBin }

	if err := LaunchMoonlightGUI(); err != nil {
		t.Fatalf("LaunchMoonlightGUI failed: %v", err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if data, err := os.ReadFile(outPath); err == nil && strings.TrimSpace(string(data)) != "" {
			if strings.TrimSpace(string(data)) != "ARGC=0" {
				t.Fatalf("expected zero args to Moonlight GUI, got %q", strings.TrimSpace(string(data)))
			}
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for mock Moonlight GUI script output at %s", outPath)
}

func flagValue(args []string, flag string) (string, bool) {
	idx := slices.Index(args, flag)
	if idx == -1 || idx+1 >= len(args) {
		return "", false
	}
	return args[idx+1], true
}

func TestBuildMoonlightArgsDisplayModesAndSystemKeys(t *testing.T) {
	cases := []struct {
		name            string
		displayMode     string
		wantDisplayMode string
		wantCaptureKeys string
	}{
		{
			name:            "fullscreen captures system keys",
			displayMode:     "fullscreen",
			wantDisplayMode: "fullscreen",
			wantCaptureKeys: "always",
		},
		{
			name:            "borderless allows local Alt-Tab",
			displayMode:     "borderless",
			wantDisplayMode: "borderless",
			wantCaptureKeys: "never",
		},
		{
			name:            "windowed allows local Alt-Tab",
			displayMode:     "windowed",
			wantDisplayMode: "windowed",
			wantCaptureKeys: "never",
		},
		{
			name:            "padded mixed-case borderless normalized",
			displayMode:     "  BoRdErLeSs  ",
			wantDisplayMode: "borderless",
			wantCaptureKeys: "never",
		},
		{
			name:            "padded mixed-case windowed normalized",
			displayMode:     "\tWindowed\t",
			wantDisplayMode: "windowed",
			wantCaptureKeys: "never",
		},
		{
			name:            "empty display mode falls back to fullscreen",
			displayMode:     "",
			wantDisplayMode: "fullscreen",
			wantCaptureKeys: "always",
		},
		{
			name:            "unknown display mode falls back to fullscreen",
			displayMode:     "ultrawide-magic",
			wantDisplayMode: "fullscreen",
			wantCaptureKeys: "always",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			args, err := BuildMoonlightArgs(LaunchOptions{
				Host:        " 100.64.0.10 ",
				DisplayMode: tc.displayMode,
			})
			if err != nil {
				t.Fatalf("BuildMoonlightArgs failed: %v", err)
			}
			if len(args) < 3 || args[0] != "stream" || args[1] != "100.64.0.10" || args[2] != "Desktop" {
				t.Fatalf("unexpected command prefix: %v", args)
			}
			gotMode, ok := flagValue(args, "--display-mode")
			if !ok || gotMode != tc.wantDisplayMode {
				t.Errorf("--display-mode = (%q, %v), want (%q, true); args=%v", gotMode, ok, tc.wantDisplayMode, args)
			}
			gotKeys, ok := flagValue(args, "--capture-system-keys")
			if !ok || gotKeys != tc.wantCaptureKeys {
				t.Errorf("--capture-system-keys = (%q, %v), want (%q, true); args=%v", gotKeys, ok, tc.wantCaptureKeys, args)
			}
		})
	}
}

func TestBuildMoonlightArgsVideoCodecs(t *testing.T) {
	cases := []struct {
		raw  string
		want string
	}{
		{raw: "", want: "auto"},
		{raw: "   ", want: "auto"},
		{raw: "auto", want: "auto"},
		{raw: " AUTO ", want: "auto"},
		{raw: "H.264", want: "H.264"},
		{raw: " h264 ", want: "H.264"},
		{raw: "HEVC", want: "HEVC"},
		{raw: " h265 ", want: "HEVC"},
		{raw: "h.265", want: "HEVC"},
		{raw: " av1 ", want: "AV1"},
		{raw: "vp9", want: "auto"},
	}

	for _, tc := range cases {
		t.Run(tc.raw, func(t *testing.T) {
			args, err := BuildMoonlightArgs(LaunchOptions{
				Host:       "100.64.0.10",
				VideoCodec: tc.raw,
			})
			if err != nil {
				t.Fatalf("BuildMoonlightArgs failed: %v", err)
			}
			got, ok := flagValue(args, "--video-codec")
			if !ok || got != tc.want {
				t.Errorf("VideoCodec=%q: --video-codec = (%q, %v), want (%q, true); args=%v", tc.raw, got, ok, tc.want, args)
			}
		})
	}
}

func TestBuildMoonlightArgsOverlayAndBitrateClamping(t *testing.T) {
	t.Run("overlay enabled emits --performance-overlay only", func(t *testing.T) {
		args, err := BuildMoonlightArgs(LaunchOptions{
			Host:        "100.64.0.10",
			PerfOverlay: true,
		})
		if err != nil {
			t.Fatalf("BuildMoonlightArgs failed: %v", err)
		}
		if !slices.Contains(args, "--performance-overlay") {
			t.Errorf("expected --performance-overlay in %v", args)
		}
		if slices.Contains(args, "--no-performance-overlay") {
			t.Errorf("unexpected --no-performance-overlay in %v", args)
		}
	})

	t.Run("overlay disabled emits --no-performance-overlay only", func(t *testing.T) {
		args, err := BuildMoonlightArgs(LaunchOptions{
			Host:        "100.64.0.10",
			PerfOverlay: false,
		})
		if err != nil {
			t.Fatalf("BuildMoonlightArgs failed: %v", err)
		}
		if !slices.Contains(args, "--no-performance-overlay") {
			t.Errorf("expected --no-performance-overlay in %v", args)
		}
		if slices.Contains(args, "--performance-overlay") {
			t.Errorf("unexpected --performance-overlay in %v", args)
		}
	})

	bitrateCases := []struct {
		name     string
		bitrate  int
		wantFlag bool
		wantVal  string
	}{
		{name: "zero omitted", bitrate: 0, wantFlag: false},
		{name: "negative omitted", bitrate: -5000, wantFlag: false},
		{name: "below min clamped to 500", bitrate: 1, wantFlag: true, wantVal: "500"},
		{name: "499 clamped to 500", bitrate: 499, wantFlag: true, wantVal: "500"},
		{name: "min boundary preserved", bitrate: 500, wantFlag: true, wantVal: "500"},
		{name: "typical bitrate preserved", bitrate: 20000, wantFlag: true, wantVal: "20000"},
		{name: "max boundary preserved", bitrate: 150000, wantFlag: true, wantVal: "150000"},
		{name: "150001 clamped to 150000", bitrate: 150001, wantFlag: true, wantVal: "150000"},
		{name: "extreme bitrate clamped to 150000", bitrate: 999999, wantFlag: true, wantVal: "150000"},
	}
	for _, tc := range bitrateCases {
		t.Run(tc.name, func(t *testing.T) {
			args, err := BuildMoonlightArgs(LaunchOptions{
				Host:        "100.64.0.10",
				BitrateKbps: tc.bitrate,
			})
			if err != nil {
				t.Fatalf("BuildMoonlightArgs failed: %v", err)
			}
			got, ok := flagValue(args, "--bitrate")
			if ok != tc.wantFlag || (tc.wantFlag && got != tc.wantVal) {
				t.Errorf("BitrateKbps=%d: --bitrate = (%q, %v), want (%q, %v); args=%v", tc.bitrate, got, ok, tc.wantVal, tc.wantFlag, args)
			}
		})
	}

	t.Run("invalid host returns error", func(t *testing.T) {
		for _, bad := range []string{"", "   ", "--help", "host with spaces"} {
			if _, err := BuildMoonlightArgs(LaunchOptions{Host: bad}); err == nil {
				t.Errorf("BuildMoonlightArgs(Host=%q) = nil error, want error", bad)
			}
		}
	})
}

func copySelfExecutable(t *testing.T, dst string) string {
	t.Helper()
	src, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable() failed: %v", err)
	}
	in, err := os.Open(src)
	if err != nil {
		t.Fatalf("open test executable: %v", err)
	}
	defer in.Close()

	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o755)
	if err != nil {
		t.Fatalf("create helper binary %s: %v", dst, err)
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		t.Fatalf("copy helper binary %s: %v", dst, err)
	}
	if err := out.Close(); err != nil {
		t.Fatalf("close helper binary %s: %v", dst, err)
	}
	return dst
}

func TestSummarizeDepFailure(t *testing.T) {
	cases := []struct {
		name         string
		tool         string
		binPath      string
		raw          string
		runErr       error
		ctxErr       error
		wantContains string
		wantExact    string
	}{
		{
			name:         "timeout from context error",
			tool:         "moonlight",
			binPath:      `C:\Program Files\Moonlight Game Streaming\Moonlight.exe`,
			runErr:       errors.New("signal: killed"),
			ctxErr:       context.DeadlineExceeded,
			wantContains: "timed out",
		},
		{
			name:         "timeout from run error",
			tool:         "gcloud",
			binPath:      `C:\Program Files\Google\Cloud SDK\google-cloud-sdk\bin\gcloud.cmd`,
			runErr:       context.DeadlineExceeded,
			wantContains: "timed out",
		},
		{
			name:         "windowsapps stub path with backslashes",
			tool:         "aws",
			binPath:      `C:\Users\gamer\AppData\Local\Microsoft\WindowsApps\aws.exe`,
			runErr:       errors.New("exit status 9009"),
			wantContains: "WindowsApps stub",
		},
		{
			name:         "windowsapps stub path with forward slashes",
			tool:         "moonlight",
			binPath:      `/c/Users/gamer/AppData/Local/Microsoft/WindowsApps/Moonlight.exe`,
			runErr:       errors.New("exit status 1"),
			wantContains: "WindowsApps stub",
		},
		{
			name:         "microsoft store alias message in output",
			tool:         "gcloud",
			binPath:      `C:\shims\gcloud.cmd`,
			raw:          "Python was not found; run without arguments to install from the Microsoft Store, or disable this shortcut from Settings.",
			runErr:       errors.New("exit status 9009"),
			wantContains: "WindowsApps stub",
		},
		{
			name:      "broken python awscli shim",
			tool:      "aws",
			binPath:   `C:\Users\gamer\.local\bin\aws.cmd`,
			raw:       "Traceback (most recent call last):\nModuleNotFoundError: No module named 'awscli'\n",
			runErr:    errors.New("exit status 1"),
			wantExact: "Broken Python awscli shim — reinstall AWS CLI v2",
		},
		{
			name:         "broken python module shim for non-aws tool",
			tool:         "gcloud",
			binPath:      `C:\shims\gcloud.cmd`,
			raw:          "ModuleNotFoundError: No module named 'googlecloudsdk'\n",
			runErr:       errors.New("exit status 1"),
			wantContains: "Broken Python shim for gcloud",
		},
		{
			name:         "broken pip launcher shim",
			tool:         "aws",
			binPath:      `C:\Python311\Scripts\aws.exe`,
			raw:          `Fatal error in launcher: Unable to create process using '"C:\OldPython\python.exe"  "C:\Python311\Scripts\aws.exe" --version'`,
			runErr:       errors.New("exit status 1"),
			wantContains: "Broken Python shim for aws",
		},
		{
			name:         "broken python venv shim",
			tool:         "gcloud",
			binPath:      `C:\venv\Scripts\gcloud.exe`,
			raw:          `No Python at 'C:\Python310\python.exe'`,
			runErr:       errors.New("exit status 103"),
			wantContains: "Broken Python shim for gcloud",
		},
		{
			name:         "broken batch shim unrecognized command",
			tool:         "gcloud",
			binPath:      `C:\shims\gcloud.cmd`,
			raw:          "'python' is not recognized as an internal or external command,\r\noperable program or batch file.\r\n",
			runErr:       errors.New("exit status 1"),
			wantContains: "Broken batch shim for gcloud",
		},
		{
			name:         "broken batch shim missing path",
			tool:         "gcloud",
			binPath:      `C:\shims\gcloud.cmd`,
			raw:          "The system cannot find the path specified.\r\n",
			runErr:       errors.New("exit status 1"),
			wantContains: "Broken batch shim for gcloud",
		},
		{
			name:      "fallback uses last non-empty line",
			tool:      "tailscale",
			binPath:   "/usr/bin/tailscale",
			raw:       "warning: something\npermission denied\n\n",
			runErr:    errors.New("exit status 1"),
			wantExact: "tailscale failed health check: permission denied",
		},
		{
			name:      "fallback uses runErr when output is empty",
			tool:      "ssh",
			binPath:   "/usr/bin/ssh",
			raw:       "   \n",
			runErr:    errors.New("exit status 2"),
			wantExact: "ssh failed health check: exit status 2",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := summarizeDepFailure(tc.tool, tc.binPath, tc.raw, tc.runErr, tc.ctxErr)
			if tc.wantExact != "" && got != tc.wantExact {
				t.Fatalf("summarizeDepFailure() = %q, want %q", got, tc.wantExact)
			}
			if tc.wantContains != "" && !strings.Contains(got, tc.wantContains) {
				t.Fatalf("summarizeDepFailure() = %q, want substring %q", got, tc.wantContains)
			}
		})
	}
}

func TestProbeCLIMoonlightAndFailures(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable() failed: %v", err)
	}

	t.Run("healthy moonlight with empty stdout", func(t *testing.T) {
		origResolve := resolveToolFunc
		t.Cleanup(func() { resolveToolFunc = origResolve })
		resolveToolFunc = func(name string) string { return exe }
		t.Setenv(moonlightHelperModeEnv, "exit0")

		st := probeCLI(context.Background(), "moonlight", []string{"--version"}, "Streaming games (all providers)")
		if !st.Installed || st.Broken || st.Error != "" || st.Path != exe {
			t.Fatalf("expected healthy moonlight status, got %+v", st)
		}
	})

	t.Run("broken moonlight non-zero exit", func(t *testing.T) {
		origResolve := resolveToolFunc
		t.Cleanup(func() { resolveToolFunc = origResolve })
		resolveToolFunc = func(name string) string { return exe }
		t.Setenv(moonlightHelperModeEnv, "exit1_output")
		t.Setenv(moonlightHelperOutputEnv, "qt.qpa.plugin: could not load platform plugin\n")

		st := probeCLI(context.Background(), "moonlight", []string{"--version"}, "Streaming games (all providers)")
		if !st.Installed || !st.Broken {
			t.Fatalf("expected broken moonlight status, got %+v", st)
		}
		if !strings.Contains(st.Error, "could not load platform plugin") {
			t.Fatalf("expected failure detail in Error, got %q", st.Error)
		}
	})

	t.Run("hanging moonlight times out", func(t *testing.T) {
		origResolve := resolveToolFunc
		origTimeout := depProbeTimeout
		t.Cleanup(func() {
			resolveToolFunc = origResolve
			depProbeTimeout = origTimeout
		})
		resolveToolFunc = func(name string) string { return exe }
		depProbeTimeout = 100 * time.Millisecond
		t.Setenv(moonlightHelperModeEnv, "sleep")

		st := probeCLI(context.Background(), "moonlight", []string{"--version"}, "Streaming games (all providers)")
		if !st.Installed || !st.Broken {
			t.Fatalf("expected timed-out moonlight to be marked broken, got %+v", st)
		}
		if !strings.Contains(st.Error, "timed out") {
			t.Fatalf("expected timeout error message, got %q", st.Error)
		}
	})

	t.Run("windowsapps stub path classified", func(t *testing.T) {
		stubDir := filepath.Join(t.TempDir(), "WindowsApps")
		if err := os.MkdirAll(stubDir, 0o755); err != nil {
			t.Fatalf("mkdir WindowsApps: %v", err)
		}
		stubBin := filepath.Join(stubDir, filepath.Base(exe))
		data, err := os.ReadFile(exe)
		if err != nil {
			t.Fatalf("read test executable: %v", err)
		}
		if err := os.WriteFile(stubBin, data, 0o755); err != nil {
			t.Fatalf("write stub executable: %v", err)
		}

		origResolve := resolveToolFunc
		t.Cleanup(func() { resolveToolFunc = origResolve })
		resolveToolFunc = func(name string) string { return stubBin }
		t.Setenv(moonlightHelperModeEnv, "exit1")

		st := probeCLI(context.Background(), "aws", []string{"--version"}, "AWS EC2 Spot provisioning")
		if !st.Installed || !st.Broken {
			t.Fatalf("expected WindowsApps stub to be marked broken, got %+v", st)
		}
		if !strings.Contains(st.Error, "WindowsApps stub") {
			t.Fatalf("expected WindowsApps stub classification, got %q", st.Error)
		}
	})

	t.Run("missing binary", func(t *testing.T) {
		origResolve := resolveToolFunc
		t.Cleanup(func() { resolveToolFunc = origResolve })
		resolveToolFunc = func(name string) string { return "" }

		st := probeCLI(context.Background(), "moonlight", []string{"--version"}, "Streaming games (all providers)")
		if st.Installed || st.Broken || st.Path != "" {
			t.Fatalf("expected missing status, got %+v", st)
		}
	})
}

func TestCheckDepsProbesMoonlightAtIndexZero(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable() failed: %v", err)
	}

	origResolve := resolveToolFunc
	t.Cleanup(func() { resolveToolFunc = origResolve })
	resolveToolFunc = func(name string) string {
		if name == "moonlight" {
			return exe
		}
		return ""
	}

	t.Setenv(moonlightHelperModeEnv, "exit1_output")
	t.Setenv(moonlightHelperOutputEnv, "The system cannot find the path specified.\r\n")

	deps := CheckDeps(context.Background())
	if len(deps) != 5 {
		t.Fatalf("expected 5 deps, got %d", len(deps))
	}
	wantOrder := []string{"moonlight", "tailscale", "gcloud", "aws", "ssh"}
	for i, want := range wantOrder {
		if deps[i].Name != want {
			t.Fatalf("deps[%d].Name = %q, want %q", i, deps[i].Name, want)
		}
	}
	if !deps[0].Installed || !deps[0].Broken {
		t.Fatalf("expected moonlight at index 0 to be probed and marked broken, got %+v", deps[0])
	}
	if !strings.Contains(deps[0].Error, "Broken batch shim for moonlight") {
		t.Fatalf("expected broken batch shim error for moonlight, got %q", deps[0].Error)
	}
	if deps[0].Required != "Streaming games (all providers)" {
		t.Fatalf("unexpected moonlight Required field: %q", deps[0].Required)
	}

	// Verify healthy moonlight with nil context still succeeds cleanly.
	t.Setenv(moonlightHelperModeEnv, "exit0")
	//nolint:staticcheck // intentionally testing nil context fallback
	deps = CheckDeps(nil)
	if !deps[0].Installed || deps[0].Broken || deps[0].Error != "" {
		t.Fatalf("expected healthy moonlight on exit 0, got %+v", deps[0])
	}
}

func TestProbeCLI(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable() failed: %v", err)
	}

	origResolve := resolveToolFunc
	t.Cleanup(func() { resolveToolFunc = origResolve })

	t.Run("missing binary", func(t *testing.T) {
		resolveToolFunc = func(string) string { return "" }
		got := probeCLI(context.Background(), "aws", []string{"--version"}, "AWS EC2")
		if got.Installed || got.Broken || got.Path != "" || got.Error != "" {
			t.Fatalf("unexpected missing DepStatus: %+v", got)
		}
		if got.Name != "aws" || got.Required != "AWS EC2" {
			t.Fatalf("unexpected metadata: %+v", got)
		}
	})

	t.Run("no version args skips execution", func(t *testing.T) {
		resolveToolFunc = func(string) string { return "/nonexistent/tool" }
		got := probeCLI(context.Background(), "custom", nil, "Custom tool")
		if !got.Installed || got.Broken || got.Path != "/nonexistent/tool" {
			t.Fatalf("unexpected DepStatus when versionArgs empty: %+v", got)
		}
	})

	t.Run("healthy binary", func(t *testing.T) {
		t.Setenv(moonlightHelperModeEnv, "exit0")
		resolveToolFunc = func(string) string { return exe }
		got := probeCLI(context.Background(), "tailscale", []string{"--version"}, "Tunnel")
		if !got.Installed || got.Broken || got.Error != "" || got.Path != exe {
			t.Fatalf("expected healthy DepStatus, got %+v", got)
		}
	})

	t.Run("broken python awscli shim", func(t *testing.T) {
		t.Setenv(moonlightHelperModeEnv, "dep-awscli-broken")
		resolveToolFunc = func(string) string { return exe }
		got := probeCLI(context.Background(), "aws", []string{"--version"}, "AWS EC2")
		if !got.Installed || !got.Broken || got.Path != exe {
			t.Fatalf("expected broken DepStatus, got %+v", got)
		}
		if got.Error != "Broken Python awscli shim — reinstall AWS CLI v2" {
			t.Fatalf("unexpected awscli shim error: %q", got.Error)
		}
	})

	t.Run("non-zero exit with stderr output", func(t *testing.T) {
		t.Setenv(moonlightHelperModeEnv, "dep-stderr")
		resolveToolFunc = func(string) string { return exe }
		got := probeCLI(context.Background(), "gcloud", []string{"--version"}, "GCP")
		if !got.Installed || !got.Broken {
			t.Fatalf("expected broken DepStatus, got %+v", got)
		}
		wantErr := "gcloud failed health check: fatal: corrupted binary shim"
		if got.Error != wantErr {
			t.Fatalf("got Error=%q, want %q", got.Error, wantErr)
		}
	})

	t.Run("non-zero exit with empty output", func(t *testing.T) {
		t.Setenv(moonlightHelperModeEnv, "exit1")
		resolveToolFunc = func(string) string { return exe }
		got := probeCLI(context.Background(), "ssh", []string{"-V"}, "SSH")
		if !got.Installed || !got.Broken {
			t.Fatalf("expected broken DepStatus, got %+v", got)
		}
		if !strings.HasPrefix(got.Error, "ssh failed health check:") {
			t.Fatalf("unexpected empty-output Error: %q", got.Error)
		}
	})
}

func TestCheckDeps(t *testing.T) {
	origFindMoonlight := findMoonlightFunc
	origResolve := resolveToolFunc
	t.Cleanup(func() {
		findMoonlightFunc = origFindMoonlight
		resolveToolFunc = origResolve
	})

	t.Run("all missing with nil context", func(t *testing.T) {
		findMoonlightFunc = func() string { return "" }
		resolveToolFunc = func(string) string { return "" }

		//nolint:staticcheck // intentionally verifying CheckDeps handles nil context safely
		deps := CheckDeps(nil)
		if len(deps) != 5 {
			t.Fatalf("expected 5 deps, got %d", len(deps))
		}
		wantNames := []string{"moonlight", "tailscale", "gcloud", "aws", "ssh"}
		for i, name := range wantNames {
			if deps[i].Name != name {
				t.Errorf("deps[%d].Name = %q, want %q", i, deps[i].Name, name)
			}
			if deps[i].Installed || deps[i].Broken {
				t.Errorf("expected %s missing and not broken, got %+v", name, deps[i])
			}
		}
	})

	t.Run("mixed healthy broken and missing tools", func(t *testing.T) {
		tmpDir := t.TempDir()
		ext := ""
		if runtime.GOOS == "windows" {
			ext = ".exe"
		}
		tailscaleBin := copySelfExecutable(t, filepath.Join(tmpDir, "tailscale"+ext))
		gcloudBin := copySelfExecutable(t, filepath.Join(tmpDir, "gcloud"+ext))
		awsBin := copySelfExecutable(t, filepath.Join(tmpDir, "aws"+ext))
		moonlightPath := copySelfExecutable(t, filepath.Join(tmpDir, "Moonlight"+ext))

		t.Setenv(moonlightHelperModeEnv, "dep-matrix")
		findMoonlightFunc = func() string { return moonlightPath }
		resolveToolFunc = func(name string) string {
			switch name {
			case "moonlight":
				return moonlightPath
			case "tailscale":
				return tailscaleBin
			case "gcloud":
				return gcloudBin
			case "aws":
				return awsBin
			case "ssh":
				return ""
			default:
				return ""
			}
		}

		deps := CheckDeps(context.Background())
		if len(deps) != 5 {
			t.Fatalf("expected 5 deps, got %d", len(deps))
		}

		// 0: moonlight found
		if !deps[0].Installed || deps[0].Broken || deps[0].Path != moonlightPath {
			t.Errorf("unexpected moonlight status: %+v", deps[0])
		}
		// 1: tailscale healthy
		if !deps[1].Installed || deps[1].Broken || deps[1].Error != "" || deps[1].Path != tailscaleBin {
			t.Errorf("unexpected tailscale status: %+v", deps[1])
		}
		// 2: gcloud non-zero exit
		if !deps[2].Installed || !deps[2].Broken || deps[2].Error != "gcloud failed health check: ERROR: Python runtime missing" {
			t.Errorf("unexpected gcloud status: %+v", deps[2])
		}
		// 3: aws broken python shim
		if !deps[3].Installed || !deps[3].Broken || deps[3].Error != "Broken Python awscli shim — reinstall AWS CLI v2" {
			t.Errorf("unexpected aws status: %+v", deps[3])
		}
		// 4: ssh missing
		if deps[4].Installed || deps[4].Broken || deps[4].Path != "" {
			t.Errorf("unexpected ssh status: %+v", deps[4])
		}
	})
}

func TestBuildMoonlightArgs(t *testing.T) {
	t.Parallel()

	t.Run("resolutions emit --resolution WxH and never legacy flags", func(t *testing.T) {
		t.Parallel()
		cases := []struct {
			name        string
			res         string
			wantResFlag bool
			wantResVal  string
		}{
			{name: "720p", res: "1280x720", wantResFlag: true, wantResVal: "1280x720"},
			{name: "1080p", res: "1920x1080", wantResFlag: true, wantResVal: "1920x1080"},
			{name: "1440p", res: "2560x1440", wantResFlag: true, wantResVal: "2560x1440"},
			{name: "4k", res: "3840x2160", wantResFlag: true, wantResVal: "3840x2160"},
			{name: "ultrawide", res: "3440x1440", wantResFlag: true, wantResVal: "3440x1440"},
			{name: "uppercase X", res: " 2560X1600 ", wantResFlag: true, wantResVal: "2560x1600"},
			{name: "auto ignored", res: "auto", wantResFlag: false},
			{name: "malformed ignored", res: "1920x1080;id", wantResFlag: false},
			{name: "empty ignored", res: "", wantResFlag: false},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				args, err := BuildMoonlightArgs(LaunchOptions{Host: "100.64.0.10", Resolution: tc.res})
				if err != nil {
					t.Fatalf("BuildMoonlightArgs failed: %v", err)
				}
				for _, legacy := range []string{"--720", "--1080", "--1440", "--4k"} {
					if slices.Contains(args, legacy) {
						t.Errorf("unexpected legacy flag %s in %v", legacy, args)
					}
				}
				idx := slices.Index(args, "--resolution")
				if tc.wantResFlag {
					if idx == -1 || idx+1 >= len(args) || args[idx+1] != tc.wantResVal {
						t.Fatalf("got args %v, want --resolution %s", args, tc.wantResVal)
					}
				} else if idx != -1 {
					t.Fatalf("expected no --resolution flag, got %v", args)
				}
			})
		}
	})

	t.Run("display modes", func(t *testing.T) {
		t.Parallel()
		cases := []struct {
			input string
			want  string
		}{
			{"fullscreen", "fullscreen"},
			{"borderless", "borderless"},
			{"windowed", "windowed"},
			{"Borderless", "borderless"},
			{"invalid", "fullscreen"},
			{"", "fullscreen"},
		}
		for _, tc := range cases {
			args, err := BuildMoonlightArgs(LaunchOptions{Host: "100.64.0.10", DisplayMode: tc.input})
			if err != nil {
				t.Fatalf("BuildMoonlightArgs failed: %v", err)
			}
			idx := slices.Index(args, "--display-mode")
			if idx == -1 || idx+1 >= len(args) || args[idx+1] != tc.want {
				t.Errorf("DisplayMode=%q: got %v, want --display-mode %s", tc.input, args, tc.want)
			}
		}
	})

	t.Run("video codecs", func(t *testing.T) {
		t.Parallel()
		cases := []struct {
			input string
			want  string
		}{
			{"auto", "auto"},
			{"AUTO", "auto"},
			{"H.264", "H.264"},
			{"h264", "H.264"},
			{"HEVC", "HEVC"},
			{"H.265", "HEVC"},
			{"h265", "HEVC"},
			{"AV1", "AV1"},
			{"av1", "AV1"},
			{"vp9", "auto"},
			{"", "auto"},
		}
		for _, tc := range cases {
			args, err := BuildMoonlightArgs(LaunchOptions{Host: "100.64.0.10", VideoCodec: tc.input})
			if err != nil {
				t.Fatalf("BuildMoonlightArgs failed: %v", err)
			}
			idx := slices.Index(args, "--video-codec")
			if idx == -1 || idx+1 >= len(args) || args[idx+1] != tc.want {
				t.Errorf("VideoCodec=%q: got %v, want --video-codec %s", tc.input, args, tc.want)
			}
		}
	})

	t.Run("fps bitrate and performance overlay", func(t *testing.T) {
		t.Parallel()
		full, err := BuildMoonlightArgs(LaunchOptions{
			Host:        "100.64.0.10",
			Resolution:  "2560x1440",
			FPS:         120,
			BitrateKbps: 35000,
			DisplayMode: "fullscreen",
			VideoCodec:  "AV1",
			PerfOverlay: true,
		})
		if err != nil {
			t.Fatalf("BuildMoonlightArgs failed: %v", err)
		}
		want := []string{
			"stream", "100.64.0.10", "Desktop",
			"--capture-system-keys", "always",
			"--fps", "120",
			"--bitrate", "35000",
			"--resolution", "2560x1440",
			"--display-mode", "fullscreen",
			"--video-codec", "AV1",
			"--performance-overlay",
		}
		if !slices.Equal(full, want) {
			t.Fatalf("got %v, want %v", full, want)
		}

		minimal, err := BuildMoonlightArgs(LaunchOptions{Host: "100.64.0.10", FPS: 0, BitrateKbps: -1, PerfOverlay: false})
		if err != nil {
			t.Fatalf("BuildMoonlightArgs failed: %v", err)
		}
		wantMinimal := []string{
			"stream", "100.64.0.10", "Desktop",
			"--capture-system-keys", "always",
			"--display-mode", "fullscreen",
			"--video-codec", "auto",
			"--no-performance-overlay",
		}
		if !slices.Equal(minimal, wantMinimal) {
			t.Fatalf("got %v, want %v", minimal, wantMinimal)
		}
	})
}

func TestMoonlightExitErrorMethods(t *testing.T) {
	t.Parallel()

	baseErr := errors.New("exit status 2")
	normal := &MoonlightExitError{Err: baseErr, Cancelled: false}
	if !strings.Contains(normal.Error(), "moonlight exited with error") || !strings.Contains(normal.Error(), "exit status 2") {
		t.Fatalf("unexpected Error() for non-cancelled exit: %q", normal.Error())
	}
	if !errors.Is(normal, baseErr) {
		t.Fatalf("expected Unwrap() to match baseErr")
	}

	cancelled := &MoonlightExitError{Err: context.Canceled, Cancelled: true}
	if !strings.Contains(cancelled.Error(), "moonlight cancelled") {
		t.Fatalf("unexpected Error() for cancelled exit: %q", cancelled.Error())
	}
	if !errors.Is(cancelled, context.Canceled) {
		t.Fatalf("expected Unwrap() to match context.Canceled")
	}
}

func TestStreamRuntimeResolveTailscaleIP(t *testing.T) {
	t.Parallel()

	t.Run("rejects invalid host without invoking binary", func(t *testing.T) {
		t.Parallel()
		called := false
		rt := streamRuntime{
			resolveTool: func(name string) string {
				called = true
				return "/mock/tailscale"
			},
			commandOutput: func(ctx context.Context, bin string, args ...string) ([]byte, error) {
				called = true
				return []byte("100.64.0.1\n"), nil
			},
		}
		if got := rt.resolveTailscaleIP(context.Background(), "--help"); got != "" {
			t.Fatalf("got %q, want empty", got)
		}
		if called {
			t.Fatal("expected invalid host to be rejected before tool lookup")
		}
	})

	t.Run("returns empty when tailscale binary missing", func(t *testing.T) {
		t.Parallel()
		rt := streamRuntime{
			resolveTool: func(name string) string { return "" },
			commandOutput: func(ctx context.Context, bin string, args ...string) ([]byte, error) {
				t.Fatal("commandOutput should not be called when binary is missing")
				return nil, nil
			},
		}
		if got := rt.resolveTailscaleIP(context.Background(), "cloudrig-box"); got != "" {
			t.Fatalf("got %q, want empty", got)
		}
	})

	t.Run("returns empty on command error", func(t *testing.T) {
		t.Parallel()
		rt := streamRuntime{
			resolveTool: func(name string) string { return "/mock/tailscale" },
			commandOutput: func(ctx context.Context, bin string, args ...string) ([]byte, error) {
				return nil, errors.New("peer not found")
			},
		}
		if got := rt.resolveTailscaleIP(context.Background(), "cloudrig-box"); got != "" {
			t.Fatalf("got %q, want empty", got)
		}
	})

	t.Run("passes option delimiter and trims IP", func(t *testing.T) {
		t.Parallel()
		var gotBin string
		var gotArgs []string
		rt := streamRuntime{
			resolveTool: func(name string) string {
				if name != "tailscale" {
					t.Errorf("resolveTool(%q), want tailscale", name)
				}
				return "/mock/tailscale"
			},
			commandOutput: func(ctx context.Context, bin string, args ...string) ([]byte, error) {
				gotBin = bin
				gotArgs = slices.Clone(args)
				return []byte("  100.64.0.42\r\n"), nil
			},
		}
		got := rt.resolveTailscaleIP(context.Background(), "  cloudrig-box  ")
		if got != "100.64.0.42" {
			t.Fatalf("got %q, want 100.64.0.42", got)
		}
		if gotBin != "/mock/tailscale" {
			t.Fatalf("bin = %q, want /mock/tailscale", gotBin)
		}
		wantArgs := []string{"ip", "-4", "--", "cloudrig-box"}
		if !slices.Equal(gotArgs, wantArgs) {
			t.Fatalf("args = %v, want %v", gotArgs, wantArgs)
		}
	})
}

func TestStreamRuntimeLaunchMoonlightWithContext(t *testing.T) {
	t.Parallel()

	t.Run("rejects invalid host", func(t *testing.T) {
		t.Parallel()
		rt := streamRuntime{
			findMoonlight: func() string {
				t.Fatal("findMoonlight should not be called for invalid host")
				return ""
			},
		}
		err := rt.launchMoonlightWithContext(context.Background(), LaunchOptions{Host: "--help"})
		if err == nil || !strings.Contains(err.Error(), "invalid Moonlight target host") {
			t.Fatalf("unexpected error: %v", err)
		}
	})

	t.Run("WaitForExit false starts detached process", func(t *testing.T) {
		t.Parallel()
		var gotBin string
		var gotArgs []string
		rt := streamRuntime{
			findMoonlight: func() string { return "/mock/moonlight" },
			startDetached: func(bin string, args ...string) error {
				gotBin = bin
				gotArgs = slices.Clone(args)
				return nil
			},
			startAndWait: func(ctx context.Context, bin string, args ...string) (func() error, error) {
				t.Fatal("startAndWait should not be called when WaitForExit is false")
				return nil, nil
			},
		}
		err := rt.launchMoonlightWithContext(context.Background(), LaunchOptions{
			Host:        "100.64.0.42",
			Resolution:  "1920x1080",
			FPS:         60,
			PerfOverlay: true,
			WaitForExit: false,
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if gotBin != "/mock/moonlight" {
			t.Fatalf("bin = %q, want /mock/moonlight", gotBin)
		}
		if !slices.Contains(gotArgs, "--performance-overlay") || !slices.Contains(gotArgs, "1920x1080") {
			t.Fatalf("unexpected args: %v", gotArgs)
		}
	})

	t.Run("WaitForExit false propagates start error", func(t *testing.T) {
		t.Parallel()
		startErr := errors.New("permission denied")
		rt := streamRuntime{
			findMoonlight: func() string { return "/mock/moonlight" },
			startDetached: func(bin string, args ...string) error { return startErr },
		}
		err := rt.launchMoonlightWithContext(context.Background(), LaunchOptions{
			Host:        "100.64.0.42",
			WaitForExit: false,
		})
		if !errors.Is(err, startErr) {
			t.Fatalf("got %v, want %v", err, startErr)
		}
	})

	t.Run("WaitForExit true start failure returns plain error", func(t *testing.T) {
		t.Parallel()
		startErr := errors.New("exec format error")
		rt := streamRuntime{
			findMoonlight: func() string { return "/mock/moonlight" },
			startAndWait: func(ctx context.Context, bin string, args ...string) (func() error, error) {
				return nil, startErr
			},
		}
		err := rt.launchMoonlightWithContext(context.Background(), LaunchOptions{
			Host:        "100.64.0.42",
			WaitForExit: true,
		})
		if !errors.Is(err, startErr) || !strings.Contains(err.Error(), "start moonlight:") {
			t.Fatalf("unexpected error: %v", err)
		}
		var exitErr *MoonlightExitError
		if errors.As(err, &exitErr) {
			t.Fatalf("start failure must not be wrapped as *MoonlightExitError: %v", err)
		}
	})

	t.Run("WaitForExit true wait failure sets Cancelled from ctx", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithCancel(context.Background())
		waitErr := errors.New("signal: killed")
		rt := streamRuntime{
			findMoonlight: func() string { return "/mock/moonlight" },
			startAndWait: func(ctx context.Context, bin string, args ...string) (func() error, error) {
				return func() error {
					cancel()
					return waitErr
				}, nil
			},
		}
		err := rt.launchMoonlightWithContext(ctx, LaunchOptions{
			Host:        "100.64.0.42",
			WaitForExit: true,
		})
		var exitErr *MoonlightExitError
		if !errors.As(err, &exitErr) {
			t.Fatalf("expected *MoonlightExitError, got %T: %v", err, err)
		}
		if !exitErr.Cancelled {
			t.Fatal("expected Cancelled=true when context is cancelled")
		}
		if !errors.Is(err, waitErr) {
			t.Fatalf("expected wrapped waitErr, got %v", err)
		}
	})
}

func TestSummarizeDepFailureStreamRuntime(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		tool string
		raw  string
		err  error
		want string
	}{
		{
			name: "broken python awscli shim",
			tool: "aws",
			raw:  "Traceback (most recent call last):\nModuleNotFoundError: No module named 'awscli'\n",
			err:  errors.New("exit status 1"),
			want: "Broken Python awscli shim — reinstall AWS CLI v2",
		},
		{
			name: "picks last non-empty line",
			tool: "gcloud",
			raw:  "line one\n  fatal: corrupted SDK installation  \n\n",
			err:  errors.New("exit status 1"),
			want: "gcloud failed health check: fatal: corrupted SDK installation",
		},
		{
			name: "classifies deadline exceeded when output empty",
			tool: "ssh",
			raw:  "   \n\t\n",
			err:  errors.New("context deadline exceeded"),
			want: "ssh health check timed out — binary may be hung or awaiting interactive input",
		},
		{
			name: "falls back to error when output empty",
			tool: "ssh",
			raw:  "   \n\t\n",
			err:  errors.New("exit status 2"),
			want: "ssh failed health check: exit status 2",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := summarizeDepFailure(tc.tool, "", tc.raw, tc.err, nil)
			if got != tc.want {
				t.Fatalf("summarizeDepFailure(%q) = %q, want %q", tc.tool, got, tc.want)
			}
		})
	}
}

func TestStreamRuntimeProbeCLI(t *testing.T) {
	t.Parallel()

	t.Run("missing binary", func(t *testing.T) {
		t.Parallel()
		rt := streamRuntime{
			resolveTool: func(name string) string { return "" },
			combinedOutput: func(ctx context.Context, bin string, args ...string) ([]byte, error) {
				t.Fatal("combinedOutput should not be called for missing binary")
				return nil, nil
			},
		}
		got := rt.probeCLI(context.Background(), "aws", []string{"--version"}, "AWS EC2")
		if got.Installed || got.Broken || got.Path != "" || got.Name != "aws" || got.Required != "AWS EC2" {
			t.Fatalf("unexpected DepStatus: %+v", got)
		}
	})

	t.Run("installed without version args skips probe", func(t *testing.T) {
		t.Parallel()
		rt := streamRuntime{
			resolveTool: func(name string) string { return "/usr/bin/custom" },
			combinedOutput: func(ctx context.Context, bin string, args ...string) ([]byte, error) {
				t.Fatal("combinedOutput should not be called when versionArgs is empty")
				return nil, nil
			},
		}
		got := rt.probeCLI(context.Background(), "custom", nil, "Custom tool")
		if !got.Installed || got.Broken || got.Path != "/usr/bin/custom" {
			t.Fatalf("unexpected DepStatus: %+v", got)
		}
	})

	t.Run("healthy binary passes version check", func(t *testing.T) {
		t.Parallel()
		var gotArgs []string
		var hasDeadline bool
		rt := streamRuntime{
			resolveTool: func(name string) string { return "/usr/bin/tailscale" },
			combinedOutput: func(ctx context.Context, bin string, args ...string) ([]byte, error) {
				_, hasDeadline = ctx.Deadline()
				gotArgs = slices.Clone(args)
				return []byte("1.80.0\n"), nil
			},
		}
		got := rt.probeCLI(context.Background(), "tailscale", []string{"--version"}, "Tunnel")
		if !got.Installed || got.Broken || got.Error != "" || got.Path != "/usr/bin/tailscale" {
			t.Fatalf("unexpected DepStatus: %+v", got)
		}
		if !hasDeadline {
			t.Fatal("expected probeCLI to apply timeout deadline to context")
		}
		if !slices.Equal(gotArgs, []string{"--version"}) {
			t.Fatalf("args = %v, want [--version]", gotArgs)
		}
	})

	t.Run("broken binary reports summarized error", func(t *testing.T) {
		t.Parallel()
		rt := streamRuntime{
			resolveTool: func(name string) string { return `C:\Python\Scripts\aws.exe` },
			combinedOutput: func(ctx context.Context, bin string, args ...string) ([]byte, error) {
				return []byte("ModuleNotFoundError: No module named 'awscli'\n"), errors.New("exit status 1")
			},
		}
		got := rt.probeCLI(context.Background(), "aws", []string{"--version"}, "AWS")
		if !got.Installed || !got.Broken {
			t.Fatalf("expected Installed=true Broken=true, got %+v", got)
		}
		if !strings.Contains(got.Error, "Broken Python awscli shim") {
			t.Fatalf("unexpected Error: %q", got.Error)
		}
	})
}

func TestStreamRuntimeCheckDepsConcurrent(t *testing.T) {
	t.Parallel()

	rt := streamRuntime{
		resolveTool: func(name string) string {
			switch name {
			case "moonlight":
				return "/opt/moonlight/Moonlight"
			case "tailscale":
				return "/usr/bin/tailscale"
			case "gcloud":
				return ""
			case "aws":
				return "/usr/bin/aws"
			case "ssh":
				return "/usr/bin/ssh"
			default:
				return ""
			}
		},
		combinedOutput: func(ctx context.Context, bin string, args ...string) ([]byte, error) {
			switch bin {
			case "/opt/moonlight/Moonlight":
				return nil, nil
			case "/usr/bin/tailscale":
				if len(args) > 0 && args[0] == "status" {
					return []byte(`{"BackendState":"Running"}`), nil
				}
				return []byte("1.80.0"), nil
			case "/usr/bin/aws":
				return []byte("ModuleNotFoundError: No module named 'awscli'"), errors.New("exit status 1")
			case "/usr/bin/ssh":
				return []byte("OpenSSH_9.9"), nil
			default:
				return nil, errors.New("unexpected binary: " + bin)
			}
		},
	}

	// Pass nil context to verify nil-safety as well as concurrent probing.
	var nilCtx context.Context
	deps := rt.checkDeps(nilCtx)
	if len(deps) != 5 {
		t.Fatalf("len(deps) = %d, want 5", len(deps))
	}

	wantOrder := []string{"moonlight", "tailscale", "gcloud", "aws", "ssh"}
	for i, name := range wantOrder {
		if deps[i].Name != name {
			t.Errorf("deps[%d].Name = %q, want %q", i, deps[i].Name, name)
		}
	}
	if !deps[0].Installed || deps[0].Broken || deps[0].Path != "/opt/moonlight/Moonlight" {
		t.Errorf("unexpected moonlight status: %+v", deps[0])
	}
	if !deps[1].Installed || deps[1].Broken {
		t.Errorf("unexpected tailscale status: %+v", deps[1])
	}
	if deps[2].Installed || deps[2].Broken {
		t.Errorf("unexpected gcloud status: %+v", deps[2])
	}
	if !deps[3].Installed || !deps[3].Broken || !strings.Contains(deps[3].Error, "Broken Python awscli shim") {
		t.Errorf("unexpected aws status: %+v", deps[3])
	}
	if !deps[4].Installed || deps[4].Broken {
		t.Errorf("unexpected ssh status: %+v", deps[4])
	}
}
func TestCheckDepsTailscaleLoginState(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell mock used in Linux/macOS test environment")
	}

	cases := []struct {
		name          string
		statusScript  string
		wantInstalled bool
		wantBroken    bool
		wantErrSubstr string
	}{
		{
			name:          "running marks tailscale healthy",
			statusScript:  `echo '{"BackendState":"Running"}'`,
			wantInstalled: true,
			wantBroken:    false,
		},
		{
			name:          "NeedsLogin exit 0 marks tailscale broken with sign-in hint",
			statusScript:  `echo '{"BackendState":"NeedsLogin"}'`,
			wantInstalled: true,
			wantBroken:    true,
			wantErrSubstr: "sign in",
		},
		{
			name:          "NeedsLogin exit 1 still parses JSON and marks broken",
			statusScript:  `echo '{"BackendState":"NeedsLogin"}'; exit 1`,
			wantInstalled: true,
			wantBroken:    true,
			wantErrSubstr: "NeedsLogin",
		},
		{
			name:          "Stopped marks tailscale broken",
			statusScript:  `echo '{"BackendState":"Stopped"}'`,
			wantInstalled: true,
			wantBroken:    true,
			wantErrSubstr: "stopped",
		},
		{
			name:          "daemon unreachable marks tailscale broken",
			statusScript:  `echo 'failed to connect to local tailscaled' >&2; exit 1`,
			wantInstalled: true,
			wantBroken:    true,
			wantErrSubstr: "sign in",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			mockBin := filepath.Join(dir, "tailscale")
			script := "#!/bin/sh\nif [ \"$1\" = \"--version\" ]; then\n  echo \"1.78.0\"\n  exit 0\nfi\nif [ \"$1\" = \"status\" ] && [ \"$2\" = \"--json\" ]; then\n  " + tc.statusScript + "\n  exit $?\nfi\nexit 1\n"
			if err := os.WriteFile(mockBin, []byte(script), 0o755); err != nil {
				t.Fatalf("write mock tailscale: %v", err)
			}
			t.Setenv("PATH", dir)

			deps := CheckDeps(context.Background())
			var tsDep *DepStatus
			for i := range deps {
				if deps[i].Name == "tailscale" {
					tsDep = &deps[i]
					break
				}
			}
			if tsDep == nil {
				t.Fatal("tailscale entry missing from CheckDeps result")
			}
			if tsDep.Installed != tc.wantInstalled {
				t.Fatalf("Installed = %v, want %v (dep=%+v)", tsDep.Installed, tc.wantInstalled, *tsDep)
			}
			if tsDep.Broken != tc.wantBroken {
				t.Fatalf("Broken = %v, want %v (dep=%+v)", tsDep.Broken, tc.wantBroken, *tsDep)
			}
			if tc.wantErrSubstr != "" && !strings.Contains(strings.ToLower(tsDep.Error), strings.ToLower(tc.wantErrSubstr)) {
				t.Fatalf("Error = %q, want substring %q", tsDep.Error, tc.wantErrSubstr)
			}
		})
	}
}
