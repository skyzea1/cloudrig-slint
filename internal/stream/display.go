package stream

import (
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"

	"github.com/skyzea1/cloudrig-slint/internal/config"
)

var (
	reDisplayDims = regexp.MustCompile(`(\d+)\s*[xX]\s*(\d+)`)
	reDisplayHz   = regexp.MustCompile(`@\s*(\d+(?:\.\d+)?)\s*[Hh][Zz]`)
	reWlrMode     = regexp.MustCompile(`(\d+)x(\d+)\s+px,\s*(\d+(?:\.\d+)?)\s*Hz`)
	reKscreenMode = regexp.MustCompile(`(\d+)x(\d+)@(\d+(?:\.\d+)?)\*`)
	reANSI        = regexp.MustCompile(`\x1b\[[0-9;]*[a-zA-Z]`)
)

func clampRefreshHz(hz float64) int {
	n := int(math.Round(hz))
	if n < config.MinGameFPS || n > config.MaxGameFPS {
		return 0
	}
	return n
}

func extractDims(s string) (int, int, bool) {
	m := reDisplayDims.FindStringSubmatch(s)
	if len(m) != 3 {
		return 0, 0, false
	}
	return config.ParseResolution(fmt.Sprintf("%sx%s", m[1], m[2]))
}

func extractHz(s string) int {
	m := reDisplayHz.FindStringSubmatch(s)
	if len(m) != 2 {
		return 0
	}
	v, err := strconv.ParseFloat(m[1], 64)
	if err != nil {
		return 0
	}
	return clampRefreshHz(v)
}

// parseMacOSDisplayJSON extracts the primary display mode from
// `system_profiler SPDisplaysDataType -json` output.
func parseMacOSDisplayJSON(data []byte) (DisplayMode, bool) {
	var payload struct {
		Displays []struct {
			Monitors []struct {
				Main          string `json:"spdisplays_main"`
				Pixels        string `json:"_spdisplays_pixels"`
				Resolution    string `json:"spdisplays_resolution"`
				UnderscoreRes string `json:"_spdisplays_resolution"`
			} `json:"spdisplays_ndrvs"`
		} `json:"SPDisplaysDataType"`
	}
	if err := json.Unmarshal(data, &payload); err != nil {
		return DisplayMode{}, false
	}

	var fallback DisplayMode
	hasFallback := false
	for _, gpu := range payload.Displays {
		for _, mon := range gpu.Monitors {
			w, h, ok := extractDims(mon.Pixels)
			if !ok {
				w, h, ok = extractDims(mon.Resolution)
			}
			if !ok {
				w, h, ok = extractDims(mon.UnderscoreRes)
			}
			if !ok {
				continue
			}
			hz := extractHz(mon.UnderscoreRes)
			if hz == 0 {
				hz = extractHz(mon.Resolution)
			}
			mode := DisplayMode{Width: w, Height: h, RefreshHz: hz}
			if strings.EqualFold(strings.TrimSpace(mon.Main), "spdisplays_yes") {
				return mode, true
			}
			if !hasFallback {
				fallback = mode
				hasFallback = true
			}
		}
	}
	return fallback, hasFallback
}

// parseWlrRandrOutput extracts the active display mode from `wlr-randr` output.
func parseWlrRandrOutput(out string) (DisplayMode, bool) {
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
			enabled = strings.Contains(strings.ToLower(trimmed), "yes")
			continue
		}
		if !enabled || !strings.Contains(trimmed, "current") {
			continue
		}
		m := reWlrMode.FindStringSubmatch(trimmed)
		if len(m) != 4 {
			continue
		}
		w, h, ok := config.ParseResolution(fmt.Sprintf("%sx%s", m[1], m[2]))
		if !ok {
			continue
		}
		hzFloat, err := strconv.ParseFloat(m[3], 64)
		hz := 0
		if err == nil {
			hz = clampRefreshHz(hzFloat)
		}
		return DisplayMode{Width: w, Height: h, RefreshHz: hz}, true
	}
	return DisplayMode{}, false
}

// parseHyprctlMonitorsJSON extracts the focused (or first active) monitor mode
// from `hyprctl monitors -j` JSON output.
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
	var fallback DisplayMode
	hasFallback := false
	for _, mon := range monitors {
		if mon.Disabled {
			continue
		}
		w, h, ok := config.ParseResolution(fmt.Sprintf("%dx%d", mon.Width, mon.Height))
		if !ok {
			continue
		}
		mode := DisplayMode{Width: w, Height: h, RefreshHz: clampRefreshHz(mon.RefreshRate)}
		if mon.Focused {
			return mode, true
		}
		if !hasFallback {
			fallback = mode
			hasFallback = true
		}
	}
	return fallback, hasFallback
}

// parseSwaymsgOutputsJSON extracts the focused (or first active) output mode
// from `swaymsg -t get_outputs` JSON output (refresh is in millihertz).
func parseSwaymsgOutputsJSON(data []byte) (DisplayMode, bool) {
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
	var fallback DisplayMode
	hasFallback := false
	for _, out := range outputs {
		if !out.Active {
			continue
		}
		w, h, ok := config.ParseResolution(fmt.Sprintf("%dx%d", out.CurrentMode.Width, out.CurrentMode.Height))
		if !ok {
			continue
		}
		mode := DisplayMode{
			Width:     w,
			Height:    h,
			RefreshHz: clampRefreshHz(float64(out.CurrentMode.Refresh) / 1000.0),
		}
		if out.Focused {
			return mode, true
		}
		if !hasFallback {
			fallback = mode
			hasFallback = true
		}
	}
	return fallback, hasFallback
}

// parseKscreenDoctorOutput extracts the active mode (marked with '*') from
// `kscreen-doctor -o` output, preferring priority 1 when present.
func parseKscreenDoctorOutput(out string) (DisplayMode, bool) {
	clean := reANSI.ReplaceAllString(out, "")
	var fallback DisplayMode
	hasFallback := false
	enabled := false
	isPrimary := false

	for _, rawLine := range strings.Split(clean, "\n") {
		trimmed := strings.TrimSpace(rawLine)
		if trimmed == "" {
			continue
		}
		if strings.HasPrefix(trimmed, "Output:") {
			enabled = true
			isPrimary = false
			continue
		}
		lower := strings.ToLower(trimmed)
		if lower == "disabled" {
			enabled = false
			continue
		}
		if lower == "enabled" {
			enabled = true
			continue
		}
		if strings.HasPrefix(lower, "priority 1") {
			isPrimary = true
			continue
		}
		if !enabled {
			continue
		}
		if m := reKscreenMode.FindStringSubmatch(trimmed); len(m) == 4 {
			w, h, ok := config.ParseResolution(fmt.Sprintf("%sx%s", m[1], m[2]))
			if !ok {
				continue
			}
			hzFloat, err := strconv.ParseFloat(m[3], 64)
			hz := 0
			if err == nil {
				hz = clampRefreshHz(hzFloat)
			}
			mode := DisplayMode{Width: w, Height: h, RefreshHz: hz}
			if isPrimary {
				return mode, true
			}
			if !hasFallback {
				fallback = mode
				hasFallback = true
			}
		}
	}
	return fallback, hasFallback
}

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
