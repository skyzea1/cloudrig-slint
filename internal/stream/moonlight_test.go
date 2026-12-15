package stream

import (
	"context"
	"errors"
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
	mode, ok := parseXrandrOutput(sample)
	if !ok {
		t.Fatalf("expected primary display detected")
	}
	if mode.Width != 3440 || mode.Height != 1440 || mode.RefreshHz != 144 {
		t.Fatalf("got %+v, want 3440x1440@144", mode)
	}

	// Falls back to first connected display when none is marked primary.
	noPrimary := `Screen 0: minimum 320 x 200, current 1920 x 1200, maximum 16384 x 16384
eDP-1 connected 1920x1200+0+0
   1920x1200     59.95*+
`
	mode, ok = parseXrandrOutput(noPrimary)
	if !ok {
		t.Fatalf("expected fallback connected display detected")
	}
	if mode.Width != 1920 || mode.Height != 1200 || mode.RefreshHz != 60 {
		t.Fatalf("got %+v, want 1920x1200@60", mode)
	}
}

const (
	moonlightHelperModeEnv  = "CLOUDRIG_MOONLIGHT_TEST_HELPER"
	moonlightHelperReadyEnv = "CLOUDRIG_MOONLIGHT_TEST_READY_FILE"
)

func TestMain(m *testing.M) {
	switch os.Getenv(moonlightHelperModeEnv) {
	case "exit0":
		os.Exit(0)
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
