//go:build linux

package stream

import (
	"context"
	"os"
	"os/exec"
	"strings"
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

func detectPrimaryDisplayOS() (DisplayMode, bool) {
	isWayland := os.Getenv("WAYLAND_DISPLAY") != "" ||
		strings.EqualFold(strings.TrimSpace(os.Getenv("XDG_SESSION_TYPE")), "wayland")

	if isWayland {
		if out, ok := runDisplayProbe("wlr-randr", "--json"); ok {
			if mode, parsed := parseWlrRandrJSON(out); parsed {
				return mode, true
			}
		}
		if out, ok := runDisplayProbe("wlr-randr"); ok {
			if mode, parsed := parseWlrRandrText(string(out)); parsed {
				return mode, true
			}
		}
		if out, ok := runDisplayProbe("kscreen-doctor", "-j"); ok {
			if mode, parsed := parseKscreenDoctorJSON(out); parsed {
				return mode, true
			}
		}
		if out, ok := runDisplayProbe("hyprctl", "monitors", "-j"); ok {
			if mode, parsed := parseHyprctlMonitorsJSON(out); parsed {
				return mode, true
			}
		}
		if out, ok := runDisplayProbe("swaymsg", "-t", "get_outputs"); ok {
			if mode, parsed := parseSwayOutputsJSON(out); parsed {
				return mode, true
			}
		}
	}

	if out, ok := runDisplayProbe("xrandr", "--current"); ok {
		return parseXrandrOutput(string(out))
	}
	return DisplayMode{}, false
}
