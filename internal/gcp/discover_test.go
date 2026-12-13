package gcp

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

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
				ResourceGroup: "GPU",
				UsageType:     "Preemptible",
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
			s.Category.ResourceFamily = "Compute"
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
