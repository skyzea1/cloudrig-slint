package main

import (
	"testing"

	"github.com/skyzea1/cloudrig-slint/internal/config"
	"github.com/skyzea1/cloudrig-slint/internal/stream"
)

func TestResolveLaunchDisplay(t *testing.T) {
	t.Run("auto uses detected monitor resolution and refresh rate", func(t *testing.T) {
		env := &config.Env{Values: map[string]string{
			"GAME_RES": "auto",
			"GAME_FPS": "60",
		}}
		res, fps := resolveLaunchDisplay(env, func() (stream.DisplayMode, bool) {
			return stream.DisplayMode{Width: 3440, Height: 1440, RefreshHz: 144}, true
		})
		if res != "3440x1440" || fps != 144 {
			t.Fatalf("got %s@%d, want 3440x1440@144", res, fps)
		}
	})

	t.Run("auto falls back cleanly when detection fails", func(t *testing.T) {
		env := &config.Env{Values: map[string]string{
			"GAME_RES": "auto",
			"GAME_FPS": "120",
		}}
		res, fps := resolveLaunchDisplay(env, func() (stream.DisplayMode, bool) {
			return stream.DisplayMode{}, false
		})
		if res != "1920x1080" || fps != 120 {
			t.Fatalf("got %s@%d, want 1920x1080@120", res, fps)
		}
	})

	t.Run("explicit custom resolution keeps configured FPS", func(t *testing.T) {
		env := &config.Env{Values: map[string]string{
			"GAME_RES": "1920x1200",
			"GAME_FPS": "90",
		}}
		called := false
		res, fps := resolveLaunchDisplay(env, func() (stream.DisplayMode, bool) {
			called = true
			return stream.DisplayMode{Width: 3840, Height: 2160, RefreshHz: 60}, true
		})
		if called {
			t.Fatalf("expected detect not to be called for explicit GAME_RES")
		}
		if res != "1920x1200" || fps != 90 {
			t.Fatalf("got %s@%d, want 1920x1200@90", res, fps)
		}
	})
}
