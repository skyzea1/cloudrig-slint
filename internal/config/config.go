// Package config manages CloudRig's .env configuration registry, defaults,
// validation, and persistence for both GCP and AWS.
package config

import (
	"bufio"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"maps"
	"math"
	"math/big"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	_ "time/tzdata"
)

// Safe bounds for dynamic display matching and streaming bitrate.
const (
	MinResWidth            = 640
	MaxResWidth            = 7680
	MinResHeight           = 480
	MaxResHeight           = 4320
	MinGameFPS             = 24
	MaxGameFPS             = 240
	MinGameBitrateKbps     = 500
	MaxGameBitrateKbps     = 150000
	DefaultGameBitrateKbps = 20000
)

// Setting describes one configurable key in .env.
type Setting struct {
	Key     string `json:"key"`
	Kind    string `json:"kind"` // text | number | choice | secret | path
	Default string `json:"default"`
	Rule    string `json:"rule,omitempty"`
	Label   string `json:"label"`
	Group   string `json:"group"`
	Note    string `json:"note"`
}

// Registry lists all CloudRig settings.
var Registry = []Setting{
	{Key: "CLOUD_PROVIDER", Kind: "choice", Default: "gcp", Rule: "gcp,aws", Label: "Active Provider", Group: "General", Note: "Which cloud backend to control by default (gcp or aws)."},
	{Key: "VM_OS_MODE", Kind: "choice", Default: "linux", Rule: "linux,windows", Label: "VM OS Mode", Group: "General", Note: "linux = automated Ubuntu 22.04 gaming VM; windows = Windows 11 Pro via bin456789/reinstall (DD raw image or official ISO from Linux, no Windows Server license fee) + gaming drivers."},
	{Key: "WIN_DD_IMAGE_URL", Kind: "text", Default: "", Label: "Win 11 DD Image URL", Group: "General", Note: "Optional raw/vhd/gz/xz/zst Windows 11 Pro image URL for bin456789/reinstall Feature 2 (dd). Leave empty to auto-install official Windows 11 Pro ISO."},
	{Key: "WIN_ISO_URL", Kind: "text", Default: "", Label: "Win 11 ISO URL", Group: "General", Note: "Optional custom Windows 11 Pro ISO URL for bin456789/reinstall. Leave empty to auto-fetch official en-us Windows 11 Pro ISO."},
	{Key: "WIN_PASSWORD", Kind: "secret", Default: "", Label: "Win 11 Admin Password", Group: "General", Note: "Windows 11 Pro Administrator password (also used for reinstall.sh SSH log access). Auto-generated on first Windows VM creation if empty."},
	{Key: "GITHUB_TOKEN", Kind: "secret", Default: "", Label: "GitHub Token (Private Updates)", Group: "General", Note: "Optional read-only GitHub token (Contents: Read) for 1-click in-app updates from a private repo."},
	{Key: "UI_TOAST_TIMEOUT_SEC", Kind: "choice", Default: "4", Rule: "0,4,10,20", Label: "Notification Auto-Dismiss (sec)", Group: "General", Note: "Seconds before success toast notifications auto-dismiss (0 disables auto-dismiss; errors always stay until dismissed)."},

	// GCP settings (referenced from Cloudy Pad)
	{Key: "GCP_PROJECT", Kind: "text", Default: "", Label: "GCP Project ID", Group: "GCP", Note: "Google Cloud project ID with Compute Engine API enabled."},
	{Key: "GCP_REGION", Kind: "text", Default: "", Label: "GCP Region", Group: "GCP", Note: "Compute Engine region (e.g. asia-southeast1, us-central1)."},
	{Key: "GCP_ZONE", Kind: "text", Default: "", Label: "GCP Zone", Group: "GCP", Note: "Compute Engine zone (leave empty for Any zone in the selected region)."},
	{Key: "GCP_INSTANCE_NAME", Kind: "text", Default: "cloudrig-box", Label: "GCP Instance Name", Group: "GCP", Note: "Name of the Compute Engine VM."},
	{Key: "GCP_MACHINE_TYPE", Kind: "text", Default: "n1-standard-4", Label: "GCP Machine Type", Group: "GCP", Note: "Gaming families: n1-standard-4 (+T4) or g2-standard-4 (built-in L4)."},
	{Key: "GCP_GPU_TYPE", Kind: "text", Default: "nvidia-tesla-t4", Label: "GCP GPU", Group: "GCP", Note: "GPU accelerator: nvidia-tesla-t4, nvidia-l4, nvidia-tesla-p4, nvidia-tesla-v100, nvidia-tesla-a100, nvidia-h100-80gb, nvidia-rtx-pro-6000."},
	{Key: "GCP_GPU_COUNT", Kind: "choice", Default: "1", Rule: "1/8,1/4,1/2,1,2,4,8", Label: "GCP GPU Count", Group: "GCP", Note: "Number of GPUs for the VM (e.g. 1/8, 1/4, 1/2 for fractional G4 vGPU; 1, 2, 4, 8 for full GPUs)."},
	{Key: "GCP_CUSTOM_IMAGE", Kind: "text", Default: "", Label: "GCP Pre-Baked Image", Group: "GCP", Note: "Optional pre-baked GCP custom Windows image name or full path (bypasses reinstall.sh DD/ISO when set)."},
	{Key: "GCP_VWS_GPU", Kind: "choice", Default: "0", Rule: "0,1", Label: "GCP NVIDIA vWS (GRID)", Group: "GCP", Note: "1 = attach NVIDIA RTX Virtual Workstation (vWS/GRID) GPU license for Windows graphics."},
	{Key: "GCP_DISK_GB", Kind: "number", Default: "60", Rule: "40", Label: "GCP Boot Disk (GB)", Group: "GCP", Note: "OS boot disk size in GB."},
	{Key: "GCP_GAMES_DISK_GB", Kind: "number", Default: "100", Rule: "0", Label: "GCP Games Disk (GB)", Group: "GCP", Note: "Separate persistent disk mounted at /home/gamer/Games (0 disables; survives VM destroy)."},
	{Key: "GCP_DISK_TYPE", Kind: "choice", Default: "pd-balanced", Rule: "pd-balanced,pd-ssd,pd-standard", Label: "GCP Disk Type", Group: "GCP", Note: "pd-balanced (recommended), pd-ssd (fastest), or pd-standard (cheapest)."},
	{Key: "GCP_NETWORK_TIER", Kind: "choice", Default: "STANDARD", Rule: "STANDARD,PREMIUM", Label: "GCP Network Tier", Group: "GCP", Note: "STANDARD includes 200 GiB/month free egress; PREMIUM lowers latency."},
	{Key: "GCP_SPOT", Kind: "choice", Default: "1", Rule: "1,0", Label: "GCP Spot VM", Group: "GCP", Note: "1 = Spot VM (up to 60-90% cheaper), 0 = Standard On-Demand."},
	{Key: "GCP_CREDENTIALS_FILE", Kind: "path", Default: "", Label: "GCP Service Account JSON", Group: "GCP", Note: "Optional path to service account key JSON. Leave empty to use gcloud CLI auth."},
	{Key: "GCP_DAILY_STOP_CRON", Kind: "text", Default: "0 4 * * *", Label: "GCP Cloud-Side Daily Stop", Group: "Guards", Note: "GCP Instance Schedule cron for forced daily shutdown even if VM hangs (e.g. 0 4 * * *)."},
	{Key: "GCP_TIMEZONE", Kind: "text", Default: "Asia/Kuala_Lumpur", Label: "GCP Schedule Timezone", Group: "Guards", Note: "IANA timezone for GCP daily stop schedule (e.g. Asia/Kuala_Lumpur, UTC)."},

	// AWS settings (Ayis-compatible)
	{Key: "AWS_REGION", Kind: "text", Default: "ap-southeast-1", Label: "AWS Region", Group: "AWS", Note: "AWS region for EC2 Spot GPU instances."},
	{Key: "AWS_INSTANCE_NAME", Kind: "text", Default: "cloudrig-box", Label: "AWS Instance Name", Group: "AWS", Note: "Name tag for the EC2 instance."},
	{Key: "AWS_INSTANCE_TYPE", Kind: "text", Default: "g4dn.xlarge", Label: "AWS Instance Type", Group: "AWS", Note: "EC2 GPU instance type (e.g. g4dn.xlarge, g6.xlarge)."},
	{Key: "AWS_CUSTOM_AMI", Kind: "text", Default: "", Label: "AWS Pre-Baked AMI", Group: "AWS", Note: "Optional pre-baked custom AMI ID (ami-...) for Windows mode (bypasses reinstall.sh DD/ISO when set)."},
	{Key: "AWS_DISK_GB", Kind: "number", Default: "80", Rule: "40", Label: "AWS Disk (GB)", Group: "AWS", Note: "Root EBS volume size in GB."},
	{Key: "AWS_GAMES_DISK_GB", Kind: "number", Default: "100", Rule: "0", Label: "AWS Games Disk (GB)", Group: "AWS", Note: "Separate persistent EBS volume for games (0 disables; survives VM destroy)."},
	{Key: "AWS_DISK_TYPE", Kind: "choice", Default: "gp3", Rule: "gp3,gp2,io2", Label: "AWS Disk Type", Group: "AWS", Note: "gp3 (General Purpose SSD, recommended), gp2 (SSD), or io2 (Provisioned IOPS SSD)."},
	{Key: "AWS_SPOT", Kind: "choice", Default: "1", Rule: "1,0", Label: "AWS Spot Instance", Group: "AWS", Note: "1 = Spot instance, 0 = On-Demand."},
	{Key: "AWS_KEY_NAME", Kind: "text", Default: "", Label: "AWS EC2 Key Pair", Group: "AWS", Note: "Optional EC2 SSH key pair name."},
	{Key: "AWS_DAILY_STOP_CRON", Kind: "text", Default: "0 4 * * *", Label: "AWS Cloud-Side Daily Stop", Group: "Guards", Note: "AWS EventBridge Scheduler cron for forced daily shutdown even if VM hangs (e.g. 0 4 * * *)."},
	{Key: "AWS_TIMEZONE", Kind: "text", Default: "Asia/Kuala_Lumpur", Label: "AWS Schedule Timezone", Group: "Guards", Note: "IANA timezone for AWS daily stop schedule (e.g. Asia/Kuala_Lumpur, UTC)."},

	// Own PC / Home Server (zero cloud cost)
	{Key: "OWN_HOST", Kind: "text", Default: "", Label: "Own PC Host / Tailscale Name", Group: "Own PC", Note: "Tailscale hostname or LAN IP of your own PC running Sunshine (zero cloud cost)."},
	{Key: "OWN_MAC", Kind: "text", Default: "", Label: "Own PC MAC (Optional WoL)", Group: "Own PC", Note: "Optional MAC address of your home PC for Wake-on-LAN (e.g. AA:BB:CC:DD:EE:FF)."},

	// Streaming & Guards
	{Key: "TAILSCALE_AUTH_KEY", Kind: "secret", Default: "", Label: "Tailscale Auth Key", Group: "Streaming", Note: "Reusable or ephemeral Tailscale auth key so the cloud VM joins your tailnet automatically."},
	{Key: "TAILSCALE_HOSTNAME", Kind: "text", Default: "cloudrig-box", Label: "Tailscale Hostname", Group: "Streaming", Note: "Hostname the cloud gaming VM advertises on your tailnet."},
	{Key: "SUNSHINE_USER", Kind: "text", Default: "cloudrig", Label: "Sunshine Username", Group: "Streaming", Note: "Username for Sunshine web UI."},
	{Key: "SUNSHINE_PASS", Kind: "secret", Default: "", Label: "Sunshine Password", Group: "Streaming", Note: "Password for Sunshine web UI (auto-generated on first VM creation if empty)."},
	{Key: "GAME_RES", Kind: "text", Default: "1920x1080", Label: "Moonlight Resolution", Group: "Streaming", Note: "Stream resolution passed to Moonlight (auto to match client monitor, or <width>x<height> e.g. 1920x1080, 3440x1440)."},
	{Key: "GAME_FPS", Kind: "text", Default: "60", Rule: "24-240", Label: "Moonlight FPS", Group: "Streaming", Note: "Stream frame rate (auto to match client monitor refresh rate, or 24-240 FPS)."},
	{Key: "GAME_BITRATE_KBPS", Kind: "number", Default: "20000", Rule: "500-150000", Label: "Moonlight Bitrate (kbps)", Group: "Streaming", Note: "Lower bitrate reduces cloud egress cost."},
	{Key: "GAME_DISPLAY_MODE", Kind: "choice", Default: "fullscreen", Rule: "fullscreen,borderless,windowed", Label: "Moonlight Display Mode", Group: "Streaming", Note: "Window mode passed to Moonlight (fullscreen, borderless, or windowed)."},
	{Key: "GAME_VIDEO_CODEC", Kind: "choice", Default: "auto", Rule: "auto,H.264,HEVC,AV1", Label: "Moonlight Video Codec", Group: "Streaming", Note: "Preferred video codec (auto, H.264, HEVC, or AV1 on L4/Ada GPUs)."},
	{Key: "GAME_PERF_OVERLAY", Kind: "choice", Default: "0", Rule: "0,1", Label: "Performance Overlay", Group: "Streaming", Note: "1 = show live FPS, bitrate, and decode latency overlay inside Moonlight."},
	{Key: "GAME_AUTO_STOP_ON_EXIT", Kind: "choice", Default: "1", Rule: "1,0", Label: "Auto-Stop on Moonlight Exit", Group: "Guards", Note: "1 = automatically stop cloud VM as soon as you close Moonlight (Layer 1 billing guard)."},
	{Key: "GAME_IDLE_MIN", Kind: "number", Default: "15", Rule: "5", Label: "Auto-Stop Idle (min)", Group: "Guards", Note: "Power off VM automatically after N idle minutes."},
	{Key: "GAME_MAX_SESSION_HOURS", Kind: "number", Default: "6", Rule: "0", Label: "Max Session (hours)", Group: "Guards", Note: "Hard session cap before forced shutdown (0 disables)."},
	{Key: "MONTHLY_BUDGET_USD", Kind: "number", Default: "0", Rule: "0", Label: "Monthly Budget Cap (USD)", Group: "Guards", Note: "Client-side monthly cloud spend cap in USD (0 disables). Blocks new launches once exceeded unless overridden."},
	{Key: "SESSION_BUDGET_USD", Kind: "number", Default: "0", Rule: "0", Label: "Session Budget Cap (USD)", Group: "Guards", Note: "Client-side single-session spend cap in USD (0 disables). Automatically stops the VM when reached."},
	{Key: "BUDGET_ALERT_PCT", Kind: "number", Default: "80", Rule: "0-100", Label: "Budget Alert Threshold (%)", Group: "Guards", Note: "Warn when monthly or session spend reaches this percentage of the cap (0 disables, 1-100)."},
}

// Env holds resolved key/value configuration.
type Env struct {
	Path       string
	Values     map[string]string
	LoadErrors map[string]string
}

var executablePathFunc = os.Executable

// DefaultEnvPath returns the absolute .env path using the shared CloudRig precedence:
//  1. CLOUDRIG_ENV when set and non-empty after trimming whitespace.
//  2. <exe_dir>/.env when <exe_dir>/.env or <exe_dir>/.portable exists and
//     <exe_dir> is not inside cloudrig/bin (extracted backend cache).
//  3. Per-user OS config directory (e.g. %APPDATA%\CloudRig\.env on Windows).
func DefaultEnvPath() string {
	exePath, _ := executablePathFunc()
	cfgDir, _ := os.UserConfigDir()
	return resolveEnvPath(os.Getenv("CLOUDRIG_ENV"), exePath, cfgDir)
}

func resolveEnvPath(overrideEnv, exePath, userConfigDir string) string {
	if p := strings.TrimSpace(overrideEnv); p != "" {
		return toAbsolutePath(p)
	}
	if strings.TrimSpace(exePath) != "" {
		dir := filepath.Dir(exePath)
		if !isExtractedBackendDir(dir) {
			candidate := filepath.Join(dir, ".env")
			portableMarker := filepath.Join(dir, ".portable")
			if isRegularFile(candidate) || isRegularFile(portableMarker) {
				return toAbsolutePath(candidate)
			}
		}
	}
	if cfgDir := strings.TrimSpace(userConfigDir); cfgDir != "" {
		return toAbsolutePath(filepath.Join(cfgDir, "CloudRig", ".env"))
	}
	if home, err := os.UserHomeDir(); err == nil && strings.TrimSpace(home) != "" {
		return toAbsolutePath(filepath.Join(home, ".cloudrig", ".env"))
	}
	return toAbsolutePath(filepath.Join("CloudRig", ".env"))
}

func isExtractedBackendDir(dir string) bool {
	normalized := strings.ReplaceAll(strings.ToLower(dir), "\\", "/")
	parts := strings.Split(normalized, "/")
	for i := 0; i+1 < len(parts); i++ {
		if parts[i] == "cloudrig" && parts[i+1] == "bin" {
			return true
		}
	}
	return false
}

func isRegularFile(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}

func toAbsolutePath(p string) string {
	if filepath.IsAbs(p) {
		return filepath.Clean(p)
	}
	if abs, err := filepath.Abs(p); err == nil {
		return abs
	}
	return filepath.Clean(p)
}

// Load reads defaults, then .env, then process environment overrides.
func Load(path string) *Env {
	if path == "" {
		path = DefaultEnvPath()
	}
	vals := make(map[string]string, len(Registry))
	for _, s := range Registry {
		vals[s.Key] = s.Default
	}
	if f, err := os.Open(path); err == nil {
		sc := bufio.NewScanner(f)
		for sc.Scan() {
			line := strings.TrimSpace(sc.Text())
			if line == "" || strings.HasPrefix(line, "#") {
				continue
			}
			k, v, ok := strings.Cut(line, "=")
			if !ok {
				continue
			}
			k = strings.TrimSpace(k)
			v = parseEnvValue(v)
			vals[k] = v
		}
		_ = sc.Err()
		_ = f.Close()
	}
	for _, s := range Registry {
		if ov, ok := os.LookupEnv(s.Key); ok && ov != "" {
			vals[s.Key] = ov
		}
	}
	loadErrors := make(map[string]string)
	for _, k := range slices.Sorted(maps.Keys(vals)) {
		if msg := Validate(k, vals[k]); msg != "" {
			loadErrors[k] = msg
		}
	}
	return &Env{Path: path, Values: vals, LoadErrors: loadErrors}
}

// LoadValidated loads configuration and returns an error if any setting is invalid.
func LoadValidated(path string) (*Env, error) {
	env := Load(path)
	if err := env.Validate(); err != nil {
		return env, err
	}
	return env, nil
}

// KeysForGroups returns the sorted, deduplicated Registry keys belonging to any
// of the specified setting groups.
func KeysForGroups(groups ...string) []string {
	if len(groups) == 0 {
		return nil
	}
	groupSet := make(map[string]bool, len(groups))
	for _, g := range groups {
		if trimmed := strings.TrimSpace(g); trimmed != "" {
			groupSet[trimmed] = true
		}
	}
	var keys []string
	seen := make(map[string]bool)
	for _, s := range Registry {
		if groupSet[s.Group] && !seen[s.Key] {
			seen[s.Key] = true
			keys = append(keys, s.Key)
		}
	}
	slices.Sort(keys)
	return keys
}

// ValidateKeys checks only the specified keys in Env and returns an actionable
// error without leaking secret values.
func (e *Env) ValidateKeys(keys ...string) error {
	if e == nil || len(keys) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(keys))
	unique := make([]string, 0, len(keys))
	for _, raw := range keys {
		k := strings.ToUpper(strings.TrimSpace(raw))
		if k == "" || seen[k] {
			continue
		}
		seen[k] = true
		unique = append(unique, k)
	}
	slices.Sort(unique)
	var errs []string
	for _, k := range unique {
		if msg := Validate(k, e.Values[k]); msg != "" {
			errs = append(errs, fmt.Sprintf("%s: %s", k, msg))
		}
	}
	if len(errs) > 0 {
		return fmt.Errorf("invalid configuration: %s", strings.Join(errs, "; "))
	}
	return nil
}

// ValidateGroups checks all Registry keys belonging to the specified groups in Env.
func (e *Env) ValidateGroups(groups ...string) error {
	return e.ValidateKeys(KeysForGroups(groups...)...)
}

// Validate checks all settings in Env and returns an actionable error without
// leaking secret values.
func (e *Env) Validate() error {
	var errs []string
	for _, k := range slices.Sorted(maps.Keys(e.Values)) {
		if msg := Validate(k, e.Values[k]); msg != "" {
			errs = append(errs, fmt.Sprintf("%s: %s", k, msg))
		}
	}
	if len(errs) > 0 {
		return fmt.Errorf("invalid configuration: %s", strings.Join(errs, "; "))
	}
	return nil
}

// Get returns a setting value or its default.
func (e *Env) Get(key string) string {
	return e.Values[key]
}

// GetInt returns an integer setting or fallback.
func (e *Env) GetInt(key string, fallback int) int {
	v, err := strconv.Atoi(strings.TrimSpace(e.Values[key]))
	if err != nil {
		return fallback
	}
	return v
}

// GetFloat returns a finite floating-point setting or fallback.
func (e *Env) GetFloat(key string, fallback float64) float64 {
	v, err := strconv.ParseFloat(strings.TrimSpace(e.Values[key]), 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
		return fallback
	}
	return v
}

// Set validates and updates a key in memory and writes .env to disk.
func (e *Env) Set(key, value string) error {
	if msg := Validate(key, value); msg != "" {
		return fmt.Errorf("%s: %s", key, msg)
	}
	e.Values[key] = value
	return e.Save()
}

// SetBatch validates all key/value pairs and writes .env once atomically.
func (e *Env) SetBatch(entries [][2]string) error {
	for _, kv := range entries {
		k := strings.ToUpper(strings.TrimSpace(kv[0]))
		if k == "" {
			return fmt.Errorf("empty config key")
		}
		if msg := Validate(k, kv[1]); msg != "" {
			return fmt.Errorf("%s: %s", k, msg)
		}
	}
	for _, kv := range entries {
		k := strings.ToUpper(strings.TrimSpace(kv[0]))
		e.Values[k] = kv[1]
	}
	return e.Save()
}

// Save writes all known settings cleanly and atomically to .env.
func (e *Env) Save() error {
	var b strings.Builder
	b.WriteString("# CloudRig configuration (auto-saved)\n")
	for _, k := range slices.Sorted(maps.Keys(e.Values)) {
		if strings.ContainsAny(k, "\r\n=") {
			return fmt.Errorf("invalid config key %q", k)
		}
		v := e.Values[k]
		if hasControlChar(v) {
			return fmt.Errorf("invalid config value for %s: must not contain control characters or newlines", k)
		}
		fmt.Fprintf(&b, "%s=%s\n", k, formatEnvValue(v))
	}

	dir := filepath.Dir(e.Path)
	if dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return fmt.Errorf("create config directory %q: %w", dir, err)
		}
	}
	tmp, err := os.CreateTemp(dir, ".env.*.tmp")
	if err != nil {
		return fmt.Errorf("create temp config file: %w", err)
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if err := restrictTempFile(tmp); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("restrict temp config file permissions: %w", err)
	}
	if _, err := tmp.WriteString(b.String()); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write temp config file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp config file: %w", err)
	}
	var renameErr error
	for attempt := 0; attempt < 4; attempt++ {
		if renameErr = os.Rename(tmpPath, e.Path); renameErr == nil {
			break
		}
		time.Sleep(60 * time.Millisecond)
	}
	if renameErr != nil {
		// Fallback on Windows if rename over existing file is blocked by a scanner/lock.
		if writeErr := os.WriteFile(e.Path, []byte(b.String()), 0o600); writeErr != nil {
			return fmt.Errorf("replace config file %q: %w (direct write: %v)", e.Path, renameErr, writeErr)
		}
		if err := restrictFilePath(e.Path); err != nil {
			return fmt.Errorf("restrict config file permissions %q: %w", e.Path, err)
		}
		_ = os.Remove(tmpPath)
	}
	cleanup = false
	return nil
}

func needsEnvQuoting(v string) bool {
	if v == "" {
		return false
	}
	if strings.TrimSpace(v) != v {
		return true
	}
	return strings.ContainsAny(v, `"'\#`)
}

func formatEnvValue(v string) string {
	if !needsEnvQuoting(v) {
		return v
	}
	var b strings.Builder
	b.Grow(len(v) + 2)
	b.WriteByte('"')
	for i := 0; i < len(v); i++ {
		switch v[i] {
		case '\\':
			b.WriteString(`\\`)
		case '"':
			b.WriteString(`\"`)
		default:
			b.WriteByte(v[i])
		}
	}
	b.WriteByte('"')
	return b.String()
}

func parseEnvValue(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if len(trimmed) < 2 {
		return trimmed
	}
	quote := trimmed[0]
	if quote == '\'' && trimmed[len(trimmed)-1] == '\'' {
		return trimmed[1 : len(trimmed)-1]
	}
	if quote == '"' && trimmed[len(trimmed)-1] == '"' {
		inner := trimmed[1 : len(trimmed)-1]
		var b strings.Builder
		b.Grow(len(inner))
		for i := 0; i < len(inner); i++ {
			if inner[i] == '\\' && i+1 < len(inner) {
				switch inner[i+1] {
				case '\\':
					b.WriteByte('\\')
					i++
					continue
				case '"':
					b.WriteByte('"')
					i++
					continue
				}
			}
			b.WriteByte(inner[i])
		}
		return b.String()
	}
	return trimmed
}

// ParseResolution parses and validates a strict <width>x<height> string
// within safe bounds (640x480 to 7680x4320).
func ParseResolution(raw string) (width, height int, ok bool) {
	if raw == "" {
		return 0, 0, false
	}
	lower := strings.ToLower(raw)
	wStr, hStr, found := strings.Cut(lower, "x")
	if !found || !isASCIIUnsignedInt(wStr) || !isASCIIUnsignedInt(hStr) {
		return 0, 0, false
	}
	w, err1 := strconv.Atoi(wStr)
	h, err2 := strconv.Atoi(hStr)
	if err1 != nil || err2 != nil {
		return 0, 0, false
	}
	if w < MinResWidth || w > MaxResWidth || h < MinResHeight || h > MaxResHeight {
		return 0, 0, false
	}
	return w, h, true
}

func isASCIIUnsignedInt(s string) bool {
	if len(s) == 0 || s[0] == '0' {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// SanitizeResolution returns a normalized "<width>x<height>" string if raw is
// a valid resolution within safe bounds, or fallback otherwise.
func SanitizeResolution(raw, fallback string) string {
	if w, h, ok := ParseResolution(strings.TrimSpace(raw)); ok {
		return fmt.Sprintf("%dx%d", w, h)
	}
	return fallback
}

// SanitizeFPS returns a validated FPS value in [MinGameFPS, MaxGameFPS], or fallback.
func SanitizeFPS(raw string, fallback int) int {
	s := strings.TrimSpace(raw)
	if !isASCIIUnsignedInt(s) {
		return fallback
	}
	n, err := strconv.Atoi(s)
	if err != nil || n < MinGameFPS || n > MaxGameFPS {
		return fallback
	}
	return n
}

// SanitizeBitrateKbps returns a validated bitrate in [MinGameBitrateKbps, MaxGameBitrateKbps], or fallback.
func SanitizeBitrateKbps(raw string, fallback int) int {
	s := strings.TrimSpace(raw)
	if !isASCIIUnsignedInt(s) {
		return fallback
	}
	n, err := strconv.Atoi(s)
	if err != nil || n < MinGameBitrateKbps || n > MaxGameBitrateKbps {
		return fallback
	}
	return n
}

// IsSecretKey reports whether key is registered as a secret setting in Registry.
func IsSecretKey(key string) bool {
	norm := strings.ToUpper(strings.TrimSpace(key))
	for _, s := range Registry {
		if s.Key == norm {
			return s.Kind == "secret"
		}
	}
	return false
}

var (
	reAWSRegion       = regexp.MustCompile(`^[a-z]{2}(-[a-z]+)+-[0-9]+$`)
	reAWSInstanceType = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*\.[a-z0-9][a-z0-9-]*$`)
	reAWSAMI          = regexp.MustCompile(`^ami-[0-9a-f]{8,17}$`)
	reHostname        = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?(\.[A-Za-z0-9]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?)*$`)
)

func hasControlChar(s string) bool {
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return true
		}
	}
	return false
}

func isValidHostOrIP(host string) bool {
	if host == "" || strings.HasPrefix(host, "-") || hasControlChar(host) {
		return false
	}
	// Support bracketed IPv6 literals such as [::1] or [fd7a:115c:a1e0::1].
	if strings.HasPrefix(host, "[") && strings.HasSuffix(host, "]") {
		inner := host[1 : len(host)-1]
		addr, err := netip.ParseAddr(inner)
		return err == nil && addr.Is6()
	}
	if _, err := netip.ParseAddr(host); err == nil {
		return true
	}
	return len(host) <= 253 && reHostname.MatchString(host)
}

const (
	defaultTailscaleHostname = "cloudrig-box"
	maxTailscaleLabelLen     = 63
	tailscaleHashSuffixLen   = 8
)

func sanitizeTailscaleLabel(raw string) string {
	var b strings.Builder
	b.Grow(len(raw))
	lastHyphen := false
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') {
			b.WriteByte(c)
			lastHyphen = false
		} else if b.Len() > 0 && !lastHyphen {
			b.WriteByte('-')
			lastHyphen = true
		}
	}
	return strings.Trim(b.String(), "-")
}

// DeriveTailscaleHostname derives a deterministic, RFC 1123 and GCP-label-safe
// Tailscale hostname (1-63 chars, lowercase ASCII [a-z0-9-], no leading/trailing
// hyphens) for a VM by combining the sanitized TAILSCALE_HOSTNAME prefix with
// the cloud VM name. When the combined label exceeds 63 characters, it truncates
// and appends a deterministic 8-hex-character SHA-256 suffix.
func DeriveTailscaleHostname(prefix, vmName string) string {
	cleanPrefix := sanitizeTailscaleLabel(prefix)
	if cleanPrefix == "" {
		cleanPrefix = defaultTailscaleHostname
	}
	rawVM := strings.TrimSpace(vmName)
	cleanVM := sanitizeTailscaleLabel(rawVM)

	shortHash := func() string {
		sum := sha256.Sum256([]byte(strings.TrimSpace(prefix) + "\x00" + rawVM))
		return hex.EncodeToString(sum[:])[:tailscaleHashSuffixLen]
	}

	var combined string
	switch {
	case rawVM == "":
		combined = cleanPrefix
	case cleanVM == "":
		combined = cleanPrefix + "-" + shortHash()
	case cleanVM == cleanPrefix:
		combined = cleanPrefix
	default:
		combined = cleanPrefix + "-" + cleanVM
	}

	if len(combined) <= maxTailscaleLabelLen {
		return combined
	}

	suffix := shortHash()
	maxBase := maxTailscaleLabelLen - 1 - len(suffix)
	base := strings.TrimRight(combined[:maxBase], "-")
	if base == "" {
		base = "vm"
	}
	return base + "-" + suffix
}

// Validate checks a value against Registry rules and rejects newline/control-character
// injection, leading-dash flags, path-traversal/URL-control characters in GCP identifiers,
// and malformed identifiers/hostnames without echoing secret values.
func Validate(key, value string) string {
	if strings.ContainsAny(value, "\r\n") {
		return "must not contain newlines"
	}
	if hasControlChar(value) {
		return "must not contain control characters"
	}
	switch key {
	case "GAME_RES":
		if strings.EqualFold(value, "auto") {
			return ""
		}
		if _, _, ok := ParseResolution(value); !ok {
			return fmt.Sprintf("must be 'auto' or <width>x<height> between %dx%d and %dx%d", MinResWidth, MinResHeight, MaxResWidth, MaxResHeight)
		}
		return ""
	case "GAME_FPS":
		if strings.EqualFold(value, "auto") {
			return ""
		}
		if !isASCIIUnsignedInt(value) {
			return fmt.Sprintf("must be 'auto' or a whole number between %d and %d", MinGameFPS, MaxGameFPS)
		}
		n, err := strconv.Atoi(value)
		if err != nil || n < MinGameFPS || n > MaxGameFPS {
			return fmt.Sprintf("must be 'auto' or a whole number between %d and %d", MinGameFPS, MaxGameFPS)
		}
		return ""
	case "GCP_DAILY_STOP_CRON":
		if strings.TrimSpace(value) == "" {
			return ""
		}
		return ValidateCron(value)
	case "AWS_DAILY_STOP_CRON":
		if strings.TrimSpace(value) == "" {
			return ""
		}
		return ValidateAWSCron(value)
	case "GCP_TIMEZONE", "AWS_TIMEZONE":
		if strings.TrimSpace(value) == "" {
			return ""
		}
		return ValidateTimezone(value)
	case "MONTHLY_BUDGET_USD", "SESSION_BUDGET_USD":
		trimmed := strings.TrimSpace(value)
		if trimmed == "" {
			return "must be a non-negative number (0 disables)"
		}
		f, err := strconv.ParseFloat(trimmed, 64)
		if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
			return "must be a valid number (0 disables)"
		}
		if f < 0 {
			return "must be 0 or greater"
		}
		return ""
	}
	for _, s := range Registry {
		if s.Key != key {
			continue
		}
		switch s.Kind {
		case "number":
			n, err := strconv.Atoi(value)
			if err != nil {
				return "must be a whole number"
			}
			if s.Rule != "" {
				if minStr, maxStr, hasRange := strings.Cut(s.Rule, "-"); hasRange {
					minVal, errMin := strconv.Atoi(minStr)
					maxVal, errMax := strconv.Atoi(maxStr)
					if errMin == nil && errMax == nil && (n < minVal || n > maxVal) {
						return fmt.Sprintf("must be between %d and %d", minVal, maxVal)
					}
				} else if minVal, err := strconv.Atoi(s.Rule); err == nil && n < minVal {
					return fmt.Sprintf("must be at least %d", minVal)
				}
			}
		case "choice":
			allowed := strings.Split(s.Rule, ",")
			if slices.Contains(allowed, value) {
				return ""
			}
			return fmt.Sprintf("must be one of: %s", s.Rule)
		}
		return validateKeySpecific(key, value)
	}
	return ""
}

func validateKeySpecific(key, value string) string {
	if value == "" {
		return ""
	}
	switch key {
	case "AWS_REGION":
		if strings.HasPrefix(value, "-") || !reAWSRegion.MatchString(value) {
			return "must be a valid AWS region (e.g. ap-southeast-1)"
		}
	case "AWS_INSTANCE_TYPE":
		if strings.HasPrefix(value, "-") || !reAWSInstanceType.MatchString(value) {
			return "must be a valid EC2 instance type (e.g. g4dn.xlarge)"
		}
	case "AWS_CUSTOM_AMI":
		if strings.HasPrefix(value, "-") || !reAWSAMI.MatchString(value) {
			return "must be a valid AWS AMI ID (e.g. ami-0123456789abcdef0)"
		}
	case "AWS_KEY_NAME", "AWS_INSTANCE_NAME":
		if strings.HasPrefix(value, "-") {
			return "must not start with '-'"
		}
		if len(value) > 255 {
			return "must be at most 255 characters"
		}
	case "OWN_HOST", "TAILSCALE_HOSTNAME":
		if strings.HasPrefix(value, "-") {
			return "must not start with '-'"
		}
		if !isValidHostOrIP(value) {
			return "must be a valid hostname or IP address"
		}
	case "OWN_MAC":
		return ValidateMAC(value)
	case "GCP_PROJECT", "GCP_REGION", "GCP_ZONE", "GCP_INSTANCE_NAME":
		if key == "GCP_ZONE" && strings.EqualFold(value, "any") {
			return ""
		}
		if strings.HasPrefix(value, "-") {
			return "must not start with '-'"
		}
		if strings.ContainsAny(value, `/\?#`) || strings.Contains(value, "..") {
			return "must not contain '/', '\\', '..', '?', or '#'"
		}
	case "GCP_MACHINE_TYPE", "GCP_GPU_TYPE", "GCP_CUSTOM_IMAGE":
		if strings.HasPrefix(value, "-") {
			return "must not start with '-'"
		}
	}
	return ""
}

// ValidateMAC validates an optional 6-byte Ethernet MAC address for Wake-on-LAN.
// Empty values are allowed because Wake-on-LAN is optional.
func ValidateMAC(mac string) string {
	if mac == "" {
		return ""
	}
	hw, err := net.ParseMAC(mac)
	if err != nil || len(hw) != 6 {
		return "must be a valid 6-byte Ethernet MAC address (e.g. AA:BB:CC:DD:EE:FF or AA-BB-CC-DD-EE-FF)"
	}
	return ""
}

// ValidateCron validates a strict 5-field standard cron expression:
// minute (0-59) hour (0-23) day-of-month (1-31) month (1-12) day-of-week (0-7).
func ValidateCron(expr string) string {
	fields := strings.Fields(strings.TrimSpace(expr))
	if len(fields) != 5 {
		return "must be a 5-field cron expression (minute hour day month weekday, e.g. 0 4 * * *)"
	}
	type fieldSpec struct {
		name     string
		min, max int
	}
	specs := [5]fieldSpec{
		{name: "minute", min: 0, max: 59},
		{name: "hour", min: 0, max: 23},
		{name: "day-of-month", min: 1, max: 31},
		{name: "month", min: 1, max: 12},
		{name: "day-of-week", min: 0, max: 7},
	}
	for i, field := range fields {
		if msg := validateCronField(field, specs[i].min, specs[i].max); msg != "" {
			return fmt.Sprintf("invalid %s field %q: %s", specs[i].name, field, msg)
		}
	}
	return ""
}

// ValidateAWSCron validates a 5-field cron expression for AWS EventBridge Scheduler,
// which requires either day-of-month or day-of-week to be '*'.
func ValidateAWSCron(expr string) string {
	if msg := ValidateCron(expr); msg != "" {
		return msg
	}
	fields := strings.Fields(strings.TrimSpace(expr))
	if fields[2] != "*" && fields[4] != "*" {
		return "AWS EventBridge Scheduler requires either day-of-month or day-of-week to be '*'"
	}
	return ""
}

func validateCronField(field string, minVal, maxVal int) string {
	parts := strings.Split(field, ",")
	for _, part := range parts {
		if part == "" {
			return "empty list item"
		}
		base := part
		if idx := strings.IndexByte(part, '/'); idx >= 0 {
			if strings.Count(part, "/") > 1 {
				return "multiple step operators"
			}
			stepStr := part[idx+1:]
			step, err := strconv.Atoi(stepStr)
			if err != nil || step < 1 {
				return "step must be a positive integer"
			}
			base = part[:idx]
		}
		if base == "*" {
			continue
		}
		if strings.Contains(base, "-") {
			if strings.Count(base, "-") > 1 {
				return "invalid range"
			}
			loStr, hiStr, _ := strings.Cut(base, "-")
			lo, err1 := strconv.Atoi(loStr)
			hi, err2 := strconv.Atoi(hiStr)
			if err1 != nil || err2 != nil {
				return fmt.Sprintf("range bounds must be integers (%d-%d)", minVal, maxVal)
			}
			if lo < minVal || hi > maxVal || lo > hi {
				return fmt.Sprintf("range must be within %d-%d with start <= end", minVal, maxVal)
			}
			continue
		}
		n, err := strconv.Atoi(base)
		if err != nil {
			return fmt.Sprintf("must be *, range, or integer %d-%d", minVal, maxVal)
		}
		if n < minVal || n > maxVal {
			return fmt.Sprintf("must be between %d and %d", minVal, maxVal)
		}
	}
	return ""
}

// ValidateTimezone validates a non-empty IANA timezone name using time.LoadLocation.
func ValidateTimezone(tz string) string {
	trimmed := strings.TrimSpace(tz)
	if trimmed == "" {
		return "must be a valid IANA timezone (e.g. UTC, Asia/Kuala_Lumpur)"
	}
	if strings.EqualFold(trimmed, "Local") {
		return "must be an explicit IANA timezone (not Local)"
	}
	if _, err := time.LoadLocation(trimmed); err != nil {
		return fmt.Sprintf("unknown IANA timezone %q (e.g. UTC, Asia/Kuala_Lumpur)", trimmed)
	}
	return ""
}

const (
	defaultGeneratedPasswordLength = 24
	pwUpper                        = "ABCDEFGHJKLMNPQRSTUVWXYZ"
	pwLower                        = "abcdefghijkmnopqrstuvwxyz"
	pwDigits                       = "23456789"
	pwSymbols                      = "!@#%+=_-"
	pwAll                          = pwUpper + pwLower + pwDigits + pwSymbols
)

var legacyDefaultPasswords = []string{
	"cloudrig-pass",
	"CloudRig2026!",
}

// IsLegacyDefaultPassword reports whether pass matches a retired hardcoded default password.
func IsLegacyDefaultPassword(pass string) bool {
	trimmed := strings.TrimSpace(pass)
	for _, legacy := range legacyDefaultPasswords {
		if strings.EqualFold(trimmed, legacy) {
			return true
		}
	}
	return false
}

func randCharFrom(alphabet string) (byte, error) {
	n, err := rand.Int(rand.Reader, big.NewInt(int64(len(alphabet))))
	if err != nil {
		return 0, fmt.Errorf("generate random password character: %w", err)
	}
	return alphabet[n.Int64()], nil
}

// GeneratePassword returns a cryptographically random password containing
// uppercase, lowercase, digits, and shell/PowerShell-safe symbols.
func GeneratePassword(length int) (string, error) {
	if length < 16 {
		length = defaultGeneratedPasswordLength
	}
	buf := make([]byte, length)
	required := []string{pwUpper, pwLower, pwDigits, pwSymbols}
	for i, alphabet := range required {
		ch, err := randCharFrom(alphabet)
		if err != nil {
			return "", err
		}
		buf[i] = ch
	}
	for i := len(required); i < length; i++ {
		ch, err := randCharFrom(pwAll)
		if err != nil {
			return "", err
		}
		buf[i] = ch
	}
	// Fisher-Yates shuffle using crypto/rand
	for i := len(buf) - 1; i > 0; i-- {
		j, err := rand.Int(rand.Reader, big.NewInt(int64(i+1)))
		if err != nil {
			return "", fmt.Errorf("shuffle generated password: %w", err)
		}
		buf[i], buf[j.Int64()] = buf[j.Int64()], buf[i]
	}
	return string(buf), nil
}

// EnsureProvisioningCredentials validates that SUNSHINE_PASS (and WIN_PASSWORD
// when needWinPassword is true) are not legacy defaults, auto-generating strong
// random passwords via crypto/rand and saving them to .env when empty.
func (e *Env) EnsureProvisioningCredentials(needWinPassword bool) error {
	if e == nil {
		return fmt.Errorf("config env is nil")
	}
	if e.Values == nil {
		e.Values = make(map[string]string)
	}

	sunPass := strings.TrimSpace(e.Values["SUNSHINE_PASS"])
	if IsLegacyDefaultPassword(sunPass) {
		return fmt.Errorf("SUNSHINE_PASS uses an insecure legacy default password; set a strong password or clear SUNSHINE_PASS in .env to auto-generate one")
	}

	winPass := strings.TrimSpace(e.Values["WIN_PASSWORD"])
	if winPass != "" && IsLegacyDefaultPassword(winPass) {
		return fmt.Errorf("WIN_PASSWORD uses an insecure legacy default password; set a strong password or clear WIN_PASSWORD in .env to auto-generate one")
	}

	changed := false
	if sunPass == "" {
		gen, err := GeneratePassword(defaultGeneratedPasswordLength)
		if err != nil {
			return fmt.Errorf("generate SUNSHINE_PASS: %w", err)
		}
		e.Values["SUNSHINE_PASS"] = gen
		changed = true
	}

	if needWinPassword && winPass == "" {
		gen, err := GeneratePassword(defaultGeneratedPasswordLength)
		if err != nil {
			return fmt.Errorf("generate WIN_PASSWORD: %w", err)
		}
		e.Values["WIN_PASSWORD"] = gen
		changed = true
	}

	if changed && strings.TrimSpace(e.Path) != "" {
		if err := e.Save(); err != nil {
			return fmt.Errorf("save generated credentials to %s: %w", e.Path, err)
		}
	}
	return nil
}

// ValidateSafetySettings validates GAME_IDLE_MIN and GAME_MAX_SESSION_HOURS
// when set to non-blank values.
func (e *Env) ValidateSafetySettings() error {
	if e == nil {
		return fmt.Errorf("config env is nil")
	}
	for _, key := range []string{"GAME_IDLE_MIN", "GAME_MAX_SESSION_HOURS"} {
		if val := strings.TrimSpace(e.Get(key)); val != "" {
			if msg := Validate(key, val); msg != "" {
				return fmt.Errorf("invalid safety setting %s: %s", key, msg)
			}
		}
	}
	return nil
}
