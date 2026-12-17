//go:build darwin

package stream

import (
	"context"
	"os/exec"
	"time"
)

func detectPrimaryDisplayOS() (DisplayMode, bool) {
	if _, err := exec.LookPath("system_profiler"); err != nil {
		return DisplayMode{}, false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "system_profiler", "SPDisplaysDataType", "-json").Output()
	if err != nil {
		return DisplayMode{}, false
	}
	return parseMacOSDisplaysJSON(out)
}
