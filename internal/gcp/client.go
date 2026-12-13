package gcp

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	cloudrig "github.com/skyzea1/cloudrig-slint"
	"github.com/skyzea1/cloudrig-slint/internal/config"
)

const (
	computeBaseURL      = "https://compute.googleapis.com/compute/v1"
	maxGCPResponseBytes = 8 << 20 // 8 MiB
	defaultOpTimeout    = 15 * time.Minute
	managedByLabelValue = "cloudrig-slint"
)

// Client talks directly to Google Compute Engine v1 REST API.
type Client struct {
	Project  string
	Zone     string
	Region   string
	CredFile string
	HTTP     *http.Client

	tokenMu     sync.Mutex
	cachedToken string
	tokenExpiry time.Time
}

// InstanceStatus is the normalized status payload returned to CLI and Rust GUI.
type InstanceStatus struct {
	Provider      string  `json:"provider"`
	Exists        bool    `json:"exists"`
	Name          string  `json:"name"`
	Project       string  `json:"project"`
	Zone          string  `json:"zone"`
	MachineType   string  `json:"machine_type"`
	GPUType       string  `json:"gpu_type"`
	Spot          bool    `json:"spot"`
	Status        string  `json:"status"` // RUNNING | TERMINATED | STAGING | PROVISIONING | NOT_FOUND
	ExternalIP    string  `json:"external_ip,omitempty"`
	InternalIP    string  `json:"internal_ip,omitempty"`
	NetworkTier   string  `json:"network_tier,omitempty"`
	EstHourlyUSD  float64 `json:"est_hourly_usd"`
	LastStartTime string  `json:"last_start_time,omitempty"`
}

// NewClient builds a GCP Compute client from .env settings.
func NewClient(env *config.Env) (*Client, error) {
	proj := strings.TrimSpace(env.Get("GCP_PROJECT"))
	if proj == "" {
		return nil, fmt.Errorf("GCP_PROJECT is not set (configure it in Cloud Config or .env)")
	}
	zone := strings.TrimSpace(env.Get("GCP_ZONE"))
	if strings.EqualFold(zone, "any") {
		zone = ""
	}
	region := strings.TrimSpace(env.Get("GCP_REGION"))
	if region == "" && zone != "" {
		region = RegionFromZone(zone)
	}
	return &Client{
		Project:  proj,
		Zone:     zone,
		Region:   region,
		CredFile: strings.TrimSpace(env.Get("GCP_CREDENTIALS_FILE")),
		HTTP:     &http.Client{Timeout: 45 * time.Second},
	}, nil
}

func (c *Client) setToken(tok string, exp time.Time) {
	c.tokenMu.Lock()
	c.cachedToken = tok
	c.tokenExpiry = exp
	c.tokenMu.Unlock()
}

func (c *Client) getToken(ctx context.Context) (string, error) {
	c.tokenMu.Lock()
	if c.cachedToken != "" && time.Now().Add(2*time.Minute).Before(c.tokenExpiry) {
		tok := c.cachedToken
		c.tokenMu.Unlock()
		return tok, nil
	}
	c.tokenMu.Unlock()

	tok, exp, err := accessTokenWithExpiry(ctx, c.CredFile)
	if err != nil {
		return "", err
	}
	c.setToken(tok, exp)
	return tok, nil
}

func (c *Client) doJSON(ctx context.Context, method, url string, reqBody any, out any) (int, error) {
	tok, err := c.getToken(ctx)
	if err != nil {
		return 0, err
	}
	var bodyReader io.Reader
	if reqBody != nil {
		b, err := json.Marshal(reqBody)
		if err != nil {
			return 0, err
		}
		bodyReader = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, url, bodyReader)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	if reqBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	httpClient := c.HTTP
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 45 * time.Second}
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxGCPResponseBytes))
	if err != nil {
		return resp.StatusCode, fmt.Errorf("read GCP API %s %s response: %w", method, url, err)
	}
	if resp.StatusCode == http.StatusNotFound {
		return http.StatusNotFound, nil
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return resp.StatusCode, fmt.Errorf("gcp API %s %s failed (%d): %s", method, url, resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	if out != nil && len(raw) > 0 {
		if err := json.Unmarshal(raw, out); err != nil {
			return resp.StatusCode, fmt.Errorf("decode GCP response: %w", err)
		}
	}
	return resp.StatusCode, nil
}

type gceOperation struct {
	Name   string `json:"name"`
	Status string `json:"status"`
	Error  *struct {
		Errors []struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"errors"`
	} `json:"error"`
}

func (c *Client) waitOp(ctx context.Context, opName string) error {
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, defaultOpTimeout)
		defer cancel()
	}
	url := fmt.Sprintf("%s/projects/%s/zones/%s/operations/%s", computeBaseURL, c.Project, c.Zone, opName)
	ticker := time.NewTicker(3 * time.Second)
	defer ticker.Stop()

	for {
		var op gceOperation
		if _, err := c.doJSON(ctx, http.MethodGet, url, nil, &op); err != nil {
			return err
		}
		if op.Status == "DONE" {
			if op.Error != nil && len(op.Error.Errors) > 0 {
				e := op.Error.Errors[0]
				return fmt.Errorf("gcp operation %s failed (%s): %s", opName, e.Code, e.Message)
			}
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

type gceInstanceResp struct {
	Name               string `json:"name"`
	Status             string `json:"status"`
	MachineType        string `json:"machineType"`
	LastStartTimestamp string `json:"lastStartTimestamp"`
	NetworkInterfaces  []struct {
		NetworkIP     string `json:"networkIP"`
		AccessConfigs []struct {
			NatIP       string `json:"natIP"`
			NetworkTier string `json:"networkTier"`
		} `json:"accessConfigs"`
	} `json:"networkInterfaces"`
	GuestAccelerators []struct {
		AcceleratorType  string `json:"acceleratorType"`
		AcceleratorCount int    `json:"acceleratorCount"`
	} `json:"guestAccelerators"`
	Scheduling struct {
		ProvisioningModel string `json:"provisioningModel"`
		Preemptible       bool   `json:"preemptible"`
	} `json:"scheduling"`
}

// EffectiveRegion returns the configured GCP region, deriving it from Zone if needed.
func (c *Client) EffectiveRegion() string {
	if r := strings.TrimSpace(c.Region); r != "" {
		return r
	}
	return RegionFromZone(c.Zone)
}

// TestConnection verifies GCP auth and Compute Engine API access in the chosen zone.
func (c *Client) TestConnection(ctx context.Context) error {
	var url string
	switch {
	case c.Zone != "":
		url = fmt.Sprintf("%s/projects/%s/zones/%s", computeBaseURL, c.Project, c.Zone)
	case c.Region != "":
		url = fmt.Sprintf("%s/projects/%s/regions/%s", computeBaseURL, c.Project, c.Region)
	default:
		url = fmt.Sprintf("%s/projects/%s/zones?maxResults=1", computeBaseURL, c.Project)
	}
	code, err := c.doJSON(ctx, http.MethodGet, url, nil, nil)
	if err != nil {
		return err
	}
	if code == http.StatusNotFound {
		return fmt.Errorf("project %q or location %q not found", c.Project, cmp.Or(c.Zone, c.Region))
	}
	return nil
}

// ResolveZoneForMachine resolves a concrete zone when GCP_ZONE is empty ("Any"),
// picking the first live zone in c.Region that actually supports the requested machine & GPU.
func (c *Client) ResolveZoneForMachine(ctx context.Context, machineType, gpuType string) (string, error) {
	if c.Zone != "" {
		return c.Zone, nil
	}
	zones := c.listZones(ctx)
	var candidates []string
	for _, z := range zones {
		if c.Region == "" || RegionFromZone(z) == c.Region {
			candidates = append(candidates, z)
		}
	}
	if len(candidates) == 0 {
		return "", fmt.Errorf("no live zones found for region %q (sync cloud and select a region)", c.Region)
	}
	mtLower := strings.ToLower(strings.TrimSpace(machineType))
	gpuLower := strings.ToLower(strings.TrimSpace(gpuType))
	needAccelCheck := !UsesBuiltInGPU(mtLower) && gpuLower != ""
	for _, z := range candidates {
		if mtLower != "" {
			machines := c.listMachineTypesInZone(ctx, z)
			hasMT := false
			for _, m := range machines {
				if strings.EqualFold(m.Name, mtLower) {
					hasMT = true
					break
				}
			}
			if !hasMT {
				continue
			}
		}
		if needAccelCheck {
			accels := c.listAcceleratorTypesInZone(ctx, z)
			if _, ok := accels[gpuLower]; !ok {
				continue
			}
		}
		c.Zone = z
		return z, nil
	}
	c.Zone = candidates[0]
	return c.Zone, nil
}

// GetStatus returns the live Compute Engine instance status.
func (c *Client) GetStatus(ctx context.Context, name string) (*InstanceStatus, error) {
	if c.Zone == "" {
		vms, err := c.listAllInstances(ctx)
		if err != nil {
			return nil, err
		}
		for _, vm := range vms {
			if vm.Name == name && (c.Region == "" || RegionFromZone(vm.Zone) == c.Region) {
				c.Zone = vm.Zone
				break
			}
		}
		if c.Zone == "" {
			for _, vm := range vms {
				if vm.Name == name {
					c.Zone = vm.Zone
					break
				}
			}
		}
		if c.Zone == "" {
			return &InstanceStatus{
				Provider: "gcp",
				Exists:   false,
				Name:     name,
				Project:  c.Project,
				Zone:     "",
				Status:   "NOT_FOUND",
			}, nil
		}
	}
	url := fmt.Sprintf("%s/projects/%s/zones/%s/instances/%s", computeBaseURL, c.Project, c.Zone, name)
	var inst gceInstanceResp
	code, err := c.doJSON(ctx, http.MethodGet, url, nil, &inst)
	if err != nil {
		return nil, err
	}
	if code == http.StatusNotFound {
		return &InstanceStatus{
			Provider: "gcp",
			Exists:   false,
			Name:     name,
			Project:  c.Project,
			Zone:     c.Zone,
			Status:   "NOT_FOUND",
		}, nil
	}
	mt := shortName(inst.MachineType)
	gpu := ""
	gpuCount := 0
	if len(inst.GuestAccelerators) > 0 {
		gpu = shortName(inst.GuestAccelerators[0].AcceleratorType)
		gpuCount = inst.GuestAccelerators[0].AcceleratorCount
	}
	var extIP, intIP, netTier string
	if len(inst.NetworkInterfaces) > 0 {
		intIP = inst.NetworkInterfaces[0].NetworkIP
		if len(inst.NetworkInterfaces[0].AccessConfigs) > 0 {
			extIP = inst.NetworkInterfaces[0].AccessConfigs[0].NatIP
			netTier = inst.NetworkInterfaces[0].AccessConfigs[0].NetworkTier
		}
	}
	isSpot := inst.Scheduling.ProvisioningModel == "SPOT" || inst.Scheduling.Preemptible
	lastStart := normalizeRFC3339(inst.LastStartTimestamp)
	estHourly := c.estimateInstanceHourlyUSD(ctx, c.Zone, mt, gpu, gpuCount, isSpot)
	return &InstanceStatus{
		Provider:      "gcp",
		Exists:        true,
		Name:          inst.Name,
		Project:       c.Project,
		Zone:          c.Zone,
		MachineType:   mt,
		GPUType:       gpu,
		Spot:          isSpot,
		Status:        inst.Status,
		ExternalIP:    extIP,
		InternalIP:    intIP,
		NetworkTier:   netTier,
		EstHourlyUSD:  estHourly,
		LastStartTime: lastStart,
	}, nil
}

func normalizeRFC3339(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t.UTC().Format(time.RFC3339)
	}
	return s
}

// BuildStartupScript renders the embedded Ubuntu bootstrap script with env vars.
func BuildStartupScript(env *config.Env) (string, error) {
	raw, err := cloudrig.Files.ReadFile("lib/bootstrap.sh")
	if err != nil {
		return "", fmt.Errorf("read embedded bootstrap.sh: %w", err)
	}
	header := fmt.Sprintf(`#!/usr/bin/env bash
export CLOUDRIG_TS_AUTH_KEY=%q
export CLOUDRIG_TS_HOSTNAME=%q
export CLOUDRIG_IDLE_MIN=%q
export CLOUDRIG_MAX_SESSION_HOURS=%q
export CLOUDRIG_SUNSHINE_USER=%q
export CLOUDRIG_SUNSHINE_PASS=%q
export CLOUDRIG_GAME_RES=%q
`,
		env.Get("TAILSCALE_AUTH_KEY"),
		env.Get("TAILSCALE_HOSTNAME"),
		env.Get("GAME_IDLE_MIN"),
		env.Get("GAME_MAX_SESSION_HOURS"),
		env.Get("SUNSHINE_USER"),
		env.Get("SUNSHINE_PASS"),
		env.Get("GAME_RES"),
	)
	return header + "\n" + string(raw), nil
}

func escapePowerShellSingleQuoted(s string) string {
	s = strings.Map(func(r rune) rune {
		if r == '\r' || r == '\n' || r == 0 {
			return -1
		}
		return r
	}, s)
	return strings.ReplaceAll(s, "'", "''")
}

func shellSingleQuote(s string) string {
	s = strings.Map(func(r rune) rune {
		if r == '\r' || r == '\n' || r == 0 {
			return -1
		}
		return r
	}, s)
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// BuildWindowsReinstallScript returns a Linux startup script that converts the
// freshly booted Ubuntu 22.04 VM into Windows 11 Pro using bin456789/reinstall
// (avoiding cloud Windows Server license fees).
//
// If WIN_DD_IMAGE_URL is configured, it runs Feature 2 (`reinstall.sh dd --img=...`).
// Otherwise, it runs unattended official Windows 11 Pro ISO installation
// (`reinstall.sh windows --image-name="Windows 11 Pro" --lang=en-us`).
func BuildWindowsReinstallScript(env *config.Env, isGCP bool) string {
	ddURL := strings.TrimSpace(env.Get("WIN_DD_IMAGE_URL"))
	isoURL := strings.TrimSpace(env.Get("WIN_ISO_URL"))
	winPass := cmp.Or(
		strings.TrimSpace(env.Get("WIN_PASSWORD")),
		strings.TrimSpace(env.Get("SUNSHINE_PASS")),
		"CloudRig2026!",
	)

	var b strings.Builder
	b.WriteString("#!/usr/bin/env bash\n")
	b.WriteString("set -euxo pipefail\n")
	b.WriteString("exec > >(tee -a /var/log/cloudrig-reinstall.log) 2>&1\n")
	b.WriteString("if [ -f /root/.cloudrig-reinstall-started ]; then exit 0; fi\n")
	b.WriteString("touch /root/.cloudrig-reinstall-started\n")
	b.WriteString("echo '[cloudrig] Starting Windows 11 Pro conversion via bin456789/reinstall...'\n")
	b.WriteString("cd /root\n")
	b.WriteString("curl -fsSLO https://raw.githubusercontent.com/bin456789/reinstall/main/reinstall.sh || wget -O reinstall.sh https://raw.githubusercontent.com/bin456789/reinstall/main/reinstall.sh\n")
	b.WriteString("chmod +x /root/reinstall.sh\n")

	if ddURL != "" {
		// Feature 2: DD raw/vhd/gz/xz/zst Windows 11 Pro image directly to hard disk
		b.WriteString("echo '[cloudrig] Running reinstall.sh dd mode...'\n")
		fmt.Fprintf(&b, "bash /root/reinstall.sh dd --img=%s --password=%s --allow-ping --no-lockout-threshold\n",
			shellSingleQuote(ddURL),
			shellSingleQuote(winPass),
		)
	} else {
		// Unattended official Windows 11 Pro ISO install (auto-bypasses TPM/CPU & injects VirtIO/cloud drivers)
		// Note: --no-lockout-threshold is DD-only in bin456789/reinstall and must NOT be passed to windows mode.
		b.WriteString("echo '[cloudrig] Running reinstall.sh windows mode (Windows 11 Pro)...'\n")
		args := []string{
			"windows",
			`--image-name='Windows 11 Pro'`,
			"--lang=en-us",
			"--password=" + shellSingleQuote(winPass),
			"--allow-ping",
		}
		if isoURL != "" {
			args = append(args, "--iso="+shellSingleQuote(isoURL))
		}
		if isGCP {
			// Avoids UEFI WinPE reboot loops on GCP with modern Windows 11 ISOs
			args = append(args, "--force-boot-mode", "bios")
		}
		fmt.Fprintf(&b, "bash /root/reinstall.sh %s\n", strings.Join(args, " "))
	}

	b.WriteString("echo '[cloudrig] reinstall.sh staged successfully — rebooting into Windows 11 Pro installer...'\n")
	b.WriteString("sync\n")
	b.WriteString("reboot\n")
	return b.String()
}

// buildWindowsWatchdogInstallSnippet renders a PowerShell snippet that installs
// CloudRig's Layer-2 3-signal idle & max-session watchdog script and registers
// the 1-minute `CloudRigIdleWatchdog` Windows scheduled task.
//
// Mirrors lib/bootstrap.sh:
//   - Boot grace window: 20 minutes (resets idle counter while warming up)
//   - Hard max-session cap: GAME_MAX_SESSION_HOURS (0 disables)
//   - Signal 1 (Streaming):   Tailscale outbound delta >= 204800 bytes/min (200 KB/min)
//   - Signal 2 (Downloading): WAN default-route inbound delta >= 10485760 bytes/min (10 MB/min)
//   - Signal 3 (Installing):  Steam appmanifest StateFlags & 1024 with writes in last 10 min
func buildWindowsWatchdogInstallSnippet(env *config.Env) string {
	idleMin := env.GetInt("GAME_IDLE_MIN", 15)
	if idleMin < 0 {
		idleMin = 0
	}
	maxHours := env.GetInt("GAME_MAX_SESSION_HOURS", 6)
	if maxHours < 0 {
		maxHours = 0
	}

	var b strings.Builder
	b.WriteString("# Install CloudRig Layer-2 3-signal idle & max-session watchdog\n")
	b.WriteString("$crDir = 'C:\\ProgramData\\CloudRig'\n")
	b.WriteString("New-Item -ItemType Directory -Force -Path $crDir | Out-Null\n")
	fmt.Fprintf(&b, "Set-Content -Path (Join-Path $crDir 'watchdog.conf') -Value @('IDLE_LIMIT=%d','MAX_SESSION_HOURS=%d','BOOT_GRACE=20') -Encoding UTF8\n", idleMin, maxHours)
	b.WriteString("$watchdogScript = @'\n")
	b.WriteString("$ErrorActionPreference = 'SilentlyContinue'\n")
	b.WriteString("$crDir = 'C:\\ProgramData\\CloudRig'\n")
	b.WriteString("$stateDir = Join-Path $crDir 'watchdog-state'\n")
	b.WriteString("$logFile = Join-Path $crDir 'watchdog.log'\n")
	b.WriteString("New-Item -ItemType Directory -Force -Path $stateDir | Out-Null\n")
	b.WriteString("$idleLimit = 15\n")
	b.WriteString("$maxSessionHours = 6\n")
	b.WriteString("$bootGrace = 20\n")
	b.WriteString("$txThreshold = 204800\n")
	b.WriteString("$rxThreshold = 10485760\n")
	b.WriteString("$steamQuietMin = 10\n")
	b.WriteString("$confPath = Join-Path $crDir 'watchdog.conf'\n")
	b.WriteString("if (Test-Path $confPath) {\n")
	b.WriteString("  foreach ($line in Get-Content $confPath) {\n")
	b.WriteString("    if ($line -match '^IDLE_LIMIT=(\\d+)$') { $idleLimit = [int]$Matches[1] }\n")
	b.WriteString("    elseif ($line -match '^MAX_SESSION_HOURS=(\\d+)$') { $maxSessionHours = [int]$Matches[1] }\n")
	b.WriteString("    elseif ($line -match '^BOOT_GRACE=(\\d+)$') { $bootGrace = [int]$Matches[1] }\n")
	b.WriteString("  }\n")
	b.WriteString("}\n")
	b.WriteString("function Write-WatchdogLog([string]$msg) {\n")
	b.WriteString("  $ts = (Get-Date).ToUniversalTime().ToString('o')\n")
	b.WriteString("  Add-Content -Path $logFile -Value \"[$ts] $msg\" -ErrorAction SilentlyContinue\n")
	b.WriteString("}\n")
	b.WriteString("# Hard max-session cap\n")
	b.WriteString("$uptimeSec = 0\n")
	b.WriteString("try {\n")
	b.WriteString("  $os = Get-CimInstance -ClassName Win32_OperatingSystem -ErrorAction Stop\n")
	b.WriteString("  $uptimeSec = [int][Math]::Floor(((Get-Date) - $os.LastBootUpTime).TotalSeconds)\n")
	b.WriteString("} catch {\n")
	b.WriteString("  $uptimeSec = [int][Math]::Floor([Environment]::TickCount64 / 1000.0)\n")
	b.WriteString("}\n")
	b.WriteString("if ($uptimeSec -lt 0) { $uptimeSec = 0 }\n")
	b.WriteString("$uptimeMin = [int][Math]::Floor($uptimeSec / 60.0)\n")
	b.WriteString("if ($maxSessionHours -gt 0 -and $uptimeSec -ge ($maxSessionHours * 3600)) {\n")
	b.WriteString("  Write-WatchdogLog \"Max session limit (${maxSessionHours}h) reached. Powering off.\"\n")
	b.WriteString("  & shutdown.exe /s /t 0 /f /c 'cloudrig max session cap'\n")
	b.WriteString("  exit 0\n")
	b.WriteString("}\n")
	b.WriteString("# 20-minute boot grace period\n")
	b.WriteString("if ($uptimeMin -lt $bootGrace) {\n")
	b.WriteString("  Set-Content -Path (Join-Path $stateDir 'idle.txt') -Value '0' -Encoding Ascii\n")
	b.WriteString("  exit 0\n")
	b.WriteString("}\n")
	b.WriteString("if ($idleLimit -le 0) { exit 0 }\n")
	b.WriteString("function Get-Delta([string]$key, [Int64]$nowVal) {\n")
	b.WriteString("  $p = Join-Path $stateDir ($key + '.txt')\n")
	b.WriteString("  $prev = $nowVal\n")
	b.WriteString("  if (Test-Path $p) {\n")
	b.WriteString("    $raw = (Get-Content $p -Raw).Trim()\n")
	b.WriteString("    [Int64]$parsed = 0\n")
	b.WriteString("    if ([Int64]::TryParse($raw, [ref]$parsed)) { $prev = $parsed }\n")
	b.WriteString("  }\n")
	b.WriteString("  Set-Content -Path $p -Value ([string]$nowVal) -Encoding Ascii\n")
	b.WriteString("  $d = $nowVal - $prev\n")
	b.WriteString("  if ($d -lt 0) { $d = 0 }\n")
	b.WriteString("  return $d\n")
	b.WriteString("}\n")
	b.WriteString("# Signal 1: Tailscale outbound streaming bytes\n")
	b.WriteString("[Int64]$txNow = 0\n")
	b.WriteString("$tsAdapters = Get-NetAdapter | Where-Object { $_.Name -like '*Tailscale*' -or $_.InterfaceDescription -like '*Tailscale*' }\n")
	b.WriteString("foreach ($ad in $tsAdapters) {\n")
	b.WriteString("  $st = Get-NetAdapterStatistics -Name $ad.Name\n")
	b.WriteString("  if ($st) { $txNow += [Int64]$st.SentBytes }\n")
	b.WriteString("}\n")
	b.WriteString("# Signal 2: WAN default-route inbound download bytes\n")
	b.WriteString("[Int64]$rxNow = 0\n")
	b.WriteString("$defRoute = Get-NetRoute -DestinationPrefix '0.0.0.0/0' | Sort-Object { $_.RouteMetric + $_.InterfaceMetric } | Select-Object -First 1\n")
	b.WriteString("if ($defRoute) {\n")
	b.WriteString("  $wanAd = Get-NetAdapter -InterfaceIndex $defRoute.InterfaceIndex\n")
	b.WriteString("  if ($wanAd) {\n")
	b.WriteString("    $st = Get-NetAdapterStatistics -Name $wanAd.Name\n")
	b.WriteString("    if ($st) { $rxNow = [Int64]$st.ReceivedBytes }\n")
	b.WriteString("  }\n")
	b.WriteString("}\n")
	b.WriteString("if ($rxNow -eq 0) {\n")
	b.WriteString("  $wanFallback = Get-NetAdapter | Where-Object { $_.Status -eq 'Up' -and $_.Name -notlike '*Tailscale*' -and $_.InterfaceDescription -notlike '*Tailscale*' }\n")
	b.WriteString("  foreach ($ad in $wanFallback) {\n")
	b.WriteString("    $st = Get-NetAdapterStatistics -Name $ad.Name\n")
	b.WriteString("    if ($st -and [Int64]$st.ReceivedBytes -gt $rxNow) { $rxNow = [Int64]$st.ReceivedBytes }\n")
	b.WriteString("  }\n")
	b.WriteString("}\n")
	b.WriteString("# Signal 3: Active Steam downloads/unpacking (StateFlags & 1024 + recent file writes)\n")
	b.WriteString("function Test-SteamWorking {\n")
	b.WriteString("  $libs = New-Object System.Collections.Generic.HashSet[string]([System.StringComparer]::OrdinalIgnoreCase)\n")
	b.WriteString("  foreach ($cand in @('C:\\Program Files (x86)\\Steam','C:\\Program Files\\Steam')) {\n")
	b.WriteString("    if (Test-Path $cand) { [void]$libs.Add($cand) }\n")
	b.WriteString("    $vdf = Join-Path $cand 'steamapps\\libraryfolders.vdf'\n")
	b.WriteString("    if (-not (Test-Path $vdf)) { $vdf = Join-Path $cand 'config\\libraryfolders.vdf' }\n")
	b.WriteString("    if (Test-Path $vdf) {\n")
	b.WriteString("      foreach ($l in Get-Content $vdf) {\n")
	b.WriteString("        if ($l -match '\"path\"\\s+\"([^\"]+)\"') {\n")
	b.WriteString("          $p = $Matches[1] -replace '\\\\\\\\', '\\'\n")
	b.WriteString("          if (Test-Path $p) { [void]$libs.Add($p) }\n")
	b.WriteString("        }\n")
	b.WriteString("      }\n")
	b.WriteString("    }\n")
	b.WriteString("  }\n")
	b.WriteString("  foreach ($drv in (Get-PSDrive -PSProvider FileSystem | Where-Object { $_.Root -ne 'C:\\' })) {\n")
	b.WriteString("    foreach ($sub in @('SteamLibrary','Games','Steam')) {\n")
	b.WriteString("      $p = Join-Path $drv.Root $sub\n")
	b.WriteString("      if (Test-Path $p) { [void]$libs.Add($p) }\n")
	b.WriteString("    }\n")
	b.WriteString("  }\n")
	b.WriteString("  $cutoff = (Get-Date).AddMinutes(-$steamQuietMin)\n")
	b.WriteString("  foreach ($lib in $libs) {\n")
	b.WriteString("    $appsDir = Join-Path $lib 'steamapps'\n")
	b.WriteString("    if (-not (Test-Path $appsDir)) { continue }\n")
	b.WriteString("    foreach ($acf in (Get-ChildItem -Path $appsDir -Filter 'appmanifest_*.acf' -File)) {\n")
	b.WriteString("      $raw = Get-Content -Path $acf.FullName -Raw\n")
	b.WriteString("      if ($raw -match '\"StateFlags\"\\s+\"(\\d+)\"') {\n")
	b.WriteString("        $flags = [int]$Matches[1]\n")
	b.WriteString("        if (($flags -band 1024) -ne 0) {\n")
	b.WriteString("          foreach ($subDir in @('downloading','common')) {\n")
	b.WriteString("            $target = Join-Path $appsDir $subDir\n")
	b.WriteString("            if (Test-Path $target) {\n")
	b.WriteString("              $recent = Get-ChildItem -Path $target -Recurse -File | Where-Object { $_.LastWriteTime -ge $cutoff } | Select-Object -First 1\n")
	b.WriteString("              if ($recent) { return $true }\n")
	b.WriteString("            }\n")
	b.WriteString("          }\n")
	b.WriteString("        }\n")
	b.WriteString("      }\n")
	b.WriteString("    }\n")
	b.WriteString("  }\n")
	b.WriteString("  return $false\n")
	b.WriteString("}\n")
	b.WriteString("$txDelta = Get-Delta 'tx' $txNow\n")
	b.WriteString("$rxDelta = Get-Delta 'rx' $rxNow\n")
	b.WriteString("$streaming = $txDelta -ge $txThreshold\n")
	b.WriteString("$downloading = $rxDelta -ge $rxThreshold\n")
	b.WriteString("$installing = Test-SteamWorking\n")
	b.WriteString("$idleFile = Join-Path $stateDir 'idle.txt'\n")
	b.WriteString("$idle = 0\n")
	b.WriteString("if (Test-Path $idleFile) {\n")
	b.WriteString("  [int]$parsedIdle = 0\n")
	b.WriteString("  if ([int]::TryParse((Get-Content $idleFile -Raw).Trim(), [ref]$parsedIdle)) { $idle = $parsedIdle }\n")
	b.WriteString("}\n")
	b.WriteString("if ($streaming -or $downloading -or $installing) { $idle = 0 } else { $idle++ }\n")
	b.WriteString("Set-Content -Path $idleFile -Value ([string]$idle) -Encoding Ascii\n")
	b.WriteString("Write-WatchdogLog \"tx=${txDelta}B rx=${rxDelta}B streaming=$streaming downloading=$downloading installing=$installing idle=${idle}/${idleLimit}\"\n")
	b.WriteString("if ($idle -ge $idleLimit) {\n")
	b.WriteString("  Write-WatchdogLog \"Idle limit (${idleLimit}m) reached with no stream, download, or Steam install. Powering off.\"\n")
	b.WriteString("  & shutdown.exe /s /t 0 /f /c 'cloudrig idle watchdog'\n")
	b.WriteString("}\n")
	b.WriteString("'@\n")
	b.WriteString("Set-Content -Path (Join-Path $crDir 'idle-watchdog.ps1') -Value $watchdogScript -Encoding UTF8\n")
	b.WriteString("schtasks /Create /TN 'CloudRigIdleWatchdog' /SC MINUTE /MO 1 /RU SYSTEM /RL HIGHEST /F /TR 'powershell.exe -NoProfile -NonInteractive -WindowStyle Hidden -ExecutionPolicy Bypass -File C:\\ProgramData\\CloudRig\\idle-watchdog.ps1' 2>$null | Out-Null\n")
	return b.String()
}

// BuildWindowsBootScript returns a lightweight PowerShell startup snippet for
// pre-baked Windows gaming images to ensure Tailscale, Sunshine, and the
// Layer-2 3-signal idle/max-session watchdog are running.
func BuildWindowsBootScript(env *config.Env) string {
	tsKey := escapePowerShellSingleQuoted(strings.TrimSpace(env.Get("TAILSCALE_AUTH_KEY")))
	tsHost := escapePowerShellSingleQuoted(cmp.Or(strings.TrimSpace(env.Get("TAILSCALE_HOSTNAME")), "cloudrig-box"))
	var b strings.Builder
	b.WriteString("Start-Service -Name 'Tailscale' -ErrorAction SilentlyContinue\n")
	if tsKey != "" {
		fmt.Fprintf(&b, "& 'C:\\Program Files\\Tailscale\\tailscale.exe' up --authkey='%s' --hostname='%s' --unattended 2>$null\n", tsKey, tsHost)
	}
	b.WriteString("Start-Service -Name 'SunshineService' -ErrorAction SilentlyContinue\n")
	b.WriteString(buildWindowsWatchdogInstallSnippet(env))
	return b.String()
}

// BuildWindowsBootstrapScript returns a complete automated PowerShell gaming
// bootstrap script for Windows 11 Pro cloud VMs:
//   - High Performance power plan (disables sleep/monitor timeout/hibernation)
//   - Windows Firewall rules for Sunshine/Moonlight + RDP
//   - NVIDIA GPU / GRID Driver (DCH Win11 64-bit)
//   - Virtual Display Driver (headless monitor for Moonlight/Sunshine)
//   - Visual C++ 2015-2022 x64 & DirectX End-User Runtimes
//   - VB-Audio Virtual Cable (headless game audio)
//   - Tailscale VPN auto-join
//   - Sunshine game streaming server (NVIDIA NVENC configured)
//   - Steam client
func BuildWindowsBootstrapScript(env *config.Env) string {
	tsKey := escapePowerShellSingleQuoted(strings.TrimSpace(env.Get("TAILSCALE_AUTH_KEY")))
	tsHost := escapePowerShellSingleQuoted(cmp.Or(strings.TrimSpace(env.Get("TAILSCALE_HOSTNAME")), "cloudrig-box"))
	sunUser := escapePowerShellSingleQuoted(cmp.Or(strings.TrimSpace(env.Get("SUNSHINE_USER")), "cloudrig"))
	sunPass := escapePowerShellSingleQuoted(cmp.Or(strings.TrimSpace(env.Get("SUNSHINE_PASS")), "cloudrig-pass"))

	var b strings.Builder
	b.WriteString("$ErrorActionPreference = 'Continue'\n")
	b.WriteString("Start-Transcript -Path 'C:\\cloudrig-bootstrap.log' -Append -ErrorAction SilentlyContinue\n")
	b.WriteString("[Net.ServicePointManager]::SecurityProtocol = [Net.SecurityProtocolType]::Tls12\n")
	b.WriteString("$tmpDir = 'C:\\Windows\\Temp\\cloudrig'\n")
	b.WriteString("New-Item -ItemType Directory -Force -Path $tmpDir | Out-Null\n")

	b.WriteString("# 1. High Performance power plan & disable sleep/hibernation\n")
	b.WriteString("powercfg /setactive 8c5e7fda-e8bf-4a96-9a85-a6e23a8c635c 2>$null\n")
	b.WriteString("powercfg /change monitor-timeout-ac 0 2>$null\n")
	b.WriteString("powercfg /change standby-timeout-ac 0 2>$null\n")
	b.WriteString("powercfg /h off 2>$null\n")

	b.WriteString("# 2. Open Windows Firewall for Sunshine/Moonlight & RDP\n")
	b.WriteString("New-NetFirewallRule -DisplayName 'CloudRig Sunshine TCP' -Direction Inbound -Protocol TCP -LocalPort 47984-47990 -Action Allow -ErrorAction SilentlyContinue | Out-Null\n")
	b.WriteString("New-NetFirewallRule -DisplayName 'CloudRig Sunshine UDP' -Direction Inbound -Protocol UDP -LocalPort 47998-48010 -Action Allow -ErrorAction SilentlyContinue | Out-Null\n")
	b.WriteString("New-NetFirewallRule -DisplayName 'CloudRig RDP' -Direction Inbound -Protocol TCP -LocalPort 3389 -Action Allow -ErrorAction SilentlyContinue | Out-Null\n")

	b.WriteString("# 3. Install NVIDIA GPU / GRID Driver for Windows 11 if missing\n")
	b.WriteString("if (-not (Get-Command nvidia-smi -ErrorAction SilentlyContinue)) {\n")
	b.WriteString("  $nvExe = Join-Path $tmpDir 'nvidia-grid-win11.exe'\n")
	b.WriteString("  Invoke-WebRequest -Uri 'https://storage.googleapis.com/nvidia-drivers-us-public/GRID/vGPU17.4/553.24_grid_win10_win11_server2022_dch_64bit_international.exe' -OutFile $nvExe -UseBasicParsing\n")
	b.WriteString("  Start-Process $nvExe -Wait -ArgumentList '-s -noreboot'\n")
	b.WriteString("}\n")

	b.WriteString("# 4. Install Virtual Display Driver (headless monitor for Moonlight/Sunshine)\n")
	b.WriteString("if (-not (Test-Path 'C:\\IddSampleDriver')) {\n")
	b.WriteString("  $vddExe = Join-Path $tmpDir 'vdd-setup.exe'\n")
	b.WriteString("  Invoke-WebRequest -Uri 'https://github.com/VirtualDrivers/Virtual-Display-Driver/releases/latest/download/Virtual.Display.Driver-v24.12.24-setup-x64.exe' -OutFile $vddExe -UseBasicParsing\n")
	b.WriteString("  Start-Process $vddExe -Wait -ArgumentList '/VERYSILENT /NORESTART'\n")
	b.WriteString("}\n")

	b.WriteString("# 5. Install Gaming Runtimes (Visual C++ 2015-2022 x64 & DirectX)\n")
	b.WriteString("$vcExe = Join-Path $tmpDir 'vc_redist.x64.exe'\n")
	b.WriteString("Invoke-WebRequest -Uri 'https://aka.ms/vs/17/release/vc_redist.x64.exe' -OutFile $vcExe -UseBasicParsing\n")
	b.WriteString("Start-Process $vcExe -Wait -ArgumentList '/install /quiet /norestart'\n")
	b.WriteString("$dxExe = Join-Path $tmpDir 'dxwebsetup.exe'\n")
	b.WriteString("Invoke-WebRequest -Uri 'https://download.microsoft.com/download/1/7/1/1718CCC4-6315-4D8E-9543-8E28A4E18C4C/dxwebsetup.exe' -OutFile $dxExe -UseBasicParsing\n")
	b.WriteString("Start-Process $dxExe -Wait -ArgumentList '/Q'\n")

	b.WriteString("# 6. Install VB-Audio Virtual Cable (headless game audio)\n")
	b.WriteString("$vbZip = Join-Path $tmpDir 'vbcable.zip'\n")
	b.WriteString("$vbDir = Join-Path $tmpDir 'vbcable'\n")
	b.WriteString("if (-not (Test-Path $vbDir)) {\n")
	b.WriteString("  Invoke-WebRequest -Uri 'https://download.vb-audio.com/Download_CABLE/VBCABLE_Driver_Pack43.zip' -OutFile $vbZip -UseBasicParsing\n")
	b.WriteString("  Expand-Archive -Path $vbZip -DestinationPath $vbDir -Force\n")
	b.WriteString("  $vbSetup = Join-Path $vbDir 'VBCABLE_Setup_x64.exe'\n")
	b.WriteString("  if (Test-Path $vbSetup) { Start-Process $vbSetup -Wait -ArgumentList '-i -h' }\n")
	b.WriteString("}\n")

	b.WriteString("# 7. Install Tailscale if missing\n")
	b.WriteString("if (-not (Test-Path 'C:\\Program Files\\Tailscale\\tailscale.exe')) {\n")
	b.WriteString("  $tsMsi = Join-Path $tmpDir 'tailscale.msi'\n")
	b.WriteString("  Invoke-WebRequest -Uri 'https://pkgs.tailscale.com/stable/tailscale-setup-latest-amd64.msi' -OutFile $tsMsi -UseBasicParsing\n")
	b.WriteString("  Start-Process msiexec.exe -Wait -ArgumentList \"/i `\"$tsMsi`\" /qn /norestart\"\n")
	b.WriteString("}\n")
	b.WriteString("Start-Service -Name 'Tailscale' -ErrorAction SilentlyContinue\n")
	if tsKey != "" {
		fmt.Fprintf(&b, "& 'C:\\Program Files\\Tailscale\\tailscale.exe' up --authkey='%s' --hostname='%s' --unattended 2>$null\n", tsKey, tsHost)
	}

	b.WriteString("# 8. Install Sunshine game streaming server\n")
	b.WriteString("if (-not (Test-Path 'C:\\Program Files\\Sunshine\\sunshine.exe')) {\n")
	b.WriteString("  $sunExe = Join-Path $tmpDir 'sunshine-installer.exe'\n")
	b.WriteString("  Invoke-WebRequest -Uri 'https://github.com/LizardByte/Sunshine/releases/latest/download/sunshine-windows-installer.exe' -OutFile $sunExe -UseBasicParsing\n")
	b.WriteString("  Start-Process $sunExe -Wait -ArgumentList '/S'\n")
	b.WriteString("}\n")
	b.WriteString("$sunConfDir = 'C:\\Program Files\\Sunshine\\config'\n")
	b.WriteString("if (Test-Path $sunConfDir) {\n")
	b.WriteString("  Set-Content -Path (Join-Path $sunConfDir 'sunshine.conf') -Value @('origin_web_ui_allowed = wan','packet_size = 1024','csrf_allowed_origins = *','adapter_name = NVIDIA') -Encoding Ascii\n")
	b.WriteString("}\n")
	b.WriteString("if (Test-Path 'C:\\Program Files\\Sunshine\\sunshine.exe') {\n")
	fmt.Fprintf(&b, "  & 'C:\\Program Files\\Sunshine\\sunshine.exe' --creds '%s' '%s' 2>$null\n", sunUser, sunPass)
	b.WriteString("}\n")
	b.WriteString("Restart-Service -Name 'SunshineService' -ErrorAction SilentlyContinue\n")

	b.WriteString("# 9. Install Steam client\n")
	b.WriteString("if (-not (Test-Path 'C:\\Program Files (x86)\\Steam\\steam.exe')) {\n")
	b.WriteString("  $steamExe = Join-Path $tmpDir 'SteamSetup.exe'\n")
	b.WriteString("  Invoke-WebRequest -Uri 'https://cdn.fastly.steamstatic.com/client/installer/SteamSetup.exe' -OutFile $steamExe -UseBasicParsing\n")
	b.WriteString("  Start-Process $steamExe -Wait -ArgumentList '/S'\n")
	b.WriteString("}\n")

	b.WriteString("# 10. Initialize or extend persistent secondary Games disk (if attached)\n")
	b.WriteString("Get-Disk | Where-Object { $_.Number -gt 0 -and $_.OperationalStatus -eq 'Online' } | ForEach-Object {\n")
	b.WriteString("  if ($_.PartitionStyle -eq 'RAW') {\n")
	b.WriteString("    Initialize-Disk -Number $_.Number -PartitionStyle GPT -PassThru | New-Partition -AssignDriveLetter -UseMaximumSize | Format-Volume -FileSystem NTFS -NewFileSystemLabel 'Games' -Confirm:$false | Out-Null\n")
	b.WriteString("  } else {\n")
	b.WriteString("    $part = Get-Partition -DiskNumber $_.Number | Where-Object { $_.Type -eq 'Basic' } | Select-Object -Last 1\n")
	b.WriteString("    if ($part) {\n")
	b.WriteString("      $max = (Get-PartitionSupportedSize -DiskNumber $_.Number -PartitionNumber $part.PartitionNumber).SizeMax\n")
	b.WriteString("      if ($max -gt $part.Size) { Resize-Partition -DiskNumber $_.Number -PartitionNumber $part.PartitionNumber -Size $max -ErrorAction SilentlyContinue }\n")
	b.WriteString("    }\n")
	b.WriteString("  }\n")
	b.WriteString("}\n")

	b.WriteString("# 11. Register native Windows startup task so baked Custom Images auto-join Tailscale & start Sunshine on every boot\n")
	b.WriteString("$crDir = 'C:\\ProgramData\\CloudRig'\n")
	b.WriteString("New-Item -ItemType Directory -Force -Path $crDir | Out-Null\n")
	b.WriteString("$bootScript = @'\n")
	b.WriteString("try {\n")
	b.WriteString("  $meta = Invoke-RestMethod -Headers @{'Metadata-Flavor'='Google'} -Uri 'http://metadata.google.internal/computeMetadata/v1/instance/attributes/windows-startup-script-ps1' -TimeoutSec 5 -ErrorAction Stop\n")
	b.WriteString("  if ($meta) { Invoke-Expression $meta }\n")
	b.WriteString("} catch {\n")
	b.WriteString("  Start-Service -Name 'Tailscale' -ErrorAction SilentlyContinue\n")
	b.WriteString("  Start-Service -Name 'SunshineService' -ErrorAction SilentlyContinue\n")
	b.WriteString("}\n")
	b.WriteString("'@\n")
	b.WriteString("Set-Content -Path (Join-Path $crDir 'boot.ps1') -Value $bootScript -Encoding UTF8\n")
	b.WriteString("schtasks /Create /TN 'CloudRigBoot' /SC ONSTART /RU SYSTEM /RL HIGHEST /F /TR 'powershell.exe -NoProfile -ExecutionPolicy Bypass -File C:\\ProgramData\\CloudRig\\boot.ps1' 2>$null | Out-Null\n")

	b.WriteString("# 12. Install 3-signal idle & max-session watchdog scheduled task\n")
	b.WriteString(buildWindowsWatchdogInstallSnippet(env))

	b.WriteString("Set-Content -Path 'C:\\cloudrig-ready' -Value (Get-Date -Format o)\n")
	b.WriteString("Stop-Transcript -ErrorAction SilentlyContinue\n")
	return b.String()
}

// CreateInstance creates a new GCP Spot (or Standard) GPU VM, supporting:
//   - Linux mode: automated Ubuntu 22.04 + NVIDIA + Sunshine + Steam
//   - Windows mode (default): boots Ubuntu 22.04 (no Windows Server license fee)
//     and runs bin456789/reinstall (Feature 2 DD image or official Windows 11 Pro ISO)
//     with full Windows 11 Pro gaming drivers bootstrap metadata
//   - Windows mode (GCP_CUSTOM_IMAGE set): boots the pre-baked custom Windows image
func (c *Client) CreateInstance(ctx context.Context, env *config.Env) error {
	name := env.Get("GCP_INSTANCE_NAME")
	mt := env.Get("GCP_MACHINE_TYPE")
	gpuType := env.Get("GCP_GPU_TYPE")
	if c.Zone == "" {
		if _, err := c.ResolveZoneForMachine(ctx, mt, gpuType); err != nil {
			return err
		}
	}
	diskGB := env.GetInt("GCP_DISK_GB", 60)
	gamesDiskGB := env.GetInt("GCP_GAMES_DISK_GB", 100)
	diskType := env.Get("GCP_DISK_TYPE")
	netTier := env.Get("GCP_NETWORK_TIER")
	useSpot := env.Get("GCP_SPOT") != "0"
	isWindows := strings.EqualFold(strings.TrimSpace(env.Get("VM_OS_MODE")), "windows")

	sourceImage := "projects/ubuntu-os-cloud/global/images/family/ubuntu-2204-lts"
	var metadataItems []map[string]string

	if isWindows {
		customImg := strings.TrimSpace(env.Get("GCP_CUSTOM_IMAGE"))
		if customImg == "" {
			// Boot free Ubuntu 22.04 and convert to Windows 11 Pro via bin456789/reinstall
			sourceImage = "projects/ubuntu-os-cloud/global/images/family/ubuntu-2204-lts"
			metadataItems = append(metadataItems,
				map[string]string{
					"key":   "startup-script",
					"value": BuildWindowsReinstallScript(env, true),
				},
				map[string]string{
					"key":   "windows-startup-script-ps1",
					"value": BuildWindowsBootstrapScript(env),
				},
			)
		} else {
			if strings.Contains(customImg, "/") {
				sourceImage = customImg
			} else {
				sourceImage = fmt.Sprintf("projects/%s/global/images/%s", c.Project, customImg)
			}
			metadataItems = append(metadataItems, map[string]string{
				"key":   "windows-startup-script-ps1",
				"value": BuildWindowsBootScript(env),
			})
		}
	} else {
		startupScript, err := BuildStartupScript(env)
		if err != nil {
			return err
		}
		metadataItems = append(metadataItems, map[string]string{
			"key":   "startup-script",
			"value": startupScript,
		})
	}

	disks := []map[string]any{
		{
			"boot":       true,
			"autoDelete": true,
			"initializeParams": map[string]any{
				"sourceImage": sourceImage,
				"diskSizeGb":  strconv.Itoa(diskGB),
				"diskType":    fmt.Sprintf("zones/%s/diskTypes/%s", c.Zone, diskType),
			},
		},
	}

	// Attach persistent secondary games disk (survives VM deletion)
	if gamesDiskGB > 0 {
		diskSource, err := c.EnsureGamesDisk(ctx, name, gamesDiskGB, diskType)
		if err != nil {
			return fmt.Errorf("ensure persistent games disk: %w", err)
		}
		disks = append(disks, map[string]any{
			"source":     diskSource,
			"deviceName": "cloudrig-games",
			"boot":       false,
			"autoDelete": false,
			"mode":       "READ_WRITE",
		})
	}

	scheduling := map[string]any{
		"onHostMaintenance": "TERMINATE",
		"automaticRestart":  !useSpot,
	}
	if useSpot {
		scheduling["provisioningModel"] = "SPOT"
		scheduling["instanceTerminationAction"] = "STOP"
		scheduling["preemptible"] = true
	} else {
		scheduling["provisioningModel"] = "STANDARD"
	}

	payload := map[string]any{
		"name":        name,
		"machineType": fmt.Sprintf("zones/%s/machineTypes/%s", c.Zone, mt),
		"disks":       disks,
		"networkInterfaces": []map[string]any{
			{
				"network": "global/networks/default",
				"accessConfigs": []map[string]any{
					{
						"name":        "External NAT",
						"type":        "ONE_TO_ONE_NAT",
						"networkTier": netTier,
					},
				},
			},
		},
		"scheduling": scheduling,
		"metadata": map[string]any{
			"items": metadataItems,
		},
		"tags": map[string]any{
			"items": []string{"cloudrig-gaming"},
		},
		"labels": map[string]string{
			"managed-by": managedByLabelValue,
		},
	}

	if !UsesBuiltInGPU(mt) && gpuType != "" {
		accel := gpuType
		if env.Get("GCP_VWS_GPU") == "1" && !strings.HasSuffix(accel, "-vws") {
			accel = accel + "-vws"
		}
		gpuCount := env.GetInt("GCP_GPU_COUNT", 1)
		if gpuCount < 1 {
			gpuCount = 1
		}
		if accels := c.listAcceleratorTypes(ctx); len(accels) > 0 {
			if info, ok := accels[strings.ToLower(gpuType)]; ok && info.MaxCards > 0 && gpuCount > info.MaxCards {
				gpuCount = info.MaxCards
			}
		}
		payload["guestAccelerators"] = []map[string]any{
			{
				"acceleratorType":  fmt.Sprintf("zones/%s/acceleratorTypes/%s", c.Zone, accel),
				"acceleratorCount": gpuCount,
			},
		}
	}

	// Best-effort: attach cloud-side daily stop schedule if configured without blocking VM creation.
	if cron := strings.TrimSpace(env.Get("GCP_DAILY_STOP_CRON")); cron != "" {
		if policyRef, err := c.EnsureDailyStopSchedule(ctx, name, cron, env.Get("GCP_TIMEZONE")); err == nil && policyRef != "" {
			payload["resourcePolicies"] = []string{policyRef}
		}
	}

	url := fmt.Sprintf("%s/projects/%s/zones/%s/instances", computeBaseURL, c.Project, c.Zone)
	var op gceOperation
	if _, err := c.doJSON(ctx, http.MethodPost, url, payload, &op); err != nil {
		return err
	}
	return c.waitOp(ctx, op.Name)
}

// StartInstance boots a stopped GCP VM.
func (c *Client) StartInstance(ctx context.Context, name string) error {
	url := fmt.Sprintf("%s/projects/%s/zones/%s/instances/%s/start", computeBaseURL, c.Project, c.Zone, name)
	var op gceOperation
	if _, err := c.doJSON(ctx, http.MethodPost, url, nil, &op); err != nil {
		return err
	}
	return c.waitOp(ctx, op.Name)
}

// StopInstance stops a running GCP VM (halts GPU billing while keeping disk).
func (c *Client) StopInstance(ctx context.Context, name string) error {
	url := fmt.Sprintf("%s/projects/%s/zones/%s/instances/%s/stop", computeBaseURL, c.Project, c.Zone, name)
	var op gceOperation
	if _, err := c.doJSON(ctx, http.MethodPost, url, nil, &op); err != nil {
		return err
	}
	return c.waitOp(ctx, op.Name)
}

// DeleteInstance permanently removes the GCP VM (boot disk auto-deletes;
// persistent games disk is preserved).
func (c *Client) DeleteInstance(ctx context.Context, name string) error {
	url := fmt.Sprintf("%s/projects/%s/zones/%s/instances/%s", computeBaseURL, c.Project, c.Zone, name)
	var op gceOperation
	code, err := c.doJSON(ctx, http.MethodDelete, url, nil, &op)
	if err != nil {
		return err
	}
	if code == http.StatusNotFound || op.Name == "" {
		return nil
	}
	return c.waitOp(ctx, op.Name)
}

func (c *Client) waitGlobalOp(ctx context.Context, opName string) error {
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, defaultOpTimeout)
		defer cancel()
	}
	url := fmt.Sprintf("%s/projects/%s/global/operations/%s", computeBaseURL, c.Project, opName)
	ticker := time.NewTicker(4 * time.Second)
	defer ticker.Stop()

	for {
		var op gceOperation
		if _, err := c.doJSON(ctx, http.MethodGet, url, nil, &op); err != nil {
			return err
		}
		if op.Status == "DONE" {
			if op.Error != nil && len(op.Error.Errors) > 0 {
				e := op.Error.Errors[0]
				return fmt.Errorf("gcp global operation %s failed (%s): %s", opName, e.Code, e.Message)
			}
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

// GetSerialPortOutput fetches live Serial Port 1 console output directly from
// the GCP Compute API (works without SSH keys or Tailscale during first boot).
func (c *Client) GetSerialPortOutput(ctx context.Context, name string) (string, error) {
	url := fmt.Sprintf("%s/projects/%s/zones/%s/instances/%s/serialPort?port=1", computeBaseURL, c.Project, c.Zone, name)
	var resp struct {
		Contents string `json:"contents"`
	}
	code, err := c.doJSON(ctx, http.MethodGet, url, nil, &resp)
	if err != nil {
		return "", err
	}
	if code == http.StatusNotFound {
		return "", fmt.Errorf("GCP instance %q not found in zone %s", name, c.Zone)
	}
	return resp.Contents, nil
}

// CreateImageFromBootDisk stops the VM (if running) and creates a reusable
// global GCP Custom Image directly from its boot disk (zero local upload).
func (c *Client) CreateImageFromBootDisk(ctx context.Context, instanceName, imageName string) (string, error) {
	st, err := c.GetStatus(ctx, instanceName)
	if err != nil {
		return "", err
	}
	if !st.Exists {
		return "", fmt.Errorf("GCP instance %q does not exist in zone %s", instanceName, c.Zone)
	}
	if st.Status != "TERMINATED" && st.Status != "STOPPED" {
		if err := c.StopInstance(ctx, instanceName); err != nil {
			return "", fmt.Errorf("stop VM before creating custom image: %w", err)
		}
	}
	imageName = strings.TrimSpace(imageName)
	if imageName == "" {
		clean := strings.ToLower(strings.ReplaceAll(instanceName, "_", "-"))
		imageName = fmt.Sprintf("cloudrig-%s-%s", clean, time.Now().UTC().Format("20060102-1504"))
	}
	payload := map[string]any{
		"name":        imageName,
		"sourceDisk":  fmt.Sprintf("zones/%s/disks/%s", c.Zone, instanceName),
		"description": "CloudRig baked custom OS image (Windows/Linux + NVIDIA + Tailscale + Sunshine)",
		"labels": map[string]string{
			"managed-by": managedByLabelValue,
		},
	}
	url := fmt.Sprintf("%s/projects/%s/global/images", computeBaseURL, c.Project)
	var op gceOperation
	if _, err := c.doJSON(ctx, http.MethodPost, url, payload, &op); err != nil {
		return "", err
	}
	if err := c.waitGlobalOp(ctx, op.Name); err != nil {
		return "", err
	}
	return imageName, nil
}

func shortName(resourceURL string) string {
	idx := strings.LastIndex(resourceURL, "/")
	if idx >= 0 && idx+1 < len(resourceURL) {
		return resourceURL[idx+1:]
	}
	return resourceURL
}
