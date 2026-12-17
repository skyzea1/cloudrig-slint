//go:build !windows && !darwin && !linux

package stream

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"time"
)

func detectPrimaryDisplayOS() (DisplayMode, error) {
	if _, err := exec.LookPath("xrandr"); err != nil {
		return DisplayMode{}, fmt.Errorf("xrandr not found in PATH: %w", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "xrandr", "--current").Output()
	if err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return DisplayMode{}, fmt.Errorf("xrandr --current timed out: %w", ctx.Err())
		}
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			if msg := strings.TrimSpace(string(exitErr.Stderr)); msg != "" {
				return DisplayMode{}, fmt.Errorf("xrandr --current failed: %s: %w", msg, err)
			}
		}
		return DisplayMode{}, fmt.Errorf("xrandr --current failed: %w", err)
	}
	return parseXrandrOutput(string(out))
}
