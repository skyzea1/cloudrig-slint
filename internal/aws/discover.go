package aws

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/skyzea1/cloudrig-slint/internal/config"
	"github.com/skyzea1/cloudrig-slint/internal/fx"
)

const awsSpotCacheTTL = time.Hour

// MachineOption describes an AWS GPU instance type discovered live with Spot pricing.
type MachineOption struct {
	MachineType string  `json:"machine_type"`
	GPULabel    string  `json:"gpu_label"`
	GPUCount    int     `json:"gpu_count,omitempty"`
	VCPU        int     `json:"vcpu,omitempty"`
	RAMGB       int     `json:"ram_gb,omitempty"`
	EstSpotHour float64 `json:"est_spot_usd_per_hour"`
	LivePrice   bool    `json:"live_price"`
	InRegion    bool    `json:"in_region,omitempty"`
}

// VMInfo summarizes an existing EC2 instance in the selected region.
type VMInfo struct {
	Name        string `json:"name"`
	InstanceID  string `json:"instance_id"`
	Status      string `json:"status"`
	MachineType string `json:"machine_type"`
	ExternalIP  string `json:"external_ip,omitempty"`
}

// DiskInfo summarizes an existing EBS volume.
type DiskInfo struct {
	Name   string `json:"name"`
	SizeGB string `json:"size_gb"`
	Type   string `json:"type"`
	Status string `json:"status"`
}

// DiscoveryResult holds live AWS account metadata for GUI dropdown selectors.
type DiscoveryResult struct {
	Provider  string          `json:"provider"`
	Regions   []string        `json:"regions"`
	Presets   []MachineOption `json:"presets"`
	Instances []VMInfo        `json:"instances"`
	Disks     []DiskInfo      `json:"disks"`
	Schedules []ScheduleInfo  `json:"schedules"`
	USDToMYR  float64         `json:"usd_to_myr,omitempty"`
	Warnings  []string        `json:"warnings,omitempty"`
}

var fetchUSDToMYRFunc = fx.FetchUSDToMYR

// Discover fetches live AWS regions, dynamically offered GPU instance types,
// live Spot prices, EC2 instances, and EBS volumes.
func Discover(ctx context.Context, env *config.Env) *DiscoveryResult {
	region := cmp.Or(strings.TrimSpace(env.Get("AWS_REGION")), "ap-southeast-1")
	res := &DiscoveryResult{
		Provider: "aws",
	}

	// Run FX rate, enabled regions, GPU preset discovery, instance listing,
	// and volume listing concurrently in Stage 1.
	discoverCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	var (
		fxRate      float64
		rawReg      []byte
		regErr      error
		livePresets []MachineOption
		instances   []VMInfo
		disks       []DiskInfo
		schedules   []ScheduleInfo
		wg          sync.WaitGroup
	)
	wg.Add(6)
	go func() {
		defer wg.Done()
		fxRate = fetchUSDToMYRFunc(ctx, nil)
	}()
	go func() {
		defer wg.Done()
		rawReg, regErr = runAWSFunc(discoverCtx, region, "ec2", "describe-regions")
		if regErr != nil {
			cancel()
		}
	}()
	go func() {
		defer wg.Done()
		livePresets = discoverLiveRegionGPUs(discoverCtx, region)
	}()
	go func() {
		defer wg.Done()
		instances = listInstances(discoverCtx, region)
	}()
	go func() {
		defer wg.Done()
		disks = listVolumes(discoverCtx, region)
	}()
	go func() {
		defer wg.Done()
		schedules = ListDailyStopSchedules(discoverCtx, region)
	}()
	wg.Wait()
	res.USDToMYR = fxRate

	if regErr != nil {
		res.Warnings = append(res.Warnings, regErr.Error())
		return res
	}
	var rResp struct {
		Regions []struct {
			RegionName string `json:"RegionName"`
		} `json:"Regions"`
	}
	if json.Unmarshal(rawReg, &rResp) == nil && len(rResp.Regions) > 0 {
		regs := make([]string, 0, len(rResp.Regions))
		for _, r := range rResp.Regions {
			if r.RegionName != "" {
				regs = append(regs, r.RegionName)
			}
		}
		slices.Sort(regs)
		res.Regions = regs
	}

	if len(livePresets) > 0 {
		res.Presets = livePresets
	} else {
		res.Warnings = append(res.Warnings, fmt.Sprintf("no live GPU instance types discovered in AWS region %s", region))
	}
	res.Instances = instances
	res.Disks = disks
	res.Schedules = schedules

	return res
}

func listInstances(ctx context.Context, region string) []VMInfo {
	raw, err := runAWSFunc(ctx, region, "ec2", "describe-instances",
		"--filters", "Name=instance-state-name,Values=pending,running,stopping,stopped")
	if err != nil {
		return nil
	}
	var iResp struct {
		Reservations []struct {
			Instances []struct {
				InstanceId      string `json:"InstanceId"`
				InstanceType    string `json:"InstanceType"`
				PublicIpAddress string `json:"PublicIpAddress"`
				State           struct {
					Name string `json:"Name"`
				} `json:"State"`
				Tags []struct {
					Key   string `json:"Key"`
					Value string `json:"Value"`
				} `json:"Tags"`
			} `json:"Instances"`
		} `json:"Reservations"`
	}
	if json.Unmarshal(raw, &iResp) != nil {
		return nil
	}
	var out []VMInfo
	for _, r := range iResp.Reservations {
		for _, inst := range r.Instances {
			name := inst.InstanceId
			for _, t := range inst.Tags {
				if t.Key == "Name" && t.Value != "" {
					name = t.Value
					break
				}
			}
			out = append(out, VMInfo{
				Name:        name,
				InstanceID:  inst.InstanceId,
				Status:      strings.ToUpper(inst.State.Name),
				MachineType: inst.InstanceType,
				ExternalIP:  inst.PublicIpAddress,
			})
		}
	}
	return out
}

func listVolumes(ctx context.Context, region string) []DiskInfo {
	raw, err := runAWSFunc(ctx, region, "ec2", "describe-volumes")
	if err != nil {
		return nil
	}
	var vResp struct {
		Volumes []struct {
			VolumeId   string `json:"VolumeId"`
			Size       int    `json:"Size"`
			VolumeType string `json:"VolumeType"`
			State      string `json:"State"`
		} `json:"Volumes"`
	}
	if json.Unmarshal(raw, &vResp) != nil {
		return nil
	}
	out := make([]DiskInfo, 0, len(vResp.Volumes))
	for _, v := range vResp.Volumes {
		out = append(out, DiskInfo{
			Name:   v.VolumeId,
			SizeGB: strconv.Itoa(v.Size),
			Type:   v.VolumeType,
			Status: v.State,
		})
	}
	return out
}

func discoverLiveRegionGPUs(ctx context.Context, region string) []MachineOption {
	// Stage 1: Query offered GPU instance types in this region
	rawOff, err := runAWSFunc(ctx, region, "ec2", "describe-instance-type-offerings",
		"--location-type", "region",
		"--filters", "Name=instance-type,Values=g4dn.*,g5.*,g6.*,g6e.*")
	if err != nil {
		return nil
	}
	var offResp struct {
		InstanceTypeOfferings []struct {
			InstanceType string `json:"InstanceType"`
		} `json:"InstanceTypeOfferings"`
	}
	if json.Unmarshal(rawOff, &offResp) != nil || len(offResp.InstanceTypeOfferings) == 0 {
		return nil
	}

	offered := make([]string, 0, len(offResp.InstanceTypeOfferings))
	for _, o := range offResp.InstanceTypeOfferings {
		// Skip bare metal / ultra-massive multi-GPU shapes for gaming picker
		if strings.HasSuffix(o.InstanceType, ".metal") || strings.Contains(o.InstanceType, "48xlarge") || strings.Contains(o.InstanceType, "24xlarge") {
			continue
		}
		offered = append(offered, o.InstanceType)
	}
	if len(offered) == 0 {
		return nil
	}
	slices.Sort(offered)
	if len(offered) > 25 {
		offered = offered[:25]
	}

	// Stage 2: Query live hardware specs and Spot prices in parallel
	stage2Ctx, cancelStage2 := context.WithCancel(ctx)
	defer cancelStage2()

	var (
		rawTypes   []byte
		typesErr   error
		spotPrices map[string]float64
		wg         sync.WaitGroup
	)
	wg.Add(2)
	go func() {
		defer wg.Done()
		args := append([]string{"ec2", "describe-instance-types", "--instance-types"}, offered...)
		rawTypes, typesErr = runAWSFunc(stage2Ctx, region, args...)
		if typesErr != nil {
			cancelStage2()
		}
	}()
	go func() {
		defer wg.Done()
		spotPrices = fetchSpotPrices(stage2Ctx, region, offered)
	}()
	wg.Wait()

	if typesErr != nil {
		return nil
	}
	var tResp struct {
		InstanceTypes []struct {
			InstanceType string `json:"InstanceType"`
			VCpuInfo     struct {
				DefaultVCpus int `json:"DefaultVCpus"`
			} `json:"VCpuInfo"`
			MemoryInfo struct {
				SizeInMiB int `json:"SizeInMiB"`
			} `json:"MemoryInfo"`
			GpuInfo struct {
				Gpus []struct {
					Name         string `json:"Name"`
					Manufacturer string `json:"Manufacturer"`
					Count        int    `json:"Count"`
					MemoryInfo   struct {
						SizeInMiB int `json:"SizeInMiB"`
					} `json:"MemoryInfo"`
				} `json:"Gpus"`
			} `json:"GpuInfo"`
		} `json:"InstanceTypes"`
	}
	if json.Unmarshal(rawTypes, &tResp) != nil {
		return nil
	}

	presets := make([]MachineOption, 0, len(tResp.InstanceTypes))
	for _, it := range tResp.InstanceTypes {
		if len(it.GpuInfo.Gpus) == 0 {
			continue
		}
		g := it.GpuInfo.Gpus[0]
		gpuCnt := g.Count
		if gpuCnt < 1 {
			gpuCnt = 1
		}
		vramGB := int(math.Round(float64(g.MemoryInfo.SizeInMiB) / 1024.0))
		ramGB := int(math.Round(float64(it.MemoryInfo.SizeInMiB) / 1024.0))
		lbl := fmt.Sprintf("%s %s (%d GB VRAM, %d vCPU / %d GB)", g.Manufacturer, g.Name, vramGB, it.VCpuInfo.DefaultVCpus, ramGB)
		presets = append(presets, MachineOption{
			MachineType: it.InstanceType,
			GPULabel:    strings.TrimSpace(lbl),
			GPUCount:    gpuCnt,
			VCPU:        it.VCpuInfo.DefaultVCpus,
			RAMGB:       ramGB,
			EstSpotHour: 0,
			InRegion:    true,
		})
	}
	if len(presets) == 0 {
		return nil
	}

	// Attach 100% live Spot prices
	for i := range presets {
		if p, ok := spotPrices[presets[i].MachineType]; ok {
			presets[i].EstSpotHour = math.Round(p*100) / 100
			presets[i].LivePrice = true
		}
	}

	slices.SortFunc(presets, func(a, b MachineOption) int {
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
	return presets
}

func fetchSpotPrices(ctx context.Context, region string, offered []string) map[string]float64 {
	if len(offered) == 0 {
		return nil
	}
	args := make([]string, 0, 7+len(offered))
	args = append(args, "ec2", "describe-spot-price-history", "--product-descriptions", "Linux/UNIX", "--instance-types")
	args = append(args, offered...)
	args = append(args, "--max-items", "60")
	raw, err := runAWSFunc(ctx, region, args...)
	if err != nil {
		return nil
	}
	var pResp struct {
		SpotPriceHistory []struct {
			InstanceType string `json:"InstanceType"`
			SpotPrice    string `json:"SpotPrice"`
		} `json:"SpotPriceHistory"`
	}
	if json.Unmarshal(raw, &pResp) != nil {
		return nil
	}
	best := make(map[string]float64)
	for _, h := range pResp.SpotPriceHistory {
		if p, err := strconv.ParseFloat(h.SpotPrice, 64); err == nil && p > 0 {
			if cur, ok := best[h.InstanceType]; !ok || p < cur {
				best[h.InstanceType] = p
			}
		}
	}
	if len(best) > 0 {
		saveAWSSpotCache(region, best)
	}
	return best
}

type awsSpotCacheEntry struct {
	UpdatedAt time.Time          `json:"updated_at"`
	Region    string             `json:"region"`
	Spot      map[string]float64 `json:"spot"`
}

func awsSpotCachePath(region string) string {
	safe := strings.Map(func(r rune) rune {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' {
			return r
		}
		return '_'
	}, strings.ToLower(strings.TrimSpace(region)))
	return filepath.Join(os.TempDir(), fmt.Sprintf("cloudrig-aws-spot-%s.json", safe))
}

func loadAWSSpotCache(region string) (map[string]float64, bool) {
	raw, err := os.ReadFile(awsSpotCachePath(region))
	if err != nil {
		return nil, false
	}
	var entry awsSpotCacheEntry
	if err := json.Unmarshal(raw, &entry); err != nil {
		return nil, false
	}
	if entry.Region != region || time.Since(entry.UpdatedAt) > awsSpotCacheTTL || len(entry.Spot) == 0 {
		return nil, false
	}
	return entry.Spot, true
}

func saveAWSSpotCache(region string, spot map[string]float64) {
	if len(spot) == 0 {
		return
	}
	merged := map[string]float64{}
	if existing, ok := loadAWSSpotCache(region); ok {
		for k, v := range existing {
			merged[k] = v
		}
	}
	for k, v := range spot {
		if v > 0 {
			merged[k] = math.Round(v*100) / 100
		}
	}
	entry := awsSpotCacheEntry{
		UpdatedAt: time.Now().UTC(),
		Region:    region,
		Spot:      merged,
	}
	if b, err := json.Marshal(entry); err == nil {
		_ = os.WriteFile(awsSpotCachePath(region), b, 0o600)
	}
}

// estimateInstanceHourlyUSD returns the cached or live hourly USD estimate for an
// AWS EC2 instance type, keeping status checks bounded under 3 seconds and
// degrading gracefully to 0 if pricing APIs are unreachable.
func estimateInstanceHourlyUSD(ctx context.Context, region, instanceType string, spot bool) float64 {
	it := strings.TrimSpace(instanceType)
	if it == "" || strings.TrimSpace(region) == "" {
		return 0
	}
	if spot {
		if cached, ok := loadAWSSpotCache(region); ok {
			if p, found := cached[it]; found && p > 0 {
				return math.Round(p*100) / 100
			}
		}
		pctx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		best := fetchSpotPrices(pctx, region, []string{it})
		if p, ok := best[it]; ok && p > 0 {
			return math.Round(p*100) / 100
		}
		return 0
	}

	// On-Demand: try a bounded query against AWS Pricing API (us-east-1), degrading to 0 on failure.
	pctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	raw, err := runAWSFunc(pctx, "us-east-1", "pricing", "get-products",
		"--service-code", "AmazonEC2",
		"--filters",
		"Type=TERM_MATCH,Field=instanceType,Value="+it,
		"Type=TERM_MATCH,Field=regionCode,Value="+region,
		"Type=TERM_MATCH,Field=operatingSystem,Value=Linux",
		"Type=TERM_MATCH,Field=tenancy,Value=Shared",
		"Type=TERM_MATCH,Field=preInstalledSw,Value=NA",
		"Type=TERM_MATCH,Field=capacitystatus,Value=Used",
		"--max-results", "1",
	)
	if err != nil {
		return 0
	}
	var resp struct {
		PriceList []string `json:"PriceList"`
	}
	if json.Unmarshal(raw, &resp) != nil || len(resp.PriceList) == 0 {
		return 0
	}
	var doc struct {
		Terms struct {
			OnDemand map[string]struct {
				PriceDimensions map[string]struct {
					PricePerUnit map[string]string `json:"pricePerUnit"`
				} `json:"priceDimensions"`
			} `json:"OnDemand"`
		} `json:"terms"`
	}
	if json.Unmarshal([]byte(resp.PriceList[0]), &doc) != nil {
		return 0
	}
	for _, term := range doc.Terms.OnDemand {
		for _, dim := range term.PriceDimensions {
			if rawUSD, ok := dim.PricePerUnit["USD"]; ok {
				if p, err := strconv.ParseFloat(rawUSD, 64); err == nil && p > 0 {
					return math.Round(p*100) / 100
				}
			}
		}
	}
	return 0
}
