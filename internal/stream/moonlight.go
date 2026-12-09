// Package stream handles local Windows tool detection (Moonlight, Tailscale,
// gcloud, aws, ssh) and launching Moonlight natively without WSL.
package stream

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
)

// DepStatus reports whether a local tool is installed and found.
type DepStatus struct {
	Name      string `json:"name"`
	Installed bool   `json:"installed"`
	Path      string `json:"path,omitempty"`
	Required  string `json:"required_for"`
}

// LaunchOptions configures how Moonlight Qt is launched.
type LaunchOptions struct {
	Host        string
	Resolution  string
	FPS         int
	BitrateKbps int
	DisplayMode string // fullscreen | borderless | windowed
	VideoCodec  string // auto | H.264 | HEVC | AV1
	PerfOverlay bool
	WaitForExit bool
}

// FindMoonlight locates the Moonlight executable on Windows, macOS, or Linux.
func FindMoonlight() string {
	for _, bin := range []string{"Moonlight", "moonlight", "moonlight-qt"} {
		if p, err := exec.LookPath(bin); err == nil {
			return p
		}
	}
	if runtime.GOOS == "windows" {
		candidates := []string{
			filepath.Join(os.Getenv("ProgramFiles"), "Moonlight Game Streaming", "Moonlight.exe"),
			filepath.Join(os.Getenv("ProgramFiles(x86)"), "Moonlight Game Streaming", "Moonlight.exe"),
			filepath.Join(os.Getenv("LocalAppData"), "Programs", "Moonlight Game Streaming", "Moonlight.exe"),
		}
		for _, c := range candidates {
			if _, err := os.Stat(c); err == nil {
				return c
			}
		}
	}
	return ""
}

// ResolveTailscaleIP asks the local Tailscale client for a peer's IPv4 address.
func ResolveTailscaleIP(ctx context.Context, hostname string) string {
	if hostname == "" {
		return ""
	}
	cmd := exec.CommandContext(ctx, "tailscale", "ip", "-4", hostname)
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// LaunchMoonlight starts Moonlight detached against the target host.
// Optional environment overrides GAME_DISPLAY_MODE, GAME_VIDEO_CODEC, and
// GAME_PERF_OVERLAY are applied automatically when set.
func LaunchMoonlight(host, res string, fps, bitrateKbps int) error {
	perfRaw := strings.ToLower(strings.TrimSpace(os.Getenv("GAME_PERF_OVERLAY")))
	return LaunchMoonlightWithOptions(LaunchOptions{
		Host:        host,
		Resolution:  res,
		FPS:         fps,
		BitrateKbps: bitrateKbps,
		DisplayMode: strings.TrimSpace(os.Getenv("GAME_DISPLAY_MODE")),
		VideoCodec:  strings.TrimSpace(os.Getenv("GAME_VIDEO_CODEC")),
		PerfOverlay: perfRaw == "1" || perfRaw == "true" || perfRaw == "yes",
	})
}

// LaunchMoonlightWithOptions starts Moonlight Qt with full display, codec,
// performance overlay, and system-key capture flags.
func LaunchMoonlightWithOptions(opts LaunchOptions) error {
	return LaunchMoonlightWithContext(context.Background(), opts)
}

// LaunchMoonlightWithContext starts Moonlight Qt and respects ctx cancellation
// when opts.WaitForExit is true.
func LaunchMoonlightWithContext(ctx context.Context, opts LaunchOptions) error {
	bin := FindMoonlight()
	if bin == "" {
		return fmt.Errorf("moonlight client not found; install it from https://moonlight-stream.org")
	}
	args := []string{}
	if opts.Host != "" {
		args = append(args, "stream", opts.Host, "Desktop")
		// Forward Alt+Tab and Windows key directly to the cloud gaming PC
		args = append(args, "--capture-system-keys", "always")
		if opts.FPS > 0 {
			args = append(args, "--fps", strconv.Itoa(opts.FPS))
		}
		if opts.BitrateKbps > 0 {
			args = append(args, "--bitrate", strconv.Itoa(opts.BitrateKbps))
		}
		if opts.Resolution != "" {
			switch opts.Resolution {
			case "1280x720":
				args = append(args, "--720")
			case "1920x1080":
				args = append(args, "--1080")
			case "2560x1440":
				args = append(args, "--1440")
			case "3840x2160":
				args = append(args, "--4k")
			}
		}
		switch strings.ToLower(opts.DisplayMode) {
		case "fullscreen", "borderless", "windowed":
			args = append(args, "--display-mode", strings.ToLower(opts.DisplayMode))
		}
		switch strings.ToUpper(opts.VideoCodec) {
		case "AUTO":
			args = append(args, "--video-codec", "auto")
		case "H.264", "H264":
			args = append(args, "--video-codec", "H.264")
		case "HEVC", "H.265", "H265":
			args = append(args, "--video-codec", "HEVC")
		case "AV1":
			args = append(args, "--video-codec", "AV1")
		}
		if opts.PerfOverlay {
			args = append(args, "--performance-overlay")
		}
	}
	if opts.WaitForExit {
		cmd := exec.CommandContext(ctx, bin, args...)
		return cmd.Run()
	}
	cmd := exec.Command(bin, args...)
	return cmd.Start()
}

// CheckDeps inspects local Windows/host tools needed for GCP, AWS, and streaming.
func CheckDeps(_ context.Context) []DepStatus {
	check := func(name, bin, req string) DepStatus {
		p, err := exec.LookPath(bin)
		return DepStatus{Name: name, Installed: err == nil, Path: p, Required: req}
	}
	moonPath := FindMoonlight()
	return []DepStatus{
		{Name: "moonlight", Installed: moonPath != "", Path: moonPath, Required: "Streaming games (all providers)"},
		check("tailscale", "tailscale", "Private encrypted tunnel to cloud VM"),
		check("gcloud", "gcloud", "GCP auth fallback (optional if using Service Account JSON)"),
		check("aws", "aws", "AWS EC2 Spot provisioning"),
		check("ssh", "ssh", "Direct shell / own Linux host"),
	}
}
