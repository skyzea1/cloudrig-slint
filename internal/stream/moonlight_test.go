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
