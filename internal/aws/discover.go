package aws

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/skyzea1/cloudrig-win/internal/config"
)

// MachineOption describes an AWS GPU instance type discovered live with Spot pricing.
type MachineOption struct {
	MachineType string  `json:"machine_type"`
	GPULabel    string  `json:"gpu_label"`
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
	USDToMYR  float64         `json:"usd_to_myr,omitempty"`
	Warnings  []string        `json:"warnings,omitempty"`
}

var defaultRegions = []string{
	"ap-southeast-1", "ap-southeast-5", "ap-southeast-3", "ap-south-1",
	"ap-northeast-1", "ap-northeast-2", "ap-southeast-2",
	"us-east-1", "us-east-2", "us-west-2",
	"eu-central-1", "eu-west-1", "eu-west-2",
}

var defaultPresets = []MachineOption{
	{MachineType: "g4dn.xlarge", GPULabel: "NVIDIA T4 (16 GB, 4 vCPU / 16 GB)", VCPU: 4, RAMGB: 16, EstSpotHour: 0.19, InRegion: true},
	{MachineType: "g4dn.2xlarge", GPULabel: "NVIDIA T4 (16 GB, 8 vCPU / 32 GB)", VCPU: 8, RAMGB: 32, EstSpotHour: 0.27, InRegion: true},
	{MachineType: "g5.xlarge", GPULabel: "NVIDIA A10G (24 GB, 4 vCPU / 16 GB)", VCPU: 4, RAMGB: 16, EstSpotHour: 0.42, InRegion: true},
	{MachineType: "g6.xlarge", GPULabel: "NVIDIA L4 (24 GB, 4 vCPU / 16 GB)", VCPU: 4, RAMGB: 16, EstSpotHour: 0.36, InRegion: true},
}

// Discover fetches live AWS regions, dynamically offered GPU instance types,
// live Spot prices, EC2 instances, and EBS volumes.
func Discover(ctx context.Context, env *config.Env) *DiscoveryResult {
	region := strings.TrimSpace(env.Get("AWS_REGION"))
	if region == "" {
		region = "ap-southeast-1"
	}
	res := &DiscoveryResult{
		Provider: "aws",
		Regions:  append([]string(nil), defaultRegions...),
		Presets:  append([]MachineOption(nil), defaultPresets...),
		USDToMYR: fetchUSDToMYR(ctx),
	}

	// 1. Live enabled regions
	if raw, err := runAWS(ctx, region, "ec2", "describe-regions"); err == nil {
		var rResp struct {
			Regions []struct {
				RegionName string `json:"RegionName"`
			} `json:"Regions"`
		}
		if json.Unmarshal(raw, &rResp) == nil && len(rResp.Regions) > 0 {
			regs := make([]string, 0, len(rResp.Regions))
			for _, r := range rResp.Regions {
				if r.RegionName != "" {
					regs = append(regs, r.RegionName)
				}
			}
			sort.Strings(regs)
			res.Regions = regs
		}
	} else {
		res.Warnings = append(res.Warnings, err.Error())
		return res
	}

	// 2. Softcoded live GPU instance discovery in the selected region
	if livePresets := discoverLiveRegionGPUs(ctx, region); len(livePresets) > 0 {
		res.Presets = livePresets
	} else {
		// Fallback: refresh live Spot prices on default presets
		refreshSpotPrices(ctx, region, res.Presets)
	}

	// 3. Existing EC2 instances
	if raw, err := runAWS(ctx, region, "ec2", "describe-instances",
		"--filters", "Name=instance-state-name,Values=pending,running,stopping,stopped"); err == nil {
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
		if json.Unmarshal(raw, &iResp) == nil {
			for _, r := range iResp.Reservations {
				for _, inst := range r.Instances {
					name := inst.InstanceId
					for _, t := range inst.Tags {
						if t.Key == "Name" && t.Value != "" {
							name = t.Value
							break
						}
					}
					res.Instances = append(res.Instances, VMInfo{
						Name:        name,
						InstanceID:  inst.InstanceId,
						Status:      strings.ToUpper(inst.State.Name),
						MachineType: inst.InstanceType,
						ExternalIP:  inst.PublicIpAddress,
					})
				}
			}
		}
	}

	// 4. Existing EBS volumes
	if raw, err := runAWS(ctx, region, "ec2", "describe-volumes"); err == nil {
		var vResp struct {
			Volumes []struct {
				VolumeId   string `json:"VolumeId"`
				Size       int    `json:"Size"`
				VolumeType string `json:"VolumeType"`
				State      string `json:"State"`
			} `json:"Volumes"`
		}
		if json.Unmarshal(raw, &vResp) == nil {
			for _, v := range vResp.Volumes {
				res.Disks = append(res.Disks, DiskInfo{
					Name:   v.VolumeId,
					SizeGB: fmt.Sprintf("%d", v.Size),
					Type:   v.VolumeType,
					Status: v.State,
				})
			}
		}
	}

	return res
}

func discoverLiveRegionGPUs(ctx context.Context, region string) []MachineOption {
	rawOff, err := runAWS(ctx, region, "ec2", "describe-instance-type-offerings",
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
		if strings.HasSuffix(o.InstanceType, ".metal") || strings.Contains(o.InstanceType, "48xlarge") || strings.Contains(o.InstanceType, "24xlarge") {
			continue
		}
		offered = append(offered, o.InstanceType)
	}
	if len(offered) == 0 {
		return nil
	}
	sort.Strings(offered)
	if len(offered) > 25 {
		offered = offered[:25]
	}

	args := append([]string{"ec2", "describe-instance-types", "--instance-types"}, offered...)
	rawTypes, err := runAWS(ctx, region, args...)
	if err != nil {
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
		if g.Count > 1 {
			continue
		}
		vramGB := int(math.Round(float64(g.MemoryInfo.SizeInMiB) / 1024.0))
		ramGB := int(math.Round(float64(it.MemoryInfo.SizeInMiB) / 1024.0))
		lbl := fmt.Sprintf("%s %s (%d GB VRAM, %d vCPU / %d GB)", g.Manufacturer, g.Name, vramGB, it.VCpuInfo.DefaultVCpus, ramGB)
		presets = append(presets, MachineOption{
			MachineType: it.InstanceType,
			GPULabel:    strings.TrimSpace(lbl),
			VCPU:        it.VCpuInfo.DefaultVCpus,
			RAMGB:       ramGB,
			EstSpotHour: 0.30,
			InRegion:    true,
		})
	}
	if len(presets) == 0 {
		return nil
	}

	refreshSpotPrices(ctx, region, presets)

	sort.Slice(presets, func(i, j int) bool {
		if presets[i].LivePrice != presets[j].LivePrice {
			return presets[i].LivePrice
		}
		if presets[i].EstSpotHour != presets[j].EstSpotHour {
			return presets[i].EstSpotHour < presets[j].EstSpotHour
		}
		return presets[i].MachineType < presets[j].MachineType
	})
	return presets
}

func refreshSpotPrices(ctx context.Context, region string, presets []MachineOption) {
	if len(presets) == 0 {
		return
	}
	args := []string{"ec2", "describe-spot-price-history", "--product-descriptions", "Linux/UNIX", "--instance-types"}
	for _, p := range presets {
		args = append(args, p.MachineType)
	}
	args = append(args, "--max-items", "60")
	raw, err := runAWS(ctx, region, args...)
	if err != nil {
		return
	}
	var pResp struct {
		SpotPriceHistory []struct {
			InstanceType string `json:"InstanceType"`
			SpotPrice    string `json:"SpotPrice"`
		} `json:"SpotPriceHistory"`
	}
	if json.Unmarshal(raw, &pResp) != nil {
		return
	}
	best := map[string]float64{}
	for _, h := range pResp.SpotPriceHistory {
		if p, err := strconv.ParseFloat(h.SpotPrice, 64); err == nil && p > 0 {
			if cur, ok := best[h.InstanceType]; !ok || p < cur {
				best[h.InstanceType] = p
			}
		}
	}
	for i := range presets {
		if p, ok := best[presets[i].MachineType]; ok {
			presets[i].EstSpotHour = math.Round(p*100) / 100
			presets[i].LivePrice = true
		}
	}
}

func fetchUSDToMYR(ctx context.Context) float64 {
	fxCtx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	hc := &http.Client{Timeout: 4 * time.Second}
	req, err := http.NewRequestWithContext(fxCtx, http.MethodGet, "https://open.er-api.com/v6/latest/USD", nil)
	if err != nil {
		return 4.45
	}
	resp, err := hc.Do(req)
	if err != nil || resp.StatusCode != http.StatusOK {
		if resp != nil {
			resp.Body.Close()
		}
		return 4.45
	}
	defer resp.Body.Close()
	var body struct {
		Rates map[string]float64 `json:"rates"`
	}
	if json.NewDecoder(resp.Body).Decode(&body) == nil {
		if r := body.Rates["MYR"]; r > 2.0 && r < 10.0 {
			return math.Round(r*100) / 100
		}
	}
	return 4.45
}
