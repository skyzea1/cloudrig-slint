package gcp

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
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
		{"spot preemptible g2 instance core running in asia", "CPU"},
		{"n1 predefined instance ram running in americas", "N1Standard"},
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

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestFetchRegionBillingRatesResourceFamilyFiltering(t *testing.T) {
	region := "us-test-billing-filter"
	cacheFile := billingCachePath(region)
	_ = os.Remove(cacheFile)
	t.Cleanup(func() { _ = os.Remove(cacheFile) })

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
			// Excluded modifier (workstation) must be skipped even for Compute.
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
