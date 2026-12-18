// Package stream handles local Windows tool detection (Moonlight, Tailscale,
// gcloud, aws, ssh) and launching Moonlight natively without WSL.
package stream

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/skyzea1/cloudrig-slint/internal/config"
	"github.com/skyzea1/cloudrig-slint/internal/diag"
	"github.com/skyzea1/cloudrig-slint/internal/toolpath"
)

var reValidHostname = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?(\.[A-Za-z0-9]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?)*$`)

// ValidateHost ensures host is a non-empty valid hostname or IPv4/IPv6 address
// and does not start with '-' or contain control characters.
func ValidateHost(host string) error {
	if host == "" {
		return fmt.Errorf("host must not be empty")
	}
	if strings.HasPrefix(host, "-") {
		return fmt.Errorf("invalid host: must not start with '-'")
	}
	for _, r := range host {
		if r < 0x20 || r == 0x7f {
			return fmt.Errorf("invalid host: must not contain control characters")
		}
	}
	if strings.HasPrefix(host, "[") && strings.HasSuffix(host, "]") {
		addr, err := netip.ParseAddr(host[1 : len(host)-1])
		if err == nil && addr.Is6() {
			return nil
		}
		return fmt.Errorf("invalid host: must be a valid hostname or IP address")
	}
	if _, err := netip.ParseAddr(host); err == nil {
		return nil
	}
	if len(host) <= 253 && reValidHostname.MatchString(host) {
		return nil
	}
	return fmt.Errorf("invalid host: must be a valid hostname or IP address")
}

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
	return toolpath.Resolve("Moonlight")
}

// ResolveTailscaleIP asks the local Tailscale client for a peer's IPv4 address.
func ResolveTailscaleIP(ctx context.Context, hostname string) string {
	return defaultStreamRuntime().resolveTailscaleIP(ctx, hostname)
}

func (r streamRuntime) resolveTailscaleIP(ctx context.Context, hostname string) string {
	hostname = strings.TrimSpace(hostname)
	if err := ValidateHost(hostname); err != nil {
		return ""
	}
	rt := r.withDefaults()
	bin := rt.resolveTool("tailscale")
	if bin == "" {
		return ""
	}
	out, err := rt.commandOutput(ctx, bin, "ip", "-4", "--", hostname)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// MoonlightExitError indicates that Moonlight started successfully and later
// exited abnormally (non-zero exit status or context cancellation).
type MoonlightExitError struct {
	Err       error
	Cancelled bool
	Stderr    string
}

func (e *MoonlightExitError) Error() string {
	if e.Cancelled {
		return fmt.Sprintf("moonlight cancelled: %v", e.Err)
	}
	if e.Stderr != "" {
		return fmt.Sprintf("moonlight exited with error: %s", e.Stderr)
	}
	return fmt.Sprintf("moonlight exited with error: %v", e.Err)
}

func (e *MoonlightExitError) Unwrap() error {
	return e.Err
}

type limitedBuffer struct {
	buf bytes.Buffer
	max int
}

func (l *limitedBuffer) Write(p []byte) (int, error) {
	rem := l.max - l.buf.Len()
	if rem > 0 {
		if len(p) > rem {
			_, _ = l.buf.Write(p[:rem])
		} else {
			_, _ = l.buf.Write(p)
		}
	}
	return len(p), nil
}

var findMoonlightFunc = FindMoonlight

var resolveToolFunc = toolpath.Resolve

// LaunchMoonlightGUI opens the Moonlight desktop window without stream
// arguments so the user can initiate pairing or select a host manually.
func LaunchMoonlightGUI() error {
	return defaultStreamRuntime().launchMoonlightGUI()
}

func (r streamRuntime) launchMoonlightGUI() error {
	rt := r.withDefaults()
	bin := rt.findMoonlight()
	if bin == "" {
		return fmt.Errorf("moonlight client not found; install it from https://moonlight-stream.org")
	}
	if err := rt.startDetached(bin); err != nil {
		return fmt.Errorf("start moonlight: %w", err)
	}
	return nil
}

// BuildMoonlightArgs validates opts.Host and constructs the CLI arguments for
// launching Moonlight Qt with normalized options and bounded bitrate.
func BuildMoonlightArgs(opts LaunchOptions) ([]string, error) {
	host := strings.TrimSpace(opts.Host)
	if err := ValidateHost(host); err != nil {
		return nil, fmt.Errorf("invalid Moonlight target host: %w", err)
	}

	displayMode := "fullscreen"
	switch strings.ToLower(strings.TrimSpace(opts.DisplayMode)) {
	case "fullscreen":
		displayMode = "fullscreen"
	case "borderless":
		displayMode = "borderless"
	case "windowed":
		displayMode = "windowed"
	}

	captureKeys := "always"
	if displayMode != "fullscreen" {
		captureKeys = "never"
	}
	args := []string{"stream", host, "Desktop"}
	// Forward Alt+Tab and Windows key only in fullscreen; allow local Alt-Tab in borderless/windowed.
	args = append(args, "--capture-system-keys", captureKeys)
	if opts.FPS > 0 {
		args = append(args, "--fps", strconv.Itoa(opts.FPS))
	}
	if opts.BitrateKbps > 0 {
		bitrate := min(max(opts.BitrateKbps, config.MinGameBitrateKbps), config.MaxGameBitrateKbps)
		args = append(args, "--bitrate", strconv.Itoa(bitrate))
	}
	if w, h, ok := config.ParseResolution(strings.TrimSpace(opts.Resolution)); ok {
		args = append(args, "--resolution", fmt.Sprintf("%dx%d", w, h))
	}
	args = append(args, "--display-mode", displayMode)

	videoCodec := "auto"
	switch strings.ToUpper(strings.TrimSpace(opts.VideoCodec)) {
	case "AUTO":
		videoCodec = "auto"
	case "H.264", "H264":
		videoCodec = "H.264"
	case "HEVC", "H.265", "H265":
		videoCodec = "HEVC"
	case "AV1":
		videoCodec = "AV1"
	}
	args = append(args, "--video-codec", videoCodec)

	if opts.PerfOverlay {
		args = append(args, "--performance-overlay")
	} else {
		args = append(args, "--no-performance-overlay")
	}

	return args, nil
}

// LaunchMoonlightWithContext starts Moonlight Qt and respects ctx cancellation
// when opts.WaitForExit is true. Pre-launch failures (missing binary or failed
// process start) return a plain error; post-launch abnormal exits return
// *MoonlightExitError so callers can distinguish them for auto-stop decisions.
func LaunchMoonlightWithContext(ctx context.Context, opts LaunchOptions) error {
	return defaultStreamRuntime().launchMoonlightWithContext(ctx, opts)
}

func (r streamRuntime) launchMoonlightWithContext(ctx context.Context, opts LaunchOptions) error {
	args, err := BuildMoonlightArgs(opts)
	if err != nil {
		return err
	}
	rt := r.withDefaults()
	bin := rt.findMoonlight()
	if bin == "" {
		return diag.New(
			diag.CodeMoonlightNotFound,
			"Moonlight client not found",
			"Install Moonlight from Config -> Tools & Updates or https://moonlight-stream.org.",
			"",
			nil,
		)
	}
	if opts.WaitForExit {
		waitFn, err := rt.startAndWait(ctx, bin, args...)
		if err != nil {
			return diag.New(
				diag.CodeMoonlightLaunchFailed,
				fmt.Sprintf("Failed to start moonlight: %v", err),
				"Verify Moonlight is installed properly or reinstall it from Config -> Tools & Updates.",
				err.Error(),
				err,
			)
		}
		if err := waitFn(); err != nil {
			var stderrText string
			var pe *processStderrError
			if errors.As(err, &pe) {
				stderrText = diag.SanitizeDetail(pe.stderr, diag.MaxDetailBytes)
				err = pe.err
			}
			return &MoonlightExitError{
				Err:       err,
				Cancelled: ctx.Err() != nil,
				Stderr:    stderrText,
			}
		}
		return nil
	}
	if err := rt.startDetached(bin, args...); err != nil {
		return diag.New(
			diag.CodeMoonlightLaunchFailed,
			fmt.Sprintf("Failed to start moonlight: %v", err),
			"Verify Moonlight is installed properly or reinstall it from Config -> Tools & Updates.",
			err.Error(),
			err,
		)
	}
	return nil
}

var depProbeTimeout = 5 * time.Second

func isWindowsAppsPath(binPath string) bool {
	normalized := strings.ToLower(strings.ReplaceAll(binPath, "/", `\`))
	return strings.Contains(normalized, `\windowsapps\`)
}

func summarizeDepFailure(name, binPath, raw string, runErr, ctxErr error) string {
	lowerRaw := strings.ToLower(raw)
	errLower := ""
	if runErr != nil {
		errLower = strings.ToLower(runErr.Error())
	}

	if errors.Is(ctxErr, context.DeadlineExceeded) ||
		errors.Is(runErr, context.DeadlineExceeded) ||
		strings.Contains(errLower, "deadline exceeded") ||
		strings.Contains(lowerRaw, "timed out") {
		return fmt.Sprintf("%s health check timed out — binary may be hung or awaiting interactive input", name)
	}

	if isWindowsAppsPath(binPath) || strings.Contains(lowerRaw, "install from the microsoft store") {
		return fmt.Sprintf("%s resolved to a WindowsApps stub — install the official native %s binary", name, name)
	}

	if errors.Is(runErr, os.ErrPermission) ||
		strings.Contains(lowerRaw, "access is denied") ||
		strings.Contains(errLower, "permission denied") ||
		strings.Contains(errLower, "access is denied") {
		return fmt.Sprintf("%s cannot be executed (permission denied) — check file permissions or antivirus", name)
	}

	if strings.Contains(raw, "ModuleNotFoundError: No module named 'awscli'") {
		return "Broken Python awscli shim — reinstall AWS CLI v2"
	}

	if strings.Contains(raw, "ModuleNotFoundError") ||
		strings.Contains(raw, "ImportError") ||
		strings.Contains(raw, "Fatal error in launcher:") ||
		strings.Contains(raw, "No Python at ") ||
		strings.Contains(lowerRaw, "python was not found") ||
		strings.Contains(raw, "Traceback (most recent call last):") {
		return fmt.Sprintf("Broken Python shim for %s — reinstall %s", name, name)
	}

	if strings.Contains(lowerRaw, "is not recognized as an internal or external command") ||
		strings.Contains(lowerRaw, "the system cannot find the path specified") ||
		strings.Contains(lowerRaw, "the system cannot find the file specified") ||
		strings.Contains(lowerRaw, "cannot find the batch label specified") ||
		strings.Contains(lowerRaw, "the input line is too long") {
		return fmt.Sprintf("Broken batch shim for %s — reinstall %s", name, name)
	}

	if strings.Contains(lowerRaw, "bad interpreter") ||
		strings.Contains(lowerRaw, "cannot execute binary file") {
		return fmt.Sprintf("%s has a broken CLI shim — reinstall %s from Config -> Tools & Updates", name, name)
	}

	lines := strings.Split(strings.TrimSpace(raw), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		line := strings.TrimSpace(lines[i])
		if line != "" {
			return fmt.Sprintf("%s failed health check: %s", name, diag.SanitizeDetail(line, 180))
		}
	}
	if runErr != nil {
		return fmt.Sprintf("%s failed health check: %s", name, diag.SanitizeDetail(runErr.Error(), 180))
	}
	return fmt.Sprintf("%s failed health check", name)
}

func probeCLI(parent context.Context, name string, versionArgs []string, req string) DepStatus {
	return defaultStreamRuntime().probeCLI(parent, name, versionArgs, req)
}

func (r streamRuntime) probeCLI(parent context.Context, name string, versionArgs []string, req string) DepStatus {
	rt := r.withDefaults()
	p := rt.resolveTool(name)
	if p == "" {
		return DepStatus{Name: name, Installed: false, Required: req}
	}
	if len(versionArgs) > 0 {
		tctx, cancel := context.WithTimeout(parent, depProbeTimeout)
		defer cancel()
		out, runErr := rt.combinedOutput(tctx, p, versionArgs...)
		if runErr != nil {
			return DepStatus{
				Name:      name,
				Installed: true,
				Broken:    true,
				Error:     summarizeDepFailure(name, p, string(out), runErr, tctx.Err()),
				Path:      p,
				Required:  req,
			}
		}
	}
	return DepStatus{Name: name, Installed: true, Path: p, Required: req}
}

type tailscaleStatusJSON struct {
	BackendState string `json:"BackendState"`
}

func formatTailscaleLoginHint(state string) string {
	switch state {
	case "NeedsLogin", "NoState", "LoggedOut":
		return fmt.Sprintf("Tailscale is not signed in (state: %s) — open Tailscale and sign in", state)
	case "Stopped":
		return "Tailscale is stopped — open Tailscale and connect"
	case "":
		return "Tailscale is not connected — open Tailscale and sign in"
	default:
		return fmt.Sprintf("Tailscale is not connected (state: %s) — open Tailscale and sign in", state)
	}
}

// CheckTailscaleStatus verifies that the local Tailscale CLI is installed,
// healthy, and signed in (`BackendState == "Running"`) within a 5-second timeout.
func CheckTailscaleStatus(parent context.Context) DepStatus {
	return defaultStreamRuntime().checkTailscaleStatus(parent)
}

func (r streamRuntime) checkTailscaleStatus(parent context.Context) DepStatus {
	const req = "Private encrypted tunnel to cloud VM"
	if parent == nil {
		parent = context.Background()
	}
	rt := r.withDefaults()
	p := rt.resolveTool("tailscale")
	if p == "" {
		return DepStatus{Name: "tailscale", Installed: false, Required: req}
	}

	tctx, cancel := context.WithTimeout(parent, 5*time.Second)
	defer cancel()

	if out, runErr := rt.combinedOutput(tctx, p, "--version"); runErr != nil {
		return DepStatus{
			Name:      "tailscale",
			Installed: true,
			Broken:    true,
			Error:     summarizeDepFailure("tailscale", p, string(out), runErr, tctx.Err()),
			Path:      p,
			Required:  req,
		}
	}

	out, runErr := rt.combinedOutput(tctx, p, "status", "--json")
	var st tailscaleStatusJSON
	if jsonErr := json.Unmarshal(out, &st); jsonErr == nil && strings.TrimSpace(st.BackendState) != "" {
		if st.BackendState == "Running" {
			return DepStatus{Name: "tailscale", Installed: true, Path: p, Required: req}
		}
		return DepStatus{
			Name:      "tailscale",
			Installed: true,
			Broken:    true,
			Error:     formatTailscaleLoginHint(strings.TrimSpace(st.BackendState)),
			Path:      p,
			Required:  req,
		}
	}

	if runErr != nil {
		detail := summarizeDepFailure("tailscale", p, string(out), runErr, tctx.Err())
		return DepStatus{
			Name:      "tailscale",
			Installed: true,
			Broken:    true,
			Error:     fmt.Sprintf("Tailscale is not signed in or daemon is not running — open Tailscale and sign in (%s)", detail),
			Path:      p,
			Required:  req,
		}
	}

	return DepStatus{
		Name:      "tailscale",
		Installed: true,
		Broken:    true,
		Error:     "Tailscale status could not be verified — open Tailscale and sign in",
		Path:      p,
		Required:  req,
	}
}

// CheckDeps inspects local Windows/host tools needed for GCP, AWS, and streaming,
// running a lightweight --version health check on CLI binaries to detect broken shims
// and verifying Tailscale login state via `tailscale status --json`.
func CheckDeps(ctx context.Context) []DepStatus {
	return defaultStreamRuntime().checkDeps(ctx)
}

func (r streamRuntime) checkDeps(ctx context.Context) []DepStatus {
	if ctx == nil {
		ctx = context.Background()
	}
	rt := r.withDefaults()

	type spec struct {
		idx  int
		name string
		args []string
		req  string
	}
	specs := []spec{
		{0, "moonlight", []string{"--version"}, "Streaming games (all providers)"},
		{2, "gcloud", []string{"--version"}, "GCP auth fallback (optional if using Service Account JSON)"},
		{3, "aws", []string{"--version"}, "AWS EC2 Spot provisioning"},
		{4, "ssh", []string{"-V"}, "Direct shell / own Linux host"},
	}

	results := make([]DepStatus, 5)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		results[1] = rt.checkTailscaleStatus(ctx)
	}()
	for _, s := range specs {
		wg.Add(1)
		go func(sp spec) {
			defer wg.Done()
			results[sp.idx] = rt.probeCLI(ctx, sp.name, sp.args, sp.req)
		}(s)
	}
	wg.Wait()
	return results
}
