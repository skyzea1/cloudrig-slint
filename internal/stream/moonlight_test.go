package stream

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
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
		name           string
		res            string
		fps            int
		wantResFlag    bool
		wantResVal     string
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
