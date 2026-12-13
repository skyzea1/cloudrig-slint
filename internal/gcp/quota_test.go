package gcp

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestQuotaReportJSON(t *testing.T) {
	rep := QuotaReport{
		Provider:   "gcp",
		Project:    "demo-proj",
		Region:     "asia-southeast1",
		AllOK:      true,
		ConsoleURL: "https://console.cloud.google.com/iam-admin/quotas?project=demo-proj",
		Quotas: []QuotaItem{
			{Metric: "GPUS_ALL_REGIONS", Scope: "global", Limit: 1, Usage: 0, Available: 1, OK: true},
			{Metric: "PREEMPTIBLE_NVIDIA_T4_GPUS", Scope: "asia-southeast1", Limit: 1, Usage: 0, Available: 1, OK: true},
		},
	}
	b, err := json.Marshal(rep)
	if err != nil {
		t.Fatalf("marshal QuotaReport: %v", err)
	}
	var parsed QuotaReport
	if err := json.Unmarshal(b, &parsed); err != nil {
		t.Fatalf("unmarshal QuotaReport: %v", err)
	}
	if !parsed.AllOK || len(parsed.Quotas) != 2 {
		t.Fatalf("unexpected parsed quota report: %+v", parsed)
	}
}

func TestCheckGPUQuotasOffline(t *testing.T) {
	t.Run("available global and regional quota matches shared fixture", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/projects/demo-proj":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"quotas": []map[string]any{
						{"metric": "GPUS_ALL_REGIONS", "limit": 2, "usage": 1},
					},
				})
			case "/projects/demo-proj/regions/asia-southeast1":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"quotas": []map[string]any{
						{"metric": "PREEMPTIBLE_NVIDIA_T4_GPUS", "limit": 1, "usage": 0},
					},
				})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer srv.Close()

		c := newTestServerClient(srv, "asia-southeast1-b", "asia-southeast1")
		rep, err := c.CheckGPUQuotas(context.Background())
		if err != nil {
			t.Fatalf("CheckGPUQuotas failed: %v", err)
		}
		if !rep.AllOK {
			t.Fatalf("expected AllOK=true, got %+v", rep)
		}

		gotRaw, err := json.Marshal(rep)
		if err != nil {
			t.Fatalf("marshal report: %v", err)
		}
		fixturePath := filepath.Join("..", "..", "testdata", "fixtures", "gcp_quota_report.json")
		wantRaw, err := os.ReadFile(fixturePath)
		if err != nil {
			t.Fatalf("read fixture %s: %v", fixturePath, err)
		}
		var gotObj, wantObj any
		if err := json.Unmarshal(gotRaw, &gotObj); err != nil {
			t.Fatalf("unmarshal got: %v", err)
		}
		if err := json.Unmarshal(wantRaw, &wantObj); err != nil {
			t.Fatalf("unmarshal fixture: %v", err)
		}
		if !reflect.DeepEqual(gotObj, wantObj) {
			t.Fatalf("CheckGPUQuotas JSON mismatch with shared fixture:\ngot:  %s\nwant: %s", gotRaw, wantRaw)
		}
	})

	t.Run("exhausted global quota fails even when limit >= 1", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/projects/demo-proj":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"quotas": []map[string]any{
						{"metric": "GPUS_ALL_REGIONS", "limit": 1, "usage": 1},
					},
				})
			case "/projects/demo-proj/regions/asia-southeast1":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"quotas": []map[string]any{
						{"metric": "PREEMPTIBLE_NVIDIA_T4_GPUS", "limit": 2, "usage": 0},
					},
				})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer srv.Close()

		c := newTestServerClient(srv, "asia-southeast1-b", "asia-southeast1")
		rep, err := c.CheckGPUQuotas(context.Background())
		if err != nil {
			t.Fatalf("CheckGPUQuotas failed: %v", err)
		}
		if rep.AllOK {
			t.Fatalf("expected AllOK=false when global quota is exhausted, got %+v", rep)
		}
		if len(rep.Quotas) < 1 || rep.Quotas[0].OK || rep.Quotas[0].Available != 0 {
			t.Fatalf("expected global quota OK=false Available=0, got %+v", rep.Quotas)
		}
		if !strings.Contains(rep.Quotas[0].Note, "No available GPU quota") {
			t.Fatalf("expected exhausted-quota note, got %q", rep.Quotas[0].Note)
		}
	})

	t.Run("exhausted regional quota fails even when limit >= 1", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/projects/demo-proj":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"quotas": []map[string]any{
						{"metric": "GPUS_ALL_REGIONS", "limit": 2, "usage": 0},
					},
				})
			case "/projects/demo-proj/regions/asia-southeast1":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"quotas": []map[string]any{
						{"metric": "PREEMPTIBLE_NVIDIA_T4_GPUS", "limit": 1, "usage": 1},
						{"metric": "NVIDIA_L4_GPUS", "limit": 1, "usage": 1},
					},
				})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer srv.Close()

		c := newTestServerClient(srv, "asia-southeast1-b", "asia-southeast1")
		rep, err := c.CheckGPUQuotas(context.Background())
		if err != nil {
			t.Fatalf("CheckGPUQuotas failed: %v", err)
		}
		if rep.AllOK {
			t.Fatalf("expected AllOK=false when all regional quotas are exhausted, got %+v", rep)
		}
		for _, q := range rep.Quotas {
			if q.Scope == "asia-southeast1" && q.OK {
				t.Fatalf("expected regional quota %s OK=false when limit==usage, got %+v", q.Metric, q)
			}
		}
	})

	t.Run("zero global limit reports Limit is 0 note", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/projects/demo-proj":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"quotas": []map[string]any{
						{"metric": "GPUS_ALL_REGIONS", "limit": 0, "usage": 0},
					},
				})
			case "/projects/demo-proj/regions/asia-southeast1":
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte("denied"))
			}
		}))
		defer srv.Close()

		c := newTestServerClient(srv, "asia-southeast1-b", "asia-southeast1")
		rep, err := c.CheckGPUQuotas(context.Background())
		if err != nil {
			t.Fatalf("CheckGPUQuotas failed: %v", err)
		}
		if rep.AllOK || rep.Quotas[0].OK {
			t.Fatalf("expected AllOK=false for zero limit, got %+v", rep)
		}
		if !strings.Contains(rep.Quotas[0].Note, "Limit is 0") {
			t.Fatalf("expected Limit is 0 note, got %q", rep.Quotas[0].Note)
		}
		if len(rep.Warnings) == 0 {
			t.Fatalf("expected regional API warning when region endpoint fails")
		}
	})
}
