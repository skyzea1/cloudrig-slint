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
	CredFile string
	HTTP     *http.Client

	tokenMu     sync.Mutex
	cachedToken string
	tokenExpiry time.Time
}

// InstanceStatus is the normalized status payload returned to CLI and Rust GUI.
type InstanceStatus struct {
	Provider     string  `json:"provider"`
	Exists       bool    `json:"exists"`
	Name         string  `json:"name"`
	Project      string  `json:"project"`
	Zone         string  `json:"zone"`
	MachineType  string  `json:"machine_type"`
	GPUType      string  `json:"gpu_type"`
	Spot         bool    `json:"spot"`
	Status       string  `json:"status"` // RUNNING | TERMINATED | STAGING | PROVISIONING | NOT_FOUND
	ExternalIP   string  `json:"external_ip,omitempty"`
	InternalIP   string  `json:"internal_ip,omitempty"`
	NetworkTier  string  `json:"network_tier,omitempty"`
	EstHourlyUSD float64 `json:"est_hourly_usd"`
}

// NewClient builds a GCP Compute client from .env settings.
func NewClient(env *config.Env) (*Client, error) {
	proj := strings.TrimSpace(env.Get("GCP_PROJECT"))
	if proj == "" {
		return nil, fmt.Errorf("GCP_PROJECT is not set (configure it in Cloud Config or .env)")
	}
	zone := cmp.Or(strings.TrimSpace(env.Get("GCP_ZONE")), "asia-southeast1-b")
	return &Client{
		Project:  proj,
		Zone:     zone,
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
	Name              string `json:"name"`
	Status            string `json:"status"`
	MachineType       string `json:"machineType"`
	NetworkInterfaces []struct {
		NetworkIP     string `json:"networkIP"`
		AccessConfigs []struct {
			NatIP       string `json:"natIP"`
			NetworkTier string `json:"networkTier"`
		} `json:"accessConfigs"`
	} `json:"networkInterfaces"`
	GuestAccelerators []struct {
		AcceleratorType string `json:"acceleratorType"`
	} `json:"guestAccelerators"`
	Scheduling struct {
		ProvisioningModel string `json:"provisioningModel"`
		Preemptible       bool   `json:"preemptible"`
	} `json:"scheduling"`
}

// TestConnection verifies GCP auth and Compute Engine API access in the chosen zone.
func (c *Client) TestConnection(ctx context.Context) error {
	url := fmt.Sprintf("%s/projects/%s/zones/%s", computeBaseURL, c.Project, c.Zone)
	code, err := c.doJSON(ctx, http.MethodGet, url, nil, nil)
	if err != nil {
		return err
	}
	if code == http.StatusNotFound {
		return fmt.Errorf("project %q or zone %q not found", c.Project, c.Zone)
	}
	return nil
}

// GetStatus returns the live Compute Engine instance status.
func (c *Client) GetStatus(ctx context.Context, name string) (*InstanceStatus, error) {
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
	if len(inst.GuestAccelerators) > 0 {
		gpu = shortName(inst.GuestAccelerators[0].AcceleratorType)
	} else if UsesBuiltInGPU(mt) {
		gpu = "nvidia-l4"
	}
	var extIP, intIP, netTier string
	if len(inst.NetworkInterfaces) > 0 {
		intIP = inst.NetworkInterfaces[0].NetworkIP
		if len(inst.NetworkInterfaces[0].AccessConfigs) > 0 {
			extIP = inst.NetworkInterfaces[0].AccessConfigs[0].NatIP
			netTier = inst.NetworkInterfaces[0].AccessConfigs[0].NetworkTier
		}
	}
	return &InstanceStatus{
		Provider:     "gcp",
		Exists:       true,
		Name:         inst.Name,
		Project:      c.Project,
		Zone:         c.Zone,
		MachineType:  mt,
		GPUType:      gpu,
		Spot:         inst.Scheduling.ProvisioningModel == "SPOT" || inst.Scheduling.Preemptible,
		Status:       inst.Status,
		ExternalIP:   extIP,
		InternalIP:   intIP,
		NetworkTier:  netTier,
		EstHourlyUSD: EstHourlySpot(mt),
	}, nil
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

// BuildWindowsBootScript returns a lightweight PowerShell startup snippet for
// pre-baked Windows gaming images to ensure Tailscale and Sunshine are running.
func BuildWindowsBootScript(env *config.Env) string {
	tsKey := escapePowerShellSingleQuoted(strings.TrimSpace(env.Get("TAILSCALE_AUTH_KEY")))
	tsHost := escapePowerShellSingleQuoted(cmp.Or(strings.TrimSpace(env.Get("TAILSCALE_HOSTNAME")), "cloudrig-box"))
	var b strings.Builder
	b.WriteString("Start-Service -Name 'Tailscale' -ErrorAction SilentlyContinue\n")
	if tsKey != "" {
		fmt.Fprintf(&b, "& 'C:\\Program Files\\Tailscale\\tailscale.exe' up --authkey='%s' --hostname='%s' --unattended 2>$null\n", tsKey, tsHost)
	}
	b.WriteString("Start-Service -Name 'SunshineService' -ErrorAction SilentlyContinue\n")
	return b.String()
}

// BuildWindowsBootstrapScript returns a full automated PowerShell bootstrap
// script for fresh Windows Server 2022 cloud VMs (installs Tailscale, Sunshine,
// Windows Firewall rules, and Steam without requiring a pre-baked custom image).
func BuildWindowsBootstrapScript(env *config.Env) string {
	tsKey := escapePowerShellSingleQuoted(strings.TrimSpace(env.Get("TAILSCALE_AUTH_KEY")))
	tsHost := escapePowerShellSingleQuoted(cmp.Or(strings.TrimSpace(env.Get("TAILSCALE_HOSTNAME")), "cloudrig-box"))
	sunUser := escapePowerShellSingleQuoted(cmp.Or(strings.TrimSpace(env.Get("SUNSHINE_USER")), "cloudrig"))
	sunPass := escapePowerShellSingleQuoted(cmp.Or(strings.TrimSpace(env.Get("SUNSHINE_PASS")), "cloudrig-pass"))
	var b strings.Builder
	b.WriteString("$ErrorActionPreference = 'Continue'\n")
	b.WriteString("Start-Transcript -Path 'C:\\cloudrig-bootstrap.log' -Append -ErrorAction SilentlyContinue\n")
	b.WriteString("[Net.ServicePointManager]::SecurityProtocol = [Net.SecurityProtocolType]::Tls12\n")
	b.WriteString("# 1. Open Windows Firewall for Sunshine/Moonlight streaming\n")
	b.WriteString("New-NetFirewallRule -DisplayName 'CloudRig Sunshine TCP' -Direction Inbound -Protocol TCP -LocalPort 47984-47990 -Action Allow -ErrorAction SilentlyContinue | Out-Null\n")
	b.WriteString("New-NetFirewallRule -DisplayName 'CloudRig Sunshine UDP' -Direction Inbound -Protocol UDP -LocalPort 47998-48010 -Action Allow -ErrorAction SilentlyContinue | Out-Null\n")
	b.WriteString("# 2. Install Tailscale if missing\n")
	b.WriteString("if (-not (Test-Path 'C:\\Program Files\\Tailscale\\tailscale.exe')) {\n")
	b.WriteString("  Invoke-WebRequest -Uri 'https://pkgs.tailscale.com/stable/tailscale-setup-latest-amd64.msi' -OutFile 'C:\\Windows\\Temp\\tailscale.msi' -UseBasicParsing\n")
	b.WriteString("  Start-Process msiexec.exe -Wait -ArgumentList '/i C:\\Windows\\Temp\\tailscale.msi /qn /norestart'\n")
	b.WriteString("}\n")
	b.WriteString("Start-Service -Name 'Tailscale' -ErrorAction SilentlyContinue\n")
	if tsKey != "" {
		fmt.Fprintf(&b, "& 'C:\\Program Files\\Tailscale\\tailscale.exe' up --authkey='%s' --hostname='%s' --unattended 2>$null\n", tsKey, tsHost)
	}
	b.WriteString("# 3. Install Sunshine if missing\n")
	b.WriteString("if (-not (Test-Path 'C:\\Program Files\\Sunshine\\sunshine.exe')) {\n")
	b.WriteString("  Invoke-WebRequest -Uri 'https://github.com/LizardByte/Sunshine/releases/latest/download/sunshine-windows-installer.exe' -OutFile 'C:\\Windows\\Temp\\sunshine-installer.exe' -UseBasicParsing\n")
	b.WriteString("  Start-Process 'C:\\Windows\\Temp\\sunshine-installer.exe' -Wait -ArgumentList '/S'\n")
	b.WriteString("}\n")
	b.WriteString("$sunConfDir = 'C:\\Program Files\\Sunshine\\config'\n")
	b.WriteString("if (Test-Path $sunConfDir) {\n")
	b.WriteString("  Set-Content -Path (Join-Path $sunConfDir 'sunshine.conf') -Value @('origin_web_ui_allowed = wan','packet_size = 1024','csrf_allowed_origins = *') -Encoding Ascii\n")
	b.WriteString("}\n")
	b.WriteString("if (Test-Path 'C:\\Program Files\\Sunshine\\sunshine.exe') {\n")
	fmt.Fprintf(&b, "  & 'C:\\Program Files\\Sunshine\\sunshine.exe' --creds '%s' '%s' 2>$null\n", sunUser, sunPass)
	b.WriteString("}\n")
	b.WriteString("Restart-Service -Name 'SunshineService' -ErrorAction SilentlyContinue\n")
	b.WriteString("Set-Content -Path 'C:\\cloudrig-ready' -Value (Get-Date -Format o)\n")
	b.WriteString("Stop-Transcript -ErrorAction SilentlyContinue\n")
	return b.String()
}

// CreateInstance creates a new GCP Spot (or Standard) GPU VM modeled after
// Cloudy Pad's GCP configuration, supporting both automated Ubuntu 22.04 and
// pre-baked custom Windows gaming images.
func (c *Client) CreateInstance(ctx context.Context, env *config.Env) error {
	name := env.Get("GCP_INSTANCE_NAME")
	mt := env.Get("GCP_MACHINE_TYPE")
	gpuType := env.Get("GCP_GPU_TYPE")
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
			sourceImage = "projects/windows-cloud/global/images/family/windows-2022"
			metadataItems = append(metadataItems, map[string]string{
				"key":   "windows-startup-script-ps1",
				"value": BuildWindowsBootstrapScript(env),
			})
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
		payload["guestAccelerators"] = []map[string]any{
			{
				"acceleratorType":  fmt.Sprintf("zones/%s/acceleratorTypes/%s", c.Zone, accel),
				"acceleratorCount": 1,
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

func shortName(resourceURL string) string {
	idx := strings.LastIndex(resourceURL, "/")
	if idx >= 0 && idx+1 < len(resourceURL) {
		return resourceURL[idx+1:]
	}
	return resourceURL
}
