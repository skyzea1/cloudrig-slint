package gcp

import "testing"

func TestBuiltInGPUAndRegionFromZone(t *testing.T) {
	if !UsesBuiltInGPU("g2-standard-4") {
		t.Fatalf("g2-standard-4 should have built-in L4 GPU")
	}
	if UsesBuiltInGPU("n1-standard-4") {
		t.Fatalf("n1-standard-4 should require attached T4 GPU")
	}
	if got := RegionFromZone("asia-southeast1-b"); got != "asia-southeast1" {
		t.Fatalf("RegionFromZone got %q, want asia-southeast1", got)
	}
	if got := GamesDiskName("cloudrig-box"); got != "cloudrig-box-games" {
		t.Fatalf("GamesDiskName got %q", got)
	}
}
