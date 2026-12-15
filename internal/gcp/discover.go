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
	"github.com/skyzea1/cloudrig-slint/internal/toolpath"
)

const (
	maxDiscoveryResponseBytes = 32 << 20 // 32 MiB (Cloud Billing SKU catalog page)
	billingCacheTTL           = 6 * time.Hour
	billingCatalogFields      = "nextPageToken,skus(description,serviceRegions,category(resourceFamily,resourceGroup,usageType),pricingInfo(pricingExpression(tieredRates(unitPrice(units,nanos)))))"
)

var (
	billingCatalogBaseURL       = "https://cloudbilling.googleapis.com/v1/services/6F81-5844-456A/skus"
	billingCacheDir             = ""
	projectsAPIEndpoint         = "https://cloudresourcemanager.googleapis.com/v1/projects?filter=lifecycleState:ACTIVE"
	discoverComputeBaseURL      = ""
	discoverAccessToken         = accessTokenWithExpiry
	discoverFetchUSDToMYR       = fx.FetchUSDToMYR
	discoverFetchProjectsGcloud = fetchProjectsGcloud
	discoverNewHTTPClient       = func() *http.Client { return &http.Client{Timeout: 30 * time.Second} }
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

func discoverProjects(ctx context.Context, hc *http.Client, tok string) []string {
	if projs := fetchProjectsAPI(ctx, hc, tok); len(projs) > 0 {
		return projs
	}
	return discoverFetchProjectsGcloud(ctx)
}

// Discover fetches live GCP projects, zones, zone/region-available GPUs & machine types,
// live Cloud Billing Catalog SKU rates, live USD->MYR exchange rate, VMs, disks, and snapshots.
func Discover(ctx context.Context, env *config.Env) *DiscoveryResult {
	httpClient := discoverNewHTTPClient()
	res := &DiscoveryResult{
		Provider: "gcp",
	}
	zoneSet := map[string]bool{}

	credFile := strings.TrimSpace(env.Get("GCP_CREDENTIALS_FILE"))
	configuredProj := strings.TrimSpace(env.Get("GCP_PROJECT"))
	projSet := map[string]bool{}
	if configuredProj != "" {
		projSet[configuredProj] = true
	}
	if p := ProjectIDFromCredFile(credFile); p != "" {
		projSet[p] = true
	}

	// Fetch FX rate in the background without blocking token-dependent GCP work.
	var (
		fxRate float64
		fxWG   sync.WaitGroup
	)
	fxWG.Add(1)
	go func() {
		defer fxWG.Done()
		fxRate = discoverFetchUSDToMYR(ctx, httpClient)
	}()

	tok, tokExp, tokErr := discoverAccessToken(ctx, credFile)
	if tokErr != nil {
		fxWG.Wait()
		res.USDToMYR = fxRate
		res.Warnings = append(res.Warnings, tokErr.Error())
		res.Projects = sortedKeys(projSet)
		res.Zones = sortedKeys(zoneSet)
		return res
	}

	// 1. Discover active GCP projects via Resource Manager API (or gcloud fallback).
	// When GCP_PROJECT is already configured, run project discovery concurrently with
	// Compute/Billing queries; otherwise await it first to choose res.Projects[0].
	var (
		activeProj      string
		discoveredProjs []string
		projWG          sync.WaitGroup
	)
	if configuredProj != "" {
		activeProj = configuredProj
		projWG.Add(1)
		go func() {
			defer projWG.Done()
			discoveredProjs = discoverProjects(ctx, httpClient, tok)
		}()
	} else {
		for _, p := range discoverProjects(ctx, httpClient, tok) {
			projSet[p] = true
		}
		res.Projects = sortedKeys(projSet)
		if len(res.Projects) > 0 {
			activeProj = res.Projects[0]
		}
	}

	activeZone := strings.TrimSpace(env.Get("GCP_ZONE"))
	if strings.EqualFold(activeZone, "any") {
		activeZone = ""
	}
	initialRegion := strings.TrimSpace(env.Get("GCP_REGION"))
	if activeZone != "" {
		zoneSet[activeZone] = true
		if initialRegion == "" {
			initialRegion = RegionFromZone(activeZone)
		}
	}

	if activeProj != "" {
		computeBase := discoverComputeBaseURL
		newClient := func(zone, region string) *Client {
			c := &Client{
				Project:  activeProj,
				Zone:     zone,
				Region:   region,
				CredFile: credFile,
				HTTP:     httpClient,
				BaseURL:  computeBase,
			}
			c.setToken(tok, tokExp)
			return c
		}
		baseClient := newClient(activeZone, initialRegion)

		type zoneCatalog struct {
			zone     string
			accels   map[string]accelInfo
			machines []machineInfo
		}

		var (
			zList          []string
			targetZones    []string
			resolvedRegion = initialRegion
			fallbackZone   = activeZone
			zoneCatalogs   []zoneCatalog
			zonesDone      = make(chan struct{})

			eagerSpotSkus        map[string]float64
			eagerOndemandSkus    map[string]float64
			eagerBillingErr      error
			eagerSchedules       []ScheduleInfo
			fallbackSpotSkus     map[string]float64
			fallbackOndemandSkus map[string]float64
			fallbackBillingErr   error
			fallbackSchedules    []ScheduleInfo

			vms       []VMInfo
			vmsErr    error
			disks     []DiskInfo
			disksErr  error
			snaps     []SnapshotInfo
			snapsErr  error
			firewalls []FirewallInfo
			wg        sync.WaitGroup
		)

		launchZoneCatalog := func(idx int, zoneName string) {
			wg.Add(1)
			go func(i int, zn string) {
				defer wg.Done()
				var zwg sync.WaitGroup
				var acc map[string]accelInfo
				var mach []machineInfo
				zwg.Add(2)
				go func() {
					defer zwg.Done()
					acc = baseClient.listAcceleratorTypesInZone(ctx, zn)
				}()
				go func() {
					defer zwg.Done()
					mach = baseClient.listMachineTypesInZone(ctx, zn)
				}()
				zwg.Wait()
				zoneCatalogs[i] = zoneCatalog{zone: zn, accels: acc, machines: mach}
			}(idx, zoneName)
		}

		// Launch explicit-zone catalog queries immediately when GCP_ZONE is configured.
		if activeZone != "" {
			targetZones = []string{activeZone}
			zoneCatalogs = make([]zoneCatalog, 1)
			launchZoneCatalog(0, activeZone)
		}

		// Launch regional billing & schedules immediately when region is known.
		if initialRegion != "" {
			wg.Add(2)
			go func() {
				defer wg.Done()
				eagerSpotSkus, eagerOndemandSkus, eagerBillingErr = fetchRegionBillingRates(ctx, httpClient, tok, activeProj, initialRegion)
			}()
			go func() {
				defer wg.Done()
				eagerSchedules, _ = baseClient.ListResourcePolicies(ctx)
			}()
		}

		// Launch zone listing and trigger zone/region-dependent queries as soon as it returns.
		wg.Add(1)
		go func() {
			defer wg.Done()
			zList = baseClient.listZones(ctx)

			if activeZone == "" {
				reg := initialRegion
				if reg == "" && len(zList) > 0 {
					reg = RegionFromZone(zList[0])
				}
				var tz []string
				if reg != "" {
					for _, z := range zList {
						if RegionFromZone(z) == reg {
							tz = append(tz, z)
						}
					}
					slices.Sort(tz)
				}
				if len(tz) == 0 && len(zList) > 0 {
					tz = []string{zList[0]}
					reg = RegionFromZone(zList[0])
				}
				targetZones = tz
				resolvedRegion = reg
				if len(tz) > 0 {
					fallbackZone = tz[0]
				}
				zoneCatalogs = make([]zoneCatalog, len(tz))
			}

			// Publish resolvedRegion, targetZones, and fallbackZone before unblocking waiters.
			close(zonesDone)

			if activeZone == "" {
				for idx, z := range targetZones {
					launchZoneCatalog(idx, z)
				}
			}

			// Run regional billing & schedules for the resolved region if it was initially unknown
			// or fell back from an unmatched region.
			if resolvedRegion != "" && resolvedRegion != initialRegion {
				regClient := newClient(fallbackZone, resolvedRegion)
				wg.Add(2)
				go func() {
					defer wg.Done()
					fallbackSpotSkus, fallbackOndemandSkus, fallbackBillingErr = fetchRegionBillingRates(ctx, httpClient, tok, activeProj, resolvedRegion)
				}()
				go func() {
					defer wg.Done()
					fallbackSchedules, _ = regClient.ListResourcePolicies(ctx)
				}()
			}
		}()

		// Launch project-scoped resource queries concurrently with listZones.
		wg.Add(4)
		go func() {
			defer wg.Done()
			vms, vmsErr = baseClient.listAllInstances(ctx)
			if vmsErr != nil && activeZone == "" {
				<-zonesDone
				if fallbackZone != "" {
					vms, vmsErr = newClient(fallbackZone, resolvedRegion).listInstances(ctx)
				}
			}
		}()
		go func() {
			defer wg.Done()
			disks, disksErr = baseClient.listAllDisks(ctx)
			if disksErr != nil && activeZone == "" {
				<-zonesDone
				if fallbackZone != "" {
					disks, disksErr = newClient(fallbackZone, resolvedRegion).listDisks(ctx)
				}
			}
		}()
		go func() {
			defer wg.Done()
			snaps, snapsErr = baseClient.ListSnapshots(ctx)
		}()
		go func() {
			defer wg.Done()
			firewalls = baseClient.listFirewalls(ctx)
		}()

		wg.Wait()

		for _, z := range zList {
			zoneSet[z] = true
		}

		spotSkus, ondemandSkus, billingErr := eagerSpotSkus, eagerOndemandSkus, eagerBillingErr
		schedules := eagerSchedules
		if resolvedRegion != initialRegion {
			spotSkus, ondemandSkus, billingErr = fallbackSpotSkus, fallbackOndemandSkus, fallbackBillingErr
			schedules = fallbackSchedules
		}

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
				scope = resolvedRegion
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

	if configuredProj != "" {
		projWG.Wait()
		for _, p := range discoveredProjs {
			projSet[p] = true
		}
		res.Projects = sortedKeys(projSet)
	}

	fxWG.Wait()
	res.USDToMYR = fxRate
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
	Name         string `json:"name"`
	GuestCpus    int    `json:"guestCpus"`
	MemoryMb     int    `json:"memoryMb"`
	Accelerators []struct {
		GuestAcceleratorType  string `json:"guestAcceleratorType"`
		GuestAcceleratorCount int    `json:"guestAcceleratorCount"`
	} `json:"accelerators"`
}

func listZonalPages[T any](ctx context.Context, c *Client, zone, resource, fields string) []T {
	if zone == "" {
		return nil
	}
	var items []T
	pageToken := ""
	for page := 0; page < 10; page++ {
		q := url.Values{"maxResults": {"500"}}
		if fields != "" {
			q.Set("fields", fields)
		}
		if pageToken != "" {
			q.Set("pageToken", pageToken)
		}
		endpoint, err := c.computeURLWithQuery(q, "projects", c.Project, "zones", zone, resource)
		if err != nil {
			break
		}
		var resp struct {
			Items         []T    `json:"items"`
			NextPageToken string `json:"nextPageToken"`
		}
		if _, err := c.doJSON(ctx, http.MethodGet, endpoint, nil, &resp); err != nil {
			break
		}
		items = append(items, resp.Items...)
		if resp.NextPageToken == "" {
			break
		}
		pageToken = resp.NextPageToken
	}
	return items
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
	endpoint, err := c.computeURLWithQuery(url.Values{"fields": {fieldsAcceleratorType}}, "projects", c.Project, "zones", z, "acceleratorTypes", gpu)
	if err != nil {
		return accelInfo{}, false
	}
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
		q.Set("fields", fieldsAggregatedMachineTypes)
		q.Set("returnPartialSuccess", "true")
		q.Set("maxResults", "500")
		if pageToken != "" {
			q.Set("pageToken", pageToken)
		}
		endpoint, err := c.computeURLWithQuery(q, "projects", c.Project, "aggregated", "machineTypes")
		if err != nil {
			break
		}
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
		q.Set("fields", fieldsAggregatedAcceleratorTypes)
		q.Set("returnPartialSuccess", "true")
		q.Set("maxResults", "500")
		if pageToken != "" {
			q.Set("pageToken", pageToken)
		}
		endpoint, err := c.computeURLWithQuery(q, "projects", c.Project, "aggregated", "acceleratorTypes")
		if err != nil {
			break
		}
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
	type accelItem struct {
		Name                    string `json:"name"`
		Description             string `json:"description"`
		MaximumCardsPerInstance int    `json:"maximumCardsPerInstance"`
	}
	items := listZonalPages[accelItem](ctx, c, zone, "acceleratorTypes", fieldsAcceleratorTypesList)
	out := make(map[string]accelInfo, len(items))
	for _, it := range items {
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
	return out
}

func (c *Client) listMachineTypesInZone(ctx context.Context, zone string) []machineInfo {
	return listZonalPages[machineInfo](ctx, c, zone, "machineTypes", fieldsMachineTypesList)
}

type regionBillingRates struct {
	Spot     map[string]float64 `json:"spot"`
	OnDemand map[string]float64 `json:"ondemand"`
}

type billingCacheEntry struct {
	UpdatedAt time.Time                     `json:"updated_at"`
	Regions   map[string]regionBillingRates `json:"regions"`
}

func billingCachePath() string {
	dir := billingCacheDir
	if dir == "" {
		dir = os.TempDir()
	}
	return filepath.Join(dir, "cloudrig-gcp-billing-global.json")
}

func loadBillingCache(region string) (map[string]float64, map[string]float64, bool) {
	raw, err := os.ReadFile(billingCachePath())
	if err != nil {
		return nil, nil, false
	}
	var entry billingCacheEntry
	if err := json.Unmarshal(raw, &entry); err != nil {
		return nil, nil, false
	}
	if entry.UpdatedAt.IsZero() || time.Since(entry.UpdatedAt) > billingCacheTTL || len(entry.Regions) == 0 {
		return nil, nil, false
	}
	spot, ondemand := extractRegionRates(entry.Regions, region)
	return spot, ondemand, true
}

func saveBillingCache(regions map[string]regionBillingRates) {
	if len(regions) == 0 {
		return
	}
	entry := billingCacheEntry{
		UpdatedAt: time.Now().UTC(),
		Regions:   regions,
	}
	b, err := json.Marshal(entry)
	if err != nil {
		return
	}
	cachePath := billingCachePath()
	tmp, err := os.CreateTemp(filepath.Dir(cachePath), "cloudrig-gcp-billing-*.tmp")
	if err != nil {
		return
	}
	tmpPath := tmp.Name()
	if _, err := tmp.Write(b); err != nil {
		tmp.Close()
		_ = os.Remove(tmpPath)
		return
	}
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		_ = os.Remove(tmpPath)
		return
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return
	}
	if err := os.Rename(tmpPath, cachePath); err != nil {
		_ = os.Remove(tmpPath)
	}
}

func hasRegionRates(allRegions map[string]regionBillingRates, region string) bool {
	rr, ok := allRegions[region]
	return ok && (len(rr.Spot) > 0 || len(rr.OnDemand) > 0)
}

func extractRegionRates(allRegions map[string]regionBillingRates, region string) (map[string]float64, map[string]float64) {
	rr, ok := allRegions[region]
	if !ok {
		return map[string]float64{}, map[string]float64{}
	}
	spot := rr.Spot
	if spot == nil {
		spot = map[string]float64{}
	}
	ondemand := rr.OnDemand
	if ondemand == nil {
		ondemand = map[string]float64{}
	}
	return spot, ondemand
}

// fetchRegionBillingRates queries Google Cloud Billing Catalog API (paginated + locally cached)
// for live regional Spot (Preemptible) and On-Demand GPU & compute SKU rates across all families.
func fetchRegionBillingRates(ctx context.Context, hc *http.Client, tok, projectID, region string) (map[string]float64, map[string]float64, error) {
	if spot, od, ok := loadBillingCache(region); ok {
		return spot, od, nil
	}

	bctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()

	allRegions := map[string]regionBillingRates{}
	pageToken := ""
	completed := false
	encodedFields := url.QueryEscape(billingCatalogFields)

	for page := 0; page < 25; page++ {
		endpoint := billingCatalogBaseURL + "?currencyCode=USD&pageSize=5000&fields=" + encodedFields
		if pageToken != "" {
			endpoint += "&pageToken=" + url.QueryEscape(pageToken)
		}
		req, err := http.NewRequestWithContext(bctx, http.MethodGet, endpoint, nil)
		if err != nil {
			spot, ondemand := extractRegionRates(allRegions, region)
			return spot, ondemand, err
		}
		req.Header.Set("Authorization", "Bearer "+tok)
		if projectID != "" {
			req.Header.Set("X-Goog-User-Project", projectID)
		}
		resp, err := hc.Do(req)
		if err != nil {
			if hasRegionRates(allRegions, region) {
				break
			}
			return nil, nil, fmt.Errorf("billing catalog request failed: %w", err)
		}
		if resp.StatusCode != http.StatusOK {
			errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
			resp.Body.Close()
			if hasRegionRates(allRegions, region) {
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
			if hasRegionRates(allRegions, region) {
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
			if s.Category.ResourceFamily != "" && !strings.EqualFold(s.Category.ResourceFamily, "Compute") {
				continue
			}
			if len(s.ServiceRegions) == 0 || len(s.PricingInfo) == 0 || len(s.PricingInfo[0].PricingExpression.TieredRates) == 0 {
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

			key := classifyBillingSKU(desc, s.Category.ResourceGroup)
			if key == "" {
				continue
			}

			for _, reg := range s.ServiceRegions {
				reg = strings.TrimSpace(reg)
				if reg == "" {
					continue
				}
				rr, ok := allRegions[reg]
				if !ok {
					rr = regionBillingRates{
						Spot:     map[string]float64{},
						OnDemand: map[string]float64{},
					}
					allRegions[reg] = rr
				}
				target := rr.Spot
				if isOnDemand {
					target = rr.OnDemand
				}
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

	if completed && len(allRegions) > 0 {
		saveBillingCache(allRegions)
	}
	spot, ondemand := extractRegionRates(allRegions, region)
	return spot, ondemand, nil
}

type machineFamilyMatcher struct {
	spacePattern string
	dashPattern  string
	cpuKey       string
	ramKey       string
}

var billingMachineFamilyMatchers = [...]machineFamilyMatcher{
	{spacePattern: "g4 ", dashPattern: "g4-", cpuKey: "g4_cpu", ramKey: "g4_ram"},
	{spacePattern: "g2 ", dashPattern: "g2-", cpuKey: "g2_cpu", ramKey: "g2_ram"},
	{spacePattern: "a4 ", dashPattern: "a4-", cpuKey: "a4_cpu", ramKey: "a4_ram"},
	{spacePattern: "a3 ", dashPattern: "a3-", cpuKey: "a3_cpu", ramKey: "a3_ram"},
	{spacePattern: "a2 ", dashPattern: "a2-", cpuKey: "a2_cpu", ramKey: "a2_ram"},
	{spacePattern: "n1 ", dashPattern: "n1-", cpuKey: "n1_cpu", ramKey: "n1_ram"},
}

// classifyBillingSKU maps a Compute Engine billing SKU description to a normalized GPU or machine-family CPU/RAM key.
func classifyBillingSKU(desc, resGroup string) string {
	// GPU SKUs
	if strings.EqualFold(resGroup, "gpu") || strings.Contains(desc, "gpu") || strings.Contains(desc, "nvidia") {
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
	for _, m := range billingMachineFamilyMatchers {
		if strings.Contains(desc, m.spacePattern) || strings.Contains(desc, m.dashPattern) {
			if isCore {
				return m.cpuKey
			}
			return m.ramKey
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

// inferBuiltInGPUType maps a built-in GPU machine type to its implicit accelerator SKU key
// when GCE omits guestAccelerators (e.g. fractional G4 vGPU shapes or pre-populated names).
func inferBuiltInGPUType(machineType string) string {
	mt := strings.ToLower(strings.TrimSpace(machineType))
	switch {
	case strings.HasPrefix(mt, "g2-"):
		return "nvidia-l4"
	case strings.HasPrefix(mt, "g4-"):
		return "nvidia-rtx-pro-6000"
	case strings.HasPrefix(mt, "a2-ultragpu-"):
		return "nvidia-a100-80gb"
	case strings.HasPrefix(mt, "a2-"):
		return "nvidia-tesla-a100"
	case strings.HasPrefix(mt, "a3-megagpu-"):
		return "nvidia-h100-mega-80gb"
	case strings.HasPrefix(mt, "a3-ultragpu-"):
		return "nvidia-h200-141gb"
	case strings.HasPrefix(mt, "a3-"):
		return "nvidia-h100-80gb"
	case strings.HasPrefix(mt, "a4-"):
		return "nvidia-b200"
	default:
		return ""
	}
}

// parseStandardMachineSpec derives (vCPUs, RAM GB) for common GCP GPU machine shapes
// without an extra API round-trip, falling back to 0, 0 for unrecognized custom names.
func parseStandardMachineSpec(machineType string) (int, int) {
	mt := strings.ToLower(strings.TrimSpace(machineType))
	parts := strings.Split(mt, "-")
	if len(parts) < 3 {
		return 0, 0
	}
	vcpus, err := strconv.Atoi(parts[len(parts)-1])
	if err != nil || vcpus <= 0 {
		return 0, 0
	}
	fam := parts[0]
	series := parts[1]
	switch fam {
	case "n1":
		switch series {
		case "standard":
			return vcpus, int(math.Round(float64(vcpus) * 3.75))
		case "highmem":
			return vcpus, int(math.Round(float64(vcpus) * 6.5))
		case "highcpu":
			return vcpus, int(math.Round(float64(vcpus) * 0.9))
		}
	case "g2":
		return vcpus, vcpus * 4
	case "g4":
		return vcpus, vcpus * 4
	case "a2":
		if series == "ultragpu" {
			return vcpus, int(math.Round(float64(vcpus) * 14.1667))
		}
		return vcpus, int(math.Round(float64(vcpus) * 7.0833))
	case "a3":
		return vcpus, vcpus * 9
	}
	return vcpus, vcpus * 4
}

// estimateInstanceHourlyUSD computes the live or cached hourly USD estimate for an existing
// GCP instance using cached Cloud Billing SKU data first and degrading gracefully to 0
// within a bounded timeout if pricing APIs are unreachable.
func (c *Client) estimateInstanceHourlyUSD(ctx context.Context, zone, machineType, gpuType string, gpuCount int, spot bool) float64 {
	mt := strings.ToLower(strings.TrimSpace(machineType))
	if mt == "" {
		return 0
	}
	region := RegionFromZone(zone)
	if region == "" {
		region = c.EffectiveRegion()
	}
	if region == "" {
		return 0
	}

	spotSkus, odSkus, ok := loadBillingCache(region)
	if !ok {
		pctx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		if tok, err := c.getToken(pctx); err == nil {
			hc := c.HTTP
			if hc == nil {
				hc = &http.Client{Timeout: 2 * time.Second}
			}
			s, od, err := fetchRegionBillingRates(pctx, hc, tok, c.Project, region)
			if err == nil {
				spotSkus, odSkus = s, od
			}
		}
	}

	skus := odSkus
	if spot {
		skus = spotSkus
	}
	if len(skus) == 0 {
		return 0
	}

	gpu := strings.ToLower(strings.TrimSpace(gpuType))
	if gpu == "" && BuiltInGPUMachine(mt) {
		gpu = inferBuiltInGPUType(mt)
	}

	var effGPUCount float64
	if BuiltInGPUMachine(mt) {
		effGPUCount = InferBuiltInGPUCount(mt, gpuCount)
		if effGPUCount <= 0 && gpu != "" {
			effGPUCount = 1
		}
	} else if gpu != "" {
		if gpuCount > 0 {
			effGPUCount = float64(gpuCount)
		} else {
			effGPUCount = 1
		}
	}

	vcpus, ramGB := parseStandardMachineSpec(mt)
	fam := MachineFamily(mt)

	total := 0.0
	if gpu != "" && effGPUCount > 0 {
		if gpuRate, ok := skus[gpu]; ok && gpuRate > 0 {
			total += effGPUCount * gpuRate
		}
	}
	if vcpus > 0 {
		total += float64(vcpus) * skus[fam+"_cpu"]
	}
	if ramGB > 0 {
		total += float64(ramGB) * skus[fam+"_ram"]
	}
	if total <= 0 {
		return 0
	}
	return round2(total)
}

type presetPricing struct {
	ramGB           int
	gpuSpotHour     float64
	estSpotHour     float64
	estOnDemandHour float64
	livePrice       bool
}

func computePresetPricing(m machineInfo, gpu, fam string, gpuCount float64, spotSkus, ondemandSkus map[string]float64) presetPricing {
	ramGB := int(math.Round(float64(m.MemoryMb) / 1024.0))
	gpuSpot, hasSpot := spotSkus[gpu]
	spot := 0.0
	if hasSpot {
		cpuRamSpot := float64(m.GuestCpus)*spotSkus[fam+"_cpu"] + float64(ramGB)*spotSkus[fam+"_ram"]
		spot = round2(gpuCount*gpuSpot + cpuRamSpot)
	}
	ondemand := 0.0
	if gpuOD, ok := ondemandSkus[gpu]; ok {
		ondemand = round2(gpuCount*gpuOD + float64(m.GuestCpus)*ondemandSkus[fam+"_cpu"] + float64(ramGB)*ondemandSkus[fam+"_ram"])
	}
	return presetPricing{
		ramGB:           ramGB,
		gpuSpotHour:     round2(gpuSpot),
		estSpotHour:     spot,
		estOnDemandHour: ondemand,
		livePrice:       hasSpot,
	}
}

func buildLiveZonePresets(accels map[string]accelInfo, machines []machineInfo, spotSkus map[string]float64, ondemandSkus map[string]float64) []MachinePreset {
	seen := map[string]bool{}
	builtInGPUs := map[string]bool{}
	var out []MachinePreset

	appendPreset := func(m machineInfo, gpu, fam string, builtIn bool, gpuCount float64, maxGPUCount int, desc string) {
		key := m.Name + "|" + gpu
		if seen[key] {
			return
		}
		seen[key] = true
		p := computePresetPricing(m, gpu, fam, gpuCount, spotSkus, ondemandSkus)
		gpuName := formatAccelName(gpu, accels)
		out = append(out, MachinePreset{
			MachineType:     m.Name,
			GPUType:         gpu,
			GPULabel:        fmt.Sprintf("%s (%d vCPU / %d GB) [In zone]", gpuName, m.GuestCpus, p.ramGB),
			BuiltInGPU:      builtIn,
			GPUCount:        gpuCount,
			GPUCountLabel:   FormatGPUCount(gpuCount),
			MaxGPUCount:     maxGPUCount,
			GPUSpotHour:     p.gpuSpotHour,
			VCPU:            m.GuestCpus,
			RAMGB:           p.ramGB,
			EstSpotHour:     p.estSpotHour,
			EstOnDemandHour: p.estOnDemandHour,
			LivePrice:       p.livePrice,
			InZone:          true,
			Description:     desc,
		})
	}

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

		appendPreset(m, gpu, MachineFamily(m.Name), true, gpuCount, int(math.Ceil(gpuCount)), "Discovered live from GCP zone machineTypes")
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

		for _, shapeName := range preferredN1 {
			m, ok := n1Shapes[shapeName]
			if !ok {
				continue
			}
			if (gpuNameKey == "nvidia-tesla-v100" || gpuNameKey == "nvidia-tesla-p100") && m.GuestCpus < 8 {
				continue
			}
			appendPreset(m, gpuNameKey, "n1", false, 1, accelMeta.MaxCards, "Discovered live from GCP zone acceleratorTypes")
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
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, projectsAPIEndpoint, nil)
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
	out, err := exec.CommandContext(ctx, toolpath.Command("gcloud"), "projects", "list", "--format=value(projectId)").Output()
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
	endpoint, err := c.computeURLWithQuery(
		url.Values{
			"fields": {fieldsItemsNameOnly},
			"filter": {"status=UP"},
		},
		"projects", c.Project, "zones",
	)
	if err != nil {
		return nil
	}
	var resp struct {
		Items []struct {
			Name string `json:"name"`
		} `json:"items"`
	}
	if _, err := c.doJSON(ctx, http.MethodGet, endpoint, nil, &resp); err != nil {
		return nil
	}
	out := make([]string, 0, len(resp.Items))
	for _, z := range resp.Items {
		if z.Name != "" {
			out = append(out, z.Name)
		}
	}
	return out
}

func vmInfoFromInstance(it gceInstanceResp, zone string) VMInfo {
	extIP := ""
	if len(it.NetworkInterfaces) > 0 && len(it.NetworkInterfaces[0].AccessConfigs) > 0 {
		extIP = it.NetworkInterfaces[0].AccessConfigs[0].NatIP
	}
	gpu := ""
	if len(it.GuestAccelerators) > 0 {
		gpu = shortName(it.GuestAccelerators[0].AcceleratorType)
	}
	return VMInfo{
		Name:        it.Name,
		Zone:        zone,
		Status:      it.Status,
		MachineType: shortName(it.MachineType),
		GPUType:     gpu,
		ExternalIP:  extIP,
		Spot:        it.Scheduling.ProvisioningModel == "SPOT" || it.Scheduling.Preemptible,
	}
}

func sortVMInfos(vms []VMInfo) {
	slices.SortFunc(vms, func(a, b VMInfo) int {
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
}

func (c *Client) listAllInstances(ctx context.Context) ([]VMInfo, error) {
	endpoint, err := c.computeURLWithQuery(url.Values{"fields": {fieldsAggregatedInstances}}, "projects", c.Project, "aggregated", "instances")
	if err != nil {
		return nil, err
	}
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
			out = append(out, vmInfoFromInstance(it, zone))
		}
	}
	sortVMInfos(out)
	return out, nil
}

func (c *Client) listInstances(ctx context.Context) ([]VMInfo, error) {
	endpoint, err := c.computeURLWithQuery(url.Values{"fields": {fieldsZoneInstances}}, "projects", c.Project, "zones", c.Zone, "instances")
	if err != nil {
		return nil, err
	}
	var resp struct {
		Items []gceInstanceResp `json:"items"`
	}
	if _, err := c.doJSON(ctx, http.MethodGet, endpoint, nil, &resp); err != nil {
		return nil, err
	}
	out := make([]VMInfo, 0, len(resp.Items))
	for _, it := range resp.Items {
		out = append(out, vmInfoFromInstance(it, c.Zone))
	}
	sortVMInfos(out)
	return out, nil
}

func diskInfoFromResp(d gceDiskResp, zone string) DiskInfo {
	return DiskInfo{
		Name:   d.Name,
		Zone:   zone,
		SizeGB: d.SizeGb,
		Type:   shortName(d.Type),
		Status: d.Status,
		InUse:  len(d.Users) > 0,
	}
}

func sortDiskInfos(disks []DiskInfo) {
	slices.SortFunc(disks, func(a, b DiskInfo) int {
		return cmp.Compare(a.Name, b.Name)
	})
}

func (c *Client) listAllDisks(ctx context.Context) ([]DiskInfo, error) {
	endpoint, err := c.computeURLWithQuery(url.Values{"fields": {fieldsAggregatedDisks}}, "projects", c.Project, "aggregated", "disks")
	if err != nil {
		return nil, err
	}
	var resp struct {
		Items map[string]struct {
			Disks []gceDiskResp `json:"disks"`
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
			out = append(out, diskInfoFromResp(d, zone))
		}
	}
	sortDiskInfos(out)
	return out, nil
}

func (c *Client) listDisks(ctx context.Context) ([]DiskInfo, error) {
	endpoint, err := c.computeURLWithQuery(url.Values{"fields": {fieldsZoneDisks}}, "projects", c.Project, "zones", c.Zone, "disks")
	if err != nil {
		return nil, err
	}
	var resp struct {
		Items []gceDiskResp `json:"items"`
	}
	if _, err := c.doJSON(ctx, http.MethodGet, endpoint, nil, &resp); err != nil {
		return nil, err
	}
	out := make([]DiskInfo, 0, len(resp.Items))
	for _, d := range resp.Items {
		out = append(out, diskInfoFromResp(d, c.Zone))
	}
	sortDiskInfos(out)
	return out, nil
}

func (c *Client) listFirewalls(ctx context.Context) []FirewallInfo {
	endpoint, err := c.computeURLWithQuery(url.Values{"fields": {fieldsFirewallsList}}, "projects", c.Project, "global", "firewalls")
	if err != nil {
		return nil
	}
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
