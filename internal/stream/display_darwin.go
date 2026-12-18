//go:build darwin

package stream

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"time"
)

func detectPrimaryDisplayOS() (DisplayMode, error) {
	if _, err := exec.LookPath("system_profiler"); err != nil {
		return DisplayMode{}, fmt.Errorf("system_profiler not found in PATH: %w", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "system_profiler", "SPDisplaysDataType", "-json").Output()
	if err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return DisplayMode{}, fmt.Errorf("system_profiler timed out: %w", ctx.Err())
		}
		return DisplayMode{}, fmt.Errorf("system_profiler failed: %w", err)
	}
	mode, ok := parseMacOSDisplaysJSON(out)
	if !ok {
		return DisplayMode{}, errors.New("system_profiler returned no supported primary display mode")
	}
	return mode, nil
}
