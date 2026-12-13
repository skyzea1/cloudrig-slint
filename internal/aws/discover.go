package aws

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/skyzea1/cloudrig-slint/internal/config"
	"github.com/skyzea1/cloudrig-slint/internal/fx"
)

// MachineOption describes an AWS GPU instance type discovered live with Spot and On-Demand pricing.
type MachineOption struct {
	MachineType     string  `json:"machine_type"`
	GPULabel        string  `json:"gpu_label"`
	GPUCount        int     `json:"gpu_count,omitempty"`
	VCPU            int     `json:"vcpu,omitempty"`
	RAMGB           int     `json:"ram_gb,omitempty"`
	EstSpotHour     float64 `json:"est_spot_usd_per_hour"`
	EstOnDemandHour float64 `json:"est_ondemand_usd_per_hour,omitempty"`
	LivePrice       bool    `json:"live_price"`
	InRegion        bool    `json:"in_region,omitempty"`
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
	USDToMYR  float64         `json:"usd_to_myr,omitempty"`
	Warnings  []string        `json:"warnings,omitempty"`
}

// Discover fetches live AWS regions, dynamically offered GPU instance types,
// live Spot prices, EC2 instances, and EBS volumes.
func Discover(ctx context.Context, env *config.Env) *DiscoveryResult {
	region := cmp.Or(strings.TrimSpace(env.Get("AWS_REGION")), "ap-southeast-1")
	res := &DiscoveryResult{
		Provider: "aws",
	}

	// 1. Fetch FX rate and live enabled regions concurrently.
	var (
		fxRate    float64
		rawReg    []byte
		regErr    error
		initWG    sync.WaitGroup
	)
	initWG.Add(2)
	go func() {
		defer initWG.Done()
		fxRate = fx.FetchUSDToMYR(ctx, nil)
	}()
	go func() {
		defer initWG.Done()
		rawReg, regErr = runAWS(ctx, region, "ec2", "describe-regions")
	}()
	initWG.Wait()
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

	// 2-4. Run GPU preset discovery, instance listing, and volume listing concurrently.
	var (
		livePresets []MachineOption
		gpuWarnings []string
		instances   []VMInfo
		disks       []DiskInfo
		wg          sync.WaitGroup
	)
	wg.Add(3)
	go func() {
		defer wg.Done()
		livePresets, gpuWarnings = discoverLiveRegionGPUs(ctx, region)
	}()
	go func() {
		defer wg.Done()
		instances = listInstances(ctx, region)
	}()
	go func() {
		defer wg.Done()
		disks = listVolumes(ctx, region)
	}()
	wg.Wait()

	if len(gpuWarnings) > 0 {
		res.Warnings = append(res.Warnings, gpuWarnings...)
	}
	if len(livePresets) > 0 {
		res.Presets = livePresets
	} else {
		res.Warnings = append(res.Warnings, fmt.Sprintf("no live GPU instance types discovered in AWS region %s", region))
	}
	res.Instances = instances
	res.Disks = disks

	return res
}

func listInstances(ctx context.Context, region string) []VMInfo {
	raw, err := runAWS(ctx, region, "ec2", "describe-instances",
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
	raw, err := runAWS(ctx, region, "ec2", "describe-volumes")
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

func discoverLiveRegionGPUs(ctx context.Context, region string) ([]MachineOption, []string) {
	// 2a. Query offered GPU instance types in this region
	rawOff, err := runAWS(ctx, region, "ec2", "describe-instance-type-offerings",
		"--location-type", "region",
		"--filters", "Name=instance-type,Values=g4dn.*,g5.*,g6.*,g6e.*")
	if err != nil {
		return nil, nil
	}
	var offResp struct {
		InstanceTypeOfferings []struct {
			InstanceType string `json:"InstanceType"`
		} `json:"InstanceTypeOfferings"`
	}
	if json.Unmarshal(rawOff, &offResp) != nil || len(offResp.InstanceTypeOfferings) == 0 {
		return nil, nil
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
		return nil, nil
	}
	slices.Sort(offered)
	if len(offered) > 25 {
		offered = offered[:25]
	}

	// 2b. Query live hardware specs (vCPU, RAM, GPU model, VRAM) via describe-instance-types
	args := append([]string{"ec2", "describe-instance-types", "--instance-types"}, offered...)
	rawTypes, err := runAWS(ctx, region, args...)
	if err != nil {
		return nil, nil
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
		return nil, nil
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
		return nil, nil
	}

	// 2c. Fetch live Spot and regional On-Demand prices concurrently.
	instanceTypes := make([]string, len(presets))
	for i, p := range presets {
		instanceTypes[i] = p.MachineType
	}
	var (
		spotPrices     map[string]float64
		onDemandPrices map[string]float64
		onDemandWarn   string
		priceWG        sync.WaitGroup
	)
	priceWG.Add(2)
	go func() {
		defer priceWG.Done()
		spotPrices = fetchSpotPrices(ctx, region, instanceTypes)
	}()
	go func() {
		defer priceWG.Done()
		onDemandPrices, onDemandWarn = fetchOnDemandPrices(ctx, region, instanceTypes)
	}()
	priceWG.Wait()

	for i := range presets {
		mt := presets[i].MachineType
		if p, ok := spotPrices[mt]; ok && p > 0 {
			presets[i].EstSpotHour = p
			presets[i].LivePrice = true
		}
		if p, ok := onDemandPrices[mt]; ok && p > 0 {
			presets[i].EstOnDemandHour = p
			presets[i].LivePrice = true
		}
	}

	var warnings []string
	if onDemandWarn != "" {
		warnings = append(warnings, onDemandWarn)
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
	return presets, warnings
}

func fetchSpotPrices(ctx context.Context, region string, instanceTypes []string) map[string]float64 {
	if len(instanceTypes) == 0 {
		return nil
	}
	args := []string{"ec2", "describe-spot-price-history", "--product-descriptions", "Linux/UNIX", "--instance-types"}
	args = append(args, instanceTypes...)
	args = append(args, "--max-items", "60")
	raw, err := runAWS(ctx, region, args...)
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
	best := map[string]float64{}
	for _, h := range pResp.SpotPriceHistory {
		if p, err := strconv.ParseFloat(h.SpotPrice, 64); err == nil && p > 0 {
			rounded := math.Round(p*100) / 100
			if cur, ok := best[h.InstanceType]; !ok || rounded < cur {
				best[h.InstanceType] = rounded
			}
		}
	}
	return best
}

func fetchOnDemandPrices(ctx context.Context, region string, instanceTypes []string) (map[string]float64, string) {
	if len(instanceTypes) == 0 {
		return nil, ""
	}
	const maxWorkers = 6
	sem := make(chan struct{}, maxWorkers)
	var (
		mu       sync.Mutex
		prices   = make(map[string]float64, len(instanceTypes))
		firstErr error
		wg       sync.WaitGroup
	)
	for _, mt := range instanceTypes {
		wg.Add(1)
		go func(instanceType string) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				return
			}
			p, err := fetchOnDemandPrice(ctx, region, instanceType)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				if firstErr == nil {
					firstErr = err
				}
				return
			}
			if p > 0 {
				prices[instanceType] = p
			}
		}(mt)
	}
	wg.Wait()

	if len(prices) == 0 && firstErr != nil {
		return prices, fmt.Sprintf("AWS On-Demand pricing unavailable (check pricing:GetProducts IAM permission): %v", firstErr)
	}
	return prices, ""
}

func fetchOnDemandPrice(ctx context.Context, region, instanceType string) (float64, error) {
	raw, err := runAWS(ctx, "us-east-1", "pricing", "get-products",
		"--service-code", "AmazonEC2",
		"--filters",
		"Type=TERM_MATCH,Field=regionCode,Value="+region,
		"Type=TERM_MATCH,Field=instanceType,Value="+instanceType,
		"Type=TERM_MATCH,Field=operatingSystem,Value=Linux",
		"Type=TERM_MATCH,Field=tenancy,Value=Shared",
		"Type=TERM_MATCH,Field=preInstalledSw,Value=NA",
		"Type=TERM_MATCH,Field=capacitystatus,Value=Used",
		"--max-results", "5",
	)
	if err != nil {
		return 0, err
	}
	return parsePricingOnDemandUSD(raw)
}

func parsePricingOnDemandUSD(raw []byte) (float64, error) {
	var resp struct {
		PriceList []json.RawMessage `json:"PriceList"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return 0, err
	}
	var best float64
	for _, entry := range resp.PriceList {
		docBytes := entry
		if len(docBytes) > 0 && docBytes[0] == '"' {
			var s string
			if err := json.Unmarshal(docBytes, &s); err != nil {
				continue
			}
			docBytes = []byte(s)
		}
		var doc struct {
			Terms struct {
				OnDemand map[string]struct {
					PriceDimensions map[string]struct {
						Unit         string            `json:"unit"`
						PricePerUnit map[string]string `json:"pricePerUnit"`
					} `json:"priceDimensions"`
				} `json:"OnDemand"`
			} `json:"terms"`
		}
		if err := json.Unmarshal(docBytes, &doc); err != nil {
			continue
		}
		for _, offer := range doc.Terms.OnDemand {
			for _, dim := range offer.PriceDimensions {
				if dim.Unit != "" && !strings.EqualFold(dim.Unit, "Hrs") {
					continue
				}
				usdStr := strings.TrimSpace(dim.PricePerUnit["USD"])
				if p, err := strconv.ParseFloat(usdStr, 64); err == nil && p > 0 {
					if best == 0 || p < best {
						best = p
					}
				}
			}
		}
	}
	if best == 0 {
		return 0, nil
	}
	return math.Round(best*100) / 100, nil
}
