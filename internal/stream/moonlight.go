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
	"sync"
	"time"
)

// DepStatus reports whether a local tool is installed, found, and healthy.
type DepStatus struct {
	Name      string `json:"name"`
	Installed bool   `json:"installed"`
	Broken    bool   `json:"broken,omitempty"`
	Error     string `json:"error,omitempty"`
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

// MoonlightExitError indicates that Moonlight started successfully and later
// exited abnormally (non-zero exit status or context cancellation).
type MoonlightExitError struct {
	Err       error
	Cancelled bool
}

func (e *MoonlightExitError) Error() string {
	if e.Cancelled {
		return fmt.Sprintf("moonlight cancelled: %v", e.Err)
	}
	return fmt.Sprintf("moonlight exited with error: %v", e.Err)
}

func (e *MoonlightExitError) Unwrap() error {
	return e.Err
}

var findMoonlightFunc = FindMoonlight

// LaunchMoonlightWithContext starts Moonlight Qt and respects ctx cancellation
// when opts.WaitForExit is true. Pre-launch failures (missing binary or failed
// process start) return a plain error; post-launch abnormal exits return
// *MoonlightExitError so callers can distinguish them for auto-stop decisions.
func LaunchMoonlightWithContext(ctx context.Context, opts LaunchOptions) error {
	bin := findMoonlightFunc()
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
		if err := cmd.Start(); err != nil {
			return fmt.Errorf("start moonlight: %w", err)
		}
		if err := cmd.Wait(); err != nil {
			return &MoonlightExitError{
				Err:       err,
				Cancelled: ctx.Err() != nil,
			}
		}
		return nil
	}
	cmd := exec.Command(bin, args...)
	return cmd.Start()
}

func summarizeDepFailure(name, raw string, err error) string {
	if strings.Contains(raw, "ModuleNotFoundError: No module named 'awscli'") {
		return "Broken Python awscli shim — reinstall AWS CLI v2"
	}
	lines := strings.Split(strings.TrimSpace(raw), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		line := strings.TrimSpace(lines[i])
		if line != "" {
			return fmt.Sprintf("%s failed health check: %s", name, line)
		}
	}
	return fmt.Sprintf("%s failed health check: %v", name, err)
}

func resolveToolBinary(name, bin string) string {
	if runtime.GOOS == "windows" && name == "aws" {
		// Always prefer the official native AWS CLI v2 binary over broken Python pip shims in PATH
		for _, candidate := range []string{
			filepath.Join(os.Getenv("ProgramFiles"), "Amazon", "AWSCLIV2", "aws.exe"),
			filepath.Join(os.Getenv("ProgramFiles(x86)"), "Amazon", "AWSCLIV2", "aws.exe"),
		} {
			if candidate != "" {
				if _, err := os.Stat(candidate); err == nil {
					return candidate
				}
			}
		}
	}
	if p, err := exec.LookPath(bin); err == nil {
		return p
	}
	if runtime.GOOS == "windows" {
		var fallbacks []string
		switch name {
		case "gcloud":
			fallbacks = []string{
				filepath.Join(os.Getenv("LocalAppData"), "Google", "Cloud SDK", "google-cloud-sdk", "bin", "gcloud.cmd"),
				filepath.Join(os.Getenv("ProgramFiles(x86)"), "Google", "Cloud SDK", "google-cloud-sdk", "bin", "gcloud.cmd"),
				filepath.Join(os.Getenv("ProgramFiles"), "Google", "Cloud SDK", "google-cloud-sdk", "bin", "gcloud.cmd"),
			}
		case "tailscale":
			fallbacks = []string{
				filepath.Join(os.Getenv("ProgramFiles"), "Tailscale", "tailscale.exe"),
				filepath.Join(os.Getenv("ProgramFiles(x86)"), "Tailscale", "tailscale.exe"),
			}
		case "ssh":
			fallbacks = []string{
				filepath.Join(os.Getenv("SystemRoot"), "System32", "OpenSSH", "ssh.exe"),
			}
		}
		for _, candidate := range fallbacks {
			if candidate != "" {
				if _, err := os.Stat(candidate); err == nil {
					return candidate
				}
			}
		}
	}
	return ""
}

func probeCLI(parent context.Context, name, bin string, versionArgs []string, req string) DepStatus {
	p := resolveToolBinary(name, bin)
	if p == "" {
		return DepStatus{Name: name, Installed: false, Required: req}
	}
	if len(versionArgs) > 0 {
		tctx, cancel := context.WithTimeout(parent, 5*time.Second)
		defer cancel()
		out, runErr := exec.CommandContext(tctx, p, versionArgs...).CombinedOutput()
		if runErr != nil {
			return DepStatus{
				Name:      name,
				Installed: true,
				Broken:    true,
				Error:     summarizeDepFailure(name, string(out), runErr),
				Path:      p,
				Required:  req,
			}
		}
	}
	return DepStatus{Name: name, Installed: true, Path: p, Required: req}
}

// CheckDeps inspects local Windows/host tools needed for GCP, AWS, and streaming,
// running a lightweight --version health check on CLI binaries to detect broken shims.
func CheckDeps(ctx context.Context) []DepStatus {
	if ctx == nil {
		ctx = context.Background()
	}
	moonPath := FindMoonlight()
	results := make([]DepStatus, 5)
	results[0] = DepStatus{
		Name:      "moonlight",
		Installed: moonPath != "",
		Path:      moonPath,
		Required:  "Streaming games (all providers)",
	}

	type spec struct {
		idx  int
		name string
		bin  string
		args []string
		req  string
	}
	specs := []spec{
		{1, "tailscale", "tailscale", []string{"--version"}, "Private encrypted tunnel to cloud VM"},
		{2, "gcloud", "gcloud", []string{"--version"}, "GCP auth fallback (optional if using Service Account JSON)"},
		{3, "aws", "aws", []string{"--version"}, "AWS EC2 Spot provisioning"},
		{4, "ssh", "ssh", []string{"-V"}, "Direct shell / own Linux host"},
	}

	var wg sync.WaitGroup
	for _, s := range specs {
		wg.Add(1)
		go func(sp spec) {
			defer wg.Done()
			results[sp.idx] = probeCLI(ctx, sp.name, sp.bin, sp.args, sp.req)
		}(s)
	}
	wg.Wait()
	return results
}
