package gcp

import "strings"

// MachinePreset describes a GCP gaming GPU configuration (softcoded from live APIs or fallback).
type MachinePreset struct {
	MachineType     string  `json:"machine_type"`
	GPUType         string  `json:"gpu_type"`
	GPULabel        string  `json:"gpu_label"`
	BuiltInGPU      bool    `json:"built_in_gpu"`
	VCPU            int     `json:"vcpu"`
	RAMGB           int     `json:"ram_gb"`
	EstSpotHour     float64 `json:"est_spot_usd_per_hour"`
	EstOnDemandHour float64 `json:"est_ondemand_usd_per_hour,omitempty"`
	LivePrice       bool    `json:"live_price,omitempty"`
	InZone          bool    `json:"in_zone,omitempty"`
	Description     string  `json:"description"`
}

// GamingPresets provides offline fallback GCP Spot GPU VM shapes before live API sync.
var GamingPresets = []MachinePreset{
	{
		MachineType:     "n1-standard-4",
		GPUType:         "nvidia-tesla-t4",
		GPULabel:        "NVIDIA T4 (16 GB VRAM, 4 vCPU / 15 GB)",
		BuiltInGPU:      false,
		VCPU:            4,
		RAMGB:           15,
		EstSpotHour:     0.16,
		EstOnDemandHour: 0.54,
		InZone:          true,
		Description:     "Best budget 1080p60 cloud gaming GPU on GCP Spot",
	},
	{
		MachineType:     "n1-standard-8",
		GPUType:         "nvidia-tesla-t4",
		GPULabel:        "NVIDIA T4 (16 GB VRAM, 8 vCPU / 30 GB)",
		BuiltInGPU:      false,
		VCPU:            8,
		RAMGB:           30,
		EstSpotHour:     0.21,
		EstOnDemandHour: 0.73,
		InZone:          true,
		Description:     "Extra CPU headroom for CPU-heavy games with T4 GPU",
	},
	{
		MachineType:     "n1-standard-16",
		GPUType:         "nvidia-tesla-t4",
		GPULabel:        "NVIDIA T4 (16 GB VRAM, 16 vCPU / 60 GB)",
		BuiltInGPU:      false,
		VCPU:            16,
		RAMGB:           60,
		EstSpotHour:     0.31,
		EstOnDemandHour: 1.11,
		InZone:          true,
		Description:     "Heavy multitasking & CPU-bound AAA titles with T4 GPU",
	},
	{
		MachineType:     "g2-standard-4",
		GPUType:         "nvidia-l4",
		GPULabel:        "NVIDIA L4 (24 GB VRAM, 4 vCPU / 16 GB)",
		BuiltInGPU:      true,
		VCPU:            4,
		RAMGB:           16,
		EstSpotHour:     0.34,
		EstOnDemandHour: 0.85,
		InZone:          true,
		Description:     "Ada Lovelace GPU (AV1 encode, great for 1440p)",
	},
	{
		MachineType:     "g2-standard-8",
		GPUType:         "nvidia-l4",
		GPULabel:        "NVIDIA L4 (24 GB VRAM, 8 vCPU / 32 GB)",
		BuiltInGPU:      true,
		VCPU:            8,
		RAMGB:           32,
		EstSpotHour:     0.42,
		EstOnDemandHour: 1.05,
		InZone:          true,
		Description:     "High-performance 1440p/120fps streaming with L4 GPU",
	},
	{
		MachineType:     "g2-standard-12",
		GPUType:         "nvidia-l4",
		GPULabel:        "NVIDIA L4 (24 GB VRAM, 12 vCPU / 48 GB)",
		BuiltInGPU:      true,
		VCPU:            12,
		RAMGB:           48,
		EstSpotHour:     0.50,
		EstOnDemandHour: 1.25,
		InZone:          true,
		Description:     "Ultra 1440p/4K gaming with extra CPU cores & L4 GPU",
	},
	{
		MachineType:     "g2-standard-16",
		GPUType:         "nvidia-l4",
		GPULabel:        "NVIDIA L4 (24 GB VRAM, 16 vCPU / 64 GB)",
		BuiltInGPU:      true,
		VCPU:            16,
		RAMGB:           64,
		EstSpotHour:     0.58,
		EstOnDemandHour: 1.45,
		InZone:          true,
		Description:     "Max single-L4 workstation & 4K cloud gaming",
	},
	{
		MachineType:     "n1-highmem-8",
		GPUType:         "nvidia-tesla-v100",
		GPULabel:        "NVIDIA V100 (16 GB VRAM, 8 vCPU / 52 GB)",
		BuiltInGPU:      false,
		VCPU:            8,
		RAMGB:           52,
		EstSpotHour:     0.85,
		EstOnDemandHour: 2.95,
		InZone:          false,
		Description:     "High-bandwidth HBM2 GPU (select zones)",
	},
	{
		MachineType:     "a2-highgpu-1g",
		GPUType:         "nvidia-tesla-a100",
		GPULabel:        "NVIDIA A100 (40 GB VRAM, 12 vCPU / 85 GB)",
		BuiltInGPU:      true,
		VCPU:            12,
		RAMGB:           85,
		EstSpotHour:     1.20,
		EstOnDemandHour: 3.67,
		InZone:          false,
		Description:     "Flagship data-center GPU (select zones)",
	},
}

// RegionInfo describes a GCP region and default GPU zone.
type RegionInfo struct {
	Region      string `json:"region"`
	DefaultZone string `json:"default_zone"`
	Location    string `json:"location"`
	Group       string `json:"group"`
}

// GamingRegions lists major GCP regions with T4/L4 GPU availability.
var GamingRegions = []RegionInfo{
	{Region: "asia-southeast1", DefaultZone: "asia-southeast1-b", Location: "Singapore", Group: "Asia / Pacific"},
	{Region: "asia-east1", DefaultZone: "asia-east1-a", Location: "Taiwan", Group: "Asia / Pacific"},
	{Region: "asia-northeast1", DefaultZone: "asia-northeast1-a", Location: "Tokyo, Japan", Group: "Asia / Pacific"},
	{Region: "asia-northeast3", DefaultZone: "asia-northeast3-b", Location: "Seoul, South Korea", Group: "Asia / Pacific"},
	{Region: "asia-south1", DefaultZone: "asia-south1-a", Location: "Mumbai, India", Group: "Asia / Pacific"},
	{Region: "australia-southeast1", DefaultZone: "australia-southeast1-a", Location: "Sydney, Australia", Group: "Australia"},
	{Region: "us-central1", DefaultZone: "us-central1-a", Location: "Iowa, USA", Group: "Americas"},
	{Region: "us-east1", DefaultZone: "us-east1-b", Location: "South Carolina, USA", Group: "Americas"},
	{Region: "us-east4", DefaultZone: "us-east4-a", Location: "Northern Virginia, USA", Group: "Americas"},
	{Region: "us-west1", DefaultZone: "us-west1-b", Location: "Oregon, USA", Group: "Americas"},
	{Region: "us-west4", DefaultZone: "us-west4-a", Location: "Las Vegas, USA", Group: "Americas"},
	{Region: "europe-west1", DefaultZone: "europe-west1-b", Location: "Belgium", Group: "Europe"},
	{Region: "europe-west4", DefaultZone: "europe-west4-a", Location: "Netherlands", Group: "Europe"},
	{Region: "europe-west2", DefaultZone: "europe-west2-a", Location: "London, UK", Group: "Europe"},
	{Region: "europe-west3", DefaultZone: "europe-west3-b", Location: "Frankfurt, Germany", Group: "Europe"},
}

// BuiltInGPUMachine returns true for GCP machine families that bundle GPUs directly.
func BuiltInGPUMachine(machineType string) bool {
	mt := strings.ToLower(strings.TrimSpace(machineType))
	return strings.HasPrefix(mt, "g2-") || strings.HasPrefix(mt, "a2-") || strings.HasPrefix(mt, "a3-")
}

// UsesBuiltInGPU is kept as a compatibility alias for BuiltInGPUMachine.
func UsesBuiltInGPU(machineType string) bool {
	return BuiltInGPUMachine(machineType)
}

// EstHourlySpot returns the approximate Spot USD/hr rate for a given GCP machine type.
func EstHourlySpot(machineType string) float64 {
	for _, p := range GamingPresets {
		if strings.EqualFold(p.MachineType, machineType) {
			return p.EstSpotHour
		}
	}
	mt := strings.ToLower(machineType)
	if strings.HasPrefix(mt, "g2-") {
		return 0.34
	}
	if strings.HasPrefix(mt, "a2-") {
		return 1.20
	}
	if strings.HasPrefix(mt, "a3-") {
		return 3.50
	}
	return 0.18
}
