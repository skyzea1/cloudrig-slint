//go:build !windows && !darwin && !linux

package stream

import (
	"context"
	"os/exec"
	"time"
)

func detectPrimaryDisplayOS() (DisplayMode, bool) {
	if _, err := exec.LookPath("xrandr"); err != nil {
		return DisplayMode{}, false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "xrandr", "--current").Output()
	if err != nil {
		return DisplayMode{}, false
	}
	return parseXrandrOutput(string(out))
}
