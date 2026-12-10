package gcp

import "strings"

// MachinePreset describes a GCP gaming GPU configuration discovered live from GCP APIs.
type MachinePreset struct {
	MachineType     string  `json:"machine_type"`
	GPUType         string  `json:"gpu_type"`
	GPULabel        string  `json:"gpu_label"`
	BuiltInGPU      bool    `json:"built_in_gpu"`
	GPUCount        int     `json:"gpu_count,omitempty"`
	MaxGPUCount     int     `json:"max_gpu_count,omitempty"`
	GPUSpotHour     float64 `json:"gpu_spot_usd_per_hour,omitempty"`
	VCPU            int     `json:"vcpu"`
	RAMGB           int     `json:"ram_gb"`
	EstSpotHour     float64 `json:"est_spot_usd_per_hour"`
	EstOnDemandHour float64 `json:"est_ondemand_usd_per_hour,omitempty"`
	LivePrice       bool    `json:"live_price,omitempty"`
	InZone          bool    `json:"in_zone,omitempty"`
	Description     string  `json:"description"`
}

// RegionInfo describes a GCP region and default GPU zone.
type RegionInfo struct {
	Region      string `json:"region"`
	DefaultZone string `json:"default_zone"`
	Location    string `json:"location"`
	Group       string `json:"group"`
}

// BuiltInGPUMachine returns true for GCP machine families that bundle GPUs directly
// (e.g., g2-standard-* includes NVIDIA L4, a2-highgpu-* includes A100, a3-* includes H100).
func BuiltInGPUMachine(machineType string) bool {
	mt := strings.ToLower(strings.TrimSpace(machineType))
	return strings.HasPrefix(mt, "g2-") || strings.HasPrefix(mt, "a2-") || strings.HasPrefix(mt, "a3-")
}

// UsesBuiltInGPU is kept as a compatibility alias for BuiltInGPUMachine.
func UsesBuiltInGPU(machineType string) bool {
	return BuiltInGPUMachine(machineType)
}
