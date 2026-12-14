package stream

import (
	"math"
	"strconv"
	"strings"

	"github.com/skyzea1/cloudrig-slint/internal/config"
)

// DisplayMode describes a local monitor's active resolution and refresh rate.
type DisplayMode struct {
	Width     int
	Height    int
	RefreshHz int
}

// DetectPrimaryDisplay queries the active resolution and refresh rate of the
// primary local monitor. Returns ok=false if detection is unavailable.
func DetectPrimaryDisplay() (DisplayMode, bool) {
	return detectPrimaryDisplayOS()
}

// parseXrandrOutput extracts the active mode (marked with '*') from xrandr --current output,
// preferring the output marked "primary" when multiple displays are connected.
func parseXrandrOutput(out string) (DisplayMode, bool) {
	var primaryMode DisplayMode
	var fallbackMode DisplayMode
	hasPrimary := false
	hasFallback := false

	inConnected := false
	isPrimaryOutput := false

	for _, rawLine := range strings.Split(out, "\n") {
		if rawLine == "" {
			continue
		}
		// Output header lines start at column 0 (no leading whitespace).
		if rawLine[0] != ' ' && rawLine[0] != '\t' {
			fields := strings.Fields(rawLine)
			if len(fields) >= 2 && fields[1] == "connected" {
				inConnected = true
				isPrimaryOutput = len(fields) >= 3 && fields[2] == "primary"
			} else {
				inConnected = false
				isPrimaryOutput = false
			}
			continue
		}
		if !inConnected {
			continue
		}
		fields := strings.Fields(rawLine)
		if len(fields) < 2 {
			continue
		}
		w, h, ok := config.ParseResolution(fields[0])
		if !ok {
			continue
		}
		// Find the active refresh rate token marked with '*'.
		for _, tok := range fields[1:] {
			if !strings.Contains(tok, "*") {
				continue
			}
			cleaned := strings.TrimRight(tok, "*+")
			hzFloat, err := strconv.ParseFloat(cleaned, 64)
			if err != nil {
				continue
			}
			hz := int(math.Round(hzFloat))
			if hz < config.MinGameFPS || hz > config.MaxGameFPS {
				hz = 0
			}
			mode := DisplayMode{Width: w, Height: h, RefreshHz: hz}
			if isPrimaryOutput && !hasPrimary {
				primaryMode = mode
				hasPrimary = true
			} else if !hasFallback {
				fallbackMode = mode
				hasFallback = true
			}
			break
		}
	}

	if hasPrimary {
		return primaryMode, true
	}
	if hasFallback {
		return fallbackMode, true
	}
	return DisplayMode{}, false
}
