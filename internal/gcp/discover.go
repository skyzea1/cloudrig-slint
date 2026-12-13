package gcp

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"math"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/skyzea1/cloudrig-slint/internal/config"
	"github.com/skyzea1/cloudrig-slint/internal/fx"
)

const (
	maxDiscoveryResponseBytes = 32 << 20 // 32 MiB (Cloud Billing SKU catalog page)
	billingCacheTTL           = 6 * time.Hour
)

// DiskInfo describes an existing GCP Compute Engine persistent disk.
type DiskInfo struct {
	Name   string `json:"name"`
	Zone   string `json:"zone,omitempty"`
	SizeGB string `json:"size_gb"`
	Type   string `json:"type"`
	Status string `json:"status"`
	InUse  bool   `json:"in_use"`
}

// VMInfo summarizes an existing GCP Compute Engine VM in a zone.
type VMInfo struct {
	Name        string `json:"name"`
	Zone        string `json:"zone,omitempty"`
	Status      string `json:"status"`
	MachineType string `json:"machine_type"`
	GPUType     string `json:"gpu_type,omitempty"`
	ExternalIP  string `json:"external_ip,omitempty"`
	Spot        bool   `json:"spot,omitempty"`
}

// FirewallInfo summarizes a GCP VPC firewall rule.
type FirewallInfo struct {
	Name    string `json:"name"`
	Network string `json:"network"`
	Ports   string `json:"ports"`
}

// DiscoveryResult holds live account metadata for GUI dropdown selectors.
type DiscoveryResult struct {
	Provider    string          `json:"provider"`
	Projects    []string        `json:"projects"`
	Zones       []string        `json:"zones"`
	Presets     []MachinePreset `json:"presets"`
	Instances   []VMInfo        `json:"instances"`
	Disks       []DiskInfo      `json:"disks"`
	Snapshots   []SnapshotInfo  `json:"snapshots"`
	Firewalls   []FirewallInfo  `json:"firewalls"`
	Schedules   []ScheduleInfo  `json:"schedules"`
	USDToMYR    float64         `json:"usd_to_myr,omitempty"`
	LivePricing bool            `json:"live_pricing,omitempty"`
	Warnings    []string        `json:"warnings,omitempty"`
}

// ProjectIDFromCredFile extracts `project_id` from a GCP service account JSON key.
func ProjectIDFromCredFile(path string) string {
	if strings.TrimSpace(path) == "" {
		return ""
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	var sa struct {
		ProjectID string `json:"project_id"`
	}
	if err := json.Unmarshal(raw, &sa); err != nil {
		return ""
	}
	return strings.TrimSpace(sa.ProjectID)
}

// Discover fetches live GCP projects, zones, zone/region-available GPUs & machine types,
// live Cloud Billing Catalog SKU rates, live USD->MYR exchange rate, VMs, disks, and snapshots.
func Discover(ctx context.Context, env *config.Env) *DiscoveryResult {
	httpClient := &http.Client{Timeout: 30 * time.Second}
	res := &DiscoveryResult{
		Provider: "gcp",
	}
	zoneSet := map[string]bool{}

	credFile := strings.TrimSpace(env.Get("GCP_CREDENTIALS_FILE"))
	projSet := map[string]bool{}
	if p := strings.TrimSpace(env.Get("GCP_PROJECT")); p != "" {
		projSet[p] = true
	}
	if p := ProjectIDFromCredFile(credFile); p != "" {
		projSet[p] = true
	}

	// Fetch FX rate concurrently while obtaining the OAuth2 access token.
	var (
		fxRate float64
		tok    string
		tokExp time.Time
		tokErr error
		initWG sync.WaitGroup
	)
	initWG.Add(2)
	go func() {
		defer initWG.Done()
		fxRate = fx.FetchUSDToMYR(ctx, httpClient)
	}()
	go func() {
		defer initWG.Done()
		tok, tokExp, tokErr = accessTokenWithExpiry(ctx, credFile)
	}()
	initWG.Wait()
	res.USDToMYR = fxRate

	if tokErr != nil {
		res.Warnings = append(res.Warnings, tokErr.Error())
		res.Projects = sortedKeys(projSet)
		res.Zones = sortedKeys(zoneSet)
		return res
	}

	// 1. Discover active GCP projects via Resource Manager API (or gcloud fallback)
	if projs := fetchProjectsAPI(ctx, httpClient, tok); len(projs) > 0 {
		for _, p := range projs {
			projSet[p] = true
		}
	} else if projs := fetchProjectsGcloud(ctx); len(projs) > 0 {
		for _, p := range projs {
			projSet[p] = true
		}
	}
	res.Projects = sortedKeys(projSet)

	activeProj := strings.TrimSpace(env.Get("GCP_PROJECT"))
	if activeProj == "" && len(res.Projects) > 0 {
		activeProj = res.Projects[0]
	}

	activeZone := strings.TrimSpace(env.Get("GCP_ZONE"))
	if strings.EqualFold(activeZone, "any") {
		activeZone = ""
	}
	activeRegion := strings.TrimSpace(env.Get("GCP_REGION"))
	if activeZone != "" {
		zoneSet[activeZone] = true
		if activeRegion == "" {
			activeRegion = RegionFromZone(activeZone)
		}
	}

	if activeProj != "" {
		c := &Client{Project: activeProj, Zone: activeZone, Region: activeRegion, CredFile: credFile, HTTP: httpClient}
		c.setToken(tok, tokExp)

		zList := c.listZones(ctx)
		for _, z := range zList {
			zoneSet[z] = true
		}
		if activeRegion == "" && len(zList) > 0 {
			activeRegion = RegionFromZone(zList[0])
			c.Region = activeRegion
		}

		// Determine target zones to query:
		// - If a specific GCP_ZONE is set, query that zone.
		// - If GCP_ZONE is empty ("Any"), query all live zones in activeRegion in parallel.
		var targetZones []string
		if activeZone != "" {
			targetZones = []string{activeZone}
		} else if activeRegion != "" {
			for _, z := range zList {
				if RegionFromZone(z) == activeRegion {
					targetZones = append(targetZones, z)
				}
			}
			slices.Sort(targetZones)
		}
		if len(targetZones) == 0 && len(zList) > 0 {
			targetZones = []string{zList[0]}
			activeRegion = RegionFromZone(zList[0])
			c.Region = activeRegion
		}

		// Ensure c.Zone has a concrete zone for zone-scoped helper fallbacks (like schedules/disks)
		if c.Zone == "" && len(targetZones) > 0 {
			c.Zone = targetZones[0]
		}

		type zoneCatalog struct {
			zone     string
			accels   map[string]accelInfo
			machines []machineInfo
		}
		zoneCatalogs := make([]zoneCatalog, len(targetZones))

		var (
			spotSkus     map[string]float64
			ondemandSkus map[string]float64
			billingErr   error
			vms          []VMInfo
			vmsErr       error
			disks        []DiskInfo
			disksErr     error
			snaps        []SnapshotInfo
			snapsErr     error
			firewalls    []FirewallInfo
			schedules    []ScheduleInfo
			wg           sync.WaitGroup
		)

		// Query each target zone's accelerators & machineTypes in parallel
		for idx, z := range targetZones {
			wg.Add(1)
			go func(i int, zoneName string) {
				defer wg.Done()
				var zwg sync.WaitGroup
				var acc map[string]accelInfo
				var mach []machineInfo
				zwg.Add(2)
				go func() {
					defer zwg.Done()
					acc = c.listAcceleratorTypesInZone(ctx, zoneName)
				}()
				go func() {
					defer zwg.Done()
					mach = c.listMachineTypesInZone(ctx, zoneName)
				}()
				zwg.Wait()
				zoneCatalogs[i] = zoneCatalog{zone: zoneName, accels: acc, machines: mach}
			}(idx, z)
		}

		// Run billing & project resource queries concurrently
		wg.Add(6)
		go func() {
			defer wg.Done()
			if activeRegion != "" {
				spotSkus, ondemandSkus, billingErr = fetchRegionBillingRates(ctx, httpClient, tok, activeProj, activeRegion)
			}
		}()
		go func() {
			defer wg.Done()
			vms, vmsErr = c.listAllInstances(ctx)
		}()
		go func() {
			defer wg.Done()
			disks, disksErr = c.listAllDisks(ctx)
		}()
		go func() {
			defer wg.Done()
			snaps, snapsErr = c.ListSnapshots(ctx)
		}()
		go func() {
			defer wg.Done()
			firewalls = c.listFirewalls(ctx)
		}()
		go func() {
			defer wg.Done()
			schedules, _ = c.ListResourcePolicies(ctx)
		}()
		wg.Wait()

		if billingErr != nil {
			res.Warnings = append(res.Warnings, "live pricing: "+billingErr.Error())
		}

		// Merge presets across all target zones
		multiZone := activeZone == "" && len(targetZones) > 1
		merged := map[string]*MachinePreset{}
		for _, zc := range zoneCatalogs {
			if len(zc.accels) == 0 && len(zc.machines) == 0 {
				continue
			}
			zonePresets := buildLiveZonePresets(zc.accels, zc.machines, spotSkus, ondemandSkus)
			for i := range zonePresets {
				p := zonePresets[i]
				key := p.MachineType + "|" + p.GPUType
				if existing, ok := merged[key]; ok {
					if !slices.Contains(existing.Zones, zc.zone) {
						existing.Zones = append(existing.Zones, zc.zone)
					}
					if p.MaxGPUCount > existing.MaxGPUCount {
						existing.MaxGPUCount = p.MaxGPUCount
					}
				} else {
					p.Zones = []string{zc.zone}
					cp := p
					merged[key] = &cp
				}
			}
		}

		presets := make([]MachinePreset, 0, len(merged))
		for _, p := range merged {
			slices.Sort(p.Zones)
			if multiZone && len(p.Zones) > 0 {
				p.GPULabel = replaceZoneSuffix(p.GPULabel, formatZonesTag(p.Zones))
			}
			presets = append(presets, *p)
		}
		sortPresets(presets)

		res.LivePricing = len(spotSkus) > 0
		res.Presets = presets
		if len(res.Presets) == 0 {
			scope := activeZone
			if scope == "" {
				scope = activeRegion
			}
			res.Warnings = append(res.Warnings, fmt.Sprintf("no live GPU presets discovered in %s", scope))
		}
		if vmsErr == nil {
			res.Instances = vms
		} else {
			res.Warnings = append(res.Warnings, "instances: "+vmsErr.Error())
		}
		if disksErr == nil {
			res.Disks = disks
		}
		if snapsErr == nil {
			res.Snapshots = snaps
		}
		res.Firewalls = firewalls
		res.Schedules = schedules
	}

	res.Zones = sortedKeys(zoneSet)
	return res
}

func replaceZoneSuffix(label, zoneTag string) string {
	const suffix = "[In zone]"
	if strings.HasSuffix(label, suffix) {
		return strings.TrimSuffix(label, suffix) + zoneTag
	}
	return label + " " + zoneTag
}

func formatZonesTag(zones []string) string {
	if len(zones) == 0 {
		return "[In zone]"
	}
	if len(zones) == 1 {
		return "[" + zones[0] + "]"
	}
	short := make([]string, 0, len(zones))
	for _, z := range zones {
		if idx := strings.LastIndexByte(z, '-'); idx >= 0 && idx+1 < len(z) {
			short = append(short, z[idx+1:])
		} else {
			short = append(short, z)
		}
	}
	return "[Zones: " + strings.Join(short, ",") + "]"
}

type accelInfo struct {
	Name        string
	Description string
	MaxCards    int
}

type machineInfo struct {
	Name         string
	GuestCpus    int
	MemoryMb     int
	Accelerators []struct {
		GuestAcceleratorType  string `json:"guestAcceleratorType"`
		GuestAcceleratorCount int    `json:"guestAcceleratorCount"`
	}
}

func escapeFilterValue(v string) string {
	v = strings.ReplaceAll(v, `\`, `\\`)
	v = strings.ReplaceAll(v, `"`, `\"`)
	return v
}

func (c *Client) getAcceleratorTypeInZone(ctx context.Context, zone, gpuType string) (accelInfo, bool) {
	z := strings.TrimSpace(zone)
	gpu := strings.ToLower(strings.TrimSpace(gpuType))
	if z == "" || gpu == "" {
		return accelInfo{}, false
	}
	endpoint := fmt.Sprintf("%s/projects/%s/zones/%s/acceleratorTypes/%s",
		computeBaseURL, c.Project, url.PathEscape(z), url.PathEscape(gpu))
	var resp struct {
		Name                    string `json:"name"`
		Description             string `json:"description"`
		MaximumCardsPerInstance int    `json:"maximumCardsPerInstance"`
	}
	code, err := c.doJSON(ctx, http.MethodGet, endpoint, nil, &resp)
	if err != nil || code == http.StatusNotFound {
		return accelInfo{}, false
	}
	name := strings.ToLower(strings.TrimSpace(resp.Name))
	if name == "" {
		name = gpu
	}
	return accelInfo{
		Name:        name,
		Description: resp.Description,
		MaxCards:    resp.MaximumCardsPerInstance,
	}, true
}

func (c *Client) listZonesWithMachineType(ctx context.Context, machineType string) map[string]bool {
	mtLower := strings.ToLower(strings.TrimSpace(machineType))
	if mtLower == "" {
		return nil
	}
	out := make(map[string]bool)
	filter := fmt.Sprintf(`name="%s"`, escapeFilterValue(mtLower))
	pageToken := ""
	for page := 0; page < 10; page++ {
		q := url.Values{}
		q.Set("filter", filter)
		q.Set("returnPartialSuccess", "true")
		q.Set("maxResults", "500")
		if pageToken != "" {
			q.Set("pageToken", pageToken)
		}
		endpoint := fmt.Sprintf("%s/projects/%s/aggregated/machineTypes?%s", computeBaseURL, c.Project, q.Encode())
		var resp struct {
			Items map[string]struct {
				MachineTypes []struct {
					Name string `json:"name"`
				} `json:"machineTypes"`
			} `json:"items"`
			NextPageToken string `json:"nextPageToken"`
		}
		if _, err := c.doJSON(ctx, http.MethodGet, endpoint, nil, &resp); err != nil {
			break
		}
		for scopeKey, scoped := range resp.Items {
			zone, ok := strings.CutPrefix(scopeKey, "zones/")
			if !ok || zone == "" {
				continue
			}
			for _, it := range scoped.MachineTypes {
				if strings.EqualFold(strings.TrimSpace(it.Name), mtLower) {
					out[zone] = true
					break
				}
			}
		}
		if resp.NextPageToken == "" {
			break
		}
		pageToken = resp.NextPageToken
	}
	return out
}

func (c *Client) listZonesWithAcceleratorType(ctx context.Context, gpuType string) map[string]accelInfo {
	gpuLower := strings.ToLower(strings.TrimSpace(gpuType))
	if gpuLower == "" {
		return nil
	}
	out := make(map[string]accelInfo)
	filter := fmt.Sprintf(`name="%s"`, escapeFilterValue(gpuLower))
	pageToken := ""
	for page := 0; page < 10; page++ {
		q := url.Values{}
		q.Set("filter", filter)
		q.Set("returnPartialSuccess", "true")
		q.Set("maxResults", "500")
		if pageToken != "" {
			q.Set("pageToken", pageToken)
		}
		endpoint := fmt.Sprintf("%s/projects/%s/aggregated/acceleratorTypes?%s", computeBaseURL, c.Project, q.Encode())
		var resp struct {
			Items map[string]struct {
				AcceleratorTypes []struct {
					Name                    string `json:"name"`
					Description             string `json:"description"`
					MaximumCardsPerInstance int    `json:"maximumCardsPerInstance"`
				} `json:"acceleratorTypes"`
			} `json:"items"`
			NextPageToken string `json:"nextPageToken"`
		}
		if _, err := c.doJSON(ctx, http.MethodGet, endpoint, nil, &resp); err != nil {
			break
		}
		for scopeKey, scoped := range resp.Items {
			zone, ok := strings.CutPrefix(scopeKey, "zones/")
			if !ok || zone == "" {
				continue
			}
			for _, it := range scoped.AcceleratorTypes {
				name := strings.ToLower(strings.TrimSpace(it.Name))
				if name == "" || strings.HasSuffix(name, "-vws") || name != gpuLower {
					continue
				}
				out[zone] = accelInfo{
					Name:        name,
					Description: it.Description,
					MaxCards:    it.MaximumCardsPerInstance,
				}
			}
		}
		if resp.NextPageToken == "" {
			break
		}
		pageToken = resp.NextPageToken
	}
	return out
}

func (c *Client) listAcceleratorTypes(ctx context.Context) map[string]accelInfo {
	return c.listAcceleratorTypesInZone(ctx, c.Zone)
}

func (c *Client) listAcceleratorTypesInZone(ctx context.Context, zone string) map[string]accelInfo {
	if zone == "" {
		return nil
	}
	out := make(map[string]accelInfo)
	pageToken := ""
	for page := 0; page < 10; page++ {
		endpoint := fmt.Sprintf("%s/projects/%s/zones/%s/acceleratorTypes?maxResults=500", computeBaseURL, c.Project, zone)
		if pageToken != "" {
			endpoint += "&pageToken=" + url.QueryEscape(pageToken)
		}
		var resp struct {
			Items []struct {
				Name                    string `json:"name"`
				Description             string `json:"description"`
				MaximumCardsPerInstance int    `json:"maximumCardsPerInstance"`
			} `json:"items"`
			NextPageToken string `json:"nextPageToken"`
		}
		if _, err := c.doJSON(ctx, http.MethodGet, endpoint, nil, &resp); err != nil {
			break
		}
		for _, it := range resp.Items {
			name := strings.ToLower(strings.TrimSpace(it.Name))
			if name == "" || strings.HasSuffix(name, "-vws") {
				continue
			}
			out[name] = accelInfo{
				Name:        name,
				Description: it.Description,
				MaxCards:    it.MaximumCardsPerInstance,
			}
		}
		if resp.NextPageToken == "" {
			break
		}
		pageToken = resp.NextPageToken
	}
	return out
}

func (c *Client) listMachineTypes(ctx context.Context) []machineInfo {
	return c.listMachineTypesInZone(ctx, c.Zone)
}

func (c *Client) listMachineTypesInZone(ctx context.Context, zone string) []machineInfo {
	if zone == "" {
		return nil
	}
	var out []machineInfo
	pageToken := ""
	for page := 0; page < 10; page++ {
		endpoint := fmt.Sprintf("%s/projects/%s/zones/%s/machineTypes?maxResults=500", computeBaseURL, c.Project, zone)
		if pageToken != "" {
			endpoint += "&pageToken=" + url.QueryEscape(pageToken)
		}
		var resp struct {
			Items []struct {
				Name         string `json:"name"`
				GuestCpus    int    `json:"guestCpus"`
				MemoryMb     int    `json:"memoryMb"`
				Accelerators []struct {
					GuestAcceleratorType  string `json:"guestAcceleratorType"`
					GuestAcceleratorCount int    `json:"guestAcceleratorCount"`
				} `json:"accelerators"`
			} `json:"items"`
			NextPageToken string `json:"nextPageToken"`
		}
		if _, err := c.doJSON(ctx, http.MethodGet, endpoint, nil, &resp); err != nil {
			break
		}
		for _, it := range resp.Items {
			out = append(out, machineInfo{
				Name:         it.Name,
				GuestCpus:    it.GuestCpus,
				MemoryMb:     it.MemoryMb,
				Accelerators: it.Accelerators,
			})
		}
		if resp.NextPageToken == "" {
			break
		}
		pageToken = resp.NextPageToken
	}
	return out
}

type billingCacheEntry struct {
	UpdatedAt time.Time          `json:"updated_at"`
	Region    string             `json:"region"`
	Spot      map[string]float64 `json:"spot"`
	OnDemand  map[string]float64 `json:"ondemand"`
}

func billingCachePath(region string) string {
	safe := strings.Map(func(r rune) rune {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' {
			return r
		}
		return '_'
	}, strings.ToLower(strings.TrimSpace(region)))
	return filepath.Join(os.TempDir(), fmt.Sprintf("cloudrig-gcp-billing-%s.json", safe))
}

func loadBillingCache(region string) (map[string]float64, map[string]float64, bool) {
	raw, err := os.ReadFile(billingCachePath(region))
	if err != nil {
		return nil, nil, false
	}
	var entry billingCacheEntry
	if err := json.Unmarshal(raw, &entry); err != nil {
		return nil, nil, false
	}
	if entry.Region != region || time.Since(entry.UpdatedAt) > billingCacheTTL || len(entry.Spot) == 0 {
		return nil, nil, false
	}
	return entry.Spot, entry.OnDemand, true
}

func saveBillingCache(region string, spot, ondemand map[string]float64) {
	if len(spot) == 0 && len(ondemand) == 0 {
		return
	}
	entry := billingCacheEntry{
		UpdatedAt: time.Now().UTC(),
		Region:    region,
		Spot:      spot,
		OnDemand:  ondemand,
	}
	if b, err := json.Marshal(entry); err == nil {
		_ = os.WriteFile(billingCachePath(region), b, 0o600)
	}
}

// fetchRegionBillingRates queries Google Cloud Billing Catalog API (paginated + locally cached)
// for live regional Spot (Preemptible) and On-Demand GPU & compute SKU rates across all families.
func fetchRegionBillingRates(ctx context.Context, hc *http.Client, tok, projectID, region string) (map[string]float64, map[string]float64, error) {
	if spot, od, ok := loadBillingCache(region); ok {
		return spot, od, nil
	}

	bctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()

	spot := map[string]float64{}
	ondemand := map[string]float64{}
	pageToken := ""
	completed := false

	for page := 0; page < 25; page++ {
		endpoint := "https://cloudbilling.googleapis.com/v1/services/6F81-5844-456A/skus?currencyCode=USD&pageSize=5000"
		if pageToken != "" {
			endpoint += "&pageToken=" + url.QueryEscape(pageToken)
		}
		req, err := http.NewRequestWithContext(bctx, http.MethodGet, endpoint, nil)
		if err != nil {
			return spot, ondemand, err
		}
		req.Header.Set("Authorization", "Bearer "+tok)
		if projectID != "" {
			req.Header.Set("X-Goog-User-Project", projectID)
		}
		resp, err := hc.Do(req)
		if err != nil {
			if len(spot) > 0 || len(ondemand) > 0 {
				break
			}
			return nil, nil, fmt.Errorf("billing catalog request failed: %w", err)
		}
		if resp.StatusCode != http.StatusOK {
			errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
			resp.Body.Close()
			if len(spot) > 0 || len(ondemand) > 0 {
				break
			}
			if resp.StatusCode == http.StatusForbidden {
				msg := strings.TrimSpace(string(errBody))
				var apiErr struct {
					Error struct {
						Message string `json:"message"`
					} `json:"error"`
				}
				if json.Unmarshal(errBody, &apiErr) == nil && apiErr.Error.Message != "" {
					msg = apiErr.Error.Message
				}
				if msg == "" {
					msg = "enable cloudbilling.googleapis.com on your GCP project for live pricing"
				}
				return nil, nil, fmt.Errorf("Cloud Billing API returned 403: %s", msg)
			}
			return nil, nil, fmt.Errorf("Cloud Billing API HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(errBody)))
		}

		var body struct {
			Skus []struct {
				Description    string   `json:"description"`
				ServiceRegions []string `json:"serviceRegions"`
				Category       struct {
					ResourceFamily string `json:"resourceFamily"`
					ResourceGroup  string `json:"resourceGroup"`
					UsageType      string `json:"usageType"`
				} `json:"category"`
				PricingInfo []struct {
					PricingExpression struct {
						TieredRates []struct {
							UnitPrice struct {
								Units string `json:"units"`
								Nanos int64  `json:"nanos"`
							} `json:"unitPrice"`
						} `json:"tieredRates"`
					} `json:"pricingExpression"`
				} `json:"pricingInfo"`
			} `json:"skus"`
			NextPageToken string `json:"nextPageToken"`
		}
		decErr := json.NewDecoder(io.LimitReader(resp.Body, maxDiscoveryResponseBytes)).Decode(&body)
		resp.Body.Close()
		if decErr != nil {
			if len(spot) > 0 || len(ondemand) > 0 {
				break
			}
			return nil, nil, fmt.Errorf("decode billing catalog: %w", decErr)
		}

		for _, s := range body.Skus {
			isSpot := strings.EqualFold(s.Category.UsageType, "Preemptible")
			isOnDemand := strings.EqualFold(s.Category.UsageType, "OnDemand")
			if !isSpot && !isOnDemand {
				continue
			}
			if !slices.Contains(s.ServiceRegions, region) || len(s.PricingInfo) == 0 || len(s.PricingInfo[0].PricingExpression.TieredRates) == 0 {
				continue
			}
			// Pick the first non-zero tiered rate (some SKUs have a 0-price free tier first)
			price := 0.0
			for _, tr := range s.PricingInfo[0].PricingExpression.TieredRates {
				units, _ := strconv.ParseFloat(tr.UnitPrice.Units, 64)
				p := units + float64(tr.UnitPrice.Nanos)/1e9
				if p > 0 {
					price = p
					break
				}
			}
			if price <= 0 {
				continue
			}

			desc := strings.ToLower(s.Description)
			// Skip unrelated modifiers: virtual workstation licenses, sole tenancy, commitments, custom/extended RAM, DWS/calendar
			if strings.Contains(desc, "workstation") ||
				strings.Contains(desc, "sole tenancy") ||
				strings.Contains(desc, "commitment") ||
				strings.Contains(desc, "extended") ||
				strings.Contains(desc, "custom") ||
				strings.Contains(desc, "dws") ||
				strings.Contains(desc, "calendar") ||
				strings.Contains(desc, "reservation") {
				continue
			}

			target := spot
			if isOnDemand {
				target = ondemand
			}

			key := classifyBillingSKU(desc, strings.ToLower(s.Category.ResourceGroup))
			if key != "" {
				// Keep the first / lowest valid standard rate if multiple match
				if prev, exists := target[key]; !exists || price < prev {
					target[key] = price
				}
			}
		}

		if body.NextPageToken == "" {
			completed = true
			break
		}
		pageToken = body.NextPageToken
	}

	if completed && (len(spot) > 0 || len(ondemand) > 0) {
		saveBillingCache(region, spot, ondemand)
	}
	return spot, ondemand, nil
}

// classifyBillingSKU maps a Compute Engine billing SKU description to a normalized GPU or machine-family CPU/RAM key.
func classifyBillingSKU(desc, resGroup string) string {
	// GPU SKUs
	if resGroup == "gpu" || strings.Contains(desc, "gpu") || strings.Contains(desc, "nvidia") {
		switch {
		case strings.Contains(desc, "rtx pro 6000") || strings.Contains(desc, "rtx-pro-6000"):
			return "nvidia-rtx-pro-6000"
		case strings.Contains(desc, "nvidia l4"):
			return "nvidia-l4"
		case strings.Contains(desc, "tesla t4"):
			return "nvidia-tesla-t4"
		case strings.Contains(desc, "tesla p4"):
			return "nvidia-tesla-p4"
		case strings.Contains(desc, "tesla p100"):
			return "nvidia-tesla-p100"
		case strings.Contains(desc, "tesla v100"):
			return "nvidia-tesla-v100"
		case strings.Contains(desc, "tesla k80"):
			return "nvidia-tesla-k80"
		case strings.Contains(desc, "a100") && strings.Contains(desc, "80gb"):
			return "nvidia-a100-80gb"
		case strings.Contains(desc, "a100"):
			return "nvidia-tesla-a100"
		case strings.Contains(desc, "h100") && strings.Contains(desc, "mega"):
			return "nvidia-h100-mega-80gb"
		case strings.Contains(desc, "h100") && strings.Contains(desc, "80gb"):
			return "nvidia-h100-80gb"
		case strings.Contains(desc, "h200"):
			return "nvidia-h200-141gb"
		case strings.Contains(desc, "b200"):
			return "nvidia-b200"
		}
	}

	// Machine family CPU & RAM SKUs (N1, G2, G4, A2, A3, A4)
	isCore := strings.Contains(desc, "core") || strings.Contains(desc, "vcpu")
	isRam := strings.Contains(desc, "ram")
	if !isCore && !isRam {
		return ""
	}
	suffix := "_ram"
	if isCore {
		suffix = "_cpu"
	}
	for _, fam := range []string{"g4", "g2", "a4", "a3", "a2", "n1"} {
		if strings.Contains(desc, fam+" ") || strings.HasPrefix(desc, fam+" ") || strings.Contains(desc, " "+fam+" ") || strings.Contains(desc, fam+"-") {
			return fam + suffix
		}
	}
	return ""
}

func formatAccelName(gpu string, accels map[string]accelInfo) string {
	if info, ok := accels[gpu]; ok && strings.TrimSpace(info.Description) != "" {
		return strings.TrimSpace(info.Description)
	}
	clean := strings.TrimPrefix(strings.ToLower(gpu), "nvidia-tesla-")
	clean = strings.TrimPrefix(clean, "nvidia-")
	return "NVIDIA " + strings.ToUpper(clean)
}

func round2(v float64) float64 {
	return math.Round(v*100) / 100
}

func buildLiveZonePresets(accels map[string]accelInfo, machines []machineInfo, spotSkus map[string]float64, ondemandSkus map[string]float64) []MachinePreset {
	seen := map[string]bool{}
	builtInGPUs := map[string]bool{}
	var out []MachinePreset

	n1Shapes := map[string]machineInfo{}
	for _, m := range machines {
		if strings.HasPrefix(m.Name, "n1-standard-") || strings.HasPrefix(m.Name, "n1-highmem-") {
			n1Shapes[m.Name] = m
		}

		// 1) Built-in GPU machines discovered directly from live zone machineTypes
		//    (covers g2-*, g4-*, a2-*, a3-*, a4-*, and any future GCP accelerator machine family).
		gpu := ""
		apiCount := 0
		if len(m.Accelerators) > 0 {
			gpu = strings.ToLower(shortName(m.Accelerators[0].GuestAcceleratorType))
			apiCount = m.Accelerators[0].GuestAcceleratorCount
		} else if strings.HasPrefix(strings.ToLower(m.Name), "g4-") {
			// Fractional G4 vGPU shapes (g4-standard-6/12/24) attach RTX PRO 6000 implicitly.
			if _, ok := accels["nvidia-rtx-pro-6000"]; ok {
				gpu = "nvidia-rtx-pro-6000"
			}
		}
		if gpu == "" {
			continue
		}

		gpuCount := InferBuiltInGPUCount(m.Name, apiCount)
		if gpuCount <= 0 || gpuCount > 16 {
			continue
		}
		builtInGPUs[gpu] = true

		ramGB := int(math.Round(float64(m.MemoryMb) / 1024.0))
		gpuName := formatAccelName(gpu, accels)
		fam := MachineFamily(m.Name)

		gpuSpot, hasSpot := spotSkus[gpu]
		live := hasSpot
		spot := 0.0
		if hasSpot {
			cpuRate := spotSkus[fam+"_cpu"]
			ramRate := spotSkus[fam+"_ram"]
			cpuRamSpot := float64(m.GuestCpus)*cpuRate + float64(ramGB)*ramRate
			spot = round2(gpuCount*gpuSpot + cpuRamSpot)
		}

		ondemand := 0.0
		if gpuOD, ok := ondemandSkus[gpu]; ok {
			cpuOD := ondemandSkus[fam+"_cpu"]
			ramOD := ondemandSkus[fam+"_ram"]
			ondemand = round2(gpuCount*gpuOD + float64(m.GuestCpus)*cpuOD + float64(ramGB)*ramOD)
		}

		key := m.Name + "|" + gpu
		if seen[key] {
			continue
		}
		seen[key] = true
		cntLabel := FormatGPUCount(gpuCount)
		out = append(out, MachinePreset{
			MachineType:     m.Name,
			GPUType:         gpu,
			GPULabel:        fmt.Sprintf("%s (%d vCPU / %d GB) [In zone]", gpuName, m.GuestCpus, ramGB),
			BuiltInGPU:      true,
			GPUCount:        gpuCount,
			GPUCountLabel:   cntLabel,
			MaxGPUCount:     int(math.Ceil(gpuCount)),
			GPUSpotHour:     round2(gpuSpot),
			VCPU:            m.GuestCpus,
			RAMGB:           ramGB,
			EstSpotHour:     spot,
			EstOnDemandHour: ondemand,
			LivePrice:       live,
			InZone:          true,
			Description:     "Discovered live from GCP zone machineTypes",
		})
	}

	// 2) Attachable N1 GPUs discovered directly from live zone acceleratorTypes.
	//    Never pair any GPU that belongs to a built-in accelerator family with N1.
	preferredN1 := []string{"n1-standard-4", "n1-standard-8", "n1-standard-16", "n1-highmem-8"}
	for gpuNameKey, accelMeta := range accels {
		if builtInGPUs[gpuNameKey] || IsBuiltInOnlyAccelerator(gpuNameKey) {
			continue
		}
		if accelMeta.MaxCards <= 0 {
			continue
		}
		gpuLabelName := formatAccelName(gpuNameKey, accels)
		gpuSpot, hasSpot := spotSkus[gpuNameKey]
		live := hasSpot

		for _, shapeName := range preferredN1 {
			m, ok := n1Shapes[shapeName]
			if !ok {
				continue
			}
			if (gpuNameKey == "nvidia-tesla-v100" || gpuNameKey == "nvidia-tesla-p100") && m.GuestCpus < 8 {
				continue
			}
			ramGB := int(math.Round(float64(m.MemoryMb) / 1024.0))
			spot := 0.0
			if hasSpot {
				cpuRate := spotSkus["n1_cpu"]
				ramRate := spotSkus["n1_ram"]
				cpuRamSpot := float64(m.GuestCpus)*cpuRate + float64(ramGB)*ramRate
				spot = round2(gpuSpot + cpuRamSpot)
			}
			ondemand := 0.0
			if gpuOD, ok := ondemandSkus[gpuNameKey]; ok {
				cpuOD := ondemandSkus["n1_cpu"]
				ramOD := ondemandSkus["n1_ram"]
				ondemand = round2(gpuOD + float64(m.GuestCpus)*cpuOD + float64(ramGB)*ramOD)
			}
			key := m.Name + "|" + gpuNameKey
			if seen[key] {
				continue
			}
			seen[key] = true
			out = append(out, MachinePreset{
				MachineType:     m.Name,
				GPUType:         gpuNameKey,
				GPULabel:        fmt.Sprintf("%s (%d vCPU / %d GB) [In zone]", gpuLabelName, m.GuestCpus, ramGB),
				BuiltInGPU:      false,
				GPUCount:        1,
				GPUCountLabel:   "1",
				MaxGPUCount:     accelMeta.MaxCards,
				GPUSpotHour:     round2(gpuSpot),
				VCPU:            m.GuestCpus,
				RAMGB:           ramGB,
				EstSpotHour:     spot,
				EstOnDemandHour: ondemand,
				LivePrice:       live,
				InZone:          true,
				Description:     "Discovered live from GCP zone acceleratorTypes",
			})
		}
	}

	sortPresets(out)
	return out
}

func sortPresets(out []MachinePreset) {
	slices.SortFunc(out, func(a, b MachinePreset) int {
		if a.InZone != b.InZone {
			if a.InZone {
				return -1
			}
			return 1
		}
		if a.LivePrice != b.LivePrice {
			if a.LivePrice {
				return -1
			}
			return 1
		}
		if c := cmp.Compare(a.EstSpotHour, b.EstSpotHour); c != 0 {
			return c
		}
		if c := cmp.Compare(a.GPUCount, b.GPUCount); c != 0 {
			return c
		}
		if c := cmp.Compare(a.VCPU, b.VCPU); c != 0 {
			return c
		}
		if c := cmp.Compare(a.RAMGB, b.RAMGB); c != 0 {
			return c
		}
		return cmp.Compare(a.MachineType, b.MachineType)
	})
}

func fetchProjectsAPI(ctx context.Context, hc *http.Client, tok string) []string {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		"https://cloudresourcemanager.googleapis.com/v1/projects?filter=lifecycleState:ACTIVE", nil)
	if err != nil {
		return nil
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	resp, err := hc.Do(req)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil
	}
	var body struct {
		Projects []struct {
			ProjectID string `json:"projectId"`
		} `json:"projects"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxGCPResponseBytes)).Decode(&body); err != nil {
		return nil
	}
	out := make([]string, 0, len(body.Projects))
	for _, p := range body.Projects {
		if p.ProjectID != "" {
			out = append(out, p.ProjectID)
		}
	}
	return out
}

func fetchProjectsGcloud(ctx context.Context) []string {
	out, err := exec.CommandContext(ctx, "gcloud", "projects", "list", "--format=value(projectId)").Output()
	if err != nil {
		return nil
	}
	var res []string
	for _, line := range strings.Split(string(out), "\n") {
		if p := strings.TrimSpace(line); p != "" {
			res = append(res, p)
		}
	}
	return res
}

func (c *Client) listZones(ctx context.Context) []string {
	endpoint := fmt.Sprintf("%s/projects/%s/zones", computeBaseURL, c.Project)
	var resp struct {
		Items []struct {
			Name   string `json:"name"`
			Status string `json:"status"`
		} `json:"items"`
	}
	if _, err := c.doJSON(ctx, http.MethodGet, endpoint, nil, &resp); err != nil {
		return nil
	}
	out := make([]string, 0, len(resp.Items))
	for _, z := range resp.Items {
		if z.Status == "UP" && z.Name != "" {
			out = append(out, z.Name)
		}
	}
	return out
}

func (c *Client) listAllInstances(ctx context.Context) ([]VMInfo, error) {
	endpoint := fmt.Sprintf("%s/projects/%s/aggregated/instances", computeBaseURL, c.Project)
	var resp struct {
		Items map[string]struct {
			Instances []gceInstanceResp `json:"instances"`
		} `json:"items"`
	}
	if _, err := c.doJSON(ctx, http.MethodGet, endpoint, nil, &resp); err != nil {
		if c.Zone != "" {
			return c.listInstances(ctx)
		}
		return nil, err
	}
	var out []VMInfo
	for scopeKey, scoped := range resp.Items {
		zone := strings.TrimPrefix(scopeKey, "zones/")
		for _, it := range scoped.Instances {
			extIP := ""
			if len(it.NetworkInterfaces) > 0 && len(it.NetworkInterfaces[0].AccessConfigs) > 0 {
				extIP = it.NetworkInterfaces[0].AccessConfigs[0].NatIP
			}
			mt := shortName(it.MachineType)
			gpu := ""
			if len(it.GuestAccelerators) > 0 {
				gpu = shortName(it.GuestAccelerators[0].AcceleratorType)
			}
			out = append(out, VMInfo{
				Name:        it.Name,
				Zone:        zone,
				Status:      it.Status,
				MachineType: mt,
				GPUType:     gpu,
				ExternalIP:  extIP,
				Spot:        it.Scheduling.ProvisioningModel == "SPOT" || it.Scheduling.Preemptible,
			})
		}
	}
	slices.SortFunc(out, func(a, b VMInfo) int {
		if a.Status != b.Status {
			if a.Status == "RUNNING" {
				return -1
			}
			if b.Status == "RUNNING" {
				return 1
			}
		}
		return cmp.Compare(a.Name, b.Name)
	})
	return out, nil
}

func (c *Client) listInstances(ctx context.Context) ([]VMInfo, error) {
	endpoint := fmt.Sprintf("%s/projects/%s/zones/%s/instances", computeBaseURL, c.Project, c.Zone)
	var resp struct {
		Items []gceInstanceResp `json:"items"`
	}
	if _, err := c.doJSON(ctx, http.MethodGet, endpoint, nil, &resp); err != nil {
		return nil, err
	}
	out := make([]VMInfo, 0, len(resp.Items))
	for _, it := range resp.Items {
		extIP := ""
		if len(it.NetworkInterfaces) > 0 && len(it.NetworkInterfaces[0].AccessConfigs) > 0 {
			extIP = it.NetworkInterfaces[0].AccessConfigs[0].NatIP
		}
		out = append(out, VMInfo{
			Name:        it.Name,
			Zone:        c.Zone,
			Status:      it.Status,
			MachineType: shortName(it.MachineType),
			ExternalIP:  extIP,
		})
	}
	return out, nil
}

func (c *Client) listAllDisks(ctx context.Context) ([]DiskInfo, error) {
	endpoint := fmt.Sprintf("%s/projects/%s/aggregated/disks", computeBaseURL, c.Project)
	var resp struct {
		Items map[string]struct {
			Disks []struct {
				Name   string   `json:"name"`
				SizeGb string   `json:"sizeGb"`
				Type   string   `json:"type"`
				Status string   `json:"status"`
				Users  []string `json:"users"`
			} `json:"disks"`
		} `json:"items"`
	}
	if _, err := c.doJSON(ctx, http.MethodGet, endpoint, nil, &resp); err != nil {
		if c.Zone != "" {
			return c.listDisks(ctx)
		}
		return nil, err
	}
	var out []DiskInfo
	for scopeKey, scoped := range resp.Items {
		zone := strings.TrimPrefix(scopeKey, "zones/")
		for _, d := range scoped.Disks {
			out = append(out, DiskInfo{
				Name:   d.Name,
				Zone:   zone,
				SizeGB: d.SizeGb,
				Type:   shortName(d.Type),
				Status: d.Status,
				InUse:  len(d.Users) > 0,
			})
		}
	}
	slices.SortFunc(out, func(a, b DiskInfo) int {
		return cmp.Compare(a.Name, b.Name)
	})
	return out, nil
}

func (c *Client) listDisks(ctx context.Context) ([]DiskInfo, error) {
	endpoint := fmt.Sprintf("%s/projects/%s/zones/%s/disks", computeBaseURL, c.Project, c.Zone)
	var resp struct {
		Items []struct {
			Name   string   `json:"name"`
			SizeGb string   `json:"sizeGb"`
			Type   string   `json:"type"`
			Status string   `json:"status"`
			Users  []string `json:"users"`
		} `json:"items"`
	}
	if _, err := c.doJSON(ctx, http.MethodGet, endpoint, nil, &resp); err != nil {
		return nil, err
	}
	out := make([]DiskInfo, 0, len(resp.Items))
	for _, d := range resp.Items {
		out = append(out, DiskInfo{
			Name:   d.Name,
			Zone:   c.Zone,
			SizeGB: d.SizeGb,
			Type:   shortName(d.Type),
			Status: d.Status,
			InUse:  len(d.Users) > 0,
		})
	}
	return out, nil
}

func (c *Client) listFirewalls(ctx context.Context) []FirewallInfo {
	endpoint := fmt.Sprintf("%s/projects/%s/global/firewalls", computeBaseURL, c.Project)
	var resp struct {
		Items []struct {
			Name    string `json:"name"`
			Network string `json:"network"`
			Allowed []struct {
				IPProtocol string   `json:"IPProtocol"`
				Ports      []string `json:"ports"`
			} `json:"allowed"`
		} `json:"items"`
	}
	if _, err := c.doJSON(ctx, http.MethodGet, endpoint, nil, &resp); err != nil {
		return nil
	}
	var out []FirewallInfo
	for _, fw := range resp.Items {
		if strings.HasPrefix(fw.Name, "default-allow-") {
			continue
		}
		var parts []string
		for _, a := range fw.Allowed {
			if len(a.Ports) > 0 {
				parts = append(parts, fmt.Sprintf("%s:%s", a.IPProtocol, strings.Join(a.Ports, ",")))
			} else if a.IPProtocol != "" {
				parts = append(parts, a.IPProtocol)
			}
		}
		out = append(out, FirewallInfo{
			Name:    fw.Name,
			Network: shortName(fw.Network),
			Ports:   strings.Join(parts, " "),
		})
	}
	return out
}

func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for _, k := range slices.Sorted(maps.Keys(m)) {
		if k != "" {
			out = append(out, k)
		}
	}
	return out
}
