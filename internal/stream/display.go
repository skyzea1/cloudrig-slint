package stream

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"regexp"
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
// primary local monitor. Returns an error if detection is unavailable or fails.
func DetectPrimaryDisplay() (DisplayMode, error) {
	return detectPrimaryDisplayOS()
}

var (
	reDimensions = regexp.MustCompile(`(\d{3,4})\s*[xX×]\s*(\d{3,4})`)
	reAtHz       = regexp.MustCompile(`@\s*([0-9]+(?:\.[0-9]+)?)\s*[Hh][Zz]`)
	rePlainHz    = regexp.MustCompile(`([0-9]+(?:\.[0-9]+)?)\s*[Hh][Zz]`)
)

func normalizeRefreshHz(hz float64) int {
	rounded := int(math.Round(hz))
	if rounded < config.MinGameFPS || rounded > config.MaxGameFPS {
		return 0
	}
	return rounded
}

func validateDisplayMode(w, h, hz int) (DisplayMode, bool) {
	pw, ph, ok := config.ParseResolution(fmt.Sprintf("%dx%d", w, h))
	if !ok {
		return DisplayMode{}, false
	}
	if hz < config.MinGameFPS || hz > config.MaxGameFPS {
		hz = 0
	}
	return DisplayMode{Width: pw, Height: ph, RefreshHz: hz}, true
}

func parseDimensionsFromText(s string) (int, int, bool) {
	m := reDimensions.FindStringSubmatch(s)
	if len(m) != 3 {
		return 0, 0, false
	}
	return config.ParseResolution(m[1] + "x" + m[2])
}

func parseRefreshHzFromText(s string) int {
	if m := reAtHz.FindStringSubmatch(s); len(m) == 2 {
		if f, err := strconv.ParseFloat(m[1], 64); err == nil {
			return normalizeRefreshHz(f)
		}
	}
	if m := rePlainHz.FindStringSubmatch(s); len(m) == 2 {
		if f, err := strconv.ParseFloat(m[1], 64); err == nil {
			return normalizeRefreshHz(f)
		}
	}
	return 0
}

// parseMacOSDisplaysJSON parses output from `system_profiler SPDisplaysDataType -json`,
// preferring the display marked spdisplays_main=spdisplays_yes.
func parseMacOSDisplaysJSON(data []byte) (DisplayMode, bool) {
	var payload struct {
		Items []struct {
			Displays []struct {
				Main       string `json:"spdisplays_main"`
				Pixels     string `json:"_spdisplays_pixels"`
				Resolution string `json:"spdisplays_resolution"`
				ResScaled  string `json:"_spdisplays_resolution"`
			} `json:"spdisplays_ndrvs"`
		} `json:"SPDisplaysDataType"`
	}
	if err := json.Unmarshal(data, &payload); err != nil {
		return DisplayMode{}, false
	}

	var primaryMode DisplayMode
	var fallbackMode DisplayMode
	hasPrimary := false
	hasFallback := false

	for _, gpu := range payload.Items {
		for _, d := range gpu.Displays {
			var w, h int
			var ok bool
			for _, candidate := range []string{d.Pixels, d.Resolution, d.ResScaled} {
				if w, h, ok = parseDimensionsFromText(candidate); ok {
					break
				}
			}
			if !ok {
				continue
			}

			hz := 0
			for _, candidate := range []string{d.Resolution, d.ResScaled, d.Pixels} {
				if hz = parseRefreshHzFromText(candidate); hz > 0 {
					break
				}
			}

			mode := DisplayMode{Width: w, Height: h, RefreshHz: hz}
			if strings.EqualFold(strings.TrimSpace(d.Main), "spdisplays_yes") && !hasPrimary {
				primaryMode = mode
				hasPrimary = true
			} else if !hasFallback {
				fallbackMode = mode
				hasFallback = true
			}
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

// parseHyprctlMonitorsJSON parses output from `hyprctl monitors -j`,
// preferring the focused enabled monitor.
func parseHyprctlMonitorsJSON(data []byte) (DisplayMode, bool) {
	var monitors []struct {
		Width       int     `json:"width"`
		Height      int     `json:"height"`
		RefreshRate float64 `json:"refreshRate"`
		Focused     bool    `json:"focused"`
		Disabled    bool    `json:"disabled"`
	}
	if err := json.Unmarshal(data, &monitors); err != nil {
		return DisplayMode{}, false
	}

	var focusedMode DisplayMode
	var fallbackMode DisplayMode
	hasFocused := false
	hasFallback := false

	for _, m := range monitors {
		if m.Disabled {
			continue
		}
		mode, ok := validateDisplayMode(m.Width, m.Height, normalizeRefreshHz(m.RefreshRate))
		if !ok {
			continue
		}
		if m.Focused && !hasFocused {
			focusedMode = mode
			hasFocused = true
		} else if !hasFallback {
			fallbackMode = mode
			hasFallback = true
		}
	}
	if hasFocused {
		return focusedMode, true
	}
	if hasFallback {
		return fallbackMode, true
	}
	return DisplayMode{}, false
}

// parseSwayOutputsJSON parses output from `swaymsg -t get_outputs`,
// preferring the focused active output.
func parseSwayOutputsJSON(data []byte) (DisplayMode, bool) {
	var outputs []struct {
		Active      bool `json:"active"`
		Focused     bool `json:"focused"`
		CurrentMode struct {
			Width   int `json:"width"`
			Height  int `json:"height"`
			Refresh int `json:"refresh"`
		} `json:"current_mode"`
	}
	if err := json.Unmarshal(data, &outputs); err != nil {
		return DisplayMode{}, false
	}

	var focusedMode DisplayMode
	var fallbackMode DisplayMode
	hasFocused := false
	hasFallback := false

	for _, o := range outputs {
		if !o.Active {
			continue
		}
		hzFloat := float64(o.CurrentMode.Refresh)
		if hzFloat >= 1000 {
			hzFloat /= 1000.0
		}
		mode, ok := validateDisplayMode(o.CurrentMode.Width, o.CurrentMode.Height, normalizeRefreshHz(hzFloat))
		if !ok {
			continue
		}
		if o.Focused && !hasFocused {
			focusedMode = mode
			hasFocused = true
		} else if !hasFallback {
			fallbackMode = mode
			hasFallback = true
		}
	}
	if hasFocused {
		return focusedMode, true
	}
	if hasFallback {
		return fallbackMode, true
	}
	return DisplayMode{}, false
}

// parseKscreenDoctorJSON parses output from `kscreen-doctor -j`,
// preferring the enabled primary (or priority=1) output.
func parseKscreenDoctorJSON(data []byte) (DisplayMode, bool) {
	var payload struct {
		Outputs []struct {
			Enabled       bool   `json:"enabled"`
			Primary       bool   `json:"primary"`
			Priority      int    `json:"priority"`
			CurrentModeID string `json:"currentModeId"`
			Modes         []struct {
				ID          string  `json:"id"`
				RefreshRate float64 `json:"refreshRate"`
				Size        struct {
					Width  int `json:"width"`
					Height int `json:"height"`
				} `json:"size"`
			} `json:"modes"`
		} `json:"outputs"`
	}
	if err := json.Unmarshal(data, &payload); err != nil {
		return DisplayMode{}, false
	}

	var primaryMode DisplayMode
	var fallbackMode DisplayMode
	hasPrimary := false
	hasFallback := false

	for _, o := range payload.Outputs {
		if !o.Enabled || o.CurrentModeID == "" {
			continue
		}
		for _, m := range o.Modes {
			if m.ID != o.CurrentModeID {
				continue
			}
			mode, ok := validateDisplayMode(m.Size.Width, m.Size.Height, normalizeRefreshHz(m.RefreshRate))
			if !ok {
				break
			}
			if (o.Primary || o.Priority == 1) && !hasPrimary {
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

// parseWlrRandrJSON parses output from `wlr-randr --json`.
func parseWlrRandrJSON(data []byte) (DisplayMode, bool) {
	var outputs []struct {
		Enabled bool `json:"enabled"`
		Modes   []struct {
			Width   int     `json:"width"`
			Height  int     `json:"height"`
			Refresh float64 `json:"refresh"`
			Current bool    `json:"current"`
		} `json:"modes"`
	}
	if err := json.Unmarshal(data, &outputs); err != nil {
		return DisplayMode{}, false
	}

	for _, o := range outputs {
		if !o.Enabled {
			continue
		}
		for _, m := range o.Modes {
			if !m.Current {
				continue
			}
			if mode, ok := validateDisplayMode(m.Width, m.Height, normalizeRefreshHz(m.Refresh)); ok {
				return mode, true
			}
		}
	}
	return DisplayMode{}, false
}

// parseWlrRandrText parses plain-text output from `wlr-randr`.
func parseWlrRandrText(out string) (DisplayMode, bool) {
	enabled := true
	for _, rawLine := range strings.Split(out, "\n") {
		if rawLine == "" {
			continue
		}
		if rawLine[0] != ' ' && rawLine[0] != '\t' {
			enabled = true
			continue
		}
		trimmed := strings.TrimSpace(rawLine)
		if strings.HasPrefix(trimmed, "Enabled:") {
			enabled = !strings.EqualFold(strings.TrimSpace(strings.TrimPrefix(trimmed, "Enabled:")), "no")
			continue
		}
		if !enabled {
			continue
		}
		lower := strings.ToLower(trimmed)
		if !strings.Contains(lower, "current") {
			continue
		}
		w, h, ok := parseDimensionsFromText(trimmed)
		if !ok {
			continue
		}
		hz := parseRefreshHzFromText(trimmed)
		return DisplayMode{Width: w, Height: h, RefreshHz: hz}, true
	}
	return DisplayMode{}, false
}

// parseXrandrOutput extracts the active mode (marked with '*') from xrandr --current output,
// preferring the output marked "primary" when multiple displays are connected.
func parseXrandrOutput(out string) (DisplayMode, error) {
	if strings.TrimSpace(out) == "" {
		return DisplayMode{}, errors.New("xrandr returned empty output")
	}

	var primaryMode DisplayMode
	var fallbackMode DisplayMode
	hasPrimary := false
	hasFallback := false

	sawConnected := false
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
				sawConnected = true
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
		return primaryMode, nil
	}
	if hasFallback {
		return fallbackMode, nil
	}
	if !sawConnected {
		return DisplayMode{}, errors.New("xrandr found no connected displays")
	}
	return DisplayMode{}, errors.New("xrandr found no active display mode")
}
