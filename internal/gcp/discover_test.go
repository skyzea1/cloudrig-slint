package gcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/skyzea1/cloudrig-slint/internal/config"
)

func TestClassifyBillingSKU(t *testing.T) {
	tests := []struct {
		name     string
		desc     string
		resGroup string
		want     string
	}{
		// GPU SKUs
		{name: "rtx pro 6000 space", desc: "nvidia rtx pro 6000 gpu running in americas", resGroup: "GPU", want: "nvidia-rtx-pro-6000"},
		{name: "rtx pro 6000 dash", desc: "preemptible rtx-pro-6000 running in europe", resGroup: "gpu", want: "nvidia-rtx-pro-6000"},
		{name: "nvidia l4", desc: "nvidia l4 gpu running in asia", resGroup: "GPU", want: "nvidia-l4"},
		{name: "tesla t4 via mixed case resGroup", desc: "tesla t4 running in us-central1", resGroup: "Gpu", want: "nvidia-tesla-t4"},
		{name: "tesla p4", desc: "nvidia tesla p4 gpu running in us", resGroup: "", want: "nvidia-tesla-p4"},
		{name: "tesla p100", desc: "nvidia tesla p100 gpu", resGroup: "GPU", want: "nvidia-tesla-p100"},
		{name: "tesla v100", desc: "nvidia tesla v100 gpu", resGroup: "GPU", want: "nvidia-tesla-v100"},
		{name: "tesla k80", desc: "nvidia tesla k80 gpu", resGroup: "GPU", want: "nvidia-tesla-k80"},
		{name: "a100 80gb", desc: "nvidia a100 80gb gpu running in us", resGroup: "GPU", want: "nvidia-a100-80gb"},
		{name: "a100 40gb", desc: "nvidia tesla a100 gpu running in us", resGroup: "GPU", want: "nvidia-tesla-a100"},
		{name: "h100 mega", desc: "nvidia h100 mega 80gb gpu", resGroup: "GPU", want: "nvidia-h100-mega-80gb"},
		{name: "h100 80gb", desc: "nvidia h100 80gb gpu", resGroup: "GPU", want: "nvidia-h100-80gb"},
		{name: "h200", desc: "nvidia h200 141gb gpu", resGroup: "GPU", want: "nvidia-h200-141gb"},
		{name: "b200", desc: "nvidia b200 gpu", resGroup: "GPU", want: "nvidia-b200"},

		// All six machine families (g4, g2, a4, a3, a2, n1) — CPU (core/vcpu) and RAM, space and dash patterns
		{name: "g4 cpu prefix space", desc: "g4 instance core running in americas", resGroup: "CPU", want: "g4_cpu"},
		{name: "g4 ram dash", desc: "spot preemptible g4-standard ram running in americas", resGroup: "RAM", want: "g4_ram"},
		{name: "g2 cpu space", desc: "spot preemptible g2 instance core running in asia", resGroup: "CPU", want: "g2_cpu"},
		{name: "g2 ram space", desc: "g2 instance ram running in asia", resGroup: "RAM", want: "g2_ram"},
		{name: "a4 cpu vcpu dash", desc: "a4-highgpu vcpu running in us", resGroup: "CPU", want: "a4_cpu"},
		{name: "a4 ram space", desc: "a4 instance ram running in us", resGroup: "RAM", want: "a4_ram"},
		{name: "a3 cpu space", desc: "preemptible a3 instance core running in us", resGroup: "CPU", want: "a3_cpu"},
		{name: "a3 ram dash", desc: "a3-highgpu ram running in us", resGroup: "RAM", want: "a3_ram"},
		{name: "a2 cpu space", desc: "a2 instance core running in us", resGroup: "CPU", want: "a2_cpu"},
		{name: "a2 ram space", desc: "a2 instance ram running in us", resGroup: "RAM", want: "a2_ram"},
		{name: "n1 cpu prefix space", desc: "n1 predefined instance core running in americas", resGroup: "N1Standard", want: "n1_cpu"},
		{name: "n1 ram dash", desc: "preemptible n1-standard ram running in americas", resGroup: "N1Standard", want: "n1_ram"},

		// Precedence: isCore takes precedence over isRam
		{name: "core precedence over ram", desc: "g2 instance core and ram bundle", resGroup: "Compute", want: "g2_cpu"},
		{name: "vcpu precedence over ram", desc: "n1 vcpu ram bundle", resGroup: "Compute", want: "n1_cpu"},

		// Precedence: family order g4 > g2 > a4 > a3 > a2 > n1
		{name: "family order g4 before g2", desc: "g2 and g4 instance core", resGroup: "CPU", want: "g4_cpu"},
		{name: "family order g2 before a4", desc: "a4 and g2 instance ram", resGroup: "RAM", want: "g2_ram"},
		{name: "family order a4 before a3", desc: "a3 and a4 instance core", resGroup: "CPU", want: "a4_cpu"},
		{name: "family order a3 before a2", desc: "a2 and a3 instance ram", resGroup: "RAM", want: "a3_ram"},
		{name: "family order a2 before n1", desc: "n1 and a2 instance core", resGroup: "CPU", want: "a2_cpu"},

		// Non-matching SKUs
		{name: "unrelated family", desc: "e2 instance core running in americas", resGroup: "CPU", want: ""},
		{name: "no core or ram", desc: "g2 instance storage running in americas", resGroup: "Storage", want: ""},
		{name: "unknown gpu model", desc: "nvidia unknown gpu running in americas", resGroup: "GPU", want: ""},

		// Mixed-case descriptions (inline ASCII folding without heap allocations)
		{name: "mixed case rtx pro 6000 space", desc: "NVIDIA RTX PRO 6000 GPU running in Americas", resGroup: "GPU", want: "nvidia-rtx-pro-6000"},
		{name: "mixed case rtx pro 6000 dash", desc: "Preemptible RTX-Pro-6000 running in Europe", resGroup: "gpu", want: "nvidia-rtx-pro-6000"},
		{name: "mixed case nvidia l4", desc: "Spot Preemptible NVIDIA L4 GPU running in Americas", resGroup: "GPU", want: "nvidia-l4"},
		{name: "mixed case tesla v100 via nvidia marker", desc: "NVIDIA Tesla V100 running in US", resGroup: "", want: "nvidia-tesla-v100"},
		{name: "mixed case a100 80gb", desc: "NVIDIA A100 80GB GPU running in US", resGroup: "GPU", want: "nvidia-a100-80gb"},
		{name: "mixed case h100 mega", desc: "NVIDIA H100 MEGA 80GB GPU", resGroup: "GPU", want: "nvidia-h100-mega-80gb"},
		{name: "mixed case h100 80gb", desc: "NVIDIA H100 80GB GPU", resGroup: "GPU", want: "nvidia-h100-80gb"},
		{name: "mixed case h200", desc: "NVIDIA H200 141GB GPU", resGroup: "GPU", want: "nvidia-h200-141gb"},
		{name: "mixed case b200", desc: "NVIDIA B200 GPU", resGroup: "GPU", want: "nvidia-b200"},
		{name: "mixed case g4 cpu", desc: "G4 Instance Core running in Americas", resGroup: "CPU", want: "g4_cpu"},
		{name: "mixed case n1 ram", desc: "N1 Predefined Instance Ram running in Americas", resGroup: "N1Standard", want: "n1_ram"},

		// Boundary indices & short descriptions
		{name: "empty description", desc: "", resGroup: "GPU", want: ""},
		{name: "short 2-byte description", desc: "g4", resGroup: "GPU", want: ""},
		{name: "short 3-byte gpu only", desc: "GPU", resGroup: "GPU", want: ""},
		{name: "exact 4-byte gpu model a100", desc: "A100", resGroup: "GPU", want: "nvidia-tesla-a100"},
		{name: "exact 4-byte gpu model b200", desc: "B200", resGroup: "gpu", want: "nvidia-b200"},
		{name: "exact 4-byte gpu model h200", desc: "H200", resGroup: "Gpu", want: "nvidia-h200-141gb"},
		{name: "exact 8-byte tesla t4", desc: "Tesla T4", resGroup: "GPU", want: "nvidia-tesla-t4"},
		{name: "exact 9-byte nvidia l4", desc: "NVIDIA L4", resGroup: "", want: "nvidia-l4"},
		{name: "exact 12-byte rtx pro 6000", desc: "RTX PRO 6000", resGroup: "GPU", want: "nvidia-rtx-pro-6000"},
		{name: "exact boundary family at end and ram at start", desc: "RAM G4 ", resGroup: "RAM", want: "g4_ram"},
		{name: "exact boundary core at end", desc: "A2-CORE", resGroup: "CPU", want: "a2_cpu"},
		{name: "exact boundary vcpu at end", desc: "N1-VCPU", resGroup: "CPU", want: "n1_cpu"},

		// GPU false triggers falling through to CPU/RAM classification
		{name: "gpu false trigger a4-highgpu cpu", desc: "A4-HighGPU vCPU running in US", resGroup: "CPU", want: "a4_cpu"},
		{name: "gpu false trigger a4-highgpu ram", desc: "Spot Preemptible A4-HighGPU RAM running in US", resGroup: "RAM", want: "a4_ram"},
		{name: "gpu false trigger a3-highgpu ram", desc: "A3-HighGPU Instance Ram running in Europe", resGroup: "RAM", want: "a3_ram"},
		{name: "gpu false trigger with GPU resGroup falls through to cpu", desc: "G2 Instance Core running in Asia", resGroup: "GPU", want: "g2_cpu"},

		// GPU precedence & overlapping prefix edge cases
		{name: "gpu wins over cpu and ram", desc: "G2 Instance Core RAM with NVIDIA L4 GPU", resGroup: "Compute", want: "nvidia-l4"},
		{name: "overlapping tesla prefix", desc: "NVIDIA Tesla Tesla T4 GPU", resGroup: "GPU", want: "nvidia-tesla-t4"},
		{name: "h100 without qualifier falls through to h200", desc: "NVIDIA H100 and H200 GPU", resGroup: "GPU", want: "nvidia-h200-141gb"},
		{name: "rtx mixed separator does not match", desc: "RTX PRO-6000 GPU", resGroup: "GPU", want: ""},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := classifyBillingSKU(tc.desc, tc.resGroup); got != tc.want {
				t.Fatalf("classifyBillingSKU(%q, %q) = %q, want %q", tc.desc, tc.resGroup, got, tc.want)
			}
		})
	}
}

func TestClassifyBillingSKUZeroAllocs(t *testing.T) {
	inputs := [][2]string{
		{"nvidia l4 gpu running in asia", "GPU"},
		{"Spot Preemptible NVIDIA L4 GPU running in Americas", "GPU"},
		{"spot preemptible g2 instance core running in asia", "CPU"},
		{"A4-HighGPU vCPU running in US", "CPU"},
		{"N1 Predefined Instance Ram running in Americas", "N1Standard"},
		{"e2 instance core running in americas", "CPU"},
		{"storage pd capacity", "Storage"},
	}

	allocs := testing.AllocsPerRun(1000, func() {
		for _, in := range inputs {
			_ = classifyBillingSKU(in[0], in[1])
		}
	})
	if allocs != 0 {
		t.Fatalf("classifyBillingSKU allocated %.2f allocs/run, want 0", allocs)
	}
}

func TestFetchRegionBillingRatesResourceFamilyFiltering(t *testing.T) {
	origDir := billingCacheDir
	billingCacheDir = t.TempDir()
	t.Cleanup(func() { billingCacheDir = origDir })

	region := "us-test-billing-filter"

	payload := map[string]any{
		"skus": []map[string]any{
			// Non-Compute ResourceFamily SKUs must be skipped even if description looks like a GPU/CPU SKU.
			{
				"description":    "NVIDIA L4 GPU attached to Storage",
				"serviceRegions": []string{region},
				"category": map[string]string{
					"resourceFamily": "Storage",
					"resourceGroup":  "GPU",
					"usageType":      "Preemptible",
				},
				"pricingInfo": []map[string]any{
					{"pricingExpression": map[string]any{"tieredRates": []map[string]any{
						{"unitPrice": map[string]any{"units": "0", "nanos": 10000000}},
					}}},
				},
			},
			{
				"description":    "G2 Instance Core Network Egress",
				"serviceRegions": []string{region},
				"category": map[string]string{
					"resourceFamily": "Network",
					"resourceGroup":  "CPU",
					"usageType":      "OnDemand",
				},
				"pricingInfo": []map[string]any{
					{"pricingExpression": map[string]any{"tieredRates": []map[string]any{
						{"unitPrice": map[string]any{"units": "0", "nanos": 5000000}},
					}}},
				},
			},
			{
				"description":    "N1 Instance RAM License",
				"serviceRegions": []string{region},
				"category": map[string]string{
					"resourceFamily": "License",
					"resourceGroup":  "RAM",
					"usageType":      "OnDemand",
				},
				"pricingInfo": []map[string]any{
					{"pricingExpression": map[string]any{"tieredRates": []map[string]any{
						{"unitPrice": map[string]any{"units": "0", "nanos": 1000000}},
					}}},
				},
			},
			// Compute ResourceFamily (mixed case) must be included.
			{
				"description":    "Spot Preemptible NVIDIA L4 GPU running in Americas",
				"serviceRegions": []string{region},
				"category": map[string]string{
					"resourceFamily": "compute",
					"resourceGroup":  "GPU",
					"usageType":      "Preemptible",
				},
				"pricingInfo": []map[string]any{
					{"pricingExpression": map[string]any{"tieredRates": []map[string]any{
						{"unitPrice": map[string]any{"units": "0", "nanos": 0}},
						{"unitPrice": map[string]any{"units": "0", "nanos": 250000000}},
					}}},
				},
			},
			// Standard Compute ResourceFamily OnDemand CPU SKU.
			{
				"description":    "G2 Instance Core running in Americas",
				"serviceRegions": []string{region},
				"category": map[string]string{
					"resourceFamily": "Compute",
					"resourceGroup":  "CPU",
					"usageType":      "OnDemand",
				},
				"pricingInfo": []map[string]any{
					{"pricingExpression": map[string]any{"tieredRates": []map[string]any{
						{"unitPrice": map[string]any{"units": "0", "nanos": 40000000}},
					}}},
				},
			},
			// Empty ResourceFamily must still fall through and classify normally.
			{
				"description":    "N1 Predefined Instance Ram running in Americas",
				"serviceRegions": []string{region},
				"category": map[string]string{
					"resourceFamily": "",
					"resourceGroup":  "N1Standard",
					"usageType":      "OnDemand",
				},
				"pricingInfo": []map[string]any{
					{"pricingExpression": map[string]any{"tieredRates": []map[string]any{
						{"unitPrice": map[string]any{"units": "0", "nanos": 4500000}},
					}}},
				},
			},
			// Excluded modifier (workstation) must be skipped even for Compute,
			// and its tieredRates must not need to be parsed.
			{
				"description":    "NVIDIA L4 Virtual Workstation GPU",
				"serviceRegions": []string{region},
				"category": map[string]string{
					"resourceFamily": "Compute",
					"resourceGroup":  "GPU",
					"usageType":      "Preemptible",
				},
				"pricingInfo": []map[string]any{
					{"pricingExpression": map[string]any{"tieredRates": []map[string]any{
						{"unitPrice": map[string]any{"units": "0", "nanos": 50000000}},
					}}},
				},
			},
			// Excluded modifiers in mixed case with lower prices must still be skipped before price parsing.
			{
				"description":    "G2 Instance Core Sole Tenancy running in Americas",
				"serviceRegions": []string{region},
				"category": map[string]string{
					"resourceFamily": "Compute",
					"resourceGroup":  "CPU",
					"usageType":      "OnDemand",
				},
				"pricingInfo": []map[string]any{
					{"pricingExpression": map[string]any{"tieredRates": []map[string]any{
						{"unitPrice": map[string]any{"units": "not-a-float", "nanos": 1000000}},
					}}},
				},
			},
			{
				"description":    "NVIDIA L4 GPU DWS Calendar Reservation running in Americas",
				"serviceRegions": []string{region},
				"category": map[string]string{
					"resourceFamily": "Compute",
					"resourceGroup":  "GPU",
					"usageType":      "Preemptible",
				},
				"pricingInfo": []map[string]any{
					{"pricingExpression": map[string]any{"tieredRates": []map[string]any{
						{"unitPrice": map[string]any{"units": "0", "nanos": 10000000}},
					}}},
				},
			},
			{
				"description":    "N1 Custom Extended Instance Ram Commitment running in Americas",
				"serviceRegions": []string{region},
				"category": map[string]string{
					"resourceFamily": "Compute",
					"resourceGroup":  "RAM",
					"usageType":      "OnDemand",
				},
				"pricingInfo": []map[string]any{
					{"pricingExpression": map[string]any{"tieredRates": []map[string]any{
						{"unitPrice": map[string]any{"units": "0", "nanos": 100000}},
					}}},
				},
			},
			// Unclassified Compute SKU with malformed units must be skipped before price parsing.
			{
				"description":    "E2 Instance Core running in Americas",
				"serviceRegions": []string{region},
				"category": map[string]string{
					"resourceFamily": "Compute",
					"resourceGroup":  "CPU",
					"usageType":      "OnDemand",
				},
				"pricingInfo": []map[string]any{
					{"pricingExpression": map[string]any{"tieredRates": []map[string]any{
						{"unitPrice": map[string]any{"units": "malformed", "nanos": 1000000}},
					}}},
				},
			},
		},
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}

	hc := &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(strings.NewReader(string(raw))),
				Header:     make(http.Header),
			}, nil
		}),
	}

	spot, ondemand, err := fetchRegionBillingRates(context.Background(), hc, "test-token", "test-project", region)
	if err != nil {
		t.Fatalf("fetchRegionBillingRates returned error: %v", err)
	}

	if got := spot["nvidia-l4"]; got != 0.25 {
		t.Fatalf("spot[nvidia-l4] = %v, want 0.25 (Storage and Workstation SKUs should be skipped)", got)
	}
	if got := ondemand["g2_cpu"]; got != 0.04 {
		t.Fatalf("ondemand[g2_cpu] = %v, want 0.04 (Network SKU should be skipped)", got)
	}
	if got := ondemand["n1_ram"]; got != 0.0045 {
		t.Fatalf("ondemand[n1_ram] = %v, want 0.0045 (empty ResourceFamily should pass, License SKU should be skipped)", got)
	}
}

func BenchmarkClassifyBillingSKU20k(b *testing.B) {
	type skuSample struct {
		desc     string
		resGroup string
	}
	templates := []skuSample{
		{desc: "spot preemptible nvidia l4 gpu running in americas", resGroup: "GPU"},
		{desc: "nvidia tesla t4 gpu running in asia", resGroup: "GPU"},
		{desc: "g4 instance core running in americas", resGroup: "CPU"},
		{desc: "g2 instance ram running in asia", resGroup: "RAM"},
		{desc: "a4-highgpu vcpu running in us", resGroup: "CPU"},
		{desc: "a3 instance core running in us", resGroup: "CPU"},
		{desc: "a2 instance ram running in europe", resGroup: "RAM"},
		{desc: "n1 predefined instance core running in americas", resGroup: "N1Standard"},
		{desc: "e2 instance core running in americas", resGroup: "CPU"},
		{desc: "c3d instance ram running in europe", resGroup: "RAM"},
		{desc: "n2d predefined instance core running in asia", resGroup: "CPU"},
		{desc: "storage pd capacity in us", resGroup: "Storage"},
	}

	skus := make([]skuSample, 20000)
	for i := range skus {
		skus[i] = templates[i%len(templates)]
	}

	b.ReportAllocs()
	b.ResetTimer()
	var sink string
	for i := 0; i < b.N; i++ {
		for _, s := range skus {
			sink = classifyBillingSKU(s.desc, s.resGroup)
		}
	}
	_ = sink
}

func newDiscoverTestClient(zone string, rt roundTripFunc) *Client {
	c := &Client{
		Project: "test-proj",
		Zone:    zone,
		HTTP:    &http.Client{Transport: rt},
	}
	c.setToken("test-token", time.Now().Add(time.Hour))
	return c
}

func TestListInstancesAggregatedAndFallbackParity(t *testing.T) {
	instanceListJSON := `[
		{
			"name": "zeta-stopped",
			"status": "TERMINATED",
			"machineType": "https://compute.googleapis.com/compute/v1/projects/test-proj/zones/asia-southeast1-b/machineTypes/n1-standard-8",
			"networkInterfaces": [{"accessConfigs": [{"natIP": "34.1.1.1"}]}],
			"guestAccelerators": [{"acceleratorType": "https://compute.googleapis.com/compute/v1/projects/test-proj/zones/asia-southeast1-b/acceleratorTypes/nvidia-tesla-t4"}],
			"scheduling": {"preemptible": true}
		},
		{
			"name": "alpha-running",
			"status": "RUNNING",
			"machineType": "https://compute.googleapis.com/compute/v1/projects/test-proj/zones/asia-southeast1-b/machineTypes/g2-standard-4",
			"networkInterfaces": [{"accessConfigs": [{"natIP": "34.2.2.2"}]}],
			"guestAccelerators": [{"acceleratorType": "https://compute.googleapis.com/compute/v1/projects/test-proj/zones/asia-southeast1-b/acceleratorTypes/nvidia-l4"}],
			"scheduling": {"provisioningModel": "SPOT"}
		},
		{
			"name": "beta-stopped",
			"status": "TERMINATED",
			"machineType": "zones/asia-southeast1-b/machineTypes/n1-standard-4",
			"scheduling": {"provisioningModel": "STANDARD"}
		}
	]`

	want := []VMInfo{
		{
			Name:        "alpha-running",
			Zone:        "asia-southeast1-b",
			Status:      "RUNNING",
			MachineType: "g2-standard-4",
			GPUType:     "nvidia-l4",
			ExternalIP:  "34.2.2.2",
			Spot:        true,
		},
		{
			Name:        "beta-stopped",
			Zone:        "asia-southeast1-b",
			Status:      "TERMINATED",
			MachineType: "n1-standard-4",
			GPUType:     "",
			ExternalIP:  "",
			Spot:        false,
		},
		{
			Name:        "zeta-stopped",
			Zone:        "asia-southeast1-b",
			Status:      "TERMINATED",
			MachineType: "n1-standard-8",
			GPUType:     "nvidia-tesla-t4",
			ExternalIP:  "34.1.1.1",
			Spot:        true,
		},
	}

	t.Run("aggregated", func(t *testing.T) {
		c := newDiscoverTestClient("asia-southeast1-b", func(req *http.Request) (*http.Response, error) {
			if req.URL.Path != "/compute/v1/projects/test-proj/aggregated/instances" {
				t.Fatalf("unexpected path: %s", req.URL.Path)
			}
			return jsonResponse(http.StatusOK, fmt.Sprintf(`{"items":{"zones/asia-southeast1-b":{"instances":%s}}}`, instanceListJSON)), nil
		})
		got, err := c.listAllInstances(context.Background())
		if err != nil {
			t.Fatalf("listAllInstances error: %v", err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("listAllInstances mismatch:\ngot:  %+v\nwant: %+v", got, want)
		}
	})

	t.Run("fallback to zonal listInstances", func(t *testing.T) {
		var paths []string
		c := newDiscoverTestClient("asia-southeast1-b", func(req *http.Request) (*http.Response, error) {
			paths = append(paths, req.URL.Path)
			if req.URL.Path == "/compute/v1/projects/test-proj/aggregated/instances" {
				return jsonResponse(http.StatusForbidden, `{"error":{"message":"forbidden"}}`), nil
			}
			if req.URL.Path == "/compute/v1/projects/test-proj/zones/asia-southeast1-b/instances" {
				return jsonResponse(http.StatusOK, fmt.Sprintf(`{"items":%s}`, instanceListJSON)), nil
			}
			t.Fatalf("unexpected path: %s", req.URL.Path)
			return nil, nil
		})
		got, err := c.listAllInstances(context.Background())
		if err != nil {
			t.Fatalf("listAllInstances fallback error: %v", err)
		}
		if len(paths) != 2 {
			t.Fatalf("expected 2 requests (aggregated + fallback), got %v", paths)
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("fallback listInstances mismatch:\ngot:  %+v\nwant: %+v", got, want)
		}
	})
}

func TestListDisksAggregatedAndFallbackParity(t *testing.T) {
	diskListJSON := `[
		{
			"name": "zeta-games",
			"sizeGb": "500",
			"type": "https://compute.googleapis.com/compute/v1/projects/test-proj/zones/us-central1-a/diskTypes/pd-ssd",
			"status": "READY",
			"users": ["https://compute.googleapis.com/compute/v1/projects/test-proj/zones/us-central1-a/instances/rig-1"]
		},
		{
			"name": "alpha-boot",
			"sizeGb": "100",
			"type": "zones/us-central1-a/diskTypes/pd-balanced",
			"status": "READY",
			"users": []
		}
	]`

	want := []DiskInfo{
		{
			Name:   "alpha-boot",
			Zone:   "us-central1-a",
			SizeGB: "100",
			Type:   "pd-balanced",
			Status: "READY",
			InUse:  false,
		},
		{
			Name:       "zeta-games",
			Zone:       "us-central1-a",
			SizeGB:     "500",
			Type:       "pd-ssd",
			Status:     "READY",
			InUse:      true,
			AttachedTo: "rig-1",
		},
	}

	t.Run("aggregated", func(t *testing.T) {
		c := newDiscoverTestClient("us-central1-a", func(req *http.Request) (*http.Response, error) {
			if req.URL.Path != "/compute/v1/projects/test-proj/aggregated/disks" {
				t.Fatalf("unexpected path: %s", req.URL.Path)
			}
			return jsonResponse(http.StatusOK, fmt.Sprintf(`{"items":{"zones/us-central1-a":{"disks":%s}}}`, diskListJSON)), nil
		})
		got, err := c.listAllDisks(context.Background())
		if err != nil {
			t.Fatalf("listAllDisks error: %v", err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("listAllDisks mismatch:\ngot:  %+v\nwant: %+v", got, want)
		}
	})

	t.Run("fallback to zonal listDisks", func(t *testing.T) {
		c := newDiscoverTestClient("us-central1-a", func(req *http.Request) (*http.Response, error) {
			if req.URL.Path == "/compute/v1/projects/test-proj/aggregated/disks" {
				return jsonResponse(http.StatusInternalServerError, `{"error":{"message":"unavailable"}}`), nil
			}
			if req.URL.Path == "/compute/v1/projects/test-proj/zones/us-central1-a/disks" {
				return jsonResponse(http.StatusOK, fmt.Sprintf(`{"items":%s}`, diskListJSON)), nil
			}
			t.Fatalf("unexpected path: %s", req.URL.Path)
			return nil, nil
		})
		got, err := c.listAllDisks(context.Background())
		if err != nil {
			t.Fatalf("listAllDisks fallback error: %v", err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("fallback listDisks mismatch:\ngot:  %+v\nwant: %+v", got, want)
		}
	})
}

func TestListZonalPagesPaginationAndEscaping(t *testing.T) {
	t.Run("empty zone guard", func(t *testing.T) {
		called := false
		c := newDiscoverTestClient("", func(req *http.Request) (*http.Response, error) {
			called = true
			return nil, nil
		})
		if acc := c.listAcceleratorTypesInZone(context.Background(), ""); acc != nil {
			t.Fatalf("expected nil accelerators for empty zone, got %+v", acc)
		}
		if mach := c.listMachineTypesInZone(context.Background(), ""); mach != nil {
			t.Fatalf("expected nil machines for empty zone, got %+v", mach)
		}
		if called {
			t.Fatalf("expected no HTTP calls when zone is empty")
		}
	})

	t.Run("acceleratorTypes multi-page with escaped pageToken", func(t *testing.T) {
		var rawQueries []string
		c := newDiscoverTestClient("us-central1-a", func(req *http.Request) (*http.Response, error) {
			rawQueries = append(rawQueries, req.URL.RawQuery)
			switch len(rawQueries) {
			case 1:
				return jsonResponse(http.StatusOK, `{
					"items": [
						{"name": "nvidia-tesla-t4", "description": "NVIDIA T4", "maximumCardsPerInstance": 4},
						{"name": "nvidia-tesla-t4-vws", "description": "NVIDIA T4 VWS", "maximumCardsPerInstance": 4}
					],
					"nextPageToken": "tok+with/chars=="
				}`), nil
			case 2:
				return jsonResponse(http.StatusOK, `{
					"items": [
						{"name": "nvidia-l4", "description": "NVIDIA L4", "maximumCardsPerInstance": 8}
					]
				}`), nil
			default:
				t.Fatalf("unexpected extra page request: %d", len(rawQueries))
				return nil, nil
			}
		})

		got := c.listAcceleratorTypesInZone(context.Background(), "us-central1-a")
		if len(rawQueries) != 2 {
			t.Fatalf("expected 2 paginated requests, got %d (%v)", len(rawQueries), rawQueries)
		}
		wantFirst := url.Values{
			"fields":     {fieldsAcceleratorTypesList},
			"maxResults": {"500"},
		}.Encode()
		if rawQueries[0] != wantFirst {
			t.Fatalf("unexpected first query: got %q, want %q", rawQueries[0], wantFirst)
		}
		wantSecond := url.Values{
			"fields":     {fieldsAcceleratorTypesList},
			"maxResults": {"500"},
			"pageToken":  {"tok+with/chars=="},
		}.Encode()
		if rawQueries[1] != wantSecond {
			t.Fatalf("expected URL-escaped pageToken, got %q, want %q", rawQueries[1], wantSecond)
		}
		want := map[string]accelInfo{
			"nvidia-tesla-t4": {Name: "nvidia-tesla-t4", Description: "NVIDIA T4", MaxCards: 4},
			"nvidia-l4":       {Name: "nvidia-l4", Description: "NVIDIA L4", MaxCards: 8},
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("listAcceleratorTypesInZone mismatch:\ngot:  %+v\nwant: %+v", got, want)
		}
	})

	t.Run("machineTypes multi-page and 10-page cap", func(t *testing.T) {
		pages := 0
		c := newDiscoverTestClient("us-central1-a", func(req *http.Request) (*http.Response, error) {
			pages++
			return jsonResponse(http.StatusOK, fmt.Sprintf(`{
				"items": [{"name": "n1-standard-%d", "guestCpus": %d, "memoryMb": 15360}],
				"nextPageToken": "page-%d"
			}`, pages, pages, pages+1)), nil
		})

		got := c.listMachineTypesInZone(context.Background(), "us-central1-a")
		if pages != 10 {
			t.Fatalf("expected pagination to cap at 10 pages, got %d", pages)
		}
		if len(got) != 10 {
			t.Fatalf("expected 10 machine types, got %d", len(got))
		}
		if got[0].Name != "n1-standard-1" || got[9].Name != "n1-standard-10" {
			t.Fatalf("unexpected machine type sequence: first=%q last=%q", got[0].Name, got[9].Name)
		}
	})

	t.Run("stops on error and preserves prior pages", func(t *testing.T) {
		pages := 0
		c := newDiscoverTestClient("us-central1-a", func(req *http.Request) (*http.Response, error) {
			pages++
			if pages == 1 {
				return jsonResponse(http.StatusOK, `{
					"items": [{"name": "g2-standard-4", "guestCpus": 4, "memoryMb": 16384}],
					"nextPageToken": "next"
				}`), nil
			}
			return jsonResponse(http.StatusBadGateway, `{"error":{"message":"bad gateway"}}`), nil
		})

		got := c.listMachineTypesInZone(context.Background(), "us-central1-a")
		if pages != 2 || len(got) != 1 || got[0].Name != "g2-standard-4" {
			t.Fatalf("expected 1 item before error stop, got pages=%d items=%+v", pages, got)
		}
	})

	t.Run("respects custom BaseURL override", func(t *testing.T) {
		var gotURL string
		c := newDiscoverTestClient("us-central1-a", func(req *http.Request) (*http.Response, error) {
			gotURL = req.URL.String()
			return jsonResponse(http.StatusOK, `{"items":[{"name":"g2-standard-4","guestCpus":4,"memoryMb":16384}]}`), nil
		})
		c.BaseURL = "http://127.0.0.1:18080"

		got := c.listMachineTypesInZone(context.Background(), "us-central1-a")
		wantURL := "http://127.0.0.1:18080/projects/test-proj/zones/us-central1-a/machineTypes?" + url.Values{
			"fields":     {fieldsMachineTypesList},
			"maxResults": {"500"},
		}.Encode()
		if gotURL != wantURL {
			t.Fatalf("listMachineTypesInZone URL = %q, want %q", gotURL, wantURL)
		}
		if len(got) != 1 || got[0].Name != "g2-standard-4" {
			t.Fatalf("unexpected items: %+v", got)
		}
	})

	t.Run("rejects unsafe zone via computeURLWithQuery", func(t *testing.T) {
		called := false
		c := newDiscoverTestClient("us-central1-a", func(req *http.Request) (*http.Response, error) {
			called = true
			return nil, nil
		})
		if got := c.listMachineTypesInZone(context.Background(), "../evil"); len(got) != 0 {
			t.Fatalf("expected empty result for invalid zone, got %+v", got)
		}
		if called {
			t.Fatalf("expected no HTTP calls for invalid zone")
		}
	})
}

func TestBuildLiveZonePresetsPricingAndAssembly(t *testing.T) {
	accels := map[string]accelInfo{
		"nvidia-l4":       {Name: "nvidia-l4", Description: "NVIDIA L4", MaxCards: 8},
		"nvidia-tesla-t4": {Name: "nvidia-tesla-t4", Description: "NVIDIA T4", MaxCards: 4},
		"nvidia-tesla-v100": {
			Name:        "nvidia-tesla-v100",
			Description: "NVIDIA V100",
			MaxCards:    8,
		},
	}

	machines := []machineInfo{
		{
			Name:      "g2-standard-4",
			GuestCpus: 4,
			MemoryMb:  16384, // 16 GB
			Accelerators: []struct {
				GuestAcceleratorType  string `json:"guestAcceleratorType"`
				GuestAcceleratorCount int    `json:"guestAcceleratorCount"`
			}{
				{GuestAcceleratorType: "zones/us-central1-a/acceleratorTypes/nvidia-l4", GuestAcceleratorCount: 1},
			},
		},
		// Duplicate built-in entry to verify seen deduplication
		{
			Name:      "g2-standard-4",
			GuestCpus: 4,
			MemoryMb:  16384,
			Accelerators: []struct {
				GuestAcceleratorType  string `json:"guestAcceleratorType"`
				GuestAcceleratorCount int    `json:"guestAcceleratorCount"`
			}{
				{GuestAcceleratorType: "nvidia-l4", GuestAcceleratorCount: 1},
			},
		},
		{
			Name:      "n1-standard-4",
			GuestCpus: 4,
			MemoryMb:  15360, // 15 GB
		},
		{
			Name:      "n1-standard-8",
			GuestCpus: 8,
			MemoryMb:  30720, // 30 GB
		},
	}

	spotSkus := map[string]float64{
		"nvidia-l4":       0.20,
		"g2_cpu":          0.01,
		"g2_ram":          0.002,
		"nvidia-tesla-t4": 0.11,
		"n1_cpu":          0.01,
		"n1_ram":          0.001,
		// Deliberately omit nvidia-tesla-v100 from spotSkus to verify LivePrice=false
	}
	ondemandSkus := map[string]float64{
		"nvidia-l4":         0.60,
		"g2_cpu":            0.03,
		"g2_ram":            0.005,
		"nvidia-tesla-t4":   0.35,
		"nvidia-tesla-v100": 2.48,
		"n1_cpu":            0.03,
		"n1_ram":            0.004,
	}

	got := buildLiveZonePresets(accels, machines, spotSkus, ondemandSkus)
	byKey := make(map[string]MachinePreset, len(got))
	for _, p := range got {
		key := p.MachineType + "|" + p.GPUType
		if _, dup := byKey[key]; dup {
			t.Fatalf("duplicate preset emitted for %s", key)
		}
		byKey[key] = p
	}

	// Built-in G2 + L4:
	// RAM = 16 GB
	// Spot = round2(1*0.20 + 4*0.01 + 16*0.002) = round2(0.272) = 0.27
	// OnDemand = round2(1*0.60 + 4*0.03 + 16*0.005) = round2(0.80) = 0.80
	g2, ok := byKey["g2-standard-4|nvidia-l4"]
	if !ok {
		t.Fatalf("missing g2-standard-4|nvidia-l4 preset")
	}
	if !g2.BuiltInGPU || g2.RAMGB != 16 || g2.EstSpotHour != 0.27 || g2.EstOnDemandHour != 0.80 || !g2.LivePrice || g2.GPUCountLabel != "1" || g2.MaxGPUCount != 1 {
		t.Fatalf("unexpected built-in G2 preset: %+v", g2)
	}

	// Attachable N1 + T4 on n1-standard-4:
	// RAM = 15 GB
	// Spot = round2(0.11 + 4*0.01 + 15*0.001) = round2(0.165) = 0.17
	// OnDemand = round2(0.35 + 4*0.03 + 15*0.004) = round2(0.53) = 0.53
	t4, ok := byKey["n1-standard-4|nvidia-tesla-t4"]
	if !ok {
		t.Fatalf("missing n1-standard-4|nvidia-tesla-t4 preset")
	}
	if t4.BuiltInGPU || t4.RAMGB != 15 || t4.EstSpotHour != 0.17 || t4.EstOnDemandHour != 0.53 || !t4.LivePrice || t4.MaxGPUCount != 4 {
		t.Fatalf("unexpected N1 T4 preset: %+v", t4)
	}

	// V100 should skip n1-standard-4 (< 8 vCPU) and include n1-standard-8 with LivePrice=false
	if _, exists := byKey["n1-standard-4|nvidia-tesla-v100"]; exists {
		t.Fatalf("expected V100 to skip n1-standard-4 (< 8 vCPU)")
	}
	v100, ok := byKey["n1-standard-8|nvidia-tesla-v100"]
	if !ok {
		t.Fatalf("missing n1-standard-8|nvidia-tesla-v100 preset")
	}
	// OnDemand = round2(2.48 + 8*0.03 + 30*0.004) = round2(2.84) = 2.84
	if v100.LivePrice || v100.EstSpotHour != 0 || v100.EstOnDemandHour != 2.84 || v100.RAMGB != 30 {
		t.Fatalf("unexpected N1 V100 preset: %+v", v100)
	}
}

func setupBillingTestEnv(t *testing.T, serverURL string) string {
	t.Helper()
	origURL := billingCatalogBaseURL
	origDir := billingCacheDir
	dir := t.TempDir()
	billingCatalogBaseURL = serverURL
	billingCacheDir = dir
	t.Cleanup(func() {
		billingCatalogBaseURL = origURL
		billingCacheDir = origDir
	})
	return dir
}

func assertRate(t *testing.T, rates map[string]float64, key string, want float64) {
	t.Helper()
	got, ok := rates[key]
	if !ok {
		t.Fatalf("missing rate for %q in %v", key, rates)
	}
	if math.Abs(got-want) > 1e-9 {
		t.Fatalf("rate[%q] = %v, want %v", key, got, want)
	}
}

func TestFetchRegionBillingRatesFieldsAndPagination(t *testing.T) {
	var reqCount atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reqCount.Add(1)
		q := r.URL.Query()
		if got := q.Get("currencyCode"); got != "USD" {
			t.Errorf("currencyCode = %q, want USD", got)
		}
		if got := q.Get("pageSize"); got != "5000" {
			t.Errorf("pageSize = %q, want 5000", got)
		}
		if got := q.Get("fields"); got != billingCatalogFields {
			t.Errorf("fields = %q, want %q", got, billingCatalogFields)
		} else if !strings.Contains(got, "category(resourceFamily,resourceGroup,usageType)") {
			t.Errorf("fields = %q, must include category(resourceFamily,resourceGroup,usageType)", got)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer test-token" {
			t.Errorf("Authorization = %q, want Bearer test-token", got)
		}
		if got := r.Header.Get("X-Goog-User-Project"); got != "my-proj" {
			t.Errorf("X-Goog-User-Project = %q, want my-proj", got)
		}

		w.Header().Set("Content-Type", "application/json")
		switch q.Get("pageToken") {
		case "":
			_, _ = w.Write([]byte(`{
				"nextPageToken": "page-2",
				"skus": [
					{
						"description": "Spot Preemptible Nvidia L4 GPU running in Americas",
						"serviceRegions": ["us-central1", "us-east1"],
						"category": {"resourceGroup": "GPU", "usageType": "Preemptible"},
						"pricingInfo": [{"pricingExpression": {"tieredRates": [
							{"unitPrice": {"units": "0", "nanos": 0}},
							{"unitPrice": {"units": "0", "nanos": 250000000}}
						]}}]
					},
					{
						"description": "Spot Preemptible Nvidia L4 GPU running in Americas (higher duplicate)",
						"serviceRegions": ["us-central1"],
						"category": {"resourceGroup": "GPU", "usageType": "Preemptible"},
						"pricingInfo": [{"pricingExpression": {"tieredRates": [
							{"unitPrice": {"units": "0", "nanos": 350000000}}
						]}}]
					},
					{
						"description": "Nvidia L4 Virtual Workstation GPU",
						"serviceRegions": ["us-central1"],
						"category": {"resourceGroup": "GPU", "usageType": "Preemptible"},
						"pricingInfo": [{"pricingExpression": {"tieredRates": [
							{"unitPrice": {"units": "0", "nanos": 100000000}}
						]}}]
					},
					{
						"description": "Commitment v1: G2 Core",
						"serviceRegions": ["us-central1"],
						"category": {"resourceGroup": "CPU", "usageType": "Commit1Yr"},
						"pricingInfo": [{"pricingExpression": {"tieredRates": [
							{"unitPrice": {"units": "0", "nanos": 10000000}}
						]}}]
					}
				]
			}`))
		case "page-2":
			_, _ = w.Write([]byte(`{
				"skus": [
					{
						"description": "Nvidia L4 GPU running in Americas",
						"serviceRegions": ["us-central1"],
						"category": {"resourceGroup": "GPU", "usageType": "OnDemand"},
						"pricingInfo": [{"pricingExpression": {"tieredRates": [
							{"unitPrice": {"units": "0", "nanos": 700000000}}
						]}}]
					},
					{
						"description": "Spot Preemptible G2 Instance Core running in Americas",
						"serviceRegions": ["us-central1", "asia-southeast1"],
						"category": {"resourceGroup": "CPU", "usageType": "Preemptible"},
						"pricingInfo": [{"pricingExpression": {"tieredRates": [
							{"unitPrice": {"units": "0", "nanos": 20000000}}
						]}}]
					}
				]
			}`))
		default:
			t.Errorf("unexpected pageToken %q", q.Get("pageToken"))
			http.Error(w, "bad token", http.StatusBadRequest)
		}
	}))
	defer srv.Close()

	setupBillingTestEnv(t, srv.URL)

	spot, od, err := fetchRegionBillingRates(context.Background(), srv.Client(), "test-token", "my-proj", "us-central1")
	if err != nil {
		t.Fatalf("fetchRegionBillingRates returned error: %v", err)
	}
	if reqCount.Load() != 2 {
		t.Fatalf("expected 2 paginated requests, got %d", reqCount.Load())
	}
	assertRate(t, spot, "nvidia-l4", 0.25)
	assertRate(t, spot, "g2_cpu", 0.02)
	assertRate(t, od, "nvidia-l4", 0.70)
}

func TestFetchRegionBillingRatesGlobalCacheAndRegionSwitch(t *testing.T) {
	var reqCount atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reqCount.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"skus": [
				{
					"description": "Spot Preemptible Nvidia L4 GPU",
					"serviceRegions": ["us-central1", "asia-southeast1"],
					"category": {"resourceGroup": "GPU", "usageType": "Preemptible"},
					"pricingInfo": [{"pricingExpression": {"tieredRates": [
						{"unitPrice": {"units": "0", "nanos": 220000000}}
					]}}]
				},
				{
					"description": "Nvidia Tesla T4 GPU",
					"serviceRegions": ["europe-west4"],
					"category": {"resourceGroup": "GPU", "usageType": "OnDemand"},
					"pricingInfo": [{"pricingExpression": {"tieredRates": [
						{"unitPrice": {"units": "0", "nanos": 350000000}}
					]}}]
				}
			]
		}`))
	}))
	defer srv.Close()

	cacheDir := setupBillingTestEnv(t, srv.URL)

	// Legacy per-region cache file should be ignored.
	legacyPath := filepath.Join(cacheDir, "cloudrig-gcp-billing-us-central1.json")
	if err := os.WriteFile(legacyPath, []byte(`{"updated_at":"2099-01-01T00:00:00Z","region":"us-central1","spot":{"nvidia-l4":9.99}}`), 0o600); err != nil {
		t.Fatalf("write legacy cache: %v", err)
	}

	// 1. Initial fetch for us-central1 populates the global cache for all regions.
	spotUS, odUS, err := fetchRegionBillingRates(context.Background(), srv.Client(), "tok", "proj", "us-central1")
	if err != nil {
		t.Fatalf("first fetch failed: %v", err)
	}
	if reqCount.Load() != 1 {
		t.Fatalf("expected 1 HTTP request, got %d", reqCount.Load())
	}
	assertRate(t, spotUS, "nvidia-l4", 0.22)
	if len(odUS) != 0 {
		t.Fatalf("expected empty ondemand for us-central1, got %v", odUS)
	}

	// 2. Switching to asia-southeast1 uses global cache with 0 additional HTTP calls.
	spotSG, odSG, err := fetchRegionBillingRates(context.Background(), srv.Client(), "tok", "proj", "asia-southeast1")
	if err != nil {
		t.Fatalf("asia-southeast1 fetch failed: %v", err)
	}
	if reqCount.Load() != 1 {
		t.Fatalf("expected 0 additional HTTP requests on region switch, total=%d", reqCount.Load())
	}
	assertRate(t, spotSG, "nvidia-l4", 0.22)
	if len(odSG) != 0 {
		t.Fatalf("expected empty ondemand for asia-southeast1, got %v", odSG)
	}

	// 3. Switching to europe-west4 uses global cache with 0 additional HTTP calls.
	spotEU, odEU, err := fetchRegionBillingRates(context.Background(), srv.Client(), "tok", "proj", "europe-west4")
	if err != nil {
		t.Fatalf("europe-west4 fetch failed: %v", err)
	}
	if reqCount.Load() != 1 {
		t.Fatalf("expected 0 additional HTTP requests for europe-west4, total=%d", reqCount.Load())
	}
	if len(spotEU) != 0 {
		t.Fatalf("expected empty spot for europe-west4, got %v", spotEU)
	}
	assertRate(t, odEU, "nvidia-tesla-t4", 0.35)

	// 4. Switching to a region absent from the valid global cache returns empty maps with 0 HTTP calls.
	spotMissing, odMissing, err := fetchRegionBillingRates(context.Background(), srv.Client(), "tok", "proj", "antarctica-south1")
	if err != nil {
		t.Fatalf("missing-region fetch failed: %v", err)
	}
	if reqCount.Load() != 1 {
		t.Fatalf("expected 0 additional HTTP requests for missing region, total=%d", reqCount.Load())
	}
	if len(spotMissing) != 0 || len(odMissing) != 0 {
		t.Fatalf("expected empty maps for missing region, got spot=%v od=%v", spotMissing, odMissing)
	}
}

func TestFetchRegionBillingRatesCacheTTLExpiry(t *testing.T) {
	var reqCount atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reqCount.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"skus": [
				{
					"description": "Spot Preemptible Nvidia L4 GPU",
					"serviceRegions": ["us-central1"],
					"category": {"resourceGroup": "GPU", "usageType": "Preemptible"},
					"pricingInfo": [{"pricingExpression": {"tieredRates": [
						{"unitPrice": {"units": "0", "nanos": 310000000}}
					]}}]
				}
			]
		}`))
	}))
	defer srv.Close()

	setupBillingTestEnv(t, srv.URL)

	// Seed an expired global cache (> 6h old).
	expired := billingCacheEntry{
		UpdatedAt: time.Now().UTC().Add(-(billingCacheTTL + time.Minute)),
		Regions: map[string]regionBillingRates{
			"us-central1": {
				Spot:     map[string]float64{"nvidia-l4": 0.99},
				OnDemand: map[string]float64{},
			},
		},
	}
	raw, err := json.Marshal(expired)
	if err != nil {
		t.Fatalf("marshal expired cache: %v", err)
	}
	if err := os.WriteFile(billingCachePath(), raw, 0o600); err != nil {
		t.Fatalf("write expired cache: %v", err)
	}

	spot, _, err := fetchRegionBillingRates(context.Background(), srv.Client(), "tok", "proj", "us-central1")
	if err != nil {
		t.Fatalf("fetch after TTL expiry failed: %v", err)
	}
	if reqCount.Load() != 1 {
		t.Fatalf("expected 1 HTTP request after TTL expiry, got %d", reqCount.Load())
	}
	assertRate(t, spot, "nvidia-l4", 0.31)

	// Verify refreshed cache is now served without another HTTP request.
	spot2, _, err := fetchRegionBillingRates(context.Background(), srv.Client(), "tok", "proj", "us-central1")
	if err != nil {
		t.Fatalf("second fetch failed: %v", err)
	}
	if reqCount.Load() != 1 {
		t.Fatalf("expected refreshed cache hit, got %d requests", reqCount.Load())
	}
	assertRate(t, spot2, "nvidia-l4", 0.31)
}

func TestFetchRegionBillingRatesErrorHandling(t *testing.T) {
	t.Run("403 with JSON error message", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"error":{"message":"billing API disabled"}}`))
		}))
		defer srv.Close()
		setupBillingTestEnv(t, srv.URL)

		_, _, err := fetchRegionBillingRates(context.Background(), srv.Client(), "tok", "proj", "us-central1")
		if err == nil || err.Error() != "Cloud Billing API returned 403: billing API disabled" {
			t.Fatalf("unexpected 403 error: %v", err)
		}
	})

	t.Run("403 with empty body fallback", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusForbidden)
		}))
		defer srv.Close()
		setupBillingTestEnv(t, srv.URL)

		_, _, err := fetchRegionBillingRates(context.Background(), srv.Client(), "tok", "proj", "us-central1")
		want := "Cloud Billing API returned 403: enable cloudbilling.googleapis.com on your GCP project for live pricing"
		if err == nil || err.Error() != want {
			t.Fatalf("got err %v, want %q", err, want)
		}
	})

	t.Run("500 HTTP error", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte("internal failure"))
		}))
		defer srv.Close()
		setupBillingTestEnv(t, srv.URL)

		_, _, err := fetchRegionBillingRates(context.Background(), srv.Client(), "tok", "proj", "us-central1")
		want := "Cloud Billing API HTTP 500: internal failure"
		if err == nil || err.Error() != want {
			t.Fatalf("got err %v, want %q", err, want)
		}
	})

	t.Run("partial pagination error returns collected region rates without overwriting cache", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Get("pageToken") == "" {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{
					"nextPageToken": "page-2",
					"skus": [
						{
							"description": "Spot Preemptible Nvidia L4 GPU",
							"serviceRegions": ["us-central1"],
							"category": {"resourceGroup": "GPU", "usageType": "Preemptible"},
							"pricingInfo": [{"pricingExpression": {"tieredRates": [
								{"unitPrice": {"units": "0", "nanos": 240000000}}
							]}}]
						}
					]
				}`))
				return
			}
			// Simulate truncated/invalid JSON on page 2.
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"skus": [`))
		}))
		defer srv.Close()
		setupBillingTestEnv(t, srv.URL)

		// Write a sentinel expired cache to verify it is NOT overwritten when completed == false.
		sentinel := []byte(`{"updated_at":"2020-01-01T00:00:00Z","regions":{"sentinel":{"spot":{"nvidia-l4":1.23},"ondemand":{}}}}`)
		if err := os.WriteFile(billingCachePath(), sentinel, 0o600); err != nil {
			t.Fatalf("write sentinel cache: %v", err)
		}

		spot, _, err := fetchRegionBillingRates(context.Background(), srv.Client(), "tok", "proj", "us-central1")
		if err != nil {
			t.Fatalf("expected partial rates with nil error, got: %v", err)
		}
		assertRate(t, spot, "nvidia-l4", 0.24)

		gotCache, err := os.ReadFile(billingCachePath())
		if err != nil {
			t.Fatalf("read cache file: %v", err)
		}
		if string(gotCache) != string(sentinel) {
			t.Fatalf("global cache was overwritten on incomplete pagination: got %s", string(gotCache))
		}
	})

	t.Run("partial pagination error returns error when requested region has no rates", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Get("pageToken") == "" {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{
					"nextPageToken": "page-2",
					"skus": [
						{
							"description": "Spot Preemptible Nvidia L4 GPU",
							"serviceRegions": ["europe-west4"],
							"category": {"resourceGroup": "GPU", "usageType": "Preemptible"},
							"pricingInfo": [{"pricingExpression": {"tieredRates": [
								{"unitPrice": {"units": "0", "nanos": 240000000}}
							]}}]
						}
					]
				}`))
				return
			}
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write([]byte("upstream down"))
		}))
		defer srv.Close()
		setupBillingTestEnv(t, srv.URL)

		_, _, err := fetchRegionBillingRates(context.Background(), srv.Client(), "tok", "proj", "us-central1")
		if err == nil || !strings.Contains(err.Error(), "Cloud Billing API HTTP 502") {
			t.Fatalf("expected 502 error for region without partial rates, got: %v", err)
		}
		if _, statErr := os.Stat(billingCachePath()); !os.IsNotExist(statErr) {
			t.Fatalf("expected no cache file to be written on error, statErr=%v", statErr)
		}
	})
}

func buildSyntheticCatalogPage(pageIdx, totalPages, skusPerPage int, filtered bool) []byte {
	regions := []string{"us-central1", "us-east1", "asia-southeast1", "europe-west4"}
	type unitPrice struct {
		CurrencyCode string `json:"currencyCode,omitempty"`
		Units        string `json:"units"`
		Nanos        int64  `json:"nanos"`
	}
	type tieredRate struct {
		StartUsageAmount float64   `json:"startUsageAmount,omitempty"`
		UnitPrice        unitPrice `json:"unitPrice"`
	}
	type pricingExpr struct {
		UsageUnit                string       `json:"usageUnit,omitempty"`
		UsageUnitDescription     string       `json:"usageUnitDescription,omitempty"`
		BaseUnit                 string       `json:"baseUnit,omitempty"`
		BaseUnitDescription      string       `json:"baseUnitDescription,omitempty"`
		BaseUnitConversionFactor float64      `json:"baseUnitConversionFactor,omitempty"`
		DisplayQuantity          float64      `json:"displayQuantity,omitempty"`
		TieredRates              []tieredRate `json:"tieredRates"`
	}
	type pricingInfo struct {
		Summary                string      `json:"summary,omitempty"`
		PricingExpression      pricingExpr `json:"pricingExpression"`
		CurrencyConversionRate float64     `json:"currencyConversionRate,omitempty"`
		EffectiveTime          string      `json:"effectiveTime,omitempty"`
	}
	type category struct {
		ServiceDisplayName string `json:"serviceDisplayName,omitempty"`
		ResourceFamily     string `json:"resourceFamily,omitempty"`
		ResourceGroup      string `json:"resourceGroup"`
		UsageType          string `json:"usageType"`
	}
	type sku struct {
		Name                string         `json:"name,omitempty"`
		SkuID               string         `json:"skuId,omitempty"`
		Description         string         `json:"description"`
		Category            category       `json:"category"`
		ServiceRegions      []string       `json:"serviceRegions"`
		PricingInfo         []pricingInfo  `json:"pricingInfo"`
		ServiceProviderName string         `json:"serviceProviderName,omitempty"`
		GeoTaxonomy         map[string]any `json:"geoTaxonomy,omitempty"`
	}
	type page struct {
		Skus          []sku  `json:"skus"`
		NextPageToken string `json:"nextPageToken,omitempty"`
	}

	p := page{Skus: make([]sku, 0, skusPerPage)}
	if pageIdx+1 < totalPages {
		p.NextPageToken = fmt.Sprintf("page-%d", pageIdx+1)
	}
	for i := 0; i < skusPerPage; i++ {
		reg := regions[(pageIdx*skusPerPage+i)%len(regions)]
		s := sku{
			Description:    "Spot Preemptible Nvidia L4 GPU running in region",
			ServiceRegions: []string{reg},
			Category: category{
				ResourceFamily: "Compute",
				ResourceGroup:  "GPU",
				UsageType:      "Preemptible",
			},
			PricingInfo: []pricingInfo{{
				PricingExpression: pricingExpr{
					TieredRates: []tieredRate{{
						UnitPrice: unitPrice{Units: "0", Nanos: 220000000},
					}},
				},
			}},
		}
		if !filtered {
			s.Name = fmt.Sprintf("services/6F81-5844-456A/skus/SKU-%04d-%04d", pageIdx, i)
			s.SkuID = fmt.Sprintf("SKU-%04d-%04d", pageIdx, i)
			s.Category.ServiceDisplayName = "Compute Engine"
			s.ServiceProviderName = "Google"
			s.GeoTaxonomy = map[string]any{"type": "REGIONAL", "regions": []string{reg}}
			s.PricingInfo[0].Summary = "Standard Compute Engine regional GPU pricing metadata summary"
			s.PricingInfo[0].CurrencyConversionRate = 1
			s.PricingInfo[0].EffectiveTime = "2026-01-01T00:00:00Z"
			s.PricingInfo[0].PricingExpression.UsageUnit = "h"
			s.PricingInfo[0].PricingExpression.UsageUnitDescription = "hour"
			s.PricingInfo[0].PricingExpression.BaseUnit = "s"
			s.PricingInfo[0].PricingExpression.BaseUnitDescription = "second"
			s.PricingInfo[0].PricingExpression.BaseUnitConversionFactor = 3600
			s.PricingInfo[0].PricingExpression.DisplayQuantity = 1
			s.PricingInfo[0].PricingExpression.TieredRates[0].UnitPrice.CurrencyCode = "USD"
		}
		p.Skus = append(p.Skus, s)
	}
	b, _ := json.Marshal(p)
	return b
}

func BenchmarkFetchRegionBillingRates(b *testing.B) {
	const (
		totalPages  = 4
		skusPerPage = 200
	)
	regions := []string{"us-central1", "us-east1", "asia-southeast1", "europe-west4"}

	unfilteredPages := make([][]byte, totalPages)
	filteredPages := make([][]byte, totalPages)
	for i := 0; i < totalPages; i++ {
		unfilteredPages[i] = buildSyntheticCatalogPage(i, totalPages, skusPerPage, false)
		filteredPages[i] = buildSyntheticCatalogPage(i, totalPages, skusPerPage, true)
	}

	b.Run("FilteredGlobalCache_4RegionSwitches", func(b *testing.B) {
		var reqCount atomic.Int64
		var payloadBytes atomic.Int64
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			reqCount.Add(1)
			pageIdx := 0
			if tok := r.URL.Query().Get("pageToken"); tok != "" {
				_, _ = fmt.Sscanf(tok, "page-%d", &pageIdx)
			}
			var body []byte
			if r.URL.Query().Get("fields") == billingCatalogFields {
				body = filteredPages[pageIdx]
			} else {
				body = unfilteredPages[pageIdx]
			}
			payloadBytes.Add(int64(len(body)))
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(body)
		}))
		defer srv.Close()

		origURL := billingCatalogBaseURL
		origDir := billingCacheDir
		billingCatalogBaseURL = srv.URL
		defer func() {
			billingCatalogBaseURL = origURL
			billingCacheDir = origDir
		}()

		hc := srv.Client()
		ctx := context.Background()

		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			billingCacheDir = b.TempDir()
			for _, reg := range regions {
				if _, _, err := fetchRegionBillingRates(ctx, hc, "tok", "proj", reg); err != nil {
					b.Fatalf("fetchRegionBillingRates(%s): %v", reg, err)
				}
			}
		}
		b.StopTimer()
		b.ReportMetric(float64(reqCount.Load())/float64(b.N), "req/op")
		b.ReportMetric(float64(payloadBytes.Load())/float64(b.N), "payload_bytes/op")
	})

	b.Run("UnfilteredPerRegionBaseline_4RegionSwitches", func(b *testing.B) {
		var reqCount atomic.Int64
		var payloadBytes atomic.Int64
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			reqCount.Add(1)
			pageIdx := 0
			if tok := r.URL.Query().Get("pageToken"); tok != "" {
				_, _ = fmt.Sscanf(tok, "page-%d", &pageIdx)
			}
			body := unfilteredPages[pageIdx]
			payloadBytes.Add(int64(len(body)))
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(body)
		}))
		defer srv.Close()

		origURL := billingCatalogBaseURL
		origDir := billingCacheDir
		billingCatalogBaseURL = srv.URL
		defer func() {
			billingCatalogBaseURL = origURL
			billingCacheDir = origDir
		}()

		hc := srv.Client()
		ctx := context.Background()

		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			// Simulate old per-region cache misses: every region switch re-downloads all unfiltered pages.
			for _, reg := range regions {
				billingCacheDir = b.TempDir()
				if _, _, err := fetchRegionBillingRates(ctx, hc, "tok", "proj", reg); err != nil {
					b.Fatalf("fetchRegionBillingRates(%s): %v", reg, err)
				}
			}
		}
		b.StopTimer()
		b.ReportMetric(float64(reqCount.Load())/float64(b.N), "req/op")
		b.ReportMetric(float64(payloadBytes.Load())/float64(b.N), "payload_bytes/op")
	})
}

func TestVMInfoFromInstanceGPUCount(t *testing.T) {
	t.Run("multi-gpu single entry", func(t *testing.T) {
		var inst gceInstanceResp
		raw := `{
			"name": "rig-4x-t4",
			"status": "RUNNING",
			"machineType": "zones/us-central1-a/machineTypes/n1-standard-8",
			"guestAccelerators": [
				{"acceleratorType": "zones/us-central1-a/acceleratorTypes/nvidia-tesla-t4", "acceleratorCount": 4}
			],
			"scheduling": {"provisioningModel": "SPOT"}
		}`
		if err := json.Unmarshal([]byte(raw), &inst); err != nil {
			t.Fatalf("unmarshal instance: %v", err)
		}
		vm := vmInfoFromInstance(inst, "us-central1-a")
		if vm.GPUType != "nvidia-tesla-t4" || vm.GPUCount != 4 || !vm.Spot {
			t.Fatalf("unexpected VMInfo: %+v", vm)
		}
		b, err := json.Marshal(vm)
		if err != nil {
			t.Fatalf("marshal VMInfo: %v", err)
		}
		if !strings.Contains(string(b), `"gpu_count":4`) {
			t.Fatalf("expected gpu_count:4 in JSON, got %s", string(b))
		}
	})

	t.Run("sums positive accelerator counts and ignores non-positive entries", func(t *testing.T) {
		var inst gceInstanceResp
		raw := `{
			"name": "rig-mixed",
			"status": "RUNNING",
			"machineType": "zones/us-central1-a/machineTypes/n1-standard-16",
			"guestAccelerators": [
				{"acceleratorType": "zones/us-central1-a/acceleratorTypes/nvidia-tesla-v100", "acceleratorCount": 2},
				{"acceleratorType": "zones/us-central1-a/acceleratorTypes/nvidia-tesla-v100", "acceleratorCount": 0},
				{"acceleratorType": "zones/us-central1-a/acceleratorTypes/nvidia-tesla-v100", "acceleratorCount": -1},
				{"acceleratorType": "zones/us-central1-a/acceleratorTypes/nvidia-tesla-v100", "acceleratorCount": 2}
			]
		}`
		if err := json.Unmarshal([]byte(raw), &inst); err != nil {
			t.Fatalf("unmarshal instance: %v", err)
		}
		vm := vmInfoFromInstance(inst, "us-central1-a")
		if vm.GPUType != "nvidia-tesla-v100" || vm.GPUCount != 4 {
			t.Fatalf("expected nvidia-tesla-v100 x4, got %+v", vm)
		}
	})

	t.Run("no accelerators omits gpu_count in JSON", func(t *testing.T) {
		var inst gceInstanceResp
		raw := `{
			"name": "rig-cpu",
			"status": "TERMINATED",
			"machineType": "zones/us-central1-a/machineTypes/n1-standard-4"
		}`
		if err := json.Unmarshal([]byte(raw), &inst); err != nil {
			t.Fatalf("unmarshal instance: %v", err)
		}
		vm := vmInfoFromInstance(inst, "us-central1-a")
		if vm.GPUType != "" || vm.GPUCount != 0 {
			t.Fatalf("expected no GPU, got %+v", vm)
		}
		b, err := json.Marshal(vm)
		if err != nil {
			t.Fatalf("marshal VMInfo: %v", err)
		}
		if strings.Contains(string(b), "gpu_count") {
			t.Fatalf("expected gpu_count omitted when 0, got %s", string(b))
		}
	})
}

func TestDiscoverInvalidCredentialsReturnsFailedSyncStatus(t *testing.T) {
	badCreds := filepath.Join(t.TempDir(), "bad-sa.json")
	if err := os.WriteFile(badCreds, []byte(`{"type":"service_account","project_id":"demo-proj","private_key":"not-a-pem"}`), 0o600); err != nil {
		t.Fatalf("write bad creds: %v", err)
	}

	env := &config.Env{
		Values: map[string]string{
			"GCP_CREDENTIALS_FILE": badCreds,
			"GCP_PROJECT":          "demo-proj",
		},
	}

	res := Discover(context.Background(), env)
	if res.SyncStatus != "failed" {
		t.Fatalf("SyncStatus = %q, want %q", res.SyncStatus, "failed")
	}
	if res.FatalError == "" {
		t.Fatalf("expected FatalError to be populated for invalid credentials")
	}
	if len(res.Warnings) == 0 {
		t.Fatalf("expected Warnings to contain token error")
	}
	raw, err := json.Marshal(res)
	if err != nil {
		t.Fatalf("json.Marshal(DiscoveryResult): %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("json.Unmarshal: %v", err)
	}
	if decoded["sync_status"] != "failed" {
		t.Fatalf("JSON sync_status = %v, want %q", decoded["sync_status"], "failed")
	}
	if decoded["fatal_error"] == nil || decoded["fatal_error"] == "" {
		t.Fatalf("JSON fatal_error missing or empty: %s", raw)
	}
}

func TestDiskInfoFromRespPopulatesAttachedTo(t *testing.T) {
	attached := diskInfoFromResp(gceDiskResp{
		Name:   "cloudrig-box",
		SizeGb: "100",
		Status: "READY",
		Type:   "https://www.googleapis.com/compute/v1/projects/p/zones/asia-southeast1-b/diskTypes/pd-balanced",
		Users:  []string{"https://www.googleapis.com/compute/v1/projects/p/zones/asia-southeast1-b/instances/cloudrig-box"},
	}, "asia-southeast1-b")
	if !attached.InUse || attached.AttachedTo != "cloudrig-box" {
		t.Fatalf("attached DiskInfo = %+v, want InUse=true AttachedTo=cloudrig-box", attached)
	}

	unattached := diskInfoFromResp(gceDiskResp{
		Name:   "cloudrig-box-games",
		SizeGb: "200",
		Status: "READY",
		Type:   "https://www.googleapis.com/compute/v1/projects/p/zones/asia-southeast1-b/diskTypes/pd-ssd",
	}, "asia-southeast1-b")
	if unattached.InUse || unattached.AttachedTo != "" {
		t.Fatalf("unattached DiskInfo = %+v, want InUse=false AttachedTo empty", unattached)
	}

	raw, err := json.Marshal(unattached)
	if err != nil {
		t.Fatalf("json.Marshal(unattached) failed: %v", err)
	}
	if strings.Contains(string(raw), "attached_to") {
		t.Fatalf("expected attached_to to be omitted when empty, got %s", string(raw))
	}
}

type discoverMockOptions struct {
	tokenDelay        time.Duration
	tokenErr          error
	fxDelay           time.Duration
	fxRate            float64
	projectsAPI       []string
	projectsGcloud    []string
	zones             []string
	aggInstances403   bool
	aggDisks403       bool
	endpointDelay     time.Duration
	onEndpointRequest func(kind string, r *http.Request)
	onFXStart         func(ctx context.Context)
}

func classifyDiscoverEndpoint(path string) string {
	switch {
	case path == "/projects-api":
		return "projects"
	case path == "/billing":
		return "billing"
	case strings.HasSuffix(path, "/zones"):
		return "zones"
	case strings.HasSuffix(path, "/global/snapshots"):
		return "snapshots"
	case strings.HasSuffix(path, "/global/firewalls"):
		return "firewalls"
	case strings.HasSuffix(path, "/aggregated/instances"):
		return "instances_aggregated"
	case strings.HasSuffix(path, "/instances"):
		return "instances_zonal"
	case strings.HasSuffix(path, "/aggregated/disks"):
		return "disks_aggregated"
	case strings.HasSuffix(path, "/disks"):
		return "disks_zonal"
	case strings.HasSuffix(path, "/resourcePolicies"):
		return "resourcePolicies"
	case strings.HasSuffix(path, "/acceleratorTypes"):
		return "acceleratorTypes"
	case strings.HasSuffix(path, "/machineTypes"):
		return "machineTypes"
	default:
		return "unknown:" + path
	}
}

func setupDiscoverMock(tb testing.TB, opts discoverMockOptions) *httptest.Server {
	tb.Helper()
	if opts.fxRate == 0 {
		opts.fxRate = 4.45
	}
	if opts.zones == nil {
		opts.zones = []string{"asia-southeast1-b", "us-central1-a", "us-central1-b"}
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		kind := classifyDiscoverEndpoint(r.URL.Path)
		if opts.onEndpointRequest != nil {
			opts.onEndpointRequest(kind, r)
		}
		if opts.endpointDelay > 0 {
			select {
			case <-time.After(opts.endpointDelay):
			case <-r.Context().Done():
				return
			}
		}

		w.Header().Set("Content-Type", "application/json")
		switch kind {
		case "projects":
			type projItem struct {
				ProjectID string `json:"projectId"`
			}
			items := make([]projItem, 0, len(opts.projectsAPI))
			for _, p := range opts.projectsAPI {
				items = append(items, projItem{ProjectID: p})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"projects": items})

		case "billing":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"skus": []map[string]any{
					{
						"description":    "Spot Preemptible NVIDIA L4 GPU running in Americas",
						"serviceRegions": []string{"us-central1", "asia-southeast1"},
						"category":       map[string]string{"resourceFamily": "Compute", "resourceGroup": "GPU", "usageType": "Preemptible"},
						"pricingInfo": []map[string]any{{
							"pricingExpression": map[string]any{
								"tieredRates": []map[string]any{{"unitPrice": map[string]any{"units": "0", "nanos": 220000000}}},
							},
						}},
					},
					{
						"description":    "NVIDIA L4 GPU running in Americas",
						"serviceRegions": []string{"us-central1", "asia-southeast1"},
						"category":       map[string]string{"resourceFamily": "Compute", "resourceGroup": "GPU", "usageType": "OnDemand"},
						"pricingInfo": []map[string]any{{
							"pricingExpression": map[string]any{
								"tieredRates": []map[string]any{{"unitPrice": map[string]any{"units": "0", "nanos": 600000000}}},
							},
						}},
					},
					{
						"description":    "Spot Preemptible G2 Instance Core running in Americas",
						"serviceRegions": []string{"us-central1", "asia-southeast1"},
						"category":       map[string]string{"resourceFamily": "Compute", "resourceGroup": "CPU", "usageType": "Preemptible"},
						"pricingInfo": []map[string]any{{
							"pricingExpression": map[string]any{
								"tieredRates": []map[string]any{{"unitPrice": map[string]any{"units": "0", "nanos": 20000000}}},
							},
						}},
					},
					{
						"description":    "Spot Preemptible G2 Instance Ram running in Americas",
						"serviceRegions": []string{"us-central1", "asia-southeast1"},
						"category":       map[string]string{"resourceFamily": "Compute", "resourceGroup": "RAM", "usageType": "Preemptible"},
						"pricingInfo": []map[string]any{{
							"pricingExpression": map[string]any{
								"tieredRates": []map[string]any{{"unitPrice": map[string]any{"units": "0", "nanos": 3000000}}},
							},
						}},
					},
				},
			})

		case "zones":
			type zoneItem struct {
				Name string `json:"name"`
			}
			items := make([]zoneItem, 0, len(opts.zones))
			for _, z := range opts.zones {
				items = append(items, zoneItem{Name: z})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"items": items})

		case "snapshots":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"items": []map[string]any{
					{
						"name":              "cloudrig-snap-1",
						"status":            "READY",
						"diskSizeGb":        "200",
						"storageBytes":      "104857600",
						"creationTimestamp": "2026-01-01T00:00:00Z",
						"sourceDisk":        "projects/p/zones/us-central1-a/disks/games-disk",
					},
				},
			})

		case "firewalls":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"items": []map[string]any{
					{
						"name":    "default-allow-ssh",
						"network": "global/networks/default",
						"allowed": []map[string]any{{"IPProtocol": "tcp", "ports": []string{"22"}}},
					},
					{
						"name":    "cloudrig-sunshine",
						"network": "global/networks/default",
						"allowed": []map[string]any{{"IPProtocol": "udp", "ports": []string{"47998-48000"}}},
					},
				},
			})

		case "instances_aggregated":
			if opts.aggInstances403 {
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(`{"error":{"code":403,"message":"aggregated instances forbidden"}}`))
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"items": map[string]any{
					"zones/us-central1-a": map[string]any{
						"instances": []map[string]any{
							{
								"name":              "rig-alpha",
								"status":            "RUNNING",
								"machineType":       "zones/us-central1-a/machineTypes/g2-standard-4",
								"networkInterfaces": []map[string]any{{"accessConfigs": []map[string]any{{"natIP": "34.10.10.1"}}}},
								"guestAccelerators": []map[string]any{{"acceleratorType": "zones/us-central1-a/acceleratorTypes/nvidia-l4"}},
								"scheduling":        map[string]any{"provisioningModel": "SPOT"},
							},
						},
					},
				},
			})

		case "instances_zonal":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"items": []map[string]any{
					{
						"name":              "rig-zonal-fallback",
						"status":            "TERMINATED",
						"machineType":       "zones/us-central1-a/machineTypes/g2-standard-4",
						"guestAccelerators": []map[string]any{{"acceleratorType": "zones/us-central1-a/acceleratorTypes/nvidia-l4"}},
						"scheduling":        map[string]any{"provisioningModel": "SPOT"},
					},
				},
			})

		case "disks_aggregated":
			if opts.aggDisks403 {
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(`{"error":{"code":403,"message":"aggregated disks forbidden"}}`))
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"items": map[string]any{
					"zones/us-central1-a": map[string]any{
						"disks": []map[string]any{
							{
								"name":   "games-disk",
								"sizeGb": "500",
								"type":   "zones/us-central1-a/diskTypes/pd-ssd",
								"status": "READY",
								"users":  []string{"zones/us-central1-a/instances/rig-alpha"},
							},
						},
					},
				},
			})

		case "disks_zonal":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"items": []map[string]any{
					{
						"name":   "zonal-fallback-disk",
						"sizeGb": "250",
						"type":   "zones/us-central1-a/diskTypes/pd-balanced",
						"status": "READY",
					},
				},
			})

		case "resourcePolicies":
			// Extract region from /compute/v1/projects/{proj}/regions/{region}/resourcePolicies
			parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
			reg := ""
			for i := 0; i+1 < len(parts); i++ {
				if parts[i] == "regions" {
					reg = parts[i+1]
					break
				}
			}
			if reg == "mars-west1" {
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"error":{"code":404,"message":"unknown region"}}`))
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"items": []map[string]any{
					{
						"name": "cloudrig-stop-" + reg,
						"instanceSchedulePolicy": map[string]any{
							"timeZone":       "UTC",
							"vmStopSchedule": map[string]any{"schedule": "0 4 * * *"},
						},
					},
				},
			})

		case "acceleratorTypes":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"items": []map[string]any{
					{"name": "nvidia-l4", "description": "NVIDIA L4", "maximumCardsPerInstance": 1},
				},
			})

		case "machineTypes":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"items": []map[string]any{
					{
						"name":      "g2-standard-4",
						"guestCpus": 4,
						"memoryMb":  16384,
						"accelerators": []map[string]any{
							{"guestAcceleratorType": "nvidia-l4", "guestAcceleratorCount": 1},
						},
					},
				},
			})

		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":{"code":404,"message":"unexpected endpoint"}}`))
		}
	}))

	origBillingURL := billingCatalogBaseURL
	origBillingDir := billingCacheDir
	origProjectsURL := projectsAPIEndpoint
	origComputeURL := discoverComputeBaseURL
	origAccessToken := discoverAccessToken
	origFetchFX := discoverFetchUSDToMYR
	origFetchGcloud := discoverFetchProjectsGcloud
	origHTTPClient := discoverNewHTTPClient

	billingCatalogBaseURL = srv.URL + "/billing"
	billingCacheDir = tb.TempDir()
	projectsAPIEndpoint = srv.URL + "/projects-api"
	discoverComputeBaseURL = srv.URL + "/compute/v1"
	discoverAccessToken = func(ctx context.Context, credFile string) (string, time.Time, error) {
		if opts.tokenDelay > 0 {
			select {
			case <-time.After(opts.tokenDelay):
			case <-ctx.Done():
				return "", time.Time{}, ctx.Err()
			}
		}
		if opts.tokenErr != nil {
			return "", time.Time{}, opts.tokenErr
		}
		return "mock-token", time.Now().Add(time.Hour), nil
	}
	discoverFetchUSDToMYR = func(ctx context.Context, hc *http.Client) float64 {
		if opts.onFXStart != nil {
			opts.onFXStart(ctx)
		}
		if opts.fxDelay > 0 {
			select {
			case <-time.After(opts.fxDelay):
			case <-ctx.Done():
				return 0
			}
		}
		return opts.fxRate
	}
	discoverFetchProjectsGcloud = func(ctx context.Context) []string {
		return slices.Clone(opts.projectsGcloud)
	}
	discoverNewHTTPClient = func() *http.Client {
		return srv.Client()
	}

	tb.Cleanup(func() {
		srv.Close()
		billingCatalogBaseURL = origBillingURL
		billingCacheDir = origBillingDir
		projectsAPIEndpoint = origProjectsURL
		discoverComputeBaseURL = origComputeURL
		discoverAccessToken = origAccessToken
		discoverFetchUSDToMYR = origFetchFX
		discoverFetchProjectsGcloud = origFetchGcloud
		discoverNewHTTPClient = origHTTPClient
	})

	return srv
}

func TestDiscoverConcurrentOverlapConfiguredProjectAndZone(t *testing.T) {
	expected := []string{
		"projects",
		"zones",
		"snapshots",
		"firewalls",
		"instances_aggregated",
		"disks_aggregated",
		"billing",
		"resourcePolicies",
		"acceleratorTypes",
		"machineTypes",
	}

	var (
		mu          sync.Mutex
		arrived     = map[string]bool{}
		allArrived  = make(chan struct{})
		fxRelease   = make(chan struct{})
		fxReleased  sync.Once
		barrierDone sync.Once
	)

	setupDiscoverMock(t, discoverMockOptions{
		projectsAPI: []string{"proj-alpha", "proj-beta"},
		zones:       []string{"us-central1-a", "us-central1-b"},
		onFXStart: func(ctx context.Context) {
			// Hold FX until at least one post-token Compute query has started.
			// If Discover waited for FX before starting GCP queries, this would time out.
			select {
			case <-fxRelease:
			case <-time.After(5 * time.Second):
				t.Errorf("FX was not decoupled from token-dependent GCP queries")
			case <-ctx.Done():
			}
		},
		onEndpointRequest: func(kind string, r *http.Request) {
			fxReleased.Do(func() { close(fxRelease) })
			mu.Lock()
			arrived[kind] = true
			if len(arrived) == len(expected) {
				barrierDone.Do(func() { close(allArrived) })
			}
			mu.Unlock()

			// Every endpoint waits until all 10 endpoints are simultaneously in flight.
			select {
			case <-allArrived:
			case <-time.After(5 * time.Second):
				mu.Lock()
				var missing []string
				for _, k := range expected {
					if !arrived[k] {
						missing = append(missing, k)
					}
				}
				mu.Unlock()
				t.Errorf("endpoint %q timed out waiting for concurrent overlap; missing endpoints: %v", kind, missing)
			case <-r.Context().Done():
			}
		},
	})

	env := &config.Env{Values: map[string]string{
		"GCP_PROJECT": "proj-alpha",
		"GCP_ZONE":    "us-central1-a",
	}}
	res := Discover(context.Background(), env)

	if !slices.Equal(res.Projects, []string{"proj-alpha", "proj-beta"}) {
		t.Fatalf("Projects = %v, want [proj-alpha proj-beta]", res.Projects)
	}
	if !slices.Equal(res.Zones, []string{"us-central1-a", "us-central1-b"}) {
		t.Fatalf("Zones = %v, want [us-central1-a us-central1-b]", res.Zones)
	}
	if res.USDToMYR != 4.45 {
		t.Fatalf("USDToMYR = %v, want 4.45", res.USDToMYR)
	}
	if !res.LivePricing || len(res.Presets) == 0 {
		t.Fatalf("expected live pricing and presets, got LivePricing=%v Presets=%d", res.LivePricing, len(res.Presets))
	}
	if len(res.Instances) != 1 || len(res.Disks) != 1 || len(res.Snapshots) != 1 || len(res.Firewalls) != 1 || len(res.Schedules) != 1 {
		t.Fatalf("unexpected resource counts: instances=%d disks=%d snaps=%d firewalls=%d schedules=%d",
			len(res.Instances), len(res.Disks), len(res.Snapshots), len(res.Firewalls), len(res.Schedules))
	}
}

func TestDiscoverRegressionNoSerialProjectOrZoneWaterfall(t *testing.T) {
	// Independent queries that must start BEFORE fetchProjectsAPI and listZones return.
	independent := []string{
		"snapshots",
		"firewalls",
		"instances_aggregated",
		"disks_aggregated",
		"billing",
		"resourcePolicies",
		"acceleratorTypes",
		"machineTypes",
	}

	var (
		mu              sync.Mutex
		seenIndependent = map[string]bool{}
		releaseGate     = make(chan struct{})
		releaseOnce     sync.Once
	)

	setupDiscoverMock(t, discoverMockOptions{
		projectsAPI: []string{"proj-alpha", "proj-extra"},
		zones:       []string{"us-central1-a", "us-central1-b"},
		onEndpointRequest: func(kind string, r *http.Request) {
			if kind == "projects" || kind == "zones" {
				// Block projects and zones until ALL independent queries have already started.
				// If Discover reverts to awaiting fetchProjectsAPI or listZones first, this fails.
				select {
				case <-releaseGate:
				case <-time.After(3 * time.Second):
					mu.Lock()
					var missing []string
					for _, k := range independent {
						if !seenIndependent[k] {
							missing = append(missing, k)
						}
					}
					mu.Unlock()
					t.Errorf("regression: %s blocked independent queries from starting; missing=%v", kind, missing)
				case <-r.Context().Done():
				}
				return
			}
			mu.Lock()
			seenIndependent[kind] = true
			if len(seenIndependent) == len(independent) {
				releaseOnce.Do(func() { close(releaseGate) })
			}
			mu.Unlock()
		},
	})

	env := &config.Env{Values: map[string]string{
		"GCP_PROJECT": "proj-alpha",
		"GCP_ZONE":    "us-central1-a",
	}}
	res := Discover(context.Background(), env)
	if len(res.Warnings) != 0 {
		t.Fatalf("unexpected warnings: %v", res.Warnings)
	}
	if !slices.Equal(res.Projects, []string{"proj-alpha", "proj-extra"}) {
		t.Fatalf("Projects = %v, want [proj-alpha proj-extra]", res.Projects)
	}
}

func TestDiscoverParityAllConfigModes(t *testing.T) {
	t.Run("configured project and zone", func(t *testing.T) {
		setupDiscoverMock(t, discoverMockOptions{
			projectsAPI: []string{"proj-b", "proj-a"},
			zones:       []string{"us-central1-b", "us-central1-a"},
		})
		res := Discover(context.Background(), &config.Env{Values: map[string]string{
			"GCP_PROJECT": "proj-a",
			"GCP_ZONE":    "us-central1-a",
		}})
		if res.Provider != "gcp" {
			t.Fatalf("Provider = %q, want gcp", res.Provider)
		}
		if !slices.Equal(res.Projects, []string{"proj-a", "proj-b"}) {
			t.Fatalf("Projects = %v, want [proj-a proj-b]", res.Projects)
		}
		if !slices.Equal(res.Zones, []string{"us-central1-a", "us-central1-b"}) {
			t.Fatalf("Zones = %v, want [us-central1-a us-central1-b]", res.Zones)
		}
		if !res.LivePricing || len(res.Presets) != 1 {
			t.Fatalf("LivePricing=%v Presets=%+v", res.LivePricing, res.Presets)
		}
		if !slices.Equal(res.Presets[0].Zones, []string{"us-central1-a"}) {
			t.Fatalf("Preset zones = %v, want [us-central1-a]", res.Presets[0].Zones)
		}
		if len(res.Schedules) != 1 || res.Schedules[0].Region != "us-central1" {
			t.Fatalf("Schedules = %+v, want us-central1", res.Schedules)
		}
		if len(res.Warnings) != 0 {
			t.Fatalf("unexpected warnings: %v", res.Warnings)
		}
	})

	t.Run("configured project and region with Any zone", func(t *testing.T) {
		var (
			mu              sync.Mutex
			zonalAccelCalls []string
		)
		setupDiscoverMock(t, discoverMockOptions{
			projectsAPI: []string{"proj-a"},
			zones:       []string{"asia-southeast1-b", "us-central1-b", "us-central1-a"},
			onEndpointRequest: func(kind string, r *http.Request) {
				if kind == "acceleratorTypes" {
					mu.Lock()
					zonalAccelCalls = append(zonalAccelCalls, r.URL.Path)
					mu.Unlock()
				}
			},
		})
		res := Discover(context.Background(), &config.Env{Values: map[string]string{
			"GCP_PROJECT": "proj-a",
			"GCP_REGION":  "us-central1",
			"GCP_ZONE":    "Any",
		}})
		if len(res.Presets) != 1 {
			t.Fatalf("expected 1 merged preset, got %+v", res.Presets)
		}
		if !slices.Equal(res.Presets[0].Zones, []string{"us-central1-a", "us-central1-b"}) {
			t.Fatalf("merged preset zones = %v, want [us-central1-a us-central1-b]", res.Presets[0].Zones)
		}
		if !strings.Contains(res.Presets[0].GPULabel, "[Zones: a,b]") {
			t.Fatalf("expected multi-zone label tag [Zones: a,b], got %q", res.Presets[0].GPULabel)
		}
		if len(zonalAccelCalls) != 2 {
			t.Fatalf("expected 2 zonal acceleratorTypes queries in us-central1, got %v", zonalAccelCalls)
		}
	})

	t.Run("unset project with credential fallback and sorted union", func(t *testing.T) {
		credPath := filepath.Join(t.TempDir(), "sa.json")
		if err := os.WriteFile(credPath, []byte(`{"project_id":"proj-cred"}`), 0o600); err != nil {
			t.Fatalf("write cred file: %v", err)
		}
		var (
			mu          sync.Mutex
			usedProject string
		)
		setupDiscoverMock(t, discoverMockOptions{
			projectsAPI:    nil, // trigger gcloud fallback
			projectsGcloud: []string{"proj-zeta", "proj-alpha"},
			zones:          []string{"us-central1-a"},
			onEndpointRequest: func(kind string, r *http.Request) {
				if kind == "zones" {
					parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
					for i := 0; i+1 < len(parts); i++ {
						if parts[i] == "projects" {
							mu.Lock()
							usedProject = parts[i+1]
							mu.Unlock()
							break
						}
					}
				}
			},
		})
		res := Discover(context.Background(), &config.Env{Values: map[string]string{
			"GCP_CREDENTIALS_FILE": credPath,
			"GCP_ZONE":             "us-central1-a",
		}})
		if !slices.Equal(res.Projects, []string{"proj-alpha", "proj-cred", "proj-zeta"}) {
			t.Fatalf("Projects = %v, want [proj-alpha proj-cred proj-zeta]", res.Projects)
		}
		if usedProject != "proj-alpha" {
			t.Fatalf("activeProj = %q, want proj-alpha (sorted res.Projects[0])", usedProject)
		}
	})

	t.Run("unset region and zone falls back to first zone", func(t *testing.T) {
		setupDiscoverMock(t, discoverMockOptions{
			projectsAPI: []string{"proj-a"},
			zones:       []string{"asia-southeast1-b", "us-central1-a"},
		})
		res := Discover(context.Background(), &config.Env{Values: map[string]string{
			"GCP_PROJECT": "proj-a",
		}})
		if len(res.Presets) != 1 || !slices.Equal(res.Presets[0].Zones, []string{"asia-southeast1-b"}) {
			t.Fatalf("expected fallback to asia-southeast1-b, got Presets=%+v", res.Presets)
		}
		if len(res.Schedules) != 1 || res.Schedules[0].Region != "asia-southeast1" {
			t.Fatalf("expected schedules in asia-southeast1, got %+v", res.Schedules)
		}
		if !res.LivePricing {
			t.Fatalf("expected LivePricing=true for fallback region asia-southeast1")
		}
	})

	t.Run("misconfigured region falls back to first zone and reruns regional queries", func(t *testing.T) {
		var (
			mu             sync.Mutex
			policyRegions  []string
			billingQueries int
		)
		setupDiscoverMock(t, discoverMockOptions{
			projectsAPI: []string{"proj-a"},
			zones:       []string{"us-central1-a", "us-central1-b"},
			onEndpointRequest: func(kind string, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				if kind == "resourcePolicies" {
					parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
					for i := 0; i+1 < len(parts); i++ {
						if parts[i] == "regions" {
							policyRegions = append(policyRegions, parts[i+1])
						}
					}
				}
				if kind == "billing" {
					billingQueries++
				}
			},
		})
		res := Discover(context.Background(), &config.Env{Values: map[string]string{
			"GCP_PROJECT": "proj-a",
			"GCP_REGION":  "mars-west1",
		}})
		if len(res.Presets) != 1 || !slices.Equal(res.Presets[0].Zones, []string{"us-central1-a"}) {
			t.Fatalf("expected fallback to us-central1-a, got Presets=%+v", res.Presets)
		}
		if len(res.Schedules) != 1 || res.Schedules[0].Region != "us-central1" || res.Schedules[0].Name != "cloudrig-stop-us-central1" {
			t.Fatalf("expected fallback schedules for us-central1, got %+v", res.Schedules)
		}
		if !res.LivePricing {
			t.Fatalf("expected LivePricing=true from fallback region us-central1")
		}
		if !slices.Contains(policyRegions, "mars-west1") || !slices.Contains(policyRegions, "us-central1") {
			t.Fatalf("expected eager mars-west1 and fallback us-central1 resourcePolicies calls, got %v", policyRegions)
		}
		if billingQueries == 0 {
			t.Fatalf("expected billing queries to run")
		}
	})

	t.Run("aggregated 403 zonal fallback with unset GCP_ZONE", func(t *testing.T) {
		setupDiscoverMock(t, discoverMockOptions{
			projectsAPI:     []string{"proj-a"},
			zones:           []string{"us-central1-a", "us-central1-b"},
			aggInstances403: true,
			aggDisks403:     true,
		})
		res := Discover(context.Background(), &config.Env{Values: map[string]string{
			"GCP_PROJECT": "proj-a",
			"GCP_REGION":  "us-central1",
			"GCP_ZONE":    "Any",
		}})
		if len(res.Instances) != 1 || res.Instances[0].Name != "rig-zonal-fallback" || res.Instances[0].Zone != "us-central1-a" {
			t.Fatalf("expected zonal fallback instance in us-central1-a, got %+v", res.Instances)
		}
		if len(res.Disks) != 1 || res.Disks[0].Name != "zonal-fallback-disk" || res.Disks[0].Zone != "us-central1-a" {
			t.Fatalf("expected zonal fallback disk in us-central1-a, got %+v", res.Disks)
		}
		if len(res.Warnings) != 0 {
			t.Fatalf("unexpected warnings on successful zonal fallback: %v", res.Warnings)
		}
	})

	t.Run("aggregated 403 zonal fallback with explicit GCP_ZONE", func(t *testing.T) {
		setupDiscoverMock(t, discoverMockOptions{
			projectsAPI:     []string{"proj-a"},
			zones:           []string{"us-central1-a", "us-central1-b"},
			aggInstances403: true,
			aggDisks403:     true,
		})
		res := Discover(context.Background(), &config.Env{Values: map[string]string{
			"GCP_PROJECT": "proj-a",
			"GCP_ZONE":    "us-central1-b",
		}})
		if len(res.Instances) != 1 || res.Instances[0].Name != "rig-zonal-fallback" || res.Instances[0].Zone != "us-central1-b" {
			t.Fatalf("expected zonal fallback instance in us-central1-b, got %+v", res.Instances)
		}
		if len(res.Disks) != 1 || res.Disks[0].Name != "zonal-fallback-disk" || res.Disks[0].Zone != "us-central1-b" {
			t.Fatalf("expected zonal fallback disk in us-central1-b, got %+v", res.Disks)
		}
	})

	t.Run("token failure returns warning and FX rate without leaking goroutines", func(t *testing.T) {
		setupDiscoverMock(t, discoverMockOptions{
			tokenErr: errors.New("auth unavailable"),
			fxRate:   4.50,
		})
		res := Discover(context.Background(), &config.Env{Values: map[string]string{
			"GCP_PROJECT": "proj-a",
		}})
		if res.USDToMYR != 4.50 {
			t.Fatalf("USDToMYR = %v, want 4.50", res.USDToMYR)
		}
		if !slices.Equal(res.Projects, []string{"proj-a"}) {
			t.Fatalf("Projects = %v, want [proj-a]", res.Projects)
		}
		if len(res.Warnings) != 1 || res.Warnings[0] != "auth unavailable" {
			t.Fatalf("Warnings = %v, want [auth unavailable]", res.Warnings)
		}
	})

	t.Run("context cancellation returns promptly without hanging", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		var inFlight atomic.Int32
		setupDiscoverMock(t, discoverMockOptions{
			projectsAPI:   []string{"proj-a"},
			zones:         []string{"us-central1-a"},
			endpointDelay: 5 * time.Second,
			onEndpointRequest: func(kind string, r *http.Request) {
				if inFlight.Add(1) >= 2 {
					cancel()
				}
			},
		})
		start := time.Now()
		_ = Discover(ctx, &config.Env{Values: map[string]string{
			"GCP_PROJECT": "proj-a",
			"GCP_ZONE":    "us-central1-a",
		}})
		if elapsed := time.Since(start); elapsed > 2*time.Second {
			t.Fatalf("Discover took %v after context cancellation, expected prompt return", elapsed)
		}
	})
}

func BenchmarkDiscoverSimulatedLatency(b *testing.B) {
	const stageLatency = 20 * time.Millisecond

	env := &config.Env{Values: map[string]string{
		"GCP_PROJECT": "proj-bench",
		"GCP_ZONE":    "us-central1-a",
	}}

	b.Run("ConcurrentPipeline", func(b *testing.B) {
		setupDiscoverMock(b, discoverMockOptions{
			tokenDelay:    stageLatency,
			fxDelay:       stageLatency,
			endpointDelay: stageLatency,
			projectsAPI:   []string{"proj-bench", "proj-other"},
			zones:         []string{"us-central1-a", "us-central1-b"},
		})
		ctx := context.Background()

		b.ResetTimer()
		start := time.Now()
		for i := 0; i < b.N; i++ {
			billingCacheDir = b.TempDir()
			res := Discover(ctx, env)
			if len(res.Presets) == 0 || !res.LivePricing {
				b.Fatalf("unexpected discovery result: presets=%d live=%v", len(res.Presets), res.LivePricing)
			}
		}
		elapsed := time.Since(start)
		b.StopTimer()
		b.ReportMetric(float64(elapsed.Milliseconds())/float64(b.N), "wall_ms/op")
	})

	b.Run("SerialWaterfallBaseline", func(b *testing.B) {
		setupDiscoverMock(b, discoverMockOptions{
			tokenDelay:    stageLatency,
			fxDelay:       stageLatency,
			endpointDelay: stageLatency,
			projectsAPI:   []string{"proj-bench", "proj-other"},
			zones:         []string{"us-central1-a", "us-central1-b"},
		})
		ctx := context.Background()

		b.ResetTimer()
		start := time.Now()
		for i := 0; i < b.N; i++ {
			billingCacheDir = b.TempDir()
			hc := discoverNewHTTPClient()

			// Stage 1: wait for both FX and token.
			var initWG sync.WaitGroup
			var tok string
			var tokExp time.Time
			initWG.Add(2)
			go func() {
				defer initWG.Done()
				_ = discoverFetchUSDToMYR(ctx, hc)
			}()
			go func() {
				defer initWG.Done()
				tok, tokExp, _ = discoverAccessToken(ctx, "")
			}()
			initWG.Wait()

			// Stage 2: await project listing serially.
			_ = fetchProjectsAPI(ctx, hc, tok)

			// Stage 3: await zone listing serially.
			c := &Client{
				Project: "proj-bench",
				Zone:    "us-central1-a",
				Region:  "us-central1",
				HTTP:    hc,
				BaseURL: discoverComputeBaseURL,
			}
			c.setToken(tok, tokExp)
			_ = c.listZones(ctx)

			// Stage 4: parallel resource, billing, and zonal catalog queries.
			var wg sync.WaitGroup
			wg.Add(8)
			go func() { defer wg.Done(); _, _, _ = fetchRegionBillingRates(ctx, hc, tok, c.Project, c.Region) }()
			go func() { defer wg.Done(); _, _ = c.listAllInstances(ctx) }()
			go func() { defer wg.Done(); _, _ = c.listAllDisks(ctx) }()
			go func() { defer wg.Done(); _, _ = c.ListSnapshots(ctx) }()
			go func() { defer wg.Done(); _ = c.listFirewalls(ctx) }()
			go func() { defer wg.Done(); _, _ = c.ListResourcePolicies(ctx) }()
			go func() { defer wg.Done(); _ = c.listAcceleratorTypesInZone(ctx, c.Zone) }()
			go func() { defer wg.Done(); _ = c.listMachineTypesInZone(ctx, c.Zone) }()
			wg.Wait()
		}
		elapsed := time.Since(start)
		b.StopTimer()
		b.ReportMetric(float64(elapsed.Milliseconds())/float64(b.N), "wall_ms/op")
	})
}
