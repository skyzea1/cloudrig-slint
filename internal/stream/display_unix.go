//go:build !windows && !darwin

package stream

import (
	"context"
	"os"
	"os/exec"
	"time"
)

func runDisplayProbe(name string, args ...string) ([]byte, bool) {
	if _, err := exec.LookPath(name); err != nil {
		return nil, false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, name, args...).Output()
	if err != nil {
		return nil, false
	}
	return out, true
}

func detectWaylandDisplay() (DisplayMode, bool) {
	if out, ok := runDisplayProbe("wlr-randr"); ok {
		if mode, parsed := parseWlrRandrOutput(string(out)); parsed {
			return mode, true
		}
	}
	if out, ok := runDisplayProbe("hyprctl", "monitors", "-j"); ok {
		if mode, parsed := parseHyprctlMonitorsJSON(out); parsed {
			return mode, true
		}
	}
	if out, ok := runDisplayProbe("swaymsg", "-t", "get_outputs"); ok {
		if mode, parsed := parseSwaymsgOutputsJSON(out); parsed {
			return mode, true
		}
	}
	if out, ok := runDisplayProbe("kscreen-doctor", "-o"); ok {
		if mode, parsed := parseKscreenDoctorOutput(string(out)); parsed {
			return mode, true
		}
	}
	return DisplayMode{}, false
}

func detectXrandrDisplay() (DisplayMode, bool) {
	out, ok := runDisplayProbe("xrandr", "--current")
	if !ok {
		return DisplayMode{}, false
	}
	return parseXrandrOutput(string(out))
}

func detectPrimaryDisplayOS() (DisplayMode, bool) {
	if os.Getenv("WAYLAND_DISPLAY") != "" {
		if mode, ok := detectWaylandDisplay(); ok {
			return mode, true
		}
		return detectXrandrDisplay()
	}
	if mode, ok := detectXrandrDisplay(); ok {
		return mode, true
	}
	return detectWaylandDisplay()
}
