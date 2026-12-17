package gcp

import (
	"bytes"
	"cmp"
	"compress/gzip"
	"context"
	"encoding/base64"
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
	"github.com/skyzea1/cloudrig-slint/internal/cloudutil"
	"github.com/skyzea1/cloudrig-slint/internal/config"
	"github.com/skyzea1/cloudrig-slint/internal/diag"
)

const (
	maxGCPResponseBytes      = 8 << 20 // 8 MiB
	maxAggregatedLookupPages = 10
	defaultOpTimeout         = 15 * time.Minute
	rollbackDiskTimeout      = 30 * time.Second
	managedByLabelValue      = "cloudrig-slint"
	tailscaleRemoteAddress   = "100.64.0.0/10,fd7a:115c:a1e0::/48"

	// Explicit Compute Engine partial-response field projections matching the
	// exact JSON fields decoded by each caller.
	fieldsNameOnly                   = "name"
	fieldsItemsNameOnly              = "items(name)"
	fieldsOperation                  = "name,status,error(errors(code,message))"
	fieldsInstanceStatus             = "name,status,machineType,lastStartTimestamp,networkInterfaces(networkIP,accessConfigs(natIP,networkTier)),guestAccelerators(acceleratorType,acceleratorCount),scheduling(provisioningModel,preemptible)"
	fieldsInstanceDisks              = "disks(boot,source,deviceName)"
	fieldsAggregatedInstanceStatus   = "items/*/instances(" + fieldsInstanceStatus + "),nextPageToken"
	fieldsAggregatedInstanceName     = "items/*/instances(name),nextPageToken"
	fieldsSerialPortOutput           = "contents"
	fieldsAggregatedInstances        = "items/*/instances(name,status,machineType,networkInterfaces(accessConfigs(natIP)),guestAccelerators(acceleratorType),scheduling(provisioningModel,preemptible))"
	fieldsZoneInstances              = "items(name,status,machineType,networkInterfaces(accessConfigs(natIP)),guestAccelerators(acceleratorType),scheduling(provisioningModel,preemptible))"
	fieldsAggregatedDisks            = "items/*/disks(name,sizeGb,type,status,users)"
	fieldsAggregatedDiskResize       = "items/*/disks(name,sizeGb,status),nextPageToken"
	fieldsAggregatedDiskName         = "items/*/disks(name),nextPageToken"
	fieldsZoneDisks                  = "items(name,sizeGb,type,status,users)"
	fieldsFirewallsList              = "items(name,network,allowed(IPProtocol,ports))"
	fieldsAcceleratorType            = "name,description,maximumCardsPerInstance"
	fieldsAcceleratorTypesList       = "items(name,description,maximumCardsPerInstance),nextPageToken"
	fieldsAggregatedAcceleratorTypes = "items/*/acceleratorTypes(name,description,maximumCardsPerInstance),nextPageToken"
	fieldsAggregatedMachineTypes     = "items/*/machineTypes(name),nextPageToken"
	fieldsMachineTypesList           = "items(name,guestCpus,memoryMb,accelerators(guestAcceleratorType,guestAcceleratorCount)),nextPageToken"
	fieldsDiskSize                   = "sizeGb"
	fieldsDiskResize                 = "sizeGb,status"
	fieldsDiskUsers                  = "users"
	fieldsDiskSizeAndLabels          = "sizeGb,labels"
	fieldsDiskStatus                 = "name,status"
	fieldsSnapshot                   = "name,status,diskSizeGb"
	fieldsDiskState                  = "sizeGb,status,users,labels"
	fieldsSnapshotsList              = "items(name,status,diskSizeGb,storageBytes,creationTimestamp,sourceDisk)"
	fieldsQuotas                     = "quotas(metric,limit,usage)"
	fieldsResourcePolicy             = "name,instanceSchedulePolicy(timeZone,vmStopSchedule(schedule))"
	fieldsResourcePoliciesList       = "items(name,instanceSchedulePolicy(timeZone,vmStopSchedule(schedule)))"

	// Pinned third-party VM bootstrap artifact URLs and SHA-256 digests.
	// Update these constants when bumping dependency versions during releases.
	reinstallCommitSHA    = "52b2feb001a36b028baab2eee35a3cb92b309e37"
	reinstallScriptURL    = "https://raw.githubusercontent.com/bin456789/reinstall/" + reinstallCommitSHA + "/reinstall.sh"
	reinstallScriptSHA256 = "0ff015ea6484c54b32d5054aee847e7a50af87a4c518464f0833567884077eb7"

	winNvidiaDriverURL    = "https://storage.googleapis.com/nvidia-drivers-us-public/GRID/vGPU17.4/553.24_grid_win10_win11_server2022_dch_64bit_international.exe"
	winNvidiaDriverSHA256 = "42e8f56c1525b8d78624a9c80e84f3f6776b611a829ec646dbf151bdc71f479e"

	winVDDURL    = "https://github.com/VirtualDrivers/Virtual-Display-Driver/releases/download/25.5.2/Virtual.Display.Driver-v25.05.03-setup-x64.exe"
	winVDDSHA256 = "ca10b85babecfb636c85b3f04d2306968d4f940dd3dd35767f866207bfba846e"

	winVCRedistURL    = "https://download.visualstudio.microsoft.com/download/pr/ced55bd0-7b56-4221-832d-ba87f2f40e8c/CC0FF0EB1DC3F5188AE6300FAEF32BF5BEEBA4BDD6E8E445A9184072096B713B/VC_redist.x64.exe"
	winVCRedistSHA256 = "cc0ff0eb1dc3f5188ae6300faef32bf5beeba4bdd6e8e445a9184072096b713b"

	winDirectXURL    = "https://download.microsoft.com/download/1/7/1/1718CCC4-6315-4D8E-9543-8E28A4E18C4C/dxwebsetup.exe"
	winDirectXSHA256 = "2cf71d098c608c56e07f4655855a886c3102553f648df88458df616b26fd612f"

	winVBAudioURL    = "https://download.vb-audio.com/Download_CABLE/VBCABLE_Driver_Pack43.zip"
	winVBAudioSHA256 = "66fd0a4d9f4896ff41632b7e3d53892c085c4561f53e8ae8d0f0bc10eedd1cdd"

	winTailscaleURL    = "https://pkgs.tailscale.com/stable/tailscale-setup-1.106.6-amd64.msi"
	winTailscaleSHA256 = "9b7bef47bc3b6eb717118fc591413321eb0737c59b801c5347ec71dd25cab38b"

	winSunshineURL    = "https://github.com/LizardByte/Sunshine/releases/download/v2026.914.233613/Sunshine-Windows-AMD64-installer.msi"
	winSunshineSHA256 = "1d7fed8beecd5889dc7ff14cf9f42d6d38f37c3066c13c6c2a5f4e91847e0ccf"

	winSteamURL = "https://cdn.fastly.steamstatic.com/client/installer/SteamSetup.exe"
)

var computeBaseURL = "https://compute.googleapis.com/compute/v1"

// Client talks directly to Google Compute Engine v1 REST API.
type Client struct {
	Project      string
	Zone         string
	Region       string
	CredFile     string
	HTTP         *http.Client
	BaseURL      string        // optional override for tests (defaults to computeBaseURL)
	PollInterval time.Duration // optional override for tests (defaults to 3s)

	tokenMu     sync.Mutex
	cachedToken string
	tokenExpiry time.Time
}

// CreateOptions customizes GCP VM creation (e.g. one-shot On-Demand override and progress logging).
type CreateOptions struct {
	ForceOnDemand     bool
	AllowNewGamesDisk bool
	OnProgress        func(string)
	OnWarn            func(string)
}

// CreateImageOptions customizes GCP custom image creation from a VM boot disk.
type CreateImageOptions struct {
	Force bool
}

// IsStockoutError returns true when a GCP Compute API error indicates zonal Spot/capacity exhaustion.
func IsStockoutError(err error) bool {
	if err == nil {
		return false
	}
	if d, ok := diag.As(err); ok && d.Code == diag.CodeGCPZoneStockout {
		return true
	}
	upper := strings.ToUpper(err.Error())
	return strings.Contains(upper, "ZONE_RESOURCE_POOL_EXHAUSTED") ||
		strings.Contains(upper, "RESOURCE_EXHAUSTED") ||
		strings.Contains(upper, "STOCKOUT")
}

func (c *Client) opPollInterval(defaultInterval time.Duration) time.Duration {
	if c.PollInterval > 0 {
		return c.PollInterval
	}
	return defaultInterval
}

// APIError represents an unsuccessful HTTP status response from the GCP API.
type APIError struct {
	Method     string
	URL        string
	StatusCode int
	Body       string
	formatted  string
}

func (e *APIError) Error() string {
	if e.formatted != "" {
		return e.formatted
	}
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

type aggregatedInstanceMatch struct {
	zone     string
	instance gceInstanceResp
}

type aggregatedDiskMatch struct {
	zone string
	disk gceDiskResp
}

func (c *Client) findAggregatedInstances(ctx context.Context, name, fields string) ([]aggregatedInstanceMatch, error) {
	if err := validateGCPName("instance", name); err != nil {
		return nil, err
	}
	filter := fmt.Sprintf(`name="%s"`, escapeFilterValue(name))
	byZone := make(map[string]gceInstanceResp)
	seenTokens := make(map[string]struct{})
	pageToken := ""
	for page := 0; page < maxAggregatedLookupPages; page++ {
		q := url.Values{
			"filter":     {filter},
			"fields":     {fields},
			"maxResults": {"500"},
		}
		if pageToken != "" {
			q.Set("pageToken", pageToken)
		}
		endpoint, err := c.computeURLWithQuery(q, "projects", c.Project, "aggregated", "instances")
		if err != nil {
			return nil, err
		}
		var resp struct {
			Items map[string]struct {
				Instances []gceInstanceResp `json:"instances"`
			} `json:"items"`
			NextPageToken string `json:"nextPageToken"`
		}
		if _, err := c.doJSON(ctx, http.MethodGet, endpoint, nil, &resp); err != nil {
			return nil, err
		}
		for scopeKey, scoped := range resp.Items {
			zone, ok := strings.CutPrefix(scopeKey, "zones/")
			if !ok || zone == "" {
				continue
			}
			for _, it := range scoped.Instances {
				if it.Name != name {
					continue
				}
				if _, exists := byZone[zone]; !exists {
					byZone[zone] = it
				}
			}
		}
		next := strings.TrimSpace(resp.NextPageToken)
		if next == "" {
			break
		}
		if _, seen := seenTokens[next]; seen {
			break
		}
		seenTokens[next] = struct{}{}
		pageToken = next
	}
	matches := make([]aggregatedInstanceMatch, 0, len(byZone))
	for zone, inst := range byZone {
		matches = append(matches, aggregatedInstanceMatch{zone: zone, instance: inst})
	}
	slices.SortFunc(matches, func(a, b aggregatedInstanceMatch) int {
		return cmp.Compare(a.zone, b.zone)
	})
	return matches, nil
}

func (c *Client) lookupAggregatedInstance(ctx context.Context, name, fields string) (gceInstanceResp, string, bool, error) {
	matches, err := c.findAggregatedInstances(ctx, name, fields)
	if err != nil {
		return gceInstanceResp{}, "", false, err
	}
	zones := make([]string, 0, len(matches))
	byZone := make(map[string]gceInstanceResp, len(matches))
	for _, m := range matches {
		zones = append(zones, m.zone)
		byZone[m.zone] = m.instance
	}
	zone, found, err := selectSingleZone("instance", name, c.Region, zones)
	if err != nil || !found {
		return gceInstanceResp{}, "", found, err
	}
	return byZone[zone], zone, true, nil
}

func (c *Client) findAggregatedDisks(ctx context.Context, diskName, fields string) ([]aggregatedDiskMatch, error) {
	if err := validateGCPName("disk", diskName); err != nil {
		return nil, err
	}
	filter := fmt.Sprintf(`name="%s"`, escapeFilterValue(diskName))
	byZone := make(map[string]gceDiskResp)
	seenTokens := make(map[string]struct{})
	pageToken := ""
	for page := 0; page < maxAggregatedLookupPages; page++ {
		q := url.Values{
			"filter":     {filter},
			"fields":     {fields},
			"maxResults": {"500"},
		}
		if pageToken != "" {
			q.Set("pageToken", pageToken)
		}
		endpoint, err := c.computeURLWithQuery(q, "projects", c.Project, "aggregated", "disks")
		if err != nil {
			return nil, err
		}
		var resp struct {
			Items map[string]struct {
				Disks []gceDiskResp `json:"disks"`
			} `json:"items"`
			NextPageToken string `json:"nextPageToken"`
		}
		if _, err := c.doJSON(ctx, http.MethodGet, endpoint, nil, &resp); err != nil {
			return nil, err
		}
		for scopeKey, scoped := range resp.Items {
			zone, ok := strings.CutPrefix(scopeKey, "zones/")
			if !ok || zone == "" {
				continue
			}
			for _, d := range scoped.Disks {
				if d.Name != diskName {
					continue
				}
				if _, exists := byZone[zone]; !exists {
					byZone[zone] = d
				}
			}
		}
		next := strings.TrimSpace(resp.NextPageToken)
		if next == "" {
			break
		}
		if _, seen := seenTokens[next]; seen {
			break
		}
		seenTokens[next] = struct{}{}
		pageToken = next
	}
	matches := make([]aggregatedDiskMatch, 0, len(byZone))
	for zone, disk := range byZone {
		matches = append(matches, aggregatedDiskMatch{zone: zone, disk: disk})
	}
	slices.SortFunc(matches, func(a, b aggregatedDiskMatch) int {
		return cmp.Compare(a.zone, b.zone)
	})
	return matches, nil
}

func (c *Client) lookupAggregatedDisk(ctx context.Context, diskName, fields string) (gceDiskResp, string, bool, error) {
	matches, err := c.findAggregatedDisks(ctx, diskName, fields)
	if err != nil {
		return gceDiskResp{}, "", false, err
	}
	zones := make([]string, 0, len(matches))
	byZone := make(map[string]gceDiskResp, len(matches))
	for _, m := range matches {
		zones = append(zones, m.zone)
		byZone[m.zone] = m.disk
	}
	zone, found, err := selectSingleZone("disk", diskName, c.Region, zones)
	if err != nil || !found {
		return gceDiskResp{}, "", found, err
	}
	return byZone[zone], zone, true, nil
}

func (c *Client) resolveInstanceZone(ctx context.Context, name string) (string, bool, error) {
	if z := strings.TrimSpace(c.Zone); z != "" {
		c.Zone = z
		return z, true, nil
	}
	_, zone, found, err := c.lookupAggregatedInstance(ctx, name, fieldsAggregatedInstanceName)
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
	_, zone, found, err := c.lookupAggregatedDisk(ctx, diskName, fieldsAggregatedDiskName)
	if err != nil || !found {
		return "", found, err
	}
	c.Zone = zone
	return zone, true, nil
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
	TailscaleIP   string  `json:"tailscale_ip,omitempty"`
	SunshineReady bool    `json:"sunshine_ready"`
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

// SetToken pre-populates the client's cached OAuth bearer token (used by tests).
func (c *Client) SetToken(tok string, exp time.Time) {
	c.setToken(tok, exp)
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

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		raw, err := io.ReadAll(io.LimitReader(resp.Body, maxGCPResponseBytes))
		if err != nil {
			return resp.StatusCode, fmt.Errorf("read GCP API %s %s response: %w", method, rawURL, err)
		}
		return resp.StatusCode, formatGCEAPIError(method, rawURL, resp.StatusCode, raw)
	}
	if out != nil {
		if err := json.NewDecoder(io.LimitReader(resp.Body, maxGCPResponseBytes)).Decode(out); err != nil && !errors.Is(err, io.EOF) {
			return resp.StatusCode, fmt.Errorf("decode GCP response: %w", err)
		}
	} else {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxGCPResponseBytes))
	}
	return resp.StatusCode, nil
}

type gceAPIErrorResp struct {
	Error *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
		Status  string `json:"status"`
		Errors  []struct {
			Message string `json:"message"`
			Domain  string `json:"domain"`
			Reason  string `json:"reason"`
		} `json:"errors"`
	} `json:"error"`
}

func formatGCEAPIError(method, url string, statusCode int, raw []byte) error {
	boundedDetail := diag.SanitizeDetail(string(raw), diag.MaxDetailBytes)
	apiErr := &APIError{
		Method:     method,
		URL:        url,
		StatusCode: statusCode,
		Body:       boundedDetail,
	}
	var parsed gceAPIErrorResp
	if len(raw) > 0 && json.Unmarshal(raw, &parsed) == nil && parsed.Error != nil {
		code := parsed.Error.Code
		if code == 0 {
			code = statusCode
		}
		status := strings.TrimSpace(parsed.Error.Status)
		reason := ""
		if len(parsed.Error.Errors) > 0 {
			reason = strings.TrimSpace(parsed.Error.Errors[0].Reason)
		}
		var tags []string
		if status != "" {
			tags = append(tags, status)
		}
		if reason != "" && !strings.EqualFold(reason, status) {
			tags = append(tags, reason)
		}
		msg := strings.TrimSpace(parsed.Error.Message)
		if msg == "" && len(parsed.Error.Errors) > 0 {
			msg = strings.TrimSpace(parsed.Error.Errors[0].Message)
		}
		msg = strings.Join(strings.Fields(msg), " ")
		if len(tags) > 0 && msg != "" {
			apiErr.formatted = fmt.Sprintf("gcp API %s %s failed (%d %s): %s", method, url, code, strings.Join(tags, "/"), msg)
		} else if len(tags) > 0 {
			apiErr.formatted = fmt.Sprintf("gcp API %s %s failed (%d %s)", method, url, code, strings.Join(tags, "/"))
		} else if msg != "" {
			apiErr.formatted = fmt.Sprintf("gcp API %s %s failed (%d): %s", method, url, code, msg)
		} else {
			apiErr.formatted = fmt.Sprintf("gcp API %s %s failed (%d)", method, url, code)
		}
		return classifyGCEError(code, status, reason, msg, apiErr.formatted, apiErr)
	}

	condensed := diag.SanitizeDetail(string(raw), 400)
	if condensed == "" {
		apiErr.formatted = fmt.Sprintf("gcp API %s %s failed (%d)", method, url, statusCode)
	} else {
		apiErr.formatted = fmt.Sprintf("gcp API %s %s failed (%d): %s", method, url, statusCode, condensed)
	}
	return classifyGCEError(statusCode, "", "", condensed, apiErr.formatted, apiErr)
}

func classifyGCEError(statusCode int, status, reason, msg, summary string, cause error) *diag.DiagnosticError {
	upper := strings.ToUpper(strings.Join([]string{status, reason, msg}, " "))
	detail := summary

	switch {
	case strings.Contains(upper, "QUOTA_EXCEEDED") || strings.Contains(upper, "QUOTA"):
		return diag.New(
			diag.CodeGCPQuotaExceeded,
			summary,
			"Open Safety -> Check Live GPU Quotas to see which GCP quota needs a limit increase.",
			detail,
			cause,
		)
	case strings.Contains(upper, "ZONE_RESOURCE_POOL_EXHAUSTED") || strings.Contains(upper, "RESOURCE_EXHAUSTED") || strings.Contains(upper, "STOCKOUT"):
		return diag.New(
			diag.CodeGCPZoneStockout,
			summary,
			"GCP Spot GPU capacity is temporarily exhausted in this zone. Retry Spot or launch On-Demand.",
			detail,
			cause,
		)
	case strings.Contains(upper, "PERMISSION_DENIED") || statusCode == http.StatusForbidden:
		return diag.New(
			diag.CodeGCPPermissionDenied,
			summary,
			"Verify your GCP Service Account or gcloud user has Compute Admin (roles/compute.admin) on this project.",
			detail,
			cause,
		)
	case strings.Contains(upper, "UNAUTHENTICATED") || statusCode == http.StatusUnauthorized:
		return diag.New(
			diag.CodeGCPUnauthenticated,
			summary,
			"Refresh your GCP credentials: run `gcloud auth login` or re-select a valid Service Account JSON key in Config.",
			detail,
			cause,
		)
	default:
		return diag.New(
			diag.CodeGCPAPIError,
			summary,
			"",
			detail,
			cause,
		)
	}
}

func classifyGCEOperationError(errPrefix, opName, opCode, opMessage string) *diag.DiagnosticError {
	code := strings.TrimSpace(opCode)
	cleanMsg := diag.SanitizeDetail(opMessage, 240)
	summary := fmt.Sprintf("%s %s failed (%s): %s", errPrefix, opName, code, cleanMsg)
	if cleanMsg == "" {
		summary = fmt.Sprintf("%s %s failed (%s)", errPrefix, opName, code)
	}
	d := classifyGCEError(0, code, "", opMessage, summary, nil)
	if d.Code == diag.CodeGCPAPIError {
		return diag.New(diag.CodeGCPOpError, summary, "", summary, nil)
	}
	return d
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
				return classifyGCEOperationError(errPrefix, opName, e.Code, e.Message)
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
	reqURL, err := c.computeURLWithQuery(url.Values{"fields": {fieldsOperation}}, "projects", c.Project, "zones", c.Zone, "operations", opName)
	if err != nil {
		return err
	}
	return c.pollOp(ctx, reqURL, opName, c.opPollInterval(3*time.Second), "gcp operation")
}

func (c *Client) waitRegionalOp(ctx context.Context, region, opName string) error {
	if strings.TrimSpace(opName) == "" {
		return nil
	}
	reqURL, err := c.computeURLWithQuery(url.Values{"fields": {fieldsOperation}}, "projects", c.Project, "regions", region, "operations", opName)
	if err != nil {
		return err
	}
	return c.pollOp(ctx, reqURL, opName, c.opPollInterval(3*time.Second), "gcp regional operation")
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
	var (
		reqURL string
		err    error
	)
	switch {
	case strings.TrimSpace(c.Zone) != "":
		reqURL, err = c.computeURLWithQuery(url.Values{"fields": {fieldsNameOnly}}, "projects", c.Project, "zones", strings.TrimSpace(c.Zone))
	case strings.TrimSpace(c.Region) != "":
		reqURL, err = c.computeURLWithQuery(url.Values{"fields": {fieldsNameOnly}}, "projects", c.Project, "regions", strings.TrimSpace(c.Region))
	default:
		reqURL, err = c.computeURLWithQuery(url.Values{"maxResults": {"1"}, "fields": {fieldsItemsNameOnly}}, "projects", c.Project, "zones")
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
	ordered, existingDiskZone, _, err := c.resolveCandidateZones(ctx, instanceName, machineType, gpuType, strings.TrimSpace(instanceName) != "")
	return ordered, existingDiskZone, err
}

func (c *Client) resolveCandidateZones(ctx context.Context, instanceName, machineType, gpuType string, checkExistingDisk bool) ([]string, string, map[string]accelInfo, error) {
	if _, err := c.getToken(ctx); err != nil {
		return nil, "", nil, err
	}

	region := c.EffectiveRegion()
	mtLower := strings.ToLower(strings.TrimSpace(machineType))
	gpuLower := strings.ToLower(strings.TrimSpace(gpuType))
	needAccelCheck := !BuiltInGPUMachine(mtLower) && gpuLower != ""
	diskName := ""
	if checkExistingDisk && strings.TrimSpace(instanceName) != "" {
		diskName = cloudutil.GamesStorageName(instanceName)
	}

	var (
		zones        []string
		mtZones      map[string]bool
		accelZones   map[string]accelInfo
		matchedDisks []aggregatedDiskMatch
		disksErr     error
		wg           sync.WaitGroup
	)
	wg.Add(1)
	go func() {
		defer wg.Done()
		zones = c.listZones(ctx)
	}()
	if mtLower != "" {
		wg.Add(1)
		go func() {
			defer wg.Done()
			mtZones = c.listZonesWithMachineType(ctx, mtLower)
		}()
	}
	if needAccelCheck {
		wg.Add(1)
		go func() {
			defer wg.Done()
			accelZones = c.listZonesWithAcceleratorType(ctx, gpuLower)
		}()
	}
	if diskName != "" {
		wg.Add(1)
		go func() {
			defer wg.Done()
			matchedDisks, disksErr = c.findAggregatedDisks(ctx, diskName, fieldsAggregatedDiskName)
		}()
	}
	wg.Wait()

	var regionZones []string
	for _, z := range zones {
		if region == "" || RegionFromZone(z) == region {
			regionZones = append(regionZones, z)
		}
	}
	slices.Sort(regionZones)
	if len(regionZones) == 0 {
		if c.Zone != "" {
			return []string{c.Zone}, "", accelZones, nil
		}
		return nil, "", nil, fmt.Errorf("no live zones found for region %q (sync cloud and select a region)", region)
	}

	var eligible []string
	for _, z := range regionZones {
		if mtLower != "" && !mtZones[z] {
			continue
		}
		if needAccelCheck {
			if _, ok := accelZones[z]; !ok {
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
	if diskName != "" && disksErr == nil {
		for _, m := range matchedDisks {
			if m.disk.Name == diskName && m.zone != "" && (region == "" || RegionFromZone(m.zone) == region) {
				existingDiskZone = m.zone
				break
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

	return ordered, existingDiskZone, accelZones, nil
}

// ResolveZoneForMachine resolves a concrete zone when GCP_ZONE is empty ("Any"),
// picking the first live zone in c.Region that actually supports the requested machine & GPU.
func (c *Client) ResolveZoneForMachine(ctx context.Context, machineType, gpuType string) (string, error) {
	zone, _, err := c.resolveZoneForMachine(ctx, machineType, gpuType)
	return zone, err
}

func (c *Client) resolveZoneForMachine(ctx context.Context, machineType, gpuType string) (string, int, error) {
	if c.Zone != "" {
		return c.Zone, 0, nil
	}
	candidates, _, accelZones, err := c.resolveCandidateZones(ctx, "", machineType, gpuType, false)
	if err != nil {
		return "", 0, err
	}
	c.Zone = candidates[0]
	maxCards := 0
	if info, ok := accelZones[c.Zone]; ok {
		maxCards = info.MaxCards
	}
	return c.Zone, maxCards, nil
}

// ResolveInstanceZone resolves the concrete zone of an existing GCP instance
// via aggregated list when c.Zone is empty (e.g. GCP_ZONE=Any).
func (c *Client) ResolveInstanceZone(ctx context.Context, name string) (string, error) {
	if z := strings.TrimSpace(c.Zone); z != "" {
		c.Zone = z
		return c.Zone, nil
	}
	matches, err := c.findAggregatedInstances(ctx, name, fieldsAggregatedInstanceName)
	if err != nil {
		return "", err
	}
	region := c.EffectiveRegion()
	for _, m := range matches {
		if m.instance.Name == name && (region == "" || RegionFromZone(m.zone) == region) {
			c.Zone = m.zone
			return c.Zone, nil
		}
	}
	for _, m := range matches {
		if m.instance.Name == name {
			c.Zone = m.zone
			return c.Zone, nil
		}
	}
	return "", fmt.Errorf("GCP instance %q not found in project %s", name, c.Project)
}

// ResolveDiskZone resolves the concrete zone of an existing GCP persistent disk
// via aggregated list when c.Zone is empty (e.g. GCP_ZONE=Any).
func (c *Client) ResolveDiskZone(ctx context.Context, diskName string) (string, error) {
	if z := strings.TrimSpace(c.Zone); z != "" {
		c.Zone = z
		return c.Zone, nil
	}
	matches, err := c.findAggregatedDisks(ctx, diskName, fieldsAggregatedDiskName)
	if err != nil {
		return "", err
	}
	region := c.EffectiveRegion()
	for _, m := range matches {
		if m.disk.Name == diskName && m.zone != "" && (region == "" || RegionFromZone(m.zone) == region) {
			c.Zone = m.zone
			return c.Zone, nil
		}
	}
	for _, m := range matches {
		if m.disk.Name == diskName && m.zone != "" {
			c.Zone = m.zone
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
	var inst gceInstanceResp
	if z := strings.TrimSpace(c.Zone); z != "" {
		c.Zone = z
		reqURL, err := c.computeURLWithQuery(url.Values{"fields": {fieldsInstanceStatus}}, "projects", c.Project, "zones", c.Zone, "instances", name)
		if err != nil {
			return nil, err
		}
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
	} else {
		resolved, zone, found, err := c.lookupAggregatedInstance(ctx, name, fieldsAggregatedInstanceStatus)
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
		c.Zone = zone
		inst = resolved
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
	lastStart := cloudutil.NormalizeRFC3339(inst.LastStartTimestamp)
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

func isAWSProvider(env *config.Env) bool {
	if env == nil {
		return false
	}
	provider := strings.ToLower(strings.TrimSpace(env.Get("CLOUD_PROVIDER")))
	if provider == "aws" {
		return true
	}
	if provider == "gcp" {
		return false
	}
	if env.Values != nil {
		_, hasAWSGames := env.Values["AWS_GAMES_DISK_GB"]
		_, hasAWSRegion := env.Values["AWS_REGION"]
		_, hasGCPGames := env.Values["GCP_GAMES_DISK_GB"]
		_, hasGCPProject := env.Values["GCP_PROJECT"]
		if (hasAWSGames || hasAWSRegion) && !hasGCPGames && !hasGCPProject {
			return true
		}
	}
	return false
}

func expectGamesDisk(env *config.Env) bool {
	if env == nil {
		return false
	}
	if isAWSProvider(env) {
		return env.GetInt("AWS_GAMES_DISK_GB", 100) > 0
	}
	return env.GetInt("GCP_GAMES_DISK_GB", 100) > 0
}

// BuildStartupScript renders the embedded Ubuntu bootstrap script with env vars.
func BuildStartupScript(env *config.Env) (string, error) {
	if err := env.EnsureProvisioningCredentials(false); err != nil {
		return "", err
	}
	raw, err := cloudrig.Files.ReadFile("lib/bootstrap.sh")
	if err != nil {
		return "", fmt.Errorf("read embedded bootstrap.sh: %w", err)
	}
	raw = bytes.ReplaceAll(raw, []byte("\r\n"), []byte("\n"))
	fallbackRes := config.SanitizeResolution(env.Get("GAME_RES"), "1920x1080")
	fallbackFPS := config.SanitizeFPS(env.Get("GAME_FPS"), 60)
	expectGames := "0"
	if expectGamesDisk(env) {
		expectGames = "1"
	}
	header := fmt.Sprintf(`#!/usr/bin/env bash
CLOUDRIG_TS_AUTH_KEY=%s
export CLOUDRIG_TS_HOSTNAME=%s
export CLOUDRIG_IDLE_MIN=%s
export CLOUDRIG_MAX_SESSION_HOURS=%s
export CLOUDRIG_SUNSHINE_USER=%s
CLOUDRIG_SUNSHINE_PASS=%s
export CLOUDRIG_GAME_RES=%s
export CLOUDRIG_GAME_FPS=%s
export CLOUDRIG_EXPECT_GAMES_DISK=%s
`,
		shellSingleQuote(env.Get("TAILSCALE_AUTH_KEY")),
		shellSingleQuote(env.Get("TAILSCALE_HOSTNAME")),
		shellSingleQuote(env.Get("GAME_IDLE_MIN")),
		shellSingleQuote(env.Get("GAME_MAX_SESSION_HOURS")),
		shellSingleQuote(env.Get("SUNSHINE_USER")),
		shellSingleQuote(env.Get("SUNSHINE_PASS")),
		shellSingleQuote(fallbackRes),
		shellSingleQuote(strconv.Itoa(fallbackFPS)),
		shellSingleQuote(expectGames),
	)
	body := strings.ReplaceAll(string(raw), "\r\n", "\n")
	return header + "\n" + body, nil
}

func escapePowerShellSingleQuoted(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		switch r {
		case '\r', '\n', 0, '\u0085', '\u2028', '\u2029':
			continue
		case '\'', '\u2018', '\u2019', '\u201a', '\u201b':
			b.WriteRune(r)
			b.WriteRune(r)
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

func powerShellBase64Expr(s string) string {
	encoded := base64.StdEncoding.EncodeToString([]byte(s))
	return fmt.Sprintf("[System.Text.Encoding]::UTF8.GetString([System.Convert]::FromBase64String('%s'))", encoded)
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

func resolveNonDefaultPassword(env *config.Env, key string, needWin bool) string {
	if env != nil {
		_ = env.EnsureProvisioningCredentials(needWin)
		p := strings.TrimSpace(env.Get(key))
		if p != "" && !config.IsLegacyDefaultPassword(p) {
			return p
		}
	}
	if gen, err := config.GeneratePassword(24); err == nil {
		return gen
	}
	return ""
}

// BuildWindowsBootTaskScript returns the C:\ProgramData\CloudRig\boot.ps1 script
// executed by the CloudRigBoot scheduled task on every Windows boot. It polls
// GCP metadata or AWS EC2 user-data (IMDSv2 with IMDSv1 fallback) when available,
// skips rerunning full bootstrap payloads once C:\cloudrig-ready exists, resumes
// local bootstrap.ps1 on AWS before readiness, and falls back to starting
// Tailscale and Sunshine services.
func BuildWindowsBootTaskScript() string {
	var b strings.Builder
	b.WriteString("$isReady = Test-Path 'C:\\cloudrig-ready'\n")
	b.WriteString("$ranMeta = $false\n")
	b.WriteString("$skippedBootstrap = $false\n")
	b.WriteString("try {\n")
	b.WriteString("  $meta = Invoke-RestMethod -Headers @{'Metadata-Flavor'='Google'} -Uri 'http://metadata.google.internal/computeMetadata/v1/instance/attributes/windows-startup-script-ps1' -TimeoutSec 5 -ErrorAction Stop\n")
	b.WriteString("  if ($meta) {\n")
	b.WriteString("    if ($isReady -and ($meta -like '*Invoke-CloudRigInstaller*')) {\n")
	b.WriteString("      $skippedBootstrap = $true\n")
	b.WriteString("    } else {\n")
	b.WriteString("      Invoke-Expression $meta\n")
	b.WriteString("      $ranMeta = $true\n")
	b.WriteString("    }\n")
	b.WriteString("  }\n")
	b.WriteString("} catch {}\n")
	b.WriteString("if (-not $ranMeta -and -not $skippedBootstrap) {\n")
	b.WriteString("  try {\n")
	b.WriteString("    $headers = @{}\n")
	b.WriteString("    try {\n")
	b.WriteString("      $token = Invoke-RestMethod -Method Put -Headers @{'X-aws-ec2-metadata-token-ttl-seconds'='60'} -Uri 'http://169.254.169.254/latest/api/token' -TimeoutSec 3 -ErrorAction Stop\n")
	b.WriteString("      if ($token) { $headers['X-aws-ec2-metadata-token'] = $token }\n")
	b.WriteString("    } catch {}\n")
	b.WriteString("    $awsMeta = Invoke-RestMethod -Headers $headers -Uri 'http://169.254.169.254/latest/user-data' -TimeoutSec 5 -ErrorAction Stop\n")
	b.WriteString("    if ($awsMeta -and $awsMeta -match '(?s)<powershell>(.*?)</powershell>') {\n")
	b.WriteString("      if ($isReady -and ($Matches[1] -like '*Invoke-CloudRigInstaller*')) {\n")
	b.WriteString("        $skippedBootstrap = $true\n")
	b.WriteString("      } else {\n")
	b.WriteString("        Invoke-Expression $Matches[1]\n")
	b.WriteString("        $ranMeta = $true\n")
	b.WriteString("      }\n")
	b.WriteString("    }\n")
	b.WriteString("  } catch {}\n")
	b.WriteString("}\n")
	b.WriteString("if (-not $ranMeta -and -not $isReady -and (Test-Path 'C:\\ProgramData\\CloudRig\\bootstrap.ps1')) {\n")
	b.WriteString("  & 'C:\\ProgramData\\CloudRig\\bootstrap.ps1'\n")
	b.WriteString("  $ranMeta = $true\n")
	b.WriteString("}\n")
	b.WriteString("if (-not $ranMeta) {\n")
	b.WriteString("  Start-Service -Name 'Tailscale' -ErrorAction SilentlyContinue\n")
	b.WriteString("  Start-Service -Name 'SunshineService' -ErrorAction SilentlyContinue\n")
	b.WriteString("}\n")
	return compactWatchdogPowerShell(b.String())
}

// BuildWindowsSetupCompleteCmd returns the native Windows SetupComplete.cmd
// first-boot trigger staged at C:\Windows\Setup\Scripts\SetupComplete.cmd.
// It ensures C:\ProgramData\CloudRig\{bootstrap.ps1,boot.ps1} are present,
// registers the CloudRigBoot scheduled task during first-boot handoff, and
// runs bootstrap.ps1 when C:\cloudrig-ready does not yet exist.
func BuildWindowsSetupCompleteCmd() string {
	var b strings.Builder
	b.WriteString("@echo off\r\n")
	b.WriteString("setlocal\r\n")
	b.WriteString("set \"CLOUDRIG_DIR=C:\\ProgramData\\CloudRig\"\r\n")
	b.WriteString("if not exist \"%CLOUDRIG_DIR%\" mkdir \"%CLOUDRIG_DIR%\"\r\n")
	b.WriteString("icacls \"%CLOUDRIG_DIR%\" /inheritance:r /grant:r \"*S-1-5-18:(OI)(CI)F\" \"*S-1-5-32-544:(OI)(CI)F\" >nul 2>&1\r\n")
	b.WriteString("if exist \"%~dp0bootstrap.ps1\" copy /Y \"%~dp0bootstrap.ps1\" \"%CLOUDRIG_DIR%\\bootstrap.ps1\" >nul\r\n")
	b.WriteString("if exist \"%~dp0boot.ps1\" copy /Y \"%~dp0boot.ps1\" \"%CLOUDRIG_DIR%\\boot.ps1\" >nul\r\n")
	b.WriteString("if exist \"%CLOUDRIG_DIR%\\bootstrap.ps1\" icacls \"%CLOUDRIG_DIR%\\bootstrap.ps1\" /inheritance:r /grant:r \"*S-1-5-18:F\" \"*S-1-5-32-544:F\" >nul 2>&1\r\n")
	b.WriteString("if exist \"%~dp0bootstrap.ps1\" icacls \"%~dp0bootstrap.ps1\" /inheritance:r /grant:r \"*S-1-5-18:F\" \"*S-1-5-32-544:F\" >nul 2>&1\r\n")
	b.WriteString("schtasks /Create /TN \"CloudRigBoot\" /SC ONSTART /RU SYSTEM /RL HIGHEST /F /TR \"powershell.exe -NoProfile -ExecutionPolicy Bypass -File C:\\ProgramData\\CloudRig\\boot.ps1\" >nul 2>&1\r\n")
	b.WriteString("if not exist \"C:\\cloudrig-ready\" (\r\n")
	b.WriteString("  powershell.exe -NoProfile -ExecutionPolicy Bypass -File \"%CLOUDRIG_DIR%\\bootstrap.ps1\"\r\n")
	b.WriteString(")\r\n")
	b.WriteString("if exist \"C:\\cloudrig-ready\" (\r\n")
	b.WriteString("  if exist \"%CLOUDRIG_DIR%\\bootstrap.ps1\" del /F /Q \"%CLOUDRIG_DIR%\\bootstrap.ps1\" >nul 2>&1\r\n")
	b.WriteString("  if exist \"%~dp0bootstrap.ps1\" del /F /Q \"%~dp0bootstrap.ps1\" >nul 2>&1\r\n")
	b.WriteString(")\r\n")
	return b.String()
}

// compactWatchdogPowerShell strips blank lines, indentation, and full-line comments
// from the embedded Layer-2 watchdog script so the gzipped reinstall.sh handoff
// payload stays safely under the AWS EC2 16 KiB user-data limit.
func compactWatchdogPowerShell(script string) string {
	lines := strings.Split(script, "\n")
	out := make([]string, 0, len(lines))
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		out = append(out, trimmed)
	}
	return strings.Join(out, "\n") + "\n"
}

// stripPowerShellCommentsAndBlankLines removes blank lines and full-line `#` comments
// while preserving leading indentation of code lines.
func stripPowerShellCommentsAndBlankLines(script string) string {
	lines := strings.Split(script, "\n")
	out := make([]string, 0, len(lines))
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		out = append(out, strings.TrimRight(line, " \t"))
	}
	return strings.Join(out, "\n") + "\n"
}

func gzipBase64(s string) string {
	var buf bytes.Buffer
	gz, err := gzip.NewWriterLevel(&buf, gzip.BestCompression)
	if err != nil {
		gz = gzip.NewWriter(&buf)
	}
	_, _ = gz.Write([]byte(s))
	_ = gz.Close()
	return base64.StdEncoding.EncodeToString(buf.Bytes())
}

// BuildWindowsReinstallScript returns a Linux startup script that converts the
// freshly booted Ubuntu 22.04 VM into Windows 11 Pro using bin456789/reinstall
// (avoiding cloud Windows Server license fees) and stages the native Windows
// first-boot handoff (C:\ProgramData\CloudRig\bootstrap.ps1,
// C:\ProgramData\CloudRig\boot.ps1, and SetupComplete.cmd) before rebooting.
//
// If WIN_DD_IMAGE_URL is configured, it runs Feature 2 (`reinstall.sh dd --img=...`).
// Otherwise, it runs unattended official Windows 11 Pro ISO installation
// (`reinstall.sh windows --image-name="Windows 11 Pro" --lang=en-us`).
func BuildWindowsReinstallScript(env *config.Env, isGCP bool, bootstrapScript string) string {
	if strings.TrimSpace(bootstrapScript) == "" {
		bootstrapScript = BuildWindowsBootstrapScript(env)
	}
	bootTaskScript := BuildWindowsBootTaskScript()
	setupCompleteCmd := BuildWindowsSetupCompleteCmd()

	bootstrapB64 := gzipBase64(bootstrapScript)
	bootTaskB64 := gzipBase64(bootTaskScript)
	setupCompleteB64 := gzipBase64(setupCompleteCmd)

	ddURL := strings.TrimSpace(env.Get("WIN_DD_IMAGE_URL"))
	isoURL := strings.TrimSpace(env.Get("WIN_ISO_URL"))
	var winPass string
	if ddURL == "" {
		winPass = resolveNonDefaultPassword(env, "WIN_PASSWORD", true)
	}
	reinstallURL := cmp.Or(strings.TrimSpace(env.Get("REINSTALL_SCRIPT_URL")), reinstallScriptURL)
	reinstallSHA256 := strings.ToLower(cmp.Or(strings.TrimSpace(env.Get("REINSTALL_SCRIPT_SHA256")), reinstallScriptSHA256))

	var b strings.Builder
	b.WriteString("#!/usr/bin/env bash\n")
	b.WriteString("set -euo pipefail\n")
	b.WriteString("umask 077\n")
	b.WriteString("exec > >(tee -a /var/log/cloudrig-reinstall.log) 2>&1\n")
	b.WriteString("[ -f /root/.cloudrig-reinstall-started ] && exit 0\n")
	b.WriteString("LOCK_DIR=/run/cloudrig-reinstall.lock\n")
	b.WriteString("if ! mkdir \"$LOCK_DIR\" 2>/dev/null; then exit 0; fi\n")
	b.WriteString("trap 'rmdir \"$LOCK_DIR\" 2>/dev/null || true' EXIT\n")
	b.WriteString("echo '[cloudrig] Starting Windows 11 Pro reinstall...'\n")
	b.WriteString("cd /root\n")

	// Stage first-boot Windows handoff payloads before running reinstall.sh so both
	// ISO ($OEM$/SetupComplete.cmd) and DD modes can inject them prior to reboot.
	b.WriteString("H=/root/cloudrig-handoff\nO=\"$H/oem\"\n")
	b.WriteString("mkdir -p \"$H\" \"$O\"'/$1/ProgramData/CloudRig' \"$O\"'/$$/Setup/Scripts'\nchmod 700 \"$H\"\n")
	b.WriteString("u(){ base64 -d|gzip -d>\"$1\"; }\n")
	fmt.Fprintf(&b, "u \"$H/bootstrap.ps1\"<<'CLOUDRIG_BOOTSTRAP_B64'\n%s\nCLOUDRIG_BOOTSTRAP_B64\n", bootstrapB64)
	fmt.Fprintf(&b, "u \"$H/boot.ps1\"<<'CLOUDRIG_BOOT_B64'\n%s\nCLOUDRIG_BOOT_B64\n", bootTaskB64)
	fmt.Fprintf(&b, "u \"$H/SetupComplete.cmd\"<<'CLOUDRIG_SETUPCOMPLETE_B64'\n%s\nCLOUDRIG_SETUPCOMPLETE_B64\n", setupCompleteB64)
	b.WriteString("cp -f \"$H/bootstrap.ps1\" \"$O\"'/$1/ProgramData/CloudRig/bootstrap.ps1'\n")
	b.WriteString("cp -f \"$H/boot.ps1\" \"$O\"'/$1/ProgramData/CloudRig/boot.ps1'\n")
	b.WriteString("cp -f \"$H\"/{SetupComplete.cmd,bootstrap.ps1,boot.ps1} \"$O\"'/$$/Setup/Scripts/'\n")

	fmt.Fprintf(&b, "REINSTALL_URL=%s\n", shellSingleQuote(reinstallURL))
	b.WriteString("curl -fsSL \"$REINSTALL_URL\" -o /root/reinstall.sh || wget -O /root/reinstall.sh \"$REINSTALL_URL\"\n")
	fmt.Fprintf(&b, "printf '%%s  /root/reinstall.sh\\n' %s | sha256sum -c - || { echo '[cloudrig] reinstall.sh SHA256 mismatch' >&2; rm -f /root/reinstall.sh; exit 1; }\n", shellSingleQuote(reinstallSHA256))
	b.WriteString("chmod +x /root/reinstall.sh\n")

	b.WriteString(`redact_reinstall_output() {
awk -v p="${1:-}" 'BEGIN{w="";if(p!=""&&(getline w<p)>0)close(p)}{if(w!="")while((i=index($0,w))>0)$0=substr($0,1,i-1)"[REDACTED]"substr($0,i+length(w));gsub(/--[Pp][Aa][Ss][Ss][Ww][Oo][Rr][Dd](=|[ \t]+)[^ \t]+/,"--password=[REDACTED]");print;fflush()}'
}
`)

	if ddURL != "" {
		// Feature 2: DD raw/vhd/gz/xz/zst Windows 11 Pro image directly to hard disk
		b.WriteString("echo '[cloudrig] reinstall.sh dd...'\n")
		fmt.Fprintf(&b, "bash /root/reinstall.sh dd --img=%s --allow-ping 2>&1 | redact_reinstall_output ''\n",
			shellSingleQuote(ddURL),
		)
	} else {
		// Unattended official Windows 11 Pro ISO install (auto-bypasses TPM/CPU & injects VirtIO/cloud drivers)
		b.WriteString("echo '[cloudrig] reinstall.sh windows...'\n")
		b.WriteString("WIN_PASS_FILE=\"$(mktemp /tmp/cloudrig-win-pass.XXXXXX)\"\n")
		b.WriteString("chmod 600 \"$WIN_PASS_FILE\"\n")
		b.WriteString("trap 'rm -f \"${WIN_PASS_FILE:-}\"' EXIT INT TERM\n")
		fmt.Fprintf(&b, "printf '%%s' %s > \"$WIN_PASS_FILE\"\n", shellSingleQuote(winPass))
		b.WriteString("WIN_PASS_VAL=\"$(<\"$WIN_PASS_FILE\")\"\n")
		args := []string{
			"windows",
			`--image-name='Windows 11 Pro'`,
			"--lang=en-us",
			`"--password=$WIN_PASS_VAL"`,
			"--allow-ping",
		}
		if isoURL != "" {
			args = append(args, "--iso="+shellSingleQuote(isoURL))
		}
		if isGCP {
			// Avoids UEFI WinPE reboot loops on GCP with modern Windows 11 ISOs
			args = append(args, "--force-boot-mode", "bios")
		}
		fmt.Fprintf(&b, "bash /root/reinstall.sh %s 2>&1 | redact_reinstall_output \"$WIN_PASS_FILE\"\n", strings.Join(args, " "))
		b.WriteString("unset WIN_PASS_VAL\n")
		b.WriteString("rm -f \"$WIN_PASS_FILE\"\n")
	}

	b.WriteString(`stage_cloudrig_windows_handoff() {
local t c d i=() p=ProgramData/CloudRig s=Setup/Scripts a='$OEM$/$1/'$p b='$OEM$/$$/'$s
for t in /os/sources /mnt/sources /boot/reinstall/sources /reinstall/sources;do
[ -d "$t" ]||continue
mkdir -p "$t/$a" "$t/$b"
cp -f "$H"/{bootstrap.ps1,boot.ps1} "$t/$a/"
cp -f "$H"/{SetupComplete.cmd,bootstrap.ps1,boot.ps1} "$t/$b/"
done
for t in /os /mnt /mnt/windows;do
[ -d "$t/Windows/System32" ]||continue
mkdir -p "$t/$p" "$t/Windows/$s"
cp -f "$H"/{bootstrap.ps1,boot.ps1} "$t/$p/"
cp -f "$H/SetupComplete.cmd" "$t/Windows/Setup/Scripts/SetupComplete.cmd"
done
command -v cpio>/dev/null 2>&1||return 0
for c in /reinstall-initrd /boot/reinstall-initrd /os/initrd.img /boot/initrd.reinstall;do [ -f "$c" ]&&i+=("$c");done
[ "${#i[@]}" -gt 0 ]||return 0
d="$(mktemp -d)";mkdir -p "$d/cloudrig-handoff"
cp -f "$H"/{bootstrap.ps1,boot.ps1,SetupComplete.cmd} "$d/cloudrig-handoff/"
for c in "${i[@]}";do (cd "$d"&&find cloudrig-handoff -print0|cpio --null -ov --format=newc 2>/dev/null|gzip -9)>>"$c";done
rm -rf "$d"
}
stage_cloudrig_windows_handoff
echo '[cloudrig] Staged handoff; rebooting...'
touch /root/.cloudrig-reinstall-started
sync
reboot
`)
	return b.String()
}

// BuildWindowsWatchdogConfig returns the JSON configuration written to
// C:\ProgramData\CloudRig\watchdog.json for the Windows Layer 2 watchdog.
func BuildWindowsWatchdogConfig(env *config.Env) string {
	idleMin := env.GetInt("GAME_IDLE_MIN", 15)
	if idleMin < 0 {
		idleMin = 15
	}
	maxHours := env.GetInt("GAME_MAX_SESSION_HOURS", 6)
	if maxHours < 0 {
		maxHours = 6
	}
	return fmt.Sprintf(`{"IDLE_LIMIT":%d,"MAX_SESSION_HOURS":%d,"BOOT_GRACE":20}`, idleMin, maxHours)
}

// BuildWindowsWatchdogScript returns the self-contained PowerShell Layer 2
// 3-signal idle & max-session watchdog script (mirroring lib/bootstrap.sh).
func BuildWindowsWatchdogScript() string {
	return `# CloudRig Layer-2 Windows on-host dead-man's switch.
# Checks 3 busy signals before counting an idle minute:
#   1. Streaming   -> outbound bytes on Tailscale adapter >= 200 KB/min
#   2. Downloading -> inbound bytes on default WAN NIC >= 10 MB/min
#   3. Installing  -> Steam appmanifest StateFlags & 1024 with recent file writes
$ErrorActionPreference = 'SilentlyContinue'

$crDir = 'C:\ProgramData\CloudRig'
$confPath = Join-Path $crDir 'watchdog.json'
$stateDir = Join-Path $crDir 'watchdog'
$logPath = Join-Path $crDir 'watchdog.log'
New-Item -ItemType Directory -Force -Path $stateDir -ErrorAction SilentlyContinue | Out-Null

$idleLimit = 15
$maxSessionHours = 6
$bootGrace = 20
$txThreshold = [int64]204800
$rxThreshold = [int64]10485760
$steamQuiet = 10

if (Test-Path $confPath) {
  try {
    $cfg = Get-Content -Path $confPath -Raw -ErrorAction Stop | ConvertFrom-Json
    if ($null -ne $cfg.IDLE_LIMIT) { $idleLimit = [int]$cfg.IDLE_LIMIT }
    if ($null -ne $cfg.MAX_SESSION_HOURS) { $maxSessionHours = [int]$cfg.MAX_SESSION_HOURS }
    if ($null -ne $cfg.BOOT_GRACE) { $bootGrace = [int]$cfg.BOOT_GRACE }
  } catch {}
}

function Write-WatchdogLog([string]$msg) {
  $ts = (Get-Date).ToUniversalTime().ToString('yyyy-MM-ddTHH:mm:ssZ')
  Add-Content -Path $logPath -Value "$ts [cloudrig-watchdog] $msg" -Encoding UTF8 -ErrorAction SilentlyContinue
}

$uptimeSec = [int64]0
try {
  $os = Get-CimInstance -ClassName Win32_OperatingSystem -ErrorAction Stop
  $uptimeSec = [int64]((Get-Date) - $os.LastBootUpTime).TotalSeconds
} catch {
  $uptimeSec = [int64]([Environment]::TickCount64 / 1000)
}
if ($uptimeSec -lt 0) { $uptimeSec = 0 }
$uptimeMin = [math]::Floor($uptimeSec / 60)

if ($maxSessionHours -gt 0 -and $uptimeSec -ge ($maxSessionHours * 3600)) {
  Write-WatchdogLog "Max session limit (${maxSessionHours}h) reached. Powering off."
  & shutdown.exe /s /t 0 /f /d p:4:1 /c "cloudrig max session cap"
  exit 0
}

if ($uptimeMin -lt $bootGrace) {
  Set-Content -Path (Join-Path $stateDir 'idle') -Value '0' -Encoding Ascii -ErrorAction SilentlyContinue
  exit 0
}

if ($idleLimit -le 0) {
  exit 0
}

function Get-CounterDelta([string]$key, [int64]$nowVal) {
  $p = Join-Path $stateDir $key
  $prev = $nowVal
  if (Test-Path $p) {
    $raw = Get-Content -Path $p -Raw -ErrorAction SilentlyContinue
    if ($raw -and ($raw.Trim() -match '^\d+$')) { $prev = [int64]$raw.Trim() }
  }
  Set-Content -Path $p -Value $nowVal.ToString() -Encoding Ascii -ErrorAction SilentlyContinue
  $d = $nowVal - $prev
  if ($d -lt 0) { $d = 0 }
  return $d
}

$tsTx = [int64]0
$tsAdapters = Get-NetAdapter -ErrorAction SilentlyContinue | Where-Object {
  $_.Status -eq 'Up' -and ($_.Name -like '*Tailscale*' -or $_.InterfaceDescription -like '*Tailscale*')
}
foreach ($a in $tsAdapters) {
  $st = Get-NetAdapterStatistics -Name $a.Name -ErrorAction SilentlyContinue
  if ($st) { $tsTx += [int64]$st.SentBytes }
}

$wanRx = [int64]0
$wanIf = Get-NetRoute -DestinationPrefix '0.0.0.0/0' -ErrorAction SilentlyContinue |
  Sort-Object -Property @{Expression={ $_.RouteMetric + $_.InterfaceMetric }} |
  ForEach-Object { Get-NetAdapter -InterfaceIndex $_.InterfaceIndex -ErrorAction SilentlyContinue } |
  Where-Object { $_ -and $_.Status -eq 'Up' -and $_.Name -notlike '*Tailscale*' -and $_.InterfaceDescription -notlike '*Tailscale*' -and $_.Name -notlike '*Loopback*' } |
  Select-Object -First 1
if (-not $wanIf) {
  $wanIf = Get-NetAdapter -ErrorAction SilentlyContinue |
    Where-Object { $_.Status -eq 'Up' -and $_.Name -notlike '*Tailscale*' -and $_.InterfaceDescription -notlike '*Tailscale*' -and $_.Name -notlike '*Loopback*' } |
    Select-Object -First 1
}
if ($wanIf) {
  $st = Get-NetAdapterStatistics -Name $wanIf.Name -ErrorAction SilentlyContinue
  if ($st) { $wanRx = [int64]$st.ReceivedBytes }
}

function Test-SteamWorking {
  $libs = [System.Collections.Generic.HashSet[string]]::new([System.StringComparer]::OrdinalIgnoreCase)
  foreach ($base in @('C:\Program Files (x86)\Steam', 'C:\Program Files\Steam')) {
    if (Test-Path $base) { [void]$libs.Add($base) }
    foreach ($vf in @((Join-Path $base 'steamapps\libraryfolders.vdf'), (Join-Path $base 'config\libraryfolders.vdf'))) {
      if (Test-Path $vf) {
        foreach ($line in (Get-Content -Path $vf -ErrorAction SilentlyContinue)) {
          if ($line -match '"path"\s*"([^"]+)"') {
            $lp = $Matches[1] -replace '\\\\', '\'
            if (Test-Path $lp) { [void]$libs.Add($lp) }
          }
        }
      }
    }
  }
  foreach ($drv in (Get-PSDrive -PSProvider FileSystem -ErrorAction SilentlyContinue)) {
    foreach ($sub in @('SteamLibrary', 'Games')) {
      $cand = Join-Path $drv.Root $sub
      if (Test-Path (Join-Path $cand 'steamapps')) { [void]$libs.Add($cand) }
    }
  }
  $cutoff = (Get-Date).AddMinutes(-$steamQuiet)
  foreach ($lib in $libs) {
    $sa = Join-Path $lib 'steamapps'
    if (-not (Test-Path $sa)) { continue }
    $manifests = Get-ChildItem -Path $sa -Filter 'appmanifest_*.acf' -File -ErrorAction SilentlyContinue
    foreach ($mf in $manifests) {
      $content = Get-Content -Path $mf.FullName -Raw -ErrorAction SilentlyContinue
      if ($content -match '"StateFlags"\s*"(\d+)"') {
        $flags = [int64]$Matches[1]
        if (($flags -band 1024) -ne 0) {
          foreach ($dirName in @('downloading', 'common')) {
            $d = Join-Path $sa $dirName
            if (Test-Path $d) {
              $recent = Get-ChildItem -Path $d -Recurse -File -ErrorAction SilentlyContinue | Where-Object { $_.LastWriteTime -ge $cutoff } | Select-Object -First 1
              if ($recent) { return $true }
            }
          }
        }
      }
    }
  }
  return $false
}

$txDelta = Get-CounterDelta 'tx' $tsTx
$rxDelta = Get-CounterDelta 'rx' $wanRx
$streaming = if ($txDelta -ge $txThreshold) { 1 } else { 0 }
$downloading = if ($rxDelta -ge $rxThreshold) { 1 } else { 0 }
$installing = if (Test-SteamWorking) { 1 } else { 0 }

$idleFile = Join-Path $stateDir 'idle'
$idle = 0
if (Test-Path $idleFile) {
  $rawIdle = Get-Content -Path $idleFile -Raw -ErrorAction SilentlyContinue
  if ($rawIdle -and ($rawIdle.Trim() -match '^\d+$')) { $idle = [int]$rawIdle.Trim() }
}
if ($streaming -eq 1 -or $downloading -eq 1 -or $installing -eq 1) {
  $idle = 0
} else {
  $idle += 1
}
Set-Content -Path $idleFile -Value $idle.ToString() -Encoding Ascii -ErrorAction SilentlyContinue
Write-WatchdogLog "tx=${txDelta}B rx=${rxDelta}B streaming=${streaming} downloading=${downloading} installing=${installing} idle=${idle}/${idleLimit}"

if ($idle -ge $idleLimit) {
  Write-WatchdogLog "Idle limit (${idleLimit}m) reached with no stream, download, or Steam install. Powering off."
  & shutdown.exe /s /t 0 /f /d p:4:1 /c "cloudrig idle watchdog"
}
`
}

// writePowerShellTailscaleUp writes PowerShell statements that Base64-decode
// the Tailscale auth key and hostname into PowerShell variables, store the
// auth key in a restricted temporary file under %SystemRoot%\Temp, invoke
// `tailscale.exe up "--authkey=file:$tsKeyFile" --hostname=$tsHost`, and
// delete the file in a finally block so the raw key never appears on the
// tailscale.exe command line and no raw single-quoted interpolation occurs.
func writePowerShellTailscaleUp(b *strings.Builder, tsKey, tsHost string, checkExit bool) {
	fmt.Fprintf(b, "$tsKey = %s\n", powerShellBase64Expr(tsKey))
	fmt.Fprintf(b, "$tsHost = %s\n", powerShellBase64Expr(tsHost))
	b.WriteString("$tsKeyFile = Join-Path $env:SystemRoot (\"Temp\\cloudrig-tskey-\" + [guid]::NewGuid().ToString('N') + \".tmp\")\n")
	b.WriteString("try {\n")
	b.WriteString("  New-Item -ItemType File -Path $tsKeyFile -Force | Out-Null\n")
	b.WriteString("  icacls $tsKeyFile /inheritance:r /grant:r '*S-1-5-18:F' '*S-1-5-32-544:F' | Out-Null\n")
	b.WriteString("  [System.IO.File]::WriteAllText($tsKeyFile, $tsKey, (New-Object System.Text.UTF8Encoding($false)))\n")
	if checkExit {
		b.WriteString("  & 'C:\\Program Files\\Tailscale\\tailscale.exe' up \"--authkey=file:$tsKeyFile\" --hostname=$tsHost --unattended *>$null\n")
		b.WriteString("  if ($LASTEXITCODE -ne 0) {\n")
		b.WriteString("    $script:LastExitCode = $LASTEXITCODE\n")
		b.WriteString("    throw \"Tailscale authentication failed with exit code $LASTEXITCODE\"\n")
		b.WriteString("  }\n")
	} else {
		b.WriteString("  & 'C:\\Program Files\\Tailscale\\tailscale.exe' up \"--authkey=file:$tsKeyFile\" --hostname=$tsHost --unattended 2>$null\n")
	}
	b.WriteString("} finally {\n")
	b.WriteString("  Remove-Item -LiteralPath $tsKeyFile -Force -ErrorAction SilentlyContinue\n")
	b.WriteString("}\n")
}

// buildWindowsDiskSetupScript returns the shared PowerShell snippet that filters
// secondary persistent games disks (skipping Disk 0 and ephemeral EC2 NVMe
// Instance Storage, and requiring EBS on AWS), brings them online, refreshes
// the Windows storage cache, safely initializes truly blank RAW disks (refusing
// ext4 or any non-zero header), and expands Basic NTFS partitions after
// GCP/AWS disk resizes while logging to C:\cloudrig-disk.log.
// When strict is true (first-boot bootstrap), failures stop the games-disk step.
func buildWindowsDiskSetupScript(indent string, env *config.Env, strict bool) string {
	expectGamesPS := "$false"
	if strict && expectGamesDisk(env) {
		expectGamesPS = "$true"
	}
	isAwsPS := "$false"
	if isAWSProvider(env) {
		isAwsPS = "$true"
	}
	rethrow := ""
	if strict {
		rethrow = "; throw"
	}
	lines := []string{
		"$diskLog = 'C:\\cloudrig-disk.log'",
		"function Write-DiskLog([string]$m) { Add-Content -Path $diskLog -Value \"$(Get-Date -Format o) [cloudrig-disk] $m\" -Encoding UTF8 -ErrorAction SilentlyContinue }",
		fmt.Sprintf("$expectGamesDisk = %s; $isAws = %s", expectGamesPS, isAwsPS),
		"$isEbs = { param($d) $d -and (([string]$d.FriendlyName -like '*Elastic Block Store*') -or ([string]$d.Model -like '*Elastic Block Store*') -or (([string]$d.SerialNumber).Trim() -like 'vol*')) }",
		"if (-not $isAws -and (& $isEbs (Get-Disk -Number 0 -ErrorAction SilentlyContinue))) { $isAws = $true }",
		"$dl = (Get-Date).AddSeconds(90); $gd = @()",
		"while ($true) {",
		"  $gd = @(Get-Disk | Where-Object { $_.Number -gt 0 } | Where-Object {",
		"    if ($_.Number -le 0) { return $false }",
		"    $fn = [string]$_.FriendlyName; $md = [string]$_.Model",
		"    if ($fn -like '*EC2 NVMe Instance Storage*' -or $md -like '*EC2 NVMe Instance Storage*' -or $fn -like '*Instance Storage*' -or $md -like '*Instance Storage*') { return $false }",
		"    if ($isAws) { return (& $isEbs $_) }",
		"    return $true",
		"  })",
		"  if ($gd.Count -gt 0 -or -not $expectGamesDisk -or (Get-Date) -ge $dl) { break }",
		"  Start-Sleep -Seconds 2",
		"}",
	}
	if strict {
		lines = append(lines, "if ($expectGamesDisk -and $gd.Count -eq 0) { $script:LastExitCode = 1; throw 'Expected persistent Games disk was not detected before timeout' }")
	}
	lines = append(lines,
		"$gd | ForEach-Object {",
		"  $diskNum = $_.Number",
		"  if ($_.OperationalStatus -eq 'Offline') {",
		"    try { Set-Disk -Number $_.Number -IsOffline $false -ErrorAction Stop } catch { Write-DiskLog \"disk=$diskNum online failed: $($_.Exception.Message)\""+rethrow+" }",
		"  }",
		"  if ($_.IsReadOnly) {",
		"    try { Set-Disk -Number $_.Number -IsReadOnly $false -ErrorAction Stop } catch { Write-DiskLog \"disk=$diskNum clear-readonly failed: $($_.Exception.Message)\""+rethrow+" }",
		"  }",
		"  Update-HostStorageCache -ErrorAction SilentlyContinue",
		"  $disk = Get-Disk -Number $diskNum -ErrorAction SilentlyContinue",
		"  if (-not $disk) { return }",
		"  if ($disk.PartitionStyle -eq 'RAW') {",
		"    $buf = New-Object byte[] 2048; $readOk = $false; $fs = $null",
		"    try {",
		"      $fs = [System.IO.FileStream]::new(\"\\\\.\\PhysicalDrive$diskNum\", [System.IO.FileMode]::Open, [System.IO.FileAccess]::Read, [System.IO.FileShare]::ReadWrite)",
		"      $readOk = ($fs.Read($buf, 0, $buf.Length) -eq $buf.Length)",
		"    } catch { Write-DiskLog \"WARNING: disk=$diskNum header read failed; refusing init: $($_.Exception.Message)\" } finally { if ($fs) { $fs.Dispose() } }",
		"    if (-not $readOk) { return }",
		"    if ($buf[0x438] -eq 0x53 -and $buf[0x439] -eq 0xEF) { Write-DiskLog \"WARNING: disk=$diskNum ext4 magic (0x53 0xEF at 0x438); refusing init\"; return }",
		"    for ($i = 0; $i -lt $buf.Length; $i++) { if ($buf[$i] -ne 0) { Write-DiskLog \"WARNING: disk=$diskNum non-zero RAW header; refusing init\"; return } }",
		"    try {",
		"      $part = Initialize-Disk -Number $diskNum -PartitionStyle GPT -PassThru -ErrorAction Stop | New-Partition -AssignDriveLetter -UseMaximumSize -ErrorAction Stop",
		"      $vol = $part | Format-Volume -FileSystem NTFS -NewFileSystemLabel 'Games' -Confirm:$false -ErrorAction Stop",
		"      if (-not $part.DriveLetter -and -not ($vol -and $vol.DriveLetter)) { throw \"Failed to mount Games disk $diskNum\" }",
		"      Write-DiskLog \"disk=$diskNum initialized GPT/NTFS (Games)\"",
		"    } catch { Write-DiskLog \"disk=$diskNum init/format failed: $($_.Exception.Message)\""+rethrow+" }",
		"  } else {",
		"    $part = Get-Partition -DiskNumber $diskNum -ErrorAction SilentlyContinue | Where-Object { $_.Type -eq 'Basic' } | Select-Object -Last 1",
		"    if ($part) {",
		"      if (-not $part.DriveLetter -and (-not $part.AccessPaths -or $part.AccessPaths.Count -eq 0)) {",
		"        try { Add-PartitionAccessPath -DiskNumber $diskNum -PartitionNumber $part.PartitionNumber -AssignDriveLetter -ErrorAction Stop; $part = Get-Partition -DiskNumber $diskNum -PartitionNumber $part.PartitionNumber -ErrorAction SilentlyContinue } catch { Write-DiskLog \"disk=$diskNum mount failed: $($_.Exception.Message)\""+rethrow+" }",
		"      }",
		"      $max = (Get-PartitionSupportedSize -DiskNumber $diskNum -PartitionNumber $part.PartitionNumber -ErrorAction SilentlyContinue).SizeMax",
		"      if ($max -gt $part.Size) {",
		"        try {",
		"          Resize-Partition -DiskNumber $diskNum -PartitionNumber $part.PartitionNumber -Size $max -ErrorAction Stop",
		"          Write-DiskLog \"disk=$diskNum partition=$($part.PartitionNumber) resized to $max\"",
		"        } catch { Write-DiskLog \"disk=$diskNum partition=$($part.PartitionNumber) resize failed: $($_.Exception.Message)\""+rethrow+" }",
		"      }",
		"    }",
		"  }",
		"}",
	)
	var b strings.Builder
	for _, line := range lines {
		b.WriteString(indent)
		b.WriteString(line)
		b.WriteByte('\n')
	}
	return b.String()
}

// BuildWindowsBootScript returns a lightweight PowerShell startup snippet for
// pre-baked Windows gaming images to ensure Tailscale, Sunshine, secondary
// games disk setup/resize, and updated Layer 2 watchdog thresholds are active
// on every boot.
func BuildWindowsBootScript(env *config.Env) string {
	tsKey := strings.TrimSpace(env.Get("TAILSCALE_AUTH_KEY"))
	tsHost := cmp.Or(strings.TrimSpace(env.Get("TAILSCALE_HOSTNAME")), "cloudrig-box")
	wdCfg := escapePowerShellSingleQuoted(BuildWindowsWatchdogConfig(env))
	var b strings.Builder
	b.WriteString("$crDir = 'C:\\ProgramData\\CloudRig'\n")
	b.WriteString("New-Item -ItemType Directory -Force -Path $crDir | Out-Null\n")
	fmt.Fprintf(&b, "Set-Content -Path (Join-Path $crDir 'watchdog.json') -Value '%s' -Encoding UTF8\n", wdCfg)
	b.WriteString("Start-Service -Name 'Tailscale' -ErrorAction SilentlyContinue\n")
	if tsKey != "" {
		writePowerShellTailscaleUp(&b, tsKey, tsHost, false)
	}
	b.WriteString("Start-Service -Name 'SunshineService' -ErrorAction SilentlyContinue\n")
	b.WriteString(buildWindowsDiskSetupScript("", env, false))
	return b.String()
}

type vddResolution struct {
	Width  int
	Height int
}

// buildVDDSettingsPayload returns sanitized vdd_settings.xml and legacy option.txt
// contents seeded with standard 16:9, 16:10, and 21:9 resolutions up to 240 Hz
// plus any validated custom GAME_RES / GAME_FPS configured by the user.
func buildVDDSettingsPayload(env *config.Env) (xmlContent, optionTxt string) {
	resolutions := []vddResolution{
		// 16:9
		{1280, 720},
		{1920, 1080},
		{2560, 1440},
		{3840, 2160},
		// 16:10
		{1280, 800},
		{1440, 900},
		{1680, 1050},
		{1920, 1200},
		{2560, 1600},
		// 21:9 ultrawide
		{2560, 1080},
		{3440, 1440},
		{3840, 1600},
		{5120, 2160},
	}
	if w, h, ok := config.ParseResolution(strings.TrimSpace(env.Get("GAME_RES"))); ok {
		exists := false
		for _, r := range resolutions {
			if r.Width == w && r.Height == h {
				exists = true
				break
			}
		}
		if !exists {
			resolutions = append(resolutions, vddResolution{w, h})
		}
	}

	rates := []int{60, 90, 120, 144, 165, 240}
	if customFPS := config.SanitizeFPS(env.Get("GAME_FPS"), 0); customFPS > 0 {
		exists := false
		for _, r := range rates {
			if r == customFPS {
				exists = true
				break
			}
		}
		if !exists {
			rates = append(rates, customFPS)
		}
	}

	var xb strings.Builder
	xb.WriteString("<?xml version=\"1.0\" encoding=\"utf-8\"?>\n")
	xb.WriteString("<vdd_settings>\n")
	xb.WriteString("  <monitors><count>1</count></monitors>\n")
	xb.WriteString("  <gpu><friendlyname>default</friendlyname></gpu>\n")
	xb.WriteString("  <global>\n")
	for _, hz := range rates {
		fmt.Fprintf(&xb, "    <g_refresh_rate>%d</g_refresh_rate>\n", hz)
	}
	xb.WriteString("  </global>\n")
	xb.WriteString("  <resolutions>\n")
	for _, r := range resolutions {
		fmt.Fprintf(&xb, "    <resolution><width>%d</width><height>%d</height><refresh_rate>60</refresh_rate></resolution>\n", r.Width, r.Height)
	}
	xb.WriteString("  </resolutions>\n")
	xb.WriteString("  <options>\n")
	xb.WriteString("    <CustomEdid>false</CustomEdid>\n")
	xb.WriteString("    <PreventSpoof>false</PreventSpoof>\n")
	xb.WriteString("    <EdidCeaOverride>false</EdidCeaOverride>\n")
	xb.WriteString("    <HardwareCursor>true</HardwareCursor>\n")
	xb.WriteString("    <SDR10bit>false</SDR10bit>\n")
	xb.WriteString("    <HDRPlus>false</HDRPlus>\n")
	xb.WriteString("    <logging>false</logging>\n")
	xb.WriteString("    <debuglogging>false</debuglogging>\n")
	xb.WriteString("  </options>\n")
	xb.WriteString("</vdd_settings>\n")

	var ob strings.Builder
	ob.WriteString("1\n")
	for _, r := range resolutions {
		for _, hz := range rates {
			fmt.Fprintf(&ob, "%d, %d, %d\n", r.Width, r.Height, hz)
		}
	}
	return xb.String(), ob.String()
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
	tsKey := strings.TrimSpace(env.Get("TAILSCALE_AUTH_KEY"))
	tsHost := cmp.Or(strings.TrimSpace(env.Get("TAILSCALE_HOSTNAME")), "cloudrig-box")
	sunUser := cmp.Or(strings.TrimSpace(env.Get("SUNSHINE_USER")), "cloudrig")
	sunPass := resolveNonDefaultPassword(env, "SUNSHINE_PASS", false)

	var b strings.Builder
	b.WriteString("$ErrorActionPreference = 'Stop'\n")
	b.WriteString("$ProgressPreference = 'SilentlyContinue'\n")
	b.WriteString("if (Test-Path 'C:\\cloudrig-ready') {\n")
	b.WriteString("  Start-Service -Name 'Tailscale' -ErrorAction SilentlyContinue\n")
	b.WriteString("  Start-Service -Name 'SunshineService' -ErrorAction SilentlyContinue\n")
	b.WriteString("  return\n")
	b.WriteString("}\n")
	b.WriteString("Start-Transcript -Path 'C:\\cloudrig-bootstrap.log' -Append -ErrorAction SilentlyContinue\n")
	b.WriteString("[Net.ServicePointManager]::SecurityProtocol = [Net.SecurityProtocolType]::Tls12\n")
	b.WriteString("$script:CurrentStep = 'init'\n")
	b.WriteString("$script:LastExitCode = 0\n")
	b.WriteString("$script:NeedsReboot = $false\n\n")

	b.WriteString("function Write-CloudRigLog {\n")
	b.WriteString("  param([Parameter(Mandatory=$true)][string]$Message)\n")
	b.WriteString("  Write-Host $Message\n")
	b.WriteString("  try {\n")
	b.WriteString("    $port = [System.IO.Ports.SerialPort]::new('COM1', 115200)\n")
	b.WriteString("    $port.Open()\n")
	b.WriteString("    $port.WriteLine($Message)\n")
	b.WriteString("    $port.Close()\n")
	b.WriteString("  } catch {}\n")
	b.WriteString("}\n\n")

	b.WriteString("function Invoke-CloudRigDownload {\n")
	b.WriteString("  param(\n")
	b.WriteString("    [Parameter(Mandatory=$true)][string]$Step,\n")
	b.WriteString("    [Parameter(Mandatory=$true)][string]$Uri,\n")
	b.WriteString("    [Parameter(Mandatory=$true)][string]$OutFile,\n")
	b.WriteString("    [string]$ExpectedSha256 = '',\n")
	b.WriteString("    [switch]$RequireAuthenticode,\n")
	b.WriteString("    [string]$ExpectedSignerSubject = ''\n")
	b.WriteString("  )\n")
	b.WriteString("  $script:CurrentStep = $Step\n")
	b.WriteString("  $script:LastExitCode = 1\n")
	b.WriteString("  if ([string]::IsNullOrWhiteSpace($ExpectedSha256) -and -not $RequireAuthenticode) {\n")
	b.WriteString("    throw \"Integrity check required for $Step (specify -ExpectedSha256 or -RequireAuthenticode)\"\n")
	b.WriteString("  }\n")
	b.WriteString("  $expectedHash = ''\n")
	b.WriteString("  if (-not [string]::IsNullOrWhiteSpace($ExpectedSha256)) {\n")
	b.WriteString("    $expectedHash = $ExpectedSha256.Trim().ToLowerInvariant()\n")
	b.WriteString("    if ($expectedHash -notmatch '^[0-9a-f]{64}$') {\n")
	b.WriteString("      throw \"Invalid ExpectedSha256 format for $Step\"\n")
	b.WriteString("    }\n")
	b.WriteString("  }\n")
	b.WriteString("  Write-CloudRigLog \"[cloudrig] Downloading $Step...\"\n")
	b.WriteString("  $resp = Invoke-WebRequest -Uri $Uri -OutFile $OutFile -UseBasicParsing -PassThru\n")
	b.WriteString("  if ($resp -and $resp.StatusCode -and ($resp.StatusCode -lt 200 -or $resp.StatusCode -ge 300)) {\n")
	b.WriteString("    Remove-Item -LiteralPath $OutFile -Force -ErrorAction SilentlyContinue\n")
	b.WriteString("    $script:LastExitCode = [int]$resp.StatusCode\n")
	b.WriteString("    throw \"Download failed for $Step (HTTP $($resp.StatusCode))\"\n")
	b.WriteString("  }\n")
	b.WriteString("  if (-not (Test-Path $OutFile) -or ((Get-Item $OutFile).Length -le 0)) {\n")
	b.WriteString("    Remove-Item -LiteralPath $OutFile -Force -ErrorAction SilentlyContinue\n")
	b.WriteString("    $script:LastExitCode = 1\n")
	b.WriteString("    throw \"Downloaded file missing or empty for $Step\"\n")
	b.WriteString("  }\n")
	b.WriteString("  if ($expectedHash) {\n")
	b.WriteString("    $actualHash = (Get-FileHash -Algorithm SHA256 -Path $OutFile).Hash.ToLowerInvariant()\n")
	b.WriteString("    if ($actualHash -ne $expectedHash) {\n")
	b.WriteString("      Remove-Item -LiteralPath $OutFile -Force -ErrorAction SilentlyContinue\n")
	b.WriteString("      $script:LastExitCode = 1\n")
	b.WriteString("      throw \"SHA-256 mismatch for $Step (expected $expectedHash, got $actualHash)\"\n")
	b.WriteString("    }\n")
	b.WriteString("  }\n")
	b.WriteString("  if ($RequireAuthenticode) {\n")
	b.WriteString("    $sig = Get-AuthenticodeSignature -FilePath $OutFile\n")
	b.WriteString("    if (-not $sig -or $sig.Status -ne 'Valid') {\n")
	b.WriteString("      $sigStatus = if ($sig) { $sig.Status } else { 'Missing' }\n")
	b.WriteString("      Remove-Item -LiteralPath $OutFile -Force -ErrorAction SilentlyContinue\n")
	b.WriteString("      $script:LastExitCode = 1\n")
	b.WriteString("      throw \"Authenticode signature verification failed for $Step (status: $sigStatus)\"\n")
	b.WriteString("    }\n")
	b.WriteString("    if (-not [string]::IsNullOrWhiteSpace($ExpectedSignerSubject)) {\n")
	b.WriteString("      $subject = if ($sig.SignerCertificate) { $sig.SignerCertificate.Subject } else { '' }\n")
	b.WriteString("      if ($subject -notlike $ExpectedSignerSubject) {\n")
	b.WriteString("        Remove-Item -LiteralPath $OutFile -Force -ErrorAction SilentlyContinue\n")
	b.WriteString("        $script:LastExitCode = 1\n")
	b.WriteString("        throw \"Authenticode signer mismatch for $Step (expected $ExpectedSignerSubject, got $subject)\"\n")
	b.WriteString("      }\n")
	b.WriteString("    }\n")
	b.WriteString("  }\n")
	b.WriteString("  $script:LastExitCode = 0\n")
	b.WriteString("}\n\n")

	b.WriteString("function Invoke-CloudRigInstaller {\n")
	b.WriteString("  param(\n")
	b.WriteString("    [Parameter(Mandatory=$true)][string]$Step,\n")
	b.WriteString("    [Parameter(Mandatory=$true)][string]$FilePath,\n")
	b.WriteString("    [Parameter(Mandatory=$true)][string]$ArgumentList\n")
	b.WriteString("  )\n")
	b.WriteString("  $script:CurrentStep = $Step\n")
	b.WriteString("  Write-CloudRigLog \"[cloudrig] Installing $Step...\"\n")
	b.WriteString("  $proc = Start-Process -FilePath $FilePath -ArgumentList $ArgumentList -Wait -PassThru\n")
	b.WriteString("  $code = $proc.ExitCode\n")
	b.WriteString("  if ($code -ne 0 -and $code -ne 3010) {\n")
	b.WriteString("    $script:LastExitCode = $code\n")
	b.WriteString("    throw \"Installer failed for $Step with exit code $code\"\n")
	b.WriteString("  }\n")
	b.WriteString("  if ($code -eq 3010) {\n")
	b.WriteString("    $script:NeedsReboot = $true\n")
	b.WriteString("  }\n")
	b.WriteString("  $script:LastExitCode = 0\n")
	b.WriteString("}\n\n")

	vddXML, vddOptionTxt := buildVDDSettingsPayload(env)

	b.WriteString("try {\n")
	b.WriteString("  Remove-Item -Path 'C:\\cloudrig-failed' -Force -ErrorAction SilentlyContinue\n")
	b.WriteString("  $tmpDir = 'C:\\Windows\\Temp\\cloudrig'\n")
	b.WriteString("  New-Item -ItemType Directory -Force -Path $tmpDir | Out-Null\n")

	b.WriteString("  $script:CurrentStep = 'power-plan'\n")
	b.WriteString("  powercfg /setactive 8c5e7fda-e8bf-4a96-9a85-a6e23a8c635c 2>$null\n")
	b.WriteString("  powercfg /change monitor-timeout-ac 0 2>$null\n")
	b.WriteString("  powercfg /change standby-timeout-ac 0 2>$null\n")
	b.WriteString("  powercfg /h off 2>$null\n")

	b.WriteString("  $script:CurrentStep = 'firewall'\n")
	b.WriteString("  if (-not (Get-NetFirewallRule -DisplayName 'CloudRig Sunshine TCP' -ErrorAction SilentlyContinue)) {\n")
	fmt.Fprintf(&b, "    New-NetFirewallRule -DisplayName 'CloudRig Sunshine TCP' -Direction Inbound -Protocol TCP -LocalPort @('47984-47990','48010') -RemoteAddress %s -Action Allow | Out-Null\n", tailscaleRemoteAddress)
	b.WriteString("  }\n")
	b.WriteString("  if (-not (Get-NetFirewallRule -DisplayName 'CloudRig Sunshine UDP' -ErrorAction SilentlyContinue)) {\n")
	fmt.Fprintf(&b, "    New-NetFirewallRule -DisplayName 'CloudRig Sunshine UDP' -Direction Inbound -Protocol UDP -LocalPort '47998-48010' -RemoteAddress %s -Action Allow | Out-Null\n", tailscaleRemoteAddress)
	b.WriteString("  }\n")
	b.WriteString("  if (-not (Get-NetFirewallRule -DisplayName 'CloudRig RDP (Tailscale)' -ErrorAction SilentlyContinue)) {\n")
	fmt.Fprintf(&b, "    New-NetFirewallRule -DisplayName 'CloudRig RDP (Tailscale)' -Direction Inbound -Protocol TCP -LocalPort 3389 -RemoteAddress %s -Action Allow | Out-Null\n", tailscaleRemoteAddress)
	b.WriteString("  }\n")

	b.WriteString("  if (-not (Get-Command nvidia-smi -ErrorAction SilentlyContinue)) {\n")
	b.WriteString("    $nvExe = Join-Path $tmpDir 'nvidia-grid-win11.exe'\n")
	fmt.Fprintf(&b, "    Invoke-CloudRigDownload -Step 'nvidia-driver' -Uri '%s' -OutFile $nvExe -ExpectedSha256 '%s'\n", winNvidiaDriverURL, winNvidiaDriverSHA256)
	b.WriteString("    Invoke-CloudRigInstaller -Step 'nvidia-driver' -FilePath $nvExe -ArgumentList '-s -noreboot'\n")
	b.WriteString("    $script:NeedsReboot = $true\n")
	b.WriteString("  }\n")

	b.WriteString("  if (-not (Test-Path 'C:\\VirtualDisplayDriver') -and -not (Test-Path 'C:\\IddSampleDriver')) {\n")
	b.WriteString("    $vddExe = Join-Path $tmpDir 'vdd-setup.exe'\n")
	fmt.Fprintf(&b, "    Invoke-CloudRigDownload -Step 'virtual-display-driver' -Uri '%s' -OutFile $vddExe -ExpectedSha256 '%s'\n", winVDDURL, winVDDSHA256)
	b.WriteString("    Invoke-CloudRigInstaller -Step 'virtual-display-driver' -FilePath $vddExe -ArgumentList '/VERYSILENT /NORESTART'\n")
	b.WriteString("    $script:NeedsReboot = $true\n")
	b.WriteString("  }\n")
	b.WriteString("  $script:CurrentStep = 'virtual-display-driver-config'\n")
	b.WriteString("  New-Item -ItemType Directory -Force -Path 'C:\\VirtualDisplayDriver' | Out-Null\n")
	b.WriteString("  $vddXml = @'\n")
	b.WriteString(vddXML)
	b.WriteString("'@\n")
	b.WriteString("  Set-Content -Path 'C:\\VirtualDisplayDriver\\vdd_settings.xml' -Value $vddXml -Encoding UTF8\n")
	b.WriteString("  if (Test-Path 'C:\\IddSampleDriver') {\n")
	b.WriteString("    $vddOpt = @'\n")
	b.WriteString(vddOptionTxt)
	b.WriteString("'@\n")
	b.WriteString("    Set-Content -Path 'C:\\IddSampleDriver\\option.txt' -Value $vddOpt -Encoding Ascii\n")
	b.WriteString("  }\n")

	b.WriteString("  if (-not (Test-Path 'HKLM:\\SOFTWARE\\Microsoft\\VisualStudio\\14.0\\VC\\Runtimes\\X64')) {\n")
	b.WriteString("    $vcExe = Join-Path $tmpDir 'vc_redist.x64.exe'\n")
	fmt.Fprintf(&b, "    Invoke-CloudRigDownload -Step 'vc-redist' -Uri '%s' -OutFile $vcExe -ExpectedSha256 '%s' -RequireAuthenticode -ExpectedSignerSubject '*CN=*Microsoft Corporation*'\n", winVCRedistURL, winVCRedistSHA256)
	b.WriteString("    Invoke-CloudRigInstaller -Step 'vc-redist' -FilePath $vcExe -ArgumentList '/install /quiet /norestart'\n")
	b.WriteString("  }\n")
	b.WriteString("  if (-not (Test-Path 'C:\\Windows\\System32\\d3dx9_43.dll')) {\n")
	b.WriteString("    $dxExe = Join-Path $tmpDir 'dxwebsetup.exe'\n")
	fmt.Fprintf(&b, "    Invoke-CloudRigDownload -Step 'directx-runtime' -Uri '%s' -OutFile $dxExe -ExpectedSha256 '%s'\n", winDirectXURL, winDirectXSHA256)
	b.WriteString("    Invoke-CloudRigInstaller -Step 'directx-runtime' -FilePath $dxExe -ArgumentList '/Q'\n")
	b.WriteString("  }\n")

	b.WriteString("  $vbZip = Join-Path $tmpDir 'vbcable.zip'\n")
	b.WriteString("  $vbDir = Join-Path $tmpDir 'vbcable'\n")
	b.WriteString("  if (-not (Test-Path $vbDir)) {\n")
	fmt.Fprintf(&b, "    Invoke-CloudRigDownload -Step 'vb-audio' -Uri '%s' -OutFile $vbZip -ExpectedSha256 '%s'\n", winVBAudioURL, winVBAudioSHA256)
	b.WriteString("    $script:CurrentStep = 'vb-audio'\n")
	b.WriteString("    Expand-Archive -Path $vbZip -DestinationPath $vbDir -Force\n")
	b.WriteString("    $vbSetup = Join-Path $vbDir 'VBCABLE_Setup_x64.exe'\n")
	b.WriteString("    if (-not (Test-Path $vbSetup)) {\n")
	b.WriteString("      $script:LastExitCode = 1\n")
	b.WriteString("      throw 'VB-Audio installer VBCABLE_Setup_x64.exe not found after extraction'\n")
	b.WriteString("    }\n")
	b.WriteString("    Invoke-CloudRigInstaller -Step 'vb-audio' -FilePath $vbSetup -ArgumentList '-i -h'\n")
	b.WriteString("  }\n")

	b.WriteString("  # 7. Ensure CloudRigBoot startup task and boot.ps1 are present before any driver reboot (idempotent with SetupComplete.cmd)\n")
	b.WriteString("  $script:CurrentStep = 'cloudrig-boot-task'\n")
	b.WriteString("  $crDir = 'C:\\ProgramData\\CloudRig'\n")
	b.WriteString("  New-Item -ItemType Directory -Force -Path $crDir | Out-Null\n")
	b.WriteString("  icacls $crDir /inheritance:r /grant:r '*S-1-5-18:(OI)(CI)F' '*S-1-5-32-544:(OI)(CI)F' | Out-Null\n")
	b.WriteString("  $bootScript = @'\n")
	b.WriteString(compactWatchdogPowerShell(BuildWindowsBootTaskScript()))
	b.WriteString("'@\n")
	b.WriteString("  Set-Content -Path (Join-Path $crDir 'boot.ps1') -Value $bootScript -Encoding UTF8\n")
	b.WriteString("  schtasks /Create /TN 'CloudRigBoot' /SC ONSTART /RU SYSTEM /RL HIGHEST /F /TR 'powershell.exe -NoProfile -ExecutionPolicy Bypass -File C:\\ProgramData\\CloudRig\\boot.ps1' 2>$null | Out-Null\n")

	b.WriteString("  $rebootMarker = Join-Path $crDir 'driver-reboot-done'\n")
	b.WriteString("  if ($script:NeedsReboot -and -not (Test-Path $rebootMarker)) {\n")
	b.WriteString("    $script:CurrentStep = 'driver-reboot'\n")
	b.WriteString("    Set-Content -Path $rebootMarker -Value (Get-Date -Format o) -Encoding UTF8\n")
	b.WriteString("    Write-CloudRigLog '[cloudrig] Rebooting once to activate installed drivers...'\n")
	b.WriteString("    Restart-Computer -Force\n")
	b.WriteString("    return\n")
	b.WriteString("  }\n")

	b.WriteString("  # 8. Install Tailscale if missing\n")
	b.WriteString("  if (-not (Test-Path 'C:\\Program Files\\Tailscale\\tailscale.exe')) {\n")
	b.WriteString("    $tsMsi = Join-Path $tmpDir 'tailscale.msi'\n")
	fmt.Fprintf(&b, "    Invoke-CloudRigDownload -Step 'tailscale' -Uri '%s' -OutFile $tsMsi -ExpectedSha256 '%s' -RequireAuthenticode -ExpectedSignerSubject '*CN=*Tailscale Inc.*'\n", winTailscaleURL, winTailscaleSHA256)
	b.WriteString("    Invoke-CloudRigInstaller -Step 'tailscale' -FilePath 'msiexec.exe' -ArgumentList \"/i `\"$tsMsi`\" /qn /norestart\"\n")
	b.WriteString("  }\n")
	b.WriteString("  $script:CurrentStep = 'tailscale'\n")
	b.WriteString("  if (-not (Test-Path 'C:\\Program Files\\Tailscale\\tailscale.exe')) {\n")
	b.WriteString("    $script:LastExitCode = 1\n")
	b.WriteString("    throw 'Tailscale binary missing after installation'\n")
	b.WriteString("  }\n")
	b.WriteString("  Start-Service -Name 'Tailscale' -ErrorAction SilentlyContinue\n")
	if tsKey != "" {
		b.WriteString("  $script:CurrentStep = 'tailscale-auth'\n")
		b.WriteString("  Stop-Transcript -ErrorAction SilentlyContinue | Out-Null\n")
		writePowerShellTailscaleUp(&b, tsKey, tsHost, true)
		b.WriteString("  Start-Transcript -Path 'C:\\cloudrig-bootstrap.log' -Append -ErrorAction SilentlyContinue | Out-Null\n")
	}

	b.WriteString("  if (-not (Test-Path 'C:\\Program Files\\Sunshine\\sunshine.exe')) {\n")
	b.WriteString("    $sunMsi = Join-Path $tmpDir 'sunshine-installer.msi'\n")
	fmt.Fprintf(&b, "    Invoke-CloudRigDownload -Step 'sunshine' -Uri '%s' -OutFile $sunMsi -ExpectedSha256 '%s'\n", winSunshineURL, winSunshineSHA256)
	b.WriteString("    Invoke-CloudRigInstaller -Step 'sunshine' -FilePath 'msiexec.exe' -ArgumentList \"/i `\"$sunMsi`\" /qn /norestart\"\n")
	b.WriteString("  }\n")
	b.WriteString("  $script:CurrentStep = 'sunshine-config'\n")
	b.WriteString("  if (-not (Test-Path 'C:\\Program Files\\Sunshine\\sunshine.exe')) {\n")
	b.WriteString("    $script:LastExitCode = 1\n")
	b.WriteString("    throw 'Sunshine binary missing after installation'\n")
	b.WriteString("  }\n")
	b.WriteString("  $sunConfDir = 'C:\\Program Files\\Sunshine\\config'\n")
	b.WriteString("  New-Item -ItemType Directory -Force -Path $sunConfDir | Out-Null\n")
	b.WriteString("  if (-not (Test-Path (Join-Path $sunConfDir 'sunshine.conf'))) {\n")
	b.WriteString("    Set-Content -Path (Join-Path $sunConfDir 'sunshine.conf') -Value @('origin_web_ui_allowed = lan','packet_size = 1024','adapter_name = NVIDIA','dd_configuration_option = ensure_only_display','dd_resolution_option = auto','dd_refresh_rate_option = auto') -Encoding Ascii\n")
	b.WriteString("  }\n")
	b.WriteString("  $script:CurrentStep = 'sunshine-creds'\n")
	b.WriteString("  Stop-Transcript -ErrorAction SilentlyContinue | Out-Null\n")
	fmt.Fprintf(&b, "  $sunUser = %s\n", powerShellBase64Expr(sunUser))
	fmt.Fprintf(&b, "  $sunPass = %s\n", powerShellBase64Expr(sunPass))
	b.WriteString("  & 'C:\\Program Files\\Sunshine\\sunshine.exe' --creds $sunUser $sunPass *>$null\n")
	b.WriteString("  $sunExitCode = $LASTEXITCODE\n")
	b.WriteString("  Start-Transcript -Path 'C:\\cloudrig-bootstrap.log' -Append -ErrorAction SilentlyContinue | Out-Null\n")
	b.WriteString("  if ($sunExitCode -ne 0) {\n")
	b.WriteString("    $script:LastExitCode = $sunExitCode\n")
	b.WriteString("    throw \"Sunshine credential configuration failed with exit code $sunExitCode\"\n")
	b.WriteString("  }\n")
	b.WriteString("  Restart-Service -Name 'SunshineService' -ErrorAction SilentlyContinue\n")

	b.WriteString("  if (-not (Test-Path 'C:\\Program Files (x86)\\Steam\\steam.exe')) {\n")
	b.WriteString("    $steamExe = Join-Path $tmpDir 'SteamSetup.exe'\n")
	fmt.Fprintf(&b, "    Invoke-CloudRigDownload -Step 'steam' -Uri '%s' -OutFile $steamExe -RequireAuthenticode -ExpectedSignerSubject '*CN=*Valve Corp.*'\n", winSteamURL)
	b.WriteString("    Invoke-CloudRigInstaller -Step 'steam' -FilePath $steamExe -ArgumentList '/S'\n")
	b.WriteString("  }\n")

	b.WriteString("  $script:CurrentStep = 'games-disk'\n")
	b.WriteString(compactWatchdogPowerShell(buildWindowsDiskSetupScript("", env, true)))

	b.WriteString("  # 11. Install 3-signal Layer 2 idle & max-session watchdog Scheduled Task (runs every minute as SYSTEM)\n")
	b.WriteString("  $script:CurrentStep = 'cloudrig-watchdog'\n")
	fmt.Fprintf(&b, "  Set-Content -Path (Join-Path $crDir 'watchdog.json') -Value '%s' -Encoding UTF8\n", escapePowerShellSingleQuoted(BuildWindowsWatchdogConfig(env)))
	b.WriteString("  $watchdogScript = @'\n")
	b.WriteString(compactWatchdogPowerShell(BuildWindowsWatchdogScript()))
	b.WriteString("'@\n")
	b.WriteString("  Set-Content -Path (Join-Path $crDir 'watchdog.ps1') -Value $watchdogScript -Encoding UTF8\n")
	b.WriteString("  schtasks /Create /TN 'CloudRigWatchdog' /SC MINUTE /MO 1 /RU SYSTEM /RL HIGHEST /F /TR 'powershell.exe -NoProfile -ExecutionPolicy Bypass -File C:\\ProgramData\\CloudRig\\watchdog.ps1' 2>$null | Out-Null\n")

	b.WriteString("  Set-Content -Path 'C:\\cloudrig-ready' -Value (Get-Date -Format o) -Encoding UTF8\n")
	b.WriteString("  Remove-Item -LiteralPath 'C:\\ProgramData\\CloudRig\\bootstrap.ps1' -Force -ErrorAction SilentlyContinue\n")
	b.WriteString("  Remove-Item -LiteralPath 'C:\\Windows\\Setup\\Scripts\\bootstrap.ps1' -Force -ErrorAction SilentlyContinue\n")
	b.WriteString("  Write-CloudRigLog '[cloudrig] Bootstrap complete'\n")
	b.WriteString("} catch {\n")
	b.WriteString("  $errStep = if ($script:CurrentStep) { $script:CurrentStep } else { 'unknown' }\n")
	b.WriteString("  $errCode = if ($script:LastExitCode -and $script:LastExitCode -ne 0) { $script:LastExitCode } else { 1 }\n")
	b.WriteString("  $errMsg = $_.Exception.Message\n")
	b.WriteString("  Remove-Item -Path 'C:\\cloudrig-ready' -Force -ErrorAction SilentlyContinue\n")
	b.WriteString("  $failInfo = \"timestamp=$(Get-Date -Format o)`nstep=$errStep`nexit_code=$errCode`nerror=$errMsg\"\n")
	b.WriteString("  Set-Content -Path 'C:\\cloudrig-failed' -Value $failInfo -Encoding UTF8\n")
	b.WriteString("  Write-CloudRigLog \"[cloudrig] Bootstrap failed: step=$errStep exit_code=$errCode error=$errMsg\"\n")
	b.WriteString("  exit $errCode\n")
	b.WriteString("} finally {\n")
	b.WriteString("  Stop-Transcript -ErrorAction SilentlyContinue\n")
	b.WriteString("}\n")
	return stripPowerShellCommentsAndBlankLines(b.String())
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
	if err := env.ValidateSafetySettings(); err != nil {
		return err
	}
	if cron := strings.TrimSpace(env.Get("GCP_DAILY_STOP_CRON")); cron != "" {
		if msg := config.ValidateCron(cron); msg != "" {
			return fmt.Errorf("invalid GCP_DAILY_STOP_CRON: %s", msg)
		}
		tz := cmp.Or(strings.TrimSpace(env.Get("GCP_TIMEZONE")), "UTC")
		if msg := config.ValidateTimezone(tz); msg != "" {
			return fmt.Errorf("invalid GCP_TIMEZONE: %s", msg)
		}
	}
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, defaultOpTimeout)
		defer cancel()
	}

	isWindows := strings.EqualFold(strings.TrimSpace(env.Get("VM_OS_MODE")), "windows")
	if err := env.EnsureProvisioningCredentials(isWindows); err != nil {
		return err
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

	var (
		candidates         []string
		existingDiskZone   string
		accelByZone        map[string]accelInfo
		candidatesResolved bool
	)
	if c.Zone != "" && gamesDiskGB <= 0 {
		// Fast path: when a concrete zone is already set and no persistent games disk
		// needs cross-zone discovery, try c.Zone first without aggregated queries and
		// only enumerate fallback zones if c.Zone hits a stockout.
		candidates = []string{c.Zone}
	} else {
		var err error
		candidates, existingDiskZone, accelByZone, err = c.resolveCandidateZones(ctx, name, mt, gpuType, gamesDiskGB > 0)
		if err != nil {
			return err
		}
		candidatesResolved = true
	}

	pinnedToExistingDiskZone := gamesDiskGB > 0 && existingDiskZone != "" && !opts.AllowNewGamesDisk
	if pinnedToExistingDiskZone {
		candidates = []string{existingDiskZone}
	}

	sourceImage := "projects/ubuntu-os-cloud/global/images/family/ubuntu-2204-lts"
	var metadataItems []map[string]string
	isWindowsConversion := false

	if isWindows {
		customImg := strings.TrimSpace(env.Get("GCP_CUSTOM_IMAGE"))
		if customImg == "" {
			isWindowsConversion = true
			// Boot free Ubuntu 22.04 and convert to Windows 11 Pro via bin456789/reinstall
			sourceImage = "projects/ubuntu-os-cloud/global/images/family/ubuntu-2204-lts"
			bootstrapScript := BuildWindowsBootstrapScript(env)
			metadataItems = append(metadataItems,
				map[string]string{
					"key":   "startup-script",
					"value": BuildWindowsReinstallScript(env, true, bootstrapScript),
				},
				map[string]string{
					"key":   "windows-startup-script-ps1",
					"value": bootstrapScript,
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

	cronExpr := strings.TrimSpace(env.Get("GCP_DAILY_STOP_CRON"))
	tz := cmp.Or(strings.TrimSpace(env.Get("GCP_TIMEZONE")), "UTC")
	policyByRegion := make(map[string]string)

	origZone := c.Zone
	origRegion := c.Region
	succeeded := false
	defer func() {
		if !succeeded {
			c.Zone = origZone
			c.Region = origRegion
		}
	}()
	var exhaustedZones []string
	var lastStockoutErr error
	var rollbackErrs []error

	attachGamesDisk := gamesDiskGB > 0 && !isWindowsConversion

	for idx := 0; idx < len(candidates); idx++ {
		zone := candidates[idx]
		if ctx.Err() != nil {
			c.Zone = origZone
			if len(rollbackErrs) > 0 {
				return errors.Join(append([]error{ctx.Err()}, rollbackErrs...)...)
			}
			return ctx.Err()
		}
		if existingDiskZone != "" && zone != existingDiskZone && gamesDiskGB > 0 && opts.OnWarn != nil {
			if attachGamesDisk {
				opts.OnWarn(fmt.Sprintf(
					"Existing persistent games disk %s remains in %s; falling back to %s creates a new empty games disk there (--allow-new-games-disk).",
					cloudutil.GamesStorageName(name), existingDiskZone, zone,
				))
			} else {
				opts.OnWarn(fmt.Sprintf(
					"Existing persistent games disk %s is in %s; falling back to %s during Windows conversion.",
					cloudutil.GamesStorageName(name), existingDiskZone, zone,
				))
			}
		}
		if idx > 0 && opts.OnProgress != nil {
			opts.OnProgress(fmt.Sprintf("Zone %s out of capacity — retrying in %s (%d/%d)...", candidates[idx-1], zone, idx+1, len(candidates)))
		}

		c.Zone = zone
		zoneRegion := RegionFromZone(zone)
		if zoneRegion != "" {
			c.Region = zoneRegion
		}

		// Attach cloud-side daily stop schedule if configured, ensuring once per region.
		var policyRef string
		if cronExpr != "" {
			if cached, ok := policyByRegion[zoneRegion]; ok {
				policyRef = cached
			} else {
				ref, err := c.EnsureDailyStopSchedule(ctx, name, cronExpr, tz)
				if err != nil {
					return fmt.Errorf("configure GCP daily stop schedule (%s %s): %w", cronExpr, tz, err)
				}
				policyByRegion[zoneRegion] = ref
				policyRef = ref
			}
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

		createdGamesDisk := false
		// Attach persistent secondary games disk (survives VM deletion).
		// Deferred during Windows in-place reinstall conversion so reinstall.sh cannot touch game data.
		if attachGamesDisk {
			targetOS := "linux"
			if isWindows {
				targetOS = "windows"
			}
			diskSource, created, err := c.ensureGamesDiskWithCreated(ctx, name, gamesDiskGB, diskType, targetOS)
			if err != nil {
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
			maxCards := 0
			if info, ok := accelByZone[c.Zone]; ok && info.MaxCards > 0 {
				maxCards = info.MaxCards
			} else if info, ok := c.getAcceleratorTypeInZone(ctx, c.Zone, gpuType); ok {
				maxCards = info.MaxCards
			}
			if maxCards > 0 && gpuCount > maxCards {
				gpuCount = maxCards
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
				if rbErr := c.rollbackCreatedGamesDisk(ctx, cloudutil.GamesStorageName(name), zone); rbErr != nil {
					err = errors.Join(err, rbErr)
				}
			}
			return err
		}
		createErr := c.postAndWait(ctx, reqURL, payload, c.waitOp)
		if createErr == nil {
			succeeded = true
			if env != nil && env.Path != "" {
				entries := [][2]string{{"GCP_ZONE", c.Zone}}
				if strings.TrimSpace(env.Get("GCP_REGION")) == "" && c.Region != "" {
					entries = append(entries, [2]string{"GCP_REGION", c.Region})
				}
				if err := env.SetBatch(entries); err != nil && opts.OnWarn != nil {
					opts.OnWarn(fmt.Sprintf("VM created in %s, but could not persist GCP_ZONE/GCP_REGION to %s: %v", c.Zone, env.Path, err))
				}
			}
			if isWindowsConversion && gamesDiskGB > 0 && opts.OnProgress != nil {
				opts.OnProgress(fmt.Sprintf(
					"Deferred persistent games disk %s (cloudrig-games) during Windows conversion; it will attach automatically on GCP_CUSTOM_IMAGE boots or via `cloudrig gcp disk attach`.",
					cloudutil.GamesStorageName(name),
				))
			}
			return nil
		}

		// Clean up newly created empty games disk in the failed zone before moving on.
		var rollbackErr error
		if createdGamesDisk {
			rollbackErr = c.rollbackCreatedGamesDisk(ctx, cloudutil.GamesStorageName(name), zone)
		}

		if IsStockoutError(createErr) {
			exhaustedZones = append(exhaustedZones, zone)
			lastStockoutErr = createErr
			if !candidatesResolved {
				candidatesResolved = true
				c.Zone = origZone
				c.Region = origRegion
				if resolved, diskZone, accels, rErr := c.resolveCandidateZones(ctx, name, mt, gpuType, gamesDiskGB > 0); rErr == nil {
					existingDiskZone = diskZone
					accelByZone = accels
					for _, z := range resolved {
						if !slices.Contains(candidates, z) {
							candidates = append(candidates, z)
						}
					}
				}
			}
			if rollbackErr != nil {
				if idx+1 < len(candidates) && opts.OnWarn != nil {
					opts.OnWarn(fmt.Sprintf("Failed to clean up newly created games disk after stockout in %s: %v", zone, rollbackErr))
				}
				rollbackErrs = append(rollbackErrs, rollbackErr)
			}
			continue
		}

		c.Zone = origZone
		if rollbackErr != nil {
			return errors.Join(createErr, rollbackErr)
		}
		return createErr
	}

	shape := mt
	if !BuiltInGPUMachine(mt) && gpuType != "" {
		shape = fmt.Sprintf("%s + %s", mt, gpuType)
	}
	mode := "Spot"
	if !useSpot {
		mode = "On-Demand"
	}
	var exhaustedErr error
	if pinnedToExistingDiskZone {
		exhaustedErr = fmt.Errorf(
			"%s capacity exhausted across %s for %s (ZONE_RESOURCE_POOL_EXHAUSTED): fallback to other zones was blocked to protect existing games disk %q in %s. Recovery options: (1) retry with --on-demand in %s, (2) migrate via snapshot (see docs/VM_TRANSITIONS_AND_STORAGE.md), or (3) rerun with --allow-new-games-disk to create a new empty games disk in another zone: %w",
			mode, cloudutil.FormatList(exhaustedZones), shape, cloudutil.GamesStorageName(name), existingDiskZone, existingDiskZone, lastStockoutErr,
		)
	} else {
		exhaustedErr = fmt.Errorf("%s capacity exhausted across %s for %s (ZONE_RESOURCE_POOL_EXHAUSTED): %w",
			mode, cloudutil.FormatList(exhaustedZones), shape, lastStockoutErr)
	}
	if len(rollbackErrs) > 0 {
		return errors.Join(append([]error{exhaustedErr}, rollbackErrs...)...)
	}
	return exhaustedErr
}

func (c *Client) rollbackCreatedGamesDisk(ctx context.Context, diskName, zone string) error {
	rollbackCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), rollbackDiskTimeout)
	defer cancel()
	if err := c.DeleteDisk(rollbackCtx, diskName); err != nil {
		return fmt.Errorf("rollback newly created games disk %q in zone %s: %w", diskName, zone, err)
	}
	return nil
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
	reqURL, err := c.computeURLWithQuery(url.Values{"fields": {fieldsOperation}}, "projects", c.Project, "global", "operations", opName)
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
	reqURL, err := c.computeURLWithQuery(url.Values{"port": {"1"}, "fields": {fieldsSerialPortOutput}}, "projects", c.Project, "zones", c.Zone, "instances", name, "serialPort")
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

type gceInstanceDisk struct {
	Boot       bool   `json:"boot"`
	Source     string `json:"source"`
	DeviceName string `json:"deviceName"`
}

func (c *Client) getInstanceDisks(ctx context.Context, instanceName string) ([]gceInstanceDisk, error) {
	reqURL, err := c.computeURLWithQuery(
		url.Values{"fields": {fieldsInstanceDisks}},
		"projects", c.Project, "zones", c.Zone, "instances", instanceName,
	)
	if err != nil {
		return nil, err
	}
	var resp struct {
		Disks []gceInstanceDisk `json:"disks"`
	}
	if _, err := c.doJSON(ctx, http.MethodGet, reqURL, nil, &resp); err != nil {
		if IsNotFound(err) {
			return nil, fmt.Errorf("GCP instance %q not found in zone %s", instanceName, c.Zone)
		}
		return nil, err
	}
	return resp.Disks, nil
}

// CreateImageFromBootDisk stops the VM (if running) and creates a reusable
// global GCP Custom Image directly from its boot disk (zero local upload).
func (c *Client) CreateImageFromBootDisk(ctx context.Context, instanceName, imageName string) (string, error) {
	return c.CreateImageFromBootDiskWithOptions(ctx, instanceName, imageName, CreateImageOptions{})
}

// CreateImageFromBootDiskWithOptions validates image naming, collision, boot disk
// metadata, and (unless opts.Force is true) Serial Port 1 bootstrap readiness
// before stopping the VM and creating a reusable global GCP Custom Image.
func (c *Client) CreateImageFromBootDiskWithOptions(ctx context.Context, instanceName, imageName string, opts CreateImageOptions) (string, error) {
	if err := validateGCPName("instance", instanceName); err != nil {
		return "", err
	}
	imageName = strings.TrimSpace(imageName)
	if imageName == "" {
		clean := strings.ToLower(strings.ReplaceAll(instanceName, "_", "-"))
		imageName = fmt.Sprintf("cloudrig-%s-%s", clean, time.Now().UTC().Format("20060102-1504"))
	}
	if err := validateGCPName("image", imageName); err != nil {
		return "", err
	}

	// Check for existing image name collision before stopping the VM.
	imgCheckURL, err := c.computeURLWithQuery(url.Values{"fields": {fieldsNameOnly}}, "projects", c.Project, "global", "images", imageName)
	if err != nil {
		return "", err
	}
	var existingImg struct {
		Name string `json:"name"`
	}
	if _, err := c.doJSON(ctx, http.MethodGet, imgCheckURL, nil, &existingImg); err == nil {
		return "", fmt.Errorf("GCP custom image %q already exists in project %s; choose a different --image-name", imageName, c.Project)
	} else if !IsNotFound(err) {
		return "", fmt.Errorf("check existing GCP image %q: %w", imageName, err)
	}

	st, err := c.GetStatus(ctx, instanceName)
	if err != nil {
		return "", err
	}
	if !st.Exists {
		return "", fmt.Errorf("GCP instance %q does not exist in zone %s", instanceName, c.Zone)
	}

	// Fetch actual boot disk metadata before stopping the VM.
	disks, err := c.getInstanceDisks(ctx, instanceName)
	if err != nil {
		return "", fmt.Errorf("fetch boot disk metadata for %q: %w", instanceName, err)
	}
	var bootDiskSource string
	for _, d := range disks {
		if d.Boot && strings.TrimSpace(d.Source) != "" {
			bootDiskSource = strings.TrimSpace(d.Source)
			break
		}
	}
	if bootDiskSource == "" {
		return "", fmt.Errorf("GCP instance %q in zone %s has no boot disk metadata", instanceName, c.Zone)
	}

	// Verify bootstrap readiness from Serial Port 1 unless --force is set.
	if !opts.Force {
		serialOut, err := c.GetSerialPortOutput(ctx, instanceName)
		if err != nil {
			return "", fmt.Errorf("read serial port output for %q before imaging (verify C:\\cloudrig-ready or pass --force): %w", instanceName, err)
		}
		if strings.TrimSpace(serialOut) == "" {
			return "", fmt.Errorf("serial port output for %q is empty (stopped VMs may clear serial logs over time); verify C:\\cloudrig-ready on the VM or pass --force to bypass this check", instanceName)
		}
		completeIdx := strings.LastIndex(serialOut, "[cloudrig] Bootstrap complete")
		failedIdx := strings.LastIndex(serialOut, "[cloudrig] Bootstrap failed")
		if failedIdx >= 0 && failedIdx > completeIdx {
			return "", fmt.Errorf("serial port output for %q shows `[cloudrig] Bootstrap failed` after any completion marker; inspect bootstrap logs, verify C:\\cloudrig-ready, or pass --force", instanceName)
		}
		if completeIdx < 0 {
			return "", fmt.Errorf("serial port output for %q does not contain `[cloudrig] Bootstrap complete` yet; wait for bootstrap to finish, verify C:\\cloudrig-ready, or pass --force", instanceName)
		}
	}

	if st.Status != "TERMINATED" && st.Status != "STOPPED" {
		if err := c.StopInstance(ctx, instanceName); err != nil {
			return "", fmt.Errorf("stop VM before creating custom image: %w", err)
		}
	}

	payload := map[string]any{
		"name":        imageName,
		"sourceDisk":  bootDiskSource,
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
