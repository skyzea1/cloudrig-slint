package gcp

import (
	"fmt"
	"math"
	"strconv"
	"strings"
)

// MachinePreset describes a GCP gaming GPU configuration discovered live from GCP APIs.
type MachinePreset struct {
	MachineType     string   `json:"machine_type"`
	GPUType         string   `json:"gpu_type"`
	GPULabel        string   `json:"gpu_label"`
	BuiltInGPU      bool     `json:"built_in_gpu"`
	GPUCount        float64  `json:"gpu_count,omitempty"`
	GPUCountLabel   string   `json:"gpu_count_label,omitempty"`
	MaxGPUCount     int      `json:"max_gpu_count,omitempty"`
	GPUSpotHour     float64  `json:"gpu_spot_usd_per_hour,omitempty"`
	VCPU            int      `json:"vcpu"`
	RAMGB           int      `json:"ram_gb"`
	EstSpotHour     float64  `json:"est_spot_usd_per_hour"`
	EstOnDemandHour float64  `json:"est_ondemand_usd_per_hour,omitempty"`
	LivePrice       bool     `json:"live_price,omitempty"`
	InZone          bool     `json:"in_zone,omitempty"`
	Zones           []string `json:"zones,omitempty"`
	Description     string   `json:"description"`
}

// RegionInfo describes a GCP region and default GPU zone.
type RegionInfo struct {
	Region      string `json:"region"`
	DefaultZone string `json:"default_zone"`
	Location    string `json:"location"`
	Group       string `json:"group"`
}

// BuiltInGPUMachine returns true for GCP machine families that bundle GPUs directly
// (e.g. g2-standard-* L4, g4-standard-* RTX PRO 6000, a2-* A100, a3-* H100/H200, a4-* B200).
func BuiltInGPUMachine(machineType string) bool {
	mt := strings.ToLower(strings.TrimSpace(machineType))
	return strings.HasPrefix(mt, "g2-") ||
		strings.HasPrefix(mt, "g4-") ||
		strings.HasPrefix(mt, "a2-") ||
		strings.HasPrefix(mt, "a3-") ||
		strings.HasPrefix(mt, "a4-")
}

// UsesBuiltInGPU is kept as a compatibility alias for BuiltInGPUMachine.
func UsesBuiltInGPU(machineType string) bool {
	return BuiltInGPUMachine(machineType)
}

// IsBuiltInOnlyAccelerator returns true for GCP GPUs that only exist on built-in
// accelerator-optimized machine families (G2, G4, A2, A3, A4) and cannot be attached to N1.
func IsBuiltInOnlyAccelerator(gpu string) bool {
	g := strings.ToLower(strings.TrimSpace(gpu))
	return g == "nvidia-l4" ||
		strings.Contains(g, "rtx-pro") ||
		strings.Contains(g, "a100") ||
		strings.Contains(g, "h100") ||
		strings.Contains(g, "h200") ||
		strings.Contains(g, "b200") ||
		strings.Contains(g, "gb200") ||
		strings.Contains(g, "tpu")
}

// MachineFamily extracts the series prefix before the first '-' (e.g. "g2", "g4", "a2", "a3", "n1").
func MachineFamily(machineType string) string {
	mt := strings.ToLower(strings.TrimSpace(machineType))
	if idx := strings.IndexByte(mt, '-'); idx > 0 {
		return mt[:idx]
	}
	return mt
}

// FormatGPUCount formats a numeric GPU count as a clean human label ("1/8", "1/4", "1/2", "1", "2", "4", "8").
func FormatGPUCount(count float64) string {
	switch {
	case math.Abs(count-0.125) < 0.001:
		return "1/8"
	case math.Abs(count-0.25) < 0.001:
		return "1/4"
	case math.Abs(count-0.5) < 0.001:
		return "1/2"
	case count <= 0:
		return "1"
	}
	rounded := math.Round(count)
	if math.Abs(count-rounded) < 0.001 {
		return strconv.Itoa(int(rounded))
	}
	return fmt.Sprintf("%.3g", count)
}

// ParseGPUCount parses fractional or integer GPU count labels ("1/8", "1/4", "1/2", "1", "2", "4", "8").
func ParseGPUCount(raw string) float64 {
	s := strings.TrimSpace(raw)
	switch s {
	case "1/8":
		return 0.125
	case "1/4":
		return 0.25
	case "1/2":
		return 0.5
	}
	if v, err := strconv.ParseFloat(s, 64); err == nil && v > 0 {
		return v
	}
	return 1
}

// InferBuiltInGPUCount returns the true GPU count (including fractional vGPU shares on G4)
// for a built-in GPU machine type, using the live API count as the primary source.
func InferBuiltInGPUCount(machineType string, apiCount int) float64 {
	mt := strings.ToLower(strings.TrimSpace(machineType))
	// GCP G4 fractional vGPU shapes slice one NVIDIA RTX PRO 6000 into 1/8, 1/4, or 1/2 shares.
	switch mt {
	case "g4-standard-6":
		return 0.125
	case "g4-standard-12":
		return 0.25
	case "g4-standard-24":
		return 0.5
	}
	if apiCount > 0 {
		return float64(apiCount)
	}
	return 0
}
