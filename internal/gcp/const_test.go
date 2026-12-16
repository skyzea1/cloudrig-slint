package gcp

import (
	"testing"

	"github.com/skyzea1/cloudrig-slint/internal/cloudutil"
)

func TestBuiltInGPUAndRegionFromZone(t *testing.T) {
	if !BuiltInGPUMachine("g2-standard-4") {
		t.Fatalf("g2-standard-4 should have built-in L4 GPU")
	}
	if !BuiltInGPUMachine("g4-standard-6") {
		t.Fatalf("g4-standard-6 should have built-in RTX PRO 6000 vGPU")
	}
	if !BuiltInGPUMachine("a4-highgpu-8g") {
		t.Fatalf("a4-highgpu-8g should have built-in GPU")
	}
	if BuiltInGPUMachine("n1-standard-4") {
		t.Fatalf("n1-standard-4 should require attached GPU")
	}
	if !IsBuiltInOnlyAccelerator("nvidia-rtx-pro-6000") {
		t.Fatalf("nvidia-rtx-pro-6000 must not be treated as N1 attachable")
	}
	if IsBuiltInOnlyAccelerator("nvidia-tesla-t4") {
		t.Fatalf("nvidia-tesla-t4 should be N1 attachable")
	}
	if got := InferBuiltInGPUCount("g4-standard-6", 1); got != 0.125 {
		t.Fatalf("g4-standard-6 GPU count = %v, want 0.125", got)
	}
	if got := FormatGPUCount(0.125); got != "1/8" {
		t.Fatalf("FormatGPUCount(0.125) = %q, want 1/8", got)
	}
	if got := ParseGPUCount("1/4"); got != 0.25 {
		t.Fatalf("ParseGPUCount(1/4) = %v, want 0.25", got)
	}
	if got := MachineFamily("g4-standard-48"); got != "g4" {
		t.Fatalf("MachineFamily(g4-standard-48) = %q, want g4", got)
	}
	if got := RegionFromZone("asia-southeast1-b"); got != "asia-southeast1" {
		t.Fatalf("RegionFromZone got %q, want asia-southeast1", got)
	}
	if got := cloudutil.GamesStorageName("cloudrig-box"); got != "cloudrig-box-games" {
		t.Fatalf("GamesStorageName got %q", got)
	}
}
