package gcp

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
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
	Project      string
	Zone         string
	Region       string
	CredFile     string
	HTTP         *http.Client
	BaseURL      string        // optional override for tests (defaults to computeBaseURL)
	PollInterval time.Duration // optional override for tests (defaults to 3s)

	// pollInterval is an optional override used by unit tests.
	pollInterval time.Duration

	tokenMu     sync.Mutex
	cachedToken string
	tokenExpiry time.Time
}

// CreateOptions customizes GCP VM creation (e.g. one-shot On-Demand override and progress logging).
type CreateOptions struct {
	ForceOnDemand bool
	OnProgress    func(string)
	OnWarn        func(string)
}

// IsStockoutError returns true when a GCP Compute API error indicates zonal Spot/capacity exhaustion.
func IsStockoutError(err error) bool {
	if err == nil {
		return false
	}
	upper := strings.ToUpper(err.Error())
	return strings.Contains(upper, "ZONE_RESOURCE_POOL_EXHAUSTED") ||
		strings.Contains(upper, "RESOURCE_EXHAUSTED") ||
		strings.Contains(upper, "STOCKOUT")
}

func formatZoneList(zones []string) string {
	switch len(zones) {
	case 0:
		return ""
	case 1:
		return zones[0]
	case 2:
		return zones[0] + " and " + zones[1]
	default:
		return strings.Join(zones[:len(zones)-1], ", ") + ", and " + zones[len(zones)-1]
	}
}

func (c *Client) opPollInterval(defaultInterval time.Duration) time.Duration {
	return cmp.Or(c.PollInterval, c.pollInterval, defaultInterval)
}

// APIError represents an unsuccessful HTTP status response from the GCP API.
type APIError struct {
	Method     string
	URL        string
	StatusCode int
	Body       string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("gcp API %s %s failed (%d): %s", e.Method, e.URL, e.StatusCode, e.Body)
}

// IsNotFound reports whether err is a typed GCP API HTTP 404 Not Found error.
func IsNotFound(err error) bool {
	var apiErr *APIError
	return errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusNotFound
}

func (c *Client) baseURL() string {
	if u := strings.TrimRight(strings.TrimSpace(c.BaseURL), "/"); u != "" {
		return u
	}
	return computeBaseURL
}

func selectSingleZone(resourceKind, name, region string, zones []string) (string, bool, error) {
	seen := make(map[string]struct{}, len(zones))
	var unique []string
	for _, z := range zones {
		z = strings.TrimSpace(z)
		if z == "" || strings.HasPrefix(z, "regions/") {
			continue
		}
		if _, ok := seen[z]; !ok {
			seen[z] = struct{}{}
			unique = append(unique, z)
		}
	}
	if len(unique) == 0 {
		return "", false, nil
	}
	slices.Sort(unique)

	region = strings.TrimSpace(region)
	if region != "" {
		var regional []string
		for _, z := range unique {
			if RegionFromZone(z) == region {
				regional = append(regional, z)
			}
		}
		if len(regional) == 1 {
			return regional[0], true, nil
		}
		if len(regional) > 1 {
			return "", false, fmt.Errorf("multiple GCP %ss named %q found in region %s (%s); pass --zone or set GCP_ZONE to disambiguate", resourceKind, name, region, strings.Join(regional, ", "))
		}
	}

	if len(unique) == 1 {
		return unique[0], true, nil
	}
	return "", false, fmt.Errorf("multiple GCP %ss named %q found across zones (%s); pass --zone or set GCP_ZONE to disambiguate", resourceKind, name, strings.Join(unique, ", "))
}

func (c *Client) resolveInstanceZone(ctx context.Context, name string) (string, bool, error) {
	if z := strings.TrimSpace(c.Zone); z != "" {
		c.Zone = z
		return z, true, nil
	}
	vms, err := c.listAllInstances(ctx)
	if err != nil {
		return "", false, err
	}
	var matches []string
	for _, vm := range vms {
		if vm.Name == name {
			matches = append(matches, vm.Zone)
		}
	}
	zone, found, err := selectSingleZone("instance", name, c.Region, matches)
	if err != nil || !found {
		return "", found, err
	}
	c.Zone = zone
	return zone, true, nil
}

func (c *Client) resolveDiskZone(ctx context.Context, diskName string) (string, bool, error) {
	if z := strings.TrimSpace(c.Zone); z != "" {
		c.Zone = z
		return z, true, nil
	}
	disks, err := c.listAllDisks(ctx)
	if err != nil {
		return "", false, err
	}
	var matches []string
	for _, d := range disks {
		if d.Name == diskName {
			matches = append(matches, d.Zone)
		}
	}
	zone, found, err := selectSingleZone("disk", diskName, c.Region, matches)
	if err != nil || !found {
		return "", found, err
	}
	c.Zone = zone
	return zone, true, nil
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
	if err := validateProjectID(proj); err != nil {
		return nil, fmt.Errorf("invalid GCP_PROJECT: %w", err)
	}
	zone := strings.TrimSpace(env.Get("GCP_ZONE"))
	if strings.EqualFold(zone, "any") {
		zone = ""
	}
	if zone != "" {
		if err := validateGCPName("zone", zone); err != nil {
			return nil, fmt.Errorf("invalid GCP_ZONE: %w", err)
		}
	}
	region := strings.TrimSpace(env.Get("GCP_REGION"))
	if region == "" && zone != "" {
		region = RegionFromZone(zone)
	}
	if region != "" {
		if err := validateGCPName("region", region); err != nil {
			return nil, fmt.Errorf("invalid GCP_REGION: %w", err)
		}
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

func (c *Client) doJSON(ctx context.Context, method, rawURL string, reqBody any, out any) (int, error) {
	if err := validateComputeRequestURL(rawURL, c.BaseURL); err != nil {
		return 0, err
	}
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
	req, err := http.NewRequestWithContext(ctx, method, rawURL, bodyReader)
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
		return resp.StatusCode, fmt.Errorf("read GCP API %s %s response: %w", method, rawURL, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return resp.StatusCode, &APIError{
			Method:     method,
			URL:        rawURL,
			StatusCode: resp.StatusCode,
			Body:       strings.TrimSpace(string(raw)),
		}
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

func (c *Client) pollOp(ctx context.Context, opURL, opName string, interval time.Duration, errPrefix string) error {
	opName = strings.TrimSpace(opName)
	if opName == "" {
		return fmt.Errorf("%s name is empty", errPrefix)
	}
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, defaultOpTimeout)
		defer cancel()
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		var op gceOperation
		if _, err := c.doJSON(ctx, http.MethodGet, opURL, nil, &op); err != nil {
			return err
		}
		if op.Status == "DONE" {
			if op.Error != nil && len(op.Error.Errors) > 0 {
				e := op.Error.Errors[0]
				return fmt.Errorf("%s %s failed (%s): %s", errPrefix, opName, e.Code, e.Message)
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

func (c *Client) postAndWait(ctx context.Context, url string, payload any, wait func(context.Context, string) error) error {
	var op gceOperation
	if _, err := c.doJSON(ctx, http.MethodPost, url, payload, &op); err != nil {
		return err
	}
	return wait(ctx, op.Name)
}

func (c *Client) waitOp(ctx context.Context, opName string) error {
	opName = strings.TrimSpace(opName)
	if opName == "" {
		return fmt.Errorf("gcp zonal operation name is empty")
	}
	reqURL, err := c.computeURL("projects", c.Project, "zones", c.Zone, "operations", opName)
	if err != nil {
		return err
	}
	return c.pollOp(ctx, reqURL, opName, c.opPollInterval(3*time.Second), "gcp operation")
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

// EffectiveRegion returns the configured GCP region, deriving it from Zone if needed.
func (c *Client) EffectiveRegion() string {
	if r := strings.TrimSpace(c.Region); r != "" {
		return r
	}
	return RegionFromZone(c.Zone)
}

// TestConnection verifies GCP auth and Compute Engine API access in the chosen zone.
func (c *Client) TestConnection(ctx context.Context) error {
	var (
		reqURL string
		err    error
	)
	switch {
	case strings.TrimSpace(c.Zone) != "":
		reqURL, err = c.computeURL("projects", c.Project, "zones", strings.TrimSpace(c.Zone))
	case strings.TrimSpace(c.Region) != "":
		reqURL, err = c.computeURL("projects", c.Project, "regions", strings.TrimSpace(c.Region))
	default:
		reqURL, err = c.computeURLWithQuery(url.Values{"maxResults": {"1"}}, "projects", c.Project, "zones")
	}
	if err != nil {
		return err
	}
	if _, err := c.doJSON(ctx, http.MethodGet, reqURL, nil, nil); err != nil {
		if IsNotFound(err) {
			return fmt.Errorf("project %q or location %q not found", c.Project, cmp.Or(c.Zone, c.Region))
		}
		return err
	}
	return nil
}

// ResolveCandidateZones enumerates all live zones in the configured region that
// support machineType and gpuType, ordering any zone containing an existing
// persistent games disk first, followed by the preferred c.Zone (if set), then
// remaining eligible zones in sorted order.
func (c *Client) ResolveCandidateZones(ctx context.Context, instanceName, machineType, gpuType string) ([]string, string, error) {
	region := c.EffectiveRegion()
	zones := c.listZones(ctx)
	var regionZones []string
	for _, z := range zones {
		if region == "" || RegionFromZone(z) == region {
			regionZones = append(regionZones, z)
		}
	}
	slices.Sort(regionZones)
	if len(regionZones) == 0 {
		if c.Zone != "" {
			return []string{c.Zone}, "", nil
		}
		return nil, "", fmt.Errorf("no live zones found for region %q (sync cloud and select a region)", region)
	}

	mtLower := strings.ToLower(strings.TrimSpace(machineType))
	gpuLower := strings.ToLower(strings.TrimSpace(gpuType))
	needAccelCheck := !BuiltInGPUMachine(mtLower) && gpuLower != ""

	var eligible []string
	for _, z := range regionZones {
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
		eligible = append(eligible, z)
	}
	if len(eligible) == 0 {
		if c.Zone != "" {
			eligible = []string{c.Zone}
		} else {
			eligible = regionZones
		}
	}

	existingDiskZone := ""
	if strings.TrimSpace(instanceName) != "" {
		diskName := GamesDiskName(instanceName)
		if disks, err := c.listAllDisks(ctx); err == nil {
			for _, d := range disks {
				if d.Name == diskName && d.Zone != "" && (region == "" || RegionFromZone(d.Zone) == region) {
					existingDiskZone = d.Zone
					break
				}
			}
		}
	}

	ordered := make([]string, 0, len(eligible))
	seen := make(map[string]bool, len(eligible))
	addIfEligible := func(z string) {
		if z == "" || seen[z] {
			return
		}
		if slices.Contains(eligible, z) {
			seen[z] = true
			ordered = append(ordered, z)
		}
	}

	// 1. Existing persistent games disk zone first (avoids creating an empty disk in another zone).
	addIfEligible(existingDiskZone)
	// 2. Configured preferred zone next.
	addIfEligible(c.Zone)
	// 3. Remaining eligible zones in sorted order.
	for _, z := range eligible {
		addIfEligible(z)
	}

	return ordered, existingDiskZone, nil
}

// ResolveZoneForMachine resolves a concrete zone when GCP_ZONE is empty ("Any"),
// picking the first live zone in c.Region that actually supports the requested machine & GPU.
func (c *Client) ResolveZoneForMachine(ctx context.Context, machineType, gpuType string) (string, error) {
	if c.Zone != "" {
		return c.Zone, nil
	}
	candidates, _, err := c.ResolveCandidateZones(ctx, "", machineType, gpuType)
	if err != nil {
		return "", err
	}
	c.Zone = candidates[0]
	return c.Zone, nil
}

// ResolveInstanceZone resolves the concrete zone of an existing GCP instance
// via aggregated list when c.Zone is empty (e.g. GCP_ZONE=Any).
func (c *Client) ResolveInstanceZone(ctx context.Context, name string) (string, error) {
	if c.Zone != "" {
		return c.Zone, nil
	}
	vms, err := c.listAllInstances(ctx)
	if err != nil {
		return "", err
	}
	region := c.EffectiveRegion()
	for _, vm := range vms {
		if vm.Name == name && (region == "" || RegionFromZone(vm.Zone) == region) {
			c.Zone = vm.Zone
			return c.Zone, nil
		}
	}
	for _, vm := range vms {
		if vm.Name == name {
			c.Zone = vm.Zone
			return c.Zone, nil
		}
	}
	return "", fmt.Errorf("GCP instance %q not found in project %s", name, c.Project)
}

// ResolveDiskZone resolves the concrete zone of an existing GCP persistent disk
// via aggregated list when c.Zone is empty (e.g. GCP_ZONE=Any).
func (c *Client) ResolveDiskZone(ctx context.Context, diskName string) (string, error) {
	if c.Zone != "" {
		return c.Zone, nil
	}
	disks, err := c.listAllDisks(ctx)
	if err != nil {
		return "", err
	}
	region := c.EffectiveRegion()
	for _, d := range disks {
		if d.Name == diskName && d.Zone != "" && (region == "" || RegionFromZone(d.Zone) == region) {
			c.Zone = d.Zone
			return c.Zone, nil
		}
	}
	for _, d := range disks {
		if d.Name == diskName && d.Zone != "" {
			c.Zone = d.Zone
			return c.Zone, nil
		}
	}
	return "", fmt.Errorf("GCP disk %q not found in project %s", diskName, c.Project)
}

// GetStatus returns the live Compute Engine instance status.
func (c *Client) GetStatus(ctx context.Context, name string) (*InstanceStatus, error) {
	if err := validateGCPName("instance", name); err != nil {
		return nil, err
	}
	_, found, err := c.resolveInstanceZone(ctx, name)
	if err != nil {
		return nil, err
	}
	if !found {
		return &InstanceStatus{
			Provider: "gcp",
			Exists:   false,
			Name:     name,
			Project:  c.Project,
			Zone:     "",
			Status:   "NOT_FOUND",
		}, nil
	}
	reqURL, err := c.computeURL("projects", c.Project, "zones", c.Zone, "instances", name)
	if err != nil {
		return nil, err
	}
	var inst gceInstanceResp
	if _, err := c.doJSON(ctx, http.MethodGet, reqURL, nil, &inst); err != nil {
		if IsNotFound(err) {
			return &InstanceStatus{
				Provider: "gcp",
				Exists:   false,
				Name:     name,
				Project:  c.Project,
				Zone:     c.Zone,
				Status:   "NOT_FOUND",
			}, nil
		}
		return nil, err
	}
	mt := shortName(inst.MachineType)
	gpu := ""
	if len(inst.GuestAccelerators) > 0 {
		gpu = shortName(inst.GuestAccelerators[0].AcceleratorType)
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
		EstHourlyUSD: 0,
	}, nil
}

// BuildStartupScript renders the embedded Ubuntu bootstrap script with env vars.
func BuildStartupScript(env *config.Env) (string, error) {
	raw, err := cloudrig.Files.ReadFile("lib/bootstrap.sh")
	if err != nil {
		return "", fmt.Errorf("read embedded bootstrap.sh: %w", err)
	}
	header := fmt.Sprintf(`#!/usr/bin/env bash
export CLOUDRIG_TS_AUTH_KEY=%s
export CLOUDRIG_TS_HOSTNAME=%s
export CLOUDRIG_IDLE_MIN=%s
export CLOUDRIG_MAX_SESSION_HOURS=%s
export CLOUDRIG_SUNSHINE_USER=%s
export CLOUDRIG_SUNSHINE_PASS=%s
export CLOUDRIG_GAME_RES=%s
`,
		shellSingleQuote(env.Get("TAILSCALE_AUTH_KEY")),
		shellSingleQuote(env.Get("TAILSCALE_HOSTNAME")),
		shellSingleQuote(env.Get("GAME_IDLE_MIN")),
		shellSingleQuote(env.Get("GAME_MAX_SESSION_HOURS")),
		shellSingleQuote(env.Get("SUNSHINE_USER")),
		shellSingleQuote(env.Get("SUNSHINE_PASS")),
		shellSingleQuote(env.Get("GAME_RES")),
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

	b.WriteString("Set-Content -Path 'C:\\cloudrig-ready' -Value (Get-Date -Format o)\n")
	b.WriteString("Stop-Transcript -ErrorAction SilentlyContinue\n")
	return b.String()
}

// CreateInstance creates a new GCP Spot (or Standard) GPU VM, automatically
// retrying across eligible zones in the configured region on capacity stockouts.
func (c *Client) CreateInstance(ctx context.Context, env *config.Env) error {
	return c.CreateInstanceWithOptions(ctx, env, CreateOptions{})
}

// CreateInstanceWithOptions creates a new GCP Spot (or Standard) GPU VM, supporting:
//   - Automatic intra-region multi-zone fallback on stockout (with empty games disk cleanup)
//   - Optional one-shot ForceOnDemand override (without modifying .env)
//   - Linux mode: automated Ubuntu 22.04 + NVIDIA + Sunshine + Steam
//   - Windows mode (default): boots Ubuntu 22.04 (no Windows Server license fee)
//     and runs bin456789/reinstall (Feature 2 DD image or official Windows 11 Pro ISO)
//     with full Windows 11 Pro gaming drivers bootstrap metadata
//   - Windows mode (GCP_CUSTOM_IMAGE set): boots the pre-baked custom Windows image
func (c *Client) CreateInstanceWithOptions(ctx context.Context, env *config.Env, opts CreateOptions) error {
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, defaultOpTimeout)
		defer cancel()
	}

	name := env.Get("GCP_INSTANCE_NAME")
	if err := validateGCPName("instance", name); err != nil {
		return err
	}
	mt := env.Get("GCP_MACHINE_TYPE")
	gpuType := env.Get("GCP_GPU_TYPE")
	diskGB := env.GetInt("GCP_DISK_GB", 60)
	gamesDiskGB := env.GetInt("GCP_GAMES_DISK_GB", 100)
	diskType := env.Get("GCP_DISK_TYPE")
	netTier := env.Get("GCP_NETWORK_TIER")
	useSpot := !opts.ForceOnDemand && env.Get("GCP_SPOT") != "0"
	isWindows := strings.EqualFold(strings.TrimSpace(env.Get("VM_OS_MODE")), "windows")

	candidates, existingDiskZone, err := c.ResolveCandidateZones(ctx, name, mt, gpuType)
	if err != nil {
		return err
	}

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

	// Best-effort: prepare regional daily stop schedule once without blocking VM creation.
	var policyRef string
	if cron := strings.TrimSpace(env.Get("GCP_DAILY_STOP_CRON")); cron != "" {
		if ref, err := c.EnsureDailyStopSchedule(ctx, name, cron, env.Get("GCP_TIMEZONE")); err == nil && ref != "" {
			policyRef = ref
		}
	}

	origZone := c.Zone
	var exhaustedZones []string
	var lastStockoutErr error

	for idx, zone := range candidates {
		if ctx.Err() != nil {
			c.Zone = origZone
			return ctx.Err()
		}
		if existingDiskZone != "" && zone != existingDiskZone && gamesDiskGB > 0 && opts.OnWarn != nil {
			opts.OnWarn(fmt.Sprintf(
				"Existing persistent games disk %s is in %s; falling back to %s will create a new empty games disk there.",
				GamesDiskName(name), existingDiskZone, zone,
			))
		}
		if idx > 0 && opts.OnProgress != nil {
			opts.OnProgress(fmt.Sprintf("Zone %s out of capacity — retrying in %s (%d/%d)...", candidates[idx-1], zone, idx+1, len(candidates)))
		}

		c.Zone = zone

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

		createdGamesDisk := false
		// Attach persistent secondary games disk (survives VM deletion)
		if gamesDiskGB > 0 {
			diskSource, created, err := c.ensureGamesDiskWithCreated(ctx, name, gamesDiskGB, diskType)
			if err != nil {
				c.Zone = origZone
				return fmt.Errorf("ensure persistent games disk in %s: %w", zone, err)
			}
			createdGamesDisk = created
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

		if !BuiltInGPUMachine(mt) && gpuType != "" {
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

		if policyRef != "" {
			payload["resourcePolicies"] = []string{policyRef}
		}

		reqURL, err := c.computeURL("projects", c.Project, "zones", c.Zone, "instances")
		if err != nil {
			if createdGamesDisk {
				_ = c.DeleteDisk(ctx, GamesDiskName(name))
			}
			c.Zone = origZone
			return err
		}
		createErr := c.postAndWait(ctx, reqURL, payload, c.waitOp)
		if createErr == nil {
			if env != nil && env.Path != "" {
				if err := env.Set("GCP_ZONE", c.Zone); err != nil && opts.OnWarn != nil {
					opts.OnWarn(fmt.Sprintf("VM created in %s, but could not persist GCP_ZONE to %s: %v", c.Zone, env.Path, err))
				}
			}
			return nil
		}

		// Clean up newly created empty games disk in the failed zone before moving on.
		if createdGamesDisk {
			_ = c.DeleteDisk(ctx, GamesDiskName(name))
		}

		if IsStockoutError(createErr) {
			exhaustedZones = append(exhaustedZones, zone)
			lastStockoutErr = createErr
			continue
		}

		c.Zone = origZone
		return createErr
	}

	c.Zone = origZone
	shape := mt
	if !BuiltInGPUMachine(mt) && gpuType != "" {
		shape = fmt.Sprintf("%s + %s", mt, gpuType)
	}
	mode := "Spot"
	if !useSpot {
		mode = "On-Demand"
	}
	return fmt.Errorf("%s capacity exhausted across %s for %s (ZONE_RESOURCE_POOL_EXHAUSTED): %w",
		mode, formatZoneList(exhaustedZones), shape, lastStockoutErr)
}

// StartInstance boots a stopped GCP VM.
func (c *Client) StartInstance(ctx context.Context, name string) error {
	if err := validateGCPName("instance", name); err != nil {
		return err
	}
	_, found, err := c.resolveInstanceZone(ctx, name)
	if err != nil {
		return err
	}
	if !found {
		return fmt.Errorf("GCP instance %q not found in project %s", name, c.Project)
	}
	reqURL, err := c.computeURL("projects", c.Project, "zones", c.Zone, "instances", name, "start")
	if err != nil {
		return err
	}
	return c.postAndWait(ctx, reqURL, nil, c.waitOp)
}

// StopInstance stops a running GCP VM (halts GPU billing while keeping disk).
func (c *Client) StopInstance(ctx context.Context, name string) error {
	if err := validateGCPName("instance", name); err != nil {
		return err
	}
	_, found, err := c.resolveInstanceZone(ctx, name)
	if err != nil {
		return err
	}
	if !found {
		return fmt.Errorf("GCP instance %q not found in project %s", name, c.Project)
	}
	reqURL, err := c.computeURL("projects", c.Project, "zones", c.Zone, "instances", name, "stop")
	if err != nil {
		return err
	}
	return c.postAndWait(ctx, reqURL, nil, c.waitOp)
}

// DeleteInstance permanently removes the GCP VM (boot disk auto-deletes;
// persistent games disk is preserved).
func (c *Client) DeleteInstance(ctx context.Context, name string) error {
	if err := validateGCPName("instance", name); err != nil {
		return err
	}
	_, found, err := c.resolveInstanceZone(ctx, name)
	if err != nil {
		return err
	}
	if !found {
		return nil
	}
	reqURL, err := c.computeURL("projects", c.Project, "zones", c.Zone, "instances", name)
	if err != nil {
		return err
	}
	var op gceOperation
	if _, err := c.doJSON(ctx, http.MethodDelete, reqURL, nil, &op); err != nil {
		if IsNotFound(err) {
			return nil
		}
		return err
	}
	if strings.TrimSpace(op.Name) == "" {
		return nil
	}
	return c.waitOp(ctx, op.Name)
}

func (c *Client) waitGlobalOp(ctx context.Context, opName string) error {
	opName = strings.TrimSpace(opName)
	if opName == "" {
		return fmt.Errorf("gcp global operation name is empty")
	}
	reqURL, err := c.computeURL("projects", c.Project, "global", "operations", opName)
	if err != nil {
		return err
	}
	return c.pollOp(ctx, reqURL, opName, c.opPollInterval(4*time.Second), "gcp global operation")
}

// GetSerialPortOutput fetches live Serial Port 1 console output directly from
// the GCP Compute API (works without SSH keys or Tailscale during first boot).
func (c *Client) GetSerialPortOutput(ctx context.Context, name string) (string, error) {
	if err := validateGCPName("instance", name); err != nil {
		return "", err
	}
	_, found, err := c.resolveInstanceZone(ctx, name)
	if err != nil {
		return "", err
	}
	if !found {
		return "", fmt.Errorf("GCP instance %q not found in project %s", name, c.Project)
	}
	reqURL, err := c.computeURLWithQuery(url.Values{"port": {"1"}}, "projects", c.Project, "zones", c.Zone, "instances", name, "serialPort")
	if err != nil {
		return "", err
	}
	var resp struct {
		Contents string `json:"contents"`
	}
	if _, err := c.doJSON(ctx, http.MethodGet, reqURL, nil, &resp); err != nil {
		if IsNotFound(err) {
			return "", fmt.Errorf("GCP instance %q not found in zone %s", name, c.Zone)
		}
		return "", err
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
	if err := validateGCPName("image", imageName); err != nil {
		return "", err
	}
	payload := map[string]any{
		"name":        imageName,
		"sourceDisk":  fmt.Sprintf("zones/%s/disks/%s", c.Zone, instanceName),
		"description": "CloudRig baked custom OS image (Windows/Linux + NVIDIA + Tailscale + Sunshine)",
		"labels": map[string]string{
			"managed-by": managedByLabelValue,
		},
	}
	reqURL, err := c.computeURL("projects", c.Project, "global", "images")
	if err != nil {
		return "", err
	}
	if err := c.postAndWait(ctx, reqURL, payload, c.waitGlobalOp); err != nil {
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
