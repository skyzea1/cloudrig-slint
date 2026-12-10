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
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/skyzea1/cloudrig-slint/internal/config"
	"github.com/skyzea1/cloudrig-slint/internal/fx"
)

const maxDiscoveryResponseBytes = 16 << 20 // 16 MiB (Cloud Billing SKU catalog can be large)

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

// Discover fetches live GCP projects, zones, zone-available GPUs & machine types,
// live USD->MYR exchange rate, VMs, disks, and snapshots using configured credentials.
func Discover(ctx context.Context, env *config.Env) *DiscoveryResult {
	httpClient := &http.Client{Timeout: 20 * time.Second}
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
	if activeZone != "" {
		zoneSet[activeZone] = true
	}

	if activeProj != "" {
		c := &Client{Project: activeProj, Zone: activeZone, CredFile: credFile, HTTP: httpClient}
		c.setToken(tok, tokExp)

		zList := c.listZones(ctx)
		for _, z := range zList {
			zoneSet[z] = true
		}
		if activeZone == "" && len(zList) > 0 {
			activeZone = zList[0]
			c.Zone = activeZone
		}

		region := RegionFromZone(activeZone)

		var (
			accels       map[string]accelInfo
			machines     []machineInfo
			spotSkus     map[string]float64
			ondemandSkus map[string]float64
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

		// Run all independent zone/project queries concurrently using the cached token.
		wg.Add(8)
		go func() {
			defer wg.Done()
			if c.Zone != "" {
				accels = c.listAcceleratorTypes(ctx)
			}
		}()
		go func() {
			defer wg.Done()
			if c.Zone != "" {
				machines = c.listMachineTypes(ctx)
			}
		}()
		go func() {
			defer wg.Done()
			if region != "" {
				spotSkus, ondemandSkus = fetchRegionBillingRates(ctx, httpClient, tok, region)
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

		if len(accels) > 0 || len(machines) > 0 {
			res.LivePricing = len(spotSkus) > 0
			res.Presets = buildLiveZonePresets(accels, machines, spotSkus, ondemandSkus)
		}
		if len(res.Presets) == 0 {
			res.Warnings = append(res.Warnings, fmt.Sprintf("no live GPU presets discovered in zone %s", activeZone))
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

func (c *Client) listAcceleratorTypes(ctx context.Context) map[string]accelInfo {
	url := fmt.Sprintf("%s/projects/%s/zones/%s/acceleratorTypes", computeBaseURL, c.Project, c.Zone)
	var resp struct {
		Items []struct {
			Name                    string `json:"name"`
			Description             string `json:"description"`
			MaximumCardsPerInstance int    `json:"maximumCardsPerInstance"`
		} `json:"items"`
	}
	if _, err := c.doJSON(ctx, http.MethodGet, url, nil, &resp); err != nil {
		return nil
	}
	out := make(map[string]accelInfo, len(resp.Items))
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
	return out
}

func (c *Client) listMachineTypes(ctx context.Context) []machineInfo {
	url := fmt.Sprintf("%s/projects/%s/zones/%s/machineTypes?maxResults=500", computeBaseURL, c.Project, c.Zone)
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
	}
	if _, err := c.doJSON(ctx, http.MethodGet, url, nil, &resp); err != nil {
		return nil
	}
	out := make([]machineInfo, 0, len(resp.Items))
	for _, it := range resp.Items {
		out = append(out, machineInfo{
			Name:         it.Name,
			GuestCpus:    it.GuestCpus,
			MemoryMb:     it.MemoryMb,
			Accelerators: it.Accelerators,
		})
	}
	return out
}

// fetchRegionBillingRates queries Google Cloud Billing Catalog API for live regional Spot and On-Demand GPU & compute rates.
func fetchRegionBillingRates(ctx context.Context, hc *http.Client, tok, region string) (spot map[string]float64, ondemand map[string]float64) {
	bctx, cancel := context.WithTimeout(ctx, 6*time.Second)
	defer cancel()
	url := "https://cloudbilling.googleapis.com/v1/services/6F81-5844-456A/skus?currencyCode=USD&pageSize=1000"
	req, err := http.NewRequestWithContext(bctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, nil
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	resp, err := hc.Do(req)
	if err != nil {
		return nil, nil
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, nil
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
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxDiscoveryResponseBytes)).Decode(&body); err != nil {
		return nil, nil
	}

	spot = map[string]float64{}
	ondemand = map[string]float64{}
	for _, s := range body.Skus {
		isSpot := strings.EqualFold(s.Category.UsageType, "Preemptible")
		isOnDemand := strings.EqualFold(s.Category.UsageType, "OnDemand")
		if !isSpot && !isOnDemand {
			continue
		}
		if !slices.Contains(s.ServiceRegions, region) || len(s.PricingInfo) == 0 || len(s.PricingInfo[0].PricingExpression.TieredRates) == 0 {
			continue
		}
		up := s.PricingInfo[0].PricingExpression.TieredRates[0].UnitPrice
		units, _ := strconv.ParseFloat(up.Units, 64)
		price := units + float64(up.Nanos)/1e9
		if price <= 0 {
			continue
		}
		target := spot
		if isOnDemand {
			target = ondemand
		}
		desc := strings.ToLower(s.Description)
		switch {
		case strings.Contains(desc, "nvidia tesla t4") && !strings.Contains(desc, "workstation"):
			target["nvidia-tesla-t4"] = price
		case strings.Contains(desc, "nvidia l4") && !strings.Contains(desc, "workstation"):
			target["nvidia-l4"] = price
		case strings.Contains(desc, "nvidia tesla p4") && !strings.Contains(desc, "workstation"):
			target["nvidia-tesla-p4"] = price
		case strings.Contains(desc, "nvidia tesla p100") && !strings.Contains(desc, "workstation"):
			target["nvidia-tesla-p100"] = price
		case strings.Contains(desc, "nvidia tesla v100") && !strings.Contains(desc, "workstation"):
			target["nvidia-tesla-v100"] = price
		case strings.Contains(desc, "nvidia tesla a100") && strings.Contains(desc, "80gb"):
			target["nvidia-a100-80gb"] = price
		case strings.Contains(desc, "nvidia tesla a100"):
			target["nvidia-tesla-a100"] = price
		case strings.Contains(desc, "nvidia h100") && strings.Contains(desc, "80gb"):
			target["nvidia-h100-80gb"] = price
		case strings.Contains(desc, "n1") && strings.Contains(desc, "core"):
			target["n1_cpu"] = price
		case strings.Contains(desc, "n1") && strings.Contains(desc, "ram"):
			target["n1_ram"] = price
		case strings.Contains(desc, "g2") && strings.Contains(desc, "core"):
			target["g2_cpu"] = price
		case strings.Contains(desc, "g2") && strings.Contains(desc, "ram"):
			target["g2_ram"] = price
		}
	}
	return spot, ondemand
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
	var out []MachinePreset

	n1Shapes := map[string]machineInfo{}
	for _, m := range machines {
		if strings.HasPrefix(m.Name, "n1-standard-") || strings.HasPrefix(m.Name, "n1-highmem-") {
			n1Shapes[m.Name] = m
		}
		// 1) Built-in GPU machines discovered directly from live zone machineTypes (g2-*, a2-*, a3-*)
		if BuiltInGPUMachine(m.Name) && len(m.Accelerators) > 0 {
			gpu := strings.ToLower(shortName(m.Accelerators[0].GuestAcceleratorType))
			gpuCount := m.Accelerators[0].GuestAcceleratorCount
			if gpu == "" || gpuCount < 1 || gpuCount > 8 {
				continue
			}
			ramGB := int(math.Round(float64(m.MemoryMb) / 1024.0))
			gpuName := formatAccelName(gpu, accels)

			gpuSpot, hasSpot := spotSkus[gpu]
			live := hasSpot
			spot := 0.0
			if hasSpot {
				cpuRate := spotSkus["g2_cpu"]
				ramRate := spotSkus["g2_ram"]
				cpuRamSpot := float64(m.GuestCpus)*cpuRate + float64(ramGB)*ramRate
				spot = round2(float64(gpuCount)*gpuSpot + cpuRamSpot)
			}

			ondemand := 0.0
			if gpuOD, ok := ondemandSkus[gpu]; ok {
				cpuOD := ondemandSkus["g2_cpu"]
				ramOD := ondemandSkus["g2_ram"]
				ondemand = round2(float64(gpuCount)*gpuOD + float64(m.GuestCpus)*cpuOD + float64(ramGB)*ramOD)
			}

			key := m.Name + "|" + gpu
			if seen[key] {
				continue
			}
			seen[key] = true
			out = append(out, MachinePreset{
				MachineType:     m.Name,
				GPUType:         gpu,
				GPULabel:        fmt.Sprintf("%s (%d vCPU / %d GB) [In zone]", gpuName, m.GuestCpus, ramGB),
				BuiltInGPU:      true,
				GPUCount:        gpuCount,
				MaxGPUCount:     gpuCount,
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
	}

	// 2) Attachable N1 GPUs discovered directly from live zone acceleratorTypes
	preferredN1 := []string{"n1-standard-4", "n1-standard-8", "n1-standard-16", "n1-highmem-8"}
	for gpuNameKey, accelMeta := range accels {
		// Skip built-in-only accelerators that cannot attach to N1
		if gpuNameKey == "nvidia-l4" || strings.Contains(gpuNameKey, "a100") || strings.Contains(gpuNameKey, "h100") || strings.Contains(gpuNameKey, "b200") || strings.Contains(gpuNameKey, "tpu") {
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
		return cmp.Compare(a.MachineType, b.MachineType)
	})
	return out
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
	url := fmt.Sprintf("%s/projects/%s/zones", computeBaseURL, c.Project)
	var resp struct {
		Items []struct {
			Name   string `json:"name"`
			Status string `json:"status"`
		} `json:"items"`
	}
	if _, err := c.doJSON(ctx, http.MethodGet, url, nil, &resp); err != nil {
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
	url := fmt.Sprintf("%s/projects/%s/aggregated/instances", computeBaseURL, c.Project)
	var resp struct {
		Items map[string]struct {
			Instances []gceInstanceResp `json:"instances"`
		} `json:"items"`
	}
	if _, err := c.doJSON(ctx, http.MethodGet, url, nil, &resp); err != nil {
		return c.listInstances(ctx)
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
			} else if UsesBuiltInGPU(mt) {
				gpu = "nvidia-l4"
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
	url := fmt.Sprintf("%s/projects/%s/zones/%s/instances", computeBaseURL, c.Project, c.Zone)
	var resp struct {
		Items []gceInstanceResp `json:"items"`
	}
	if _, err := c.doJSON(ctx, http.MethodGet, url, nil, &resp); err != nil {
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
	url := fmt.Sprintf("%s/projects/%s/aggregated/disks", computeBaseURL, c.Project)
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
	if _, err := c.doJSON(ctx, http.MethodGet, url, nil, &resp); err != nil {
		return c.listDisks(ctx)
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
	url := fmt.Sprintf("%s/projects/%s/zones/%s/disks", computeBaseURL, c.Project, c.Zone)
	var resp struct {
		Items []struct {
			Name   string   `json:"name"`
			SizeGb string   `json:"sizeGb"`
			Type   string   `json:"type"`
			Status string   `json:"status"`
			Users  []string `json:"users"`
		} `json:"items"`
	}
	if _, err := c.doJSON(ctx, http.MethodGet, url, nil, &resp); err != nil {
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
	url := fmt.Sprintf("%s/projects/%s/global/firewalls", computeBaseURL, c.Project)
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
	if _, err := c.doJSON(ctx, http.MethodGet, url, nil, &resp); err != nil {
		return nil
	}
	var out []FirewallInfo
	for _, fw := range resp.Items {
		// Show non-default or CloudRig-related firewall rules so inventory stays focused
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
