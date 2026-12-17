package stream

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestParseXrandrOutputErrorsAndEdgeCases(t *testing.T) {
	t.Run("empty output returns error", func(t *testing.T) {
		_, err := parseXrandrOutput("   \n\t\n")
		if err == nil {
			t.Fatal("expected error for empty xrandr output")
		}
		if !strings.Contains(err.Error(), "empty output") {
			t.Fatalf("unexpected error: %v", err)
		}
	})

	t.Run("no connected displays returns error", func(t *testing.T) {
		out := `Screen 0: minimum 320 x 200, current 1920 x 1080, maximum 16384 x 16384
HDMI-1 disconnected (normal left inverted right x axis y axis)
DP-1 disconnected (normal left inverted right x axis y axis)
`
		_, err := parseXrandrOutput(out)
		if err == nil {
			t.Fatal("expected error when no displays are connected")
		}
		if !strings.Contains(err.Error(), "no connected displays") {
			t.Fatalf("unexpected error: %v", err)
		}
	})

	t.Run("connected display without active asterisk mode returns error", func(t *testing.T) {
		out := `Screen 0: minimum 320 x 200, current 1920 x 1080, maximum 16384 x 16384
DP-1 connected primary 2560x1440+0+0
   2560x1440    144.00+  60.00
   1920x1080     60.00
`
		_, err := parseXrandrOutput(out)
		if err == nil {
			t.Fatal("expected error when no active mode is marked with '*'")
		}
		if !strings.Contains(err.Error(), "no active display mode") {
			t.Fatalf("unexpected error: %v", err)
		}
	})

	t.Run("connected display with out-of-bounds resolution returns error", func(t *testing.T) {
		out := `Screen 0: minimum 320 x 200, current 320 x 200, maximum 16384 x 16384
DP-1 connected primary 320x200+0+0
   320x200      60.00*+
`
		_, err := parseXrandrOutput(out)
		if err == nil {
			t.Fatal("expected error when only out-of-bounds resolution is active")
		}
		if !strings.Contains(err.Error(), "no active display mode") {
			t.Fatalf("unexpected error: %v", err)
		}
	})

	t.Run("out-of-range refresh rate clears RefreshHz without error", func(t *testing.T) {
		out := `Screen 0: minimum 320 x 200, current 2560 x 1440, maximum 16384 x 16384
DP-1 connected primary 2560x1440+0+0
   2560x1440    500.00*+
`
		mode, err := parseXrandrOutput(out)
		if err != nil {
			t.Fatalf("expected valid resolution with zeroed refresh rate, got error: %v", err)
		}
		if mode.Width != 2560 || mode.Height != 1440 || mode.RefreshHz != 0 {
			t.Fatalf("got %+v, want 2560x1440@0", mode)
		}
	})
}

func TestDetectPrimaryDisplayUnixErrors(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("xrandr PATH shim test runs on unix")
	}

	t.Run("missing xrandr returns error", func(t *testing.T) {
		t.Setenv("PATH", t.TempDir())
		_, err := DetectPrimaryDisplay()
		if err == nil {
			t.Fatal("expected error when xrandr is missing from PATH")
		}
		if !strings.Contains(err.Error(), "xrandr not found") {
			t.Fatalf("unexpected error: %v", err)
		}
	})

	t.Run("xrandr stderr failure is preserved in error", func(t *testing.T) {
		dir := t.TempDir()
		fakeXrandr := filepath.Join(dir, "xrandr")
		script := "#!/bin/sh\necho \"Can't open display :0\" >&2\nexit 1\n"
		if err := os.WriteFile(fakeXrandr, []byte(script), 0o755); err != nil {
			t.Fatalf("write fake xrandr: %v", err)
		}
		t.Setenv("PATH", dir)

		_, err := DetectPrimaryDisplay()
		if err == nil {
			t.Fatal("expected error when xrandr fails")
		}
		if !strings.Contains(err.Error(), "Can't open display :0") {
			t.Fatalf("expected stderr in error, got: %v", err)
		}
	})

	t.Run("valid xrandr output succeeds", func(t *testing.T) {
		dir := t.TempDir()
		fakeXrandr := filepath.Join(dir, "xrandr")
		script := "#!/bin/sh\nprintf '%s\\n' \\\n  'Screen 0: minimum 320 x 200, current 2560 x 1440, maximum 16384 x 16384' \\\n  'DP-1 connected primary 2560x1440+0+0' \\\n  '   2560x1440    120.00*+'\n"
		if err := os.WriteFile(fakeXrandr, []byte(script), 0o755); err != nil {
			t.Fatalf("write fake xrandr: %v", err)
		}
		t.Setenv("PATH", dir)

		mode, err := DetectPrimaryDisplay()
		if err != nil {
			t.Fatalf("expected success, got error: %v", err)
		}
		if mode.Width != 2560 || mode.Height != 1440 || mode.RefreshHz != 120 {
			t.Fatalf("got %+v, want 2560x1440@120", mode)
		}
	})
}
