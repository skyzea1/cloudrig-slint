package stream

import "testing"

func TestParseMacOSDisplaysJSON(t *testing.T) {
	sample := `{
		"SPDisplaysDataType": [
			{
				"_name": "Apple M3 Pro",
				"spdisplays_ndrvs": [
					{
						"_name": "External Monitor",
						"_spdisplays_pixels": "2560 x 1440",
						"spdisplays_resolution": "2560 x 1440 @ 60.00Hz"
					},
					{
						"_name": "Color LCD",
						"spdisplays_main": "spdisplays_yes",
						"_spdisplays_pixels": "3024 x 1964",
						"spdisplays_resolution": "3024 x 1964 Retina",
						"_spdisplays_resolution": "1512 x 982 @ 120.00Hz"
					}
				]
			}
		]
	}`

	mode, ok := parseMacOSDisplaysJSON([]byte(sample))
	if !ok {
		t.Fatalf("expected macOS primary display detected")
	}
	if mode.Width != 3024 || mode.Height != 1964 || mode.RefreshHz != 120 {
		t.Fatalf("got %+v, want 3024x1964@120", mode)
	}

	// Falls back to first valid display when none is marked spdisplays_main.
	noMain := `{
		"SPDisplaysDataType": [
			{
				"spdisplays_ndrvs": [
					{
						"_name": "Studio Display",
						"spdisplays_resolution": "5120 x 2880 @ 60.00Hz"
					}
				]
			}
		]
	}`
	mode, ok = parseMacOSDisplaysJSON([]byte(noMain))
	if !ok {
		t.Fatalf("expected fallback macOS display detected")
	}
	if mode.Width != 5120 || mode.Height != 2880 || mode.RefreshHz != 60 {
		t.Fatalf("got %+v, want 5120x2880@60", mode)
	}

	if _, ok := parseMacOSDisplaysJSON([]byte(`not-json`)); ok {
		t.Fatalf("expected invalid JSON to return ok=false")
	}
}

func TestParseWaylandDisplayParsers(t *testing.T) {
	t.Run("hyprctl monitors json prefers focused monitor", func(t *testing.T) {
		sample := `[
			{"name":"HDMI-A-1","width":1920,"height":1080,"refreshRate":60.0,"focused":false,"disabled":false},
			{"name":"DP-1","width":3440,"height":1440,"refreshRate":143.998,"focused":true,"disabled":false}
		]`
		mode, ok := parseHyprctlMonitorsJSON([]byte(sample))
		if !ok {
			t.Fatalf("expected hyprctl display detected")
		}
		if mode.Width != 3440 || mode.Height != 1440 || mode.RefreshHz != 144 {
			t.Fatalf("got %+v, want 3440x1440@144", mode)
		}
	})

	t.Run("swaymsg get_outputs converts mHz to Hz and prefers focused active output", func(t *testing.T) {
		sample := `[
			{"name":"HDMI-A-1","active":false,"focused":true,"current_mode":{"width":1920,"height":1080,"refresh":60000}},
			{"name":"DP-1","active":true,"focused":false,"current_mode":{"width":2560,"height":1440,"refresh":120000}},
			{"name":"DP-2","active":true,"focused":true,"current_mode":{"width":5120,"height":1440,"refresh":239998}}
		]`
		mode, ok := parseSwayOutputsJSON([]byte(sample))
		if !ok {
			t.Fatalf("expected sway display detected")
		}
		if mode.Width != 5120 || mode.Height != 1440 || mode.RefreshHz != 240 {
			t.Fatalf("got %+v, want 5120x1440@240", mode)
		}
	})

	t.Run("kscreen-doctor json prefers primary enabled output", func(t *testing.T) {
		sample := `{
			"outputs": [
				{
					"enabled": true,
					"primary": false,
					"priority": 2,
					"currentModeId": "1",
					"modes": [
						{"id": "1", "refreshRate": 60.0, "size": {"width": 1920, "height": 1080}}
					]
				},
				{
					"enabled": true,
					"primary": true,
					"priority": 1,
					"currentModeId": "2",
					"modes": [
						{"id": "1", "refreshRate": 60.0, "size": {"width": 2560, "height": 1440}},
						{"id": "2", "refreshRate": 165.002, "size": {"width": 2560, "height": 1440}}
					]
				}
			]
		}`
		mode, ok := parseKscreenDoctorJSON([]byte(sample))
		if !ok {
			t.Fatalf("expected kscreen-doctor display detected")
		}
		if mode.Width != 2560 || mode.Height != 1440 || mode.RefreshHz != 165 {
			t.Fatalf("got %+v, want 2560x1440@165", mode)
		}
	})

	t.Run("wlr-randr json", func(t *testing.T) {
		sample := `[
			{
				"name": "DP-1",
				"enabled": true,
				"modes": [
					{"width": 3840, "height": 2160, "refresh": 60.0, "current": false},
					{"width": 3840, "height": 2160, "refresh": 119.998, "current": true}
				]
			}
		]`
		mode, ok := parseWlrRandrJSON([]byte(sample))
		if !ok {
			t.Fatalf("expected wlr-randr json display detected")
		}
		if mode.Width != 3840 || mode.Height != 2160 || mode.RefreshHz != 120 {
			t.Fatalf("got %+v, want 3840x2160@120", mode)
		}
	})

	t.Run("wlr-randr text skips disabled outputs", func(t *testing.T) {
		sample := `HDMI-A-1 "Disabled"
  Enabled: no
  Modes:
    1920x1080 px, 60.000000 Hz (current)
DP-2 "Ultrawide"
  Enabled: yes
  Modes:
    3440x1440 px, 143.998001 Hz (preferred, current)
    2560x1440 px, 60.000000 Hz
`
		mode, ok := parseWlrRandrText(sample)
		if !ok {
			t.Fatalf("expected wlr-randr text display detected")
		}
		if mode.Width != 3440 || mode.Height != 1440 || mode.RefreshHz != 144 {
			t.Fatalf("got %+v, want 3440x1440@144", mode)
		}
	})
}
