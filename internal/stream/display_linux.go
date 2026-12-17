//go:build linux

package stream

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"
)

func runDisplayProbe(name string, args ...string) ([]byte, error) {
	if _, err := exec.LookPath(name); err != nil {
		return nil, fmt.Errorf("%s not found in PATH: %w", name, err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, name, args...).Output()
	if err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return nil, fmt.Errorf("%s timed out: %w", name, ctx.Err())
		}
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			if msg := strings.TrimSpace(string(exitErr.Stderr)); msg != "" {
				return nil, fmt.Errorf("%s failed: %s: %w", name, msg, err)
			}
		}
		return nil, fmt.Errorf("%s failed: %w", name, err)
	}
	return out, nil
}

func detectPrimaryDisplayOS() (DisplayMode, error) {
	isWayland := os.Getenv("WAYLAND_DISPLAY") != "" ||
		strings.EqualFold(strings.TrimSpace(os.Getenv("XDG_SESSION_TYPE")), "wayland")

	var lastErr error
	if isWayland {
		if out, err := runDisplayProbe("wlr-randr", "--json"); err == nil {
			if mode, parsed := parseWlrRandrJSON(out); parsed {
				return mode, nil
			}
		} else {
			lastErr = err
		}
		if out, err := runDisplayProbe("wlr-randr"); err == nil {
			if mode, parsed := parseWlrRandrText(string(out)); parsed {
				return mode, nil
			}
		} else if lastErr == nil {
			lastErr = err
		}
		if out, err := runDisplayProbe("kscreen-doctor", "-j"); err == nil {
			if mode, parsed := parseKscreenDoctorJSON(out); parsed {
				return mode, nil
			}
		}
		if out, err := runDisplayProbe("hyprctl", "monitors", "-j"); err == nil {
			if mode, parsed := parseHyprctlMonitorsJSON(out); parsed {
				return mode, nil
			}
		}
		if out, err := runDisplayProbe("swaymsg", "-t", "get_outputs"); err == nil {
			if mode, parsed := parseSwayOutputsJSON(out); parsed {
				return mode, nil
			}
		}
	}

	out, err := runDisplayProbe("xrandr", "--current")
	if err != nil {
		if lastErr != nil {
			return DisplayMode{}, fmt.Errorf("wayland display probe failed (%v) and %w", lastErr, err)
		}
		return DisplayMode{}, err
	}
	return parseXrandrOutput(string(out))
}
