package gcp

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/skyzea1/cloudrig-slint/internal/config"
)

type rewriteTransport struct {
	target *url.URL
	base   http.RoundTripper
}

func (rt *rewriteTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	clone.URL.Scheme = rt.target.Scheme
	clone.URL.Host = rt.target.Host
	return rt.base.RoundTrip(clone)
}

func newTestGCPClient(t *testing.T, srv *httptest.Server, region, zone string) *Client {
	t.Helper()
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatalf("parse test server URL: %v", err)
	}
	c := &Client{
		Project: "demo-proj",
		Region:  region,
		Zone:    zone,
		HTTP: &http.Client{
			Transport: &rewriteTransport{
				target: u,
				base:   srv.Client().Transport,
			},
			Timeout: 10 * time.Second,
		},
	}
	c.setToken("test-token", time.Now().Add(time.Hour))
	return c
}

func TestBuildWindowsBootScriptEscaping(t *testing.T) {
	env := &config.Env{
		Values: map[string]string{
			"TAILSCALE_AUTH_KEY": "tskey-auth-'evil'\nwhoami",
			"TAILSCALE_HOSTNAME": "box'01\r\n",
		},
	}
	script := BuildWindowsBootScript(env)
	if strings.Contains(script, "\nwhoami") {
		t.Fatalf("newline injection was not stripped:\n%s", script)
	}
	if !strings.Contains(script, "--authkey='tskey-auth-''evil''whoami'") {
		t.Fatalf("expected single quotes escaped in authkey, got:\n%s", script)
	}
	if !strings.Contains(script, "--hostname='box''01'") {
		t.Fatalf("expected single quotes escaped in hostname, got:\n%s", script)
	}
}

func TestHelpers(t *testing.T) {
	if got := RegionFromZone("asia-southeast1-b"); got != "asia-southeast1" {
		t.Fatalf("RegionFromZone got %q, want asia-southeast1", got)
	}
	if got := shortName("https://compute.googleapis.com/compute/v1/projects/p/zones/z/machineTypes/g2-standard-4"); got != "g2-standard-4" {
		t.Fatalf("shortName got %q, want g2-standard-4", got)
	}
	if got := GamesDiskName("cloudrig-box"); got != "cloudrig-box-games" {
		t.Fatalf("GamesDiskName got %q", got)
	}
	if got := SchedulePolicyName("cloudrig-box"); got != "cloudrig-box-daily-stop" {
		t.Fatalf("SchedulePolicyName got %q", got)
	}
	if got := escapeFilterValue(`foo"bar\baz`); got != `foo\"bar\\baz` {
		t.Fatalf("escapeFilterValue got %q", got)
	}
}

func TestResolveZoneForMachineParallelAggregated(t *testing.T) {
	var totalCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		totalCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/compute/v1/projects/demo-proj/zones":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"items": []map[string]any{
					{"name": "us-central1-a", "status": "UP"},
					{"name": "asia-southeast1-a", "status": "UP"},
					{"name": "asia-southeast1-b", "status": "UP"},
					{"name": "asia-southeast1-c", "status": "DOWN"},
					{"name": "asia-southeast1-d", "status": "UP"},
				},
			})
		case "/compute/v1/projects/demo-proj/aggregated/machineTypes":
			if got := r.URL.Query().Get("returnPartialSuccess"); got != "true" {
				t.Errorf("machineTypes returnPartialSuccess = %q, want true", got)
			}
			if got := r.URL.Query().Get("filter"); got != `name="n1-standard-4"` {
				t.Errorf("machineTypes filter = %q, want name=\"n1-standard-4\"", got)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"items": map[string]any{
					"zones/us-central1-a":     map[string]any{"machineTypes": []map[string]any{{"name": "n1-standard-4"}}},
					"zones/asia-southeast1-a": map[string]any{"machineTypes": []map[string]any{{"name": "n1-standard-4"}}},
					"zones/asia-southeast1-b": map[string]any{"machineTypes": []map[string]any{{"name": "n1-standard-4"}}},
					"zones/asia-southeast1-d": map[string]any{"machineTypes": []map[string]any{{"name": "n1-standard-4"}}},
				},
			})
		case "/compute/v1/projects/demo-proj/aggregated/acceleratorTypes":
			if got := r.URL.Query().Get("returnPartialSuccess"); got != "true" {
				t.Errorf("acceleratorTypes returnPartialSuccess = %q, want true", got)
			}
			if got := r.URL.Query().Get("filter"); got != `name="nvidia-tesla-t4"` {
				t.Errorf("acceleratorTypes filter = %q, want name=\"nvidia-tesla-t4\"", got)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"items": map[string]any{
					"zones/us-central1-a":     map[string]any{"acceleratorTypes": []map[string]any{{"name": "nvidia-tesla-t4", "maximumCardsPerInstance": 4}}},
					"zones/asia-southeast1-b": map[string]any{"acceleratorTypes": []map[string]any{{"name": "nvidia-tesla-t4-vws", "maximumCardsPerInstance": 4}}},
					"zones/asia-southeast1-d": map[string]any{"acceleratorTypes": []map[string]any{{"name": "nvidia-tesla-t4", "description": "NVIDIA T4", "maximumCardsPerInstance": 4}}},
				},
			})
		default:
			t.Errorf("unexpected request path: %s", r.URL.Path)
			http.Error(w, "unexpected path", http.StatusNotFound)
		}
	}))
	defer srv.Close()

	c := newTestGCPClient(t, srv, "asia-southeast1", "")
	zone, maxCards, err := c.resolveZoneForMachine(context.Background(), "n1-standard-4", "nvidia-tesla-t4")
	if err != nil {
		t.Fatalf("resolveZoneForMachine failed: %v", err)
	}
	if zone != "asia-southeast1-d" {
		t.Fatalf("zone = %q, want asia-southeast1-d", zone)
	}
	if c.Zone != "asia-southeast1-d" {
		t.Fatalf("c.Zone = %q, want asia-southeast1-d", c.Zone)
	}
	if maxCards != 4 {
		t.Fatalf("maxCards = %d, want 4", maxCards)
	}
	if calls := totalCalls.Load(); calls > 3 {
		t.Fatalf("expected at most 3 HTTP calls, got %d", calls)
	}
}

func TestResolveZoneForMachineBuiltInGPUSkipsAcceleratorQuery(t *testing.T) {
	var totalCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		totalCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/compute/v1/projects/demo-proj/zones":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"items": []map[string]any{
					{"name": "asia-southeast1-a", "status": "UP"},
					{"name": "asia-southeast1-b", "status": "UP"},
				},
			})
		case "/compute/v1/projects/demo-proj/aggregated/machineTypes":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"items": map[string]any{
					"zones/asia-southeast1-b": map[string]any{"machineTypes": []map[string]any{{"name": "g2-standard-4"}}},
				},
			})
		default:
			t.Errorf("unexpected request path for built-in GPU: %s", r.URL.Path)
			http.Error(w, "unexpected path", http.StatusNotFound)
		}
	}))
	defer srv.Close()

	c := newTestGCPClient(t, srv, "asia-southeast1", "")
	zone, err := c.ResolveZoneForMachine(context.Background(), "g2-standard-4", "nvidia-l4")
	if err != nil {
		t.Fatalf("ResolveZoneForMachine failed: %v", err)
	}
	if zone != "asia-southeast1-b" {
		t.Fatalf("zone = %q, want asia-southeast1-b", zone)
	}
	if calls := totalCalls.Load(); calls != 2 {
		t.Fatalf("expected 2 HTTP calls for built-in GPU, got %d", calls)
	}
}

func TestResolveZoneForMachineAggregatedPagination(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/compute/v1/projects/demo-proj/zones":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"items": []map[string]any{
					{"name": "asia-southeast1-a", "status": "UP"},
					{"name": "asia-southeast1-b", "status": "UP"},
				},
			})
		case "/compute/v1/projects/demo-proj/aggregated/machineTypes":
			if r.URL.Query().Get("pageToken") == "" {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"items":         map[string]any{},
					"nextPageToken": "page-2",
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"items": map[string]any{
					"zones/asia-southeast1-b": map[string]any{"machineTypes": []map[string]any{{"name": "n1-standard-4"}}},
				},
			})
		case "/compute/v1/projects/demo-proj/aggregated/acceleratorTypes":
			if r.URL.Query().Get("pageToken") == "" {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"items":         map[string]any{},
					"nextPageToken": "page-2",
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"items": map[string]any{
					"zones/asia-southeast1-b": map[string]any{
						"acceleratorTypes": []map[string]any{
							{"name": "nvidia-tesla-t4", "maximumCardsPerInstance": 2},
						},
					},
				},
			})
		default:
			http.Error(w, "unexpected path", http.StatusNotFound)
		}
	}))
	defer srv.Close()

	c := newTestGCPClient(t, srv, "asia-southeast1", "")
	zone, maxCards, err := c.resolveZoneForMachine(context.Background(), "n1-standard-4", "nvidia-tesla-t4")
	if err != nil {
		t.Fatalf("resolveZoneForMachine failed: %v", err)
	}
	if zone != "asia-southeast1-b" || maxCards != 2 {
		t.Fatalf("got zone=%q maxCards=%d, want asia-southeast1-b and 2", zone, maxCards)
	}
}

func TestResolveZoneForMachineFallbackAndEmptyCandidates(t *testing.T) {
	t.Run("fallback to candidates[0] on aggregated error", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/compute/v1/projects/demo-proj/zones":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"items": []map[string]any{
						{"name": "asia-southeast1-a", "status": "UP"},
						{"name": "asia-southeast1-b", "status": "UP"},
					},
				})
			default:
				http.Error(w, "backend error", http.StatusInternalServerError)
			}
		}))
		defer srv.Close()

		c := newTestGCPClient(t, srv, "asia-southeast1", "")
		zone, maxCards, err := c.resolveZoneForMachine(context.Background(), "n1-standard-4", "nvidia-tesla-t4")
		if err != nil {
			t.Fatalf("unexpected error on fallback: %v", err)
		}
		if zone != "asia-southeast1-a" || maxCards != 0 {
			t.Fatalf("got zone=%q maxCards=%d, want asia-southeast1-a and 0", zone, maxCards)
		}
	})

	t.Run("error when no live candidate zones", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"items": []map[string]any{}})
		}))
		defer srv.Close()

		c := newTestGCPClient(t, srv, "asia-southeast1", "")
		if _, err := c.ResolveZoneForMachine(context.Background(), "n1-standard-4", "nvidia-tesla-t4"); err == nil {
			t.Fatal("expected error when no live candidate zones exist")
		}
	})
}

func TestCreateInstanceReusesMaxCardsWithoutDuplicateFetch(t *testing.T) {
	var (
		mu             sync.Mutex
		paths          []string
		createdPayload map[string]any
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		paths = append(paths, r.Method+" "+r.URL.Path)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")

		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/compute/v1/projects/demo-proj/zones":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"items": []map[string]any{
					{"name": "asia-southeast1-a", "status": "UP"},
					{"name": "asia-southeast1-b", "status": "UP"},
				},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/compute/v1/projects/demo-proj/aggregated/machineTypes":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"items": map[string]any{
					"zones/asia-southeast1-b": map[string]any{"machineTypes": []map[string]any{{"name": "n1-standard-4"}}},
				},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/compute/v1/projects/demo-proj/aggregated/acceleratorTypes":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"items": map[string]any{
					"zones/asia-southeast1-b": map[string]any{
						"acceleratorTypes": []map[string]any{
							{"name": "nvidia-tesla-t4", "maximumCardsPerInstance": 4},
						},
					},
				},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/compute/v1/projects/demo-proj/zones/asia-southeast1-b/instances":
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("decode instance create payload: %v", err)
			}
			mu.Lock()
			createdPayload = body
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"name": "op-create", "status": "RUNNING"})
		case r.Method == http.MethodGet && r.URL.Path == "/compute/v1/projects/demo-proj/zones/asia-southeast1-b/operations/op-create":
			_ = json.NewEncoder(w).Encode(map[string]any{"name": "op-create", "status": "DONE"})
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.String())
			http.Error(w, "unexpected request", http.StatusNotFound)
		}
	}))
	defer srv.Close()

	c := newTestGCPClient(t, srv, "asia-southeast1", "")
	env := &config.Env{
		Values: map[string]string{
			"GCP_INSTANCE_NAME": "cloudrig-box",
			"GCP_MACHINE_TYPE":  "n1-standard-4",
			"GCP_GPU_TYPE":      "nvidia-tesla-t4",
			"GCP_GPU_COUNT":     "8",
			"GCP_DISK_GB":       "60",
			"GCP_GAMES_DISK_GB": "0",
			"GCP_DISK_TYPE":     "pd-balanced",
			"GCP_NETWORK_TIER":  "PREMIUM",
			"VM_OS_MODE":        "linux",
		},
	}

	if err := c.CreateInstance(context.Background(), env); err != nil {
		t.Fatalf("CreateInstance failed: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	for _, p := range paths {
		if strings.Contains(p, "/zones/asia-southeast1-b/acceleratorTypes") {
			t.Fatalf("unexpected duplicate accelerator lookup: %s", p)
		}
	}
	accels, ok := createdPayload["guestAccelerators"].([]any)
	if !ok || len(accels) != 1 {
		t.Fatalf("unexpected guestAccelerators: %#v", createdPayload["guestAccelerators"])
	}
	accelMap := accels[0].(map[string]any)
	if got := int(accelMap["acceleratorCount"].(float64)); got != 4 {
		t.Fatalf("acceleratorCount = %d, want 4 (clamped to MaxCards)", got)
	}
}

func TestCreateInstancePreSetZoneUsesTargetedAcceleratorLookup(t *testing.T) {
	var (
		mu             sync.Mutex
		sawTargetedGet bool
		createdPayload map[string]any
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/compute/v1/projects/demo-proj/zones/asia-southeast1-b/acceleratorTypes/nvidia-tesla-t4":
			mu.Lock()
			sawTargetedGet = true
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"name":                    "nvidia-tesla-t4",
				"description":             "NVIDIA T4",
				"maximumCardsPerInstance": 2,
			})
		case r.Method == http.MethodPost && r.URL.Path == "/compute/v1/projects/demo-proj/zones/asia-southeast1-b/instances":
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("decode instance create payload: %v", err)
			}
			mu.Lock()
			createdPayload = body
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"name": "op-create", "status": "RUNNING"})
		case r.Method == http.MethodGet && r.URL.Path == "/compute/v1/projects/demo-proj/zones/asia-southeast1-b/operations/op-create":
			_ = json.NewEncoder(w).Encode(map[string]any{"name": "op-create", "status": "DONE"})
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.String())
			http.Error(w, "unexpected request", http.StatusNotFound)
		}
	}))
	defer srv.Close()

	c := newTestGCPClient(t, srv, "asia-southeast1", "asia-southeast1-b")
	env := &config.Env{
		Values: map[string]string{
			"GCP_INSTANCE_NAME": "cloudrig-box",
			"GCP_MACHINE_TYPE":  "n1-standard-4",
			"GCP_GPU_TYPE":      "nvidia-tesla-t4",
			"GCP_GPU_COUNT":     "6",
			"GCP_DISK_GB":       "60",
			"GCP_GAMES_DISK_GB": "0",
			"GCP_DISK_TYPE":     "pd-balanced",
			"GCP_NETWORK_TIER":  "PREMIUM",
			"VM_OS_MODE":        "linux",
		},
	}

	if err := c.CreateInstance(context.Background(), env); err != nil {
		t.Fatalf("CreateInstance failed: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if !sawTargetedGet {
		t.Fatal("expected targeted GET /zones/asia-southeast1-b/acceleratorTypes/nvidia-tesla-t4")
	}
	accels := createdPayload["guestAccelerators"].([]any)
	accelMap := accels[0].(map[string]any)
	if got := int(accelMap["acceleratorCount"].(float64)); got != 2 {
		t.Fatalf("acceleratorCount = %d, want 2 (clamped to MaxCards)", got)
	}
}
