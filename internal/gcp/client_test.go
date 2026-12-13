package gcp

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/skyzea1/cloudrig-slint/internal/config"
)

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
}

func newMockGCPClient(t *testing.T, handler http.HandlerFunc) (*Client, *httptest.Server) {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	c := &Client{
		Project:      "test-proj",
		HTTP:         srv.Client(),
		baseURL:      srv.URL,
		pollInterval: 5 * time.Millisecond,
	}
	c.setToken("test-token", time.Now().Add(time.Hour))
	return c, srv
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func TestDoJSONReturnsTyped404Error(t *testing.T) {
	c, _ := newMockGCPClient(t, func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"error":{"code":404,"message":"not found"}}`, http.StatusNotFound)
	})
	code, err := c.doJSON(context.Background(), http.MethodGet, c.apiBaseURL()+"/projects/test-proj/zones/us-central1-a/instances/missing", nil, nil)
	if code != http.StatusNotFound {
		t.Fatalf("status code = %d, want 404", code)
	}
	if err == nil {
		t.Fatalf("expected non-nil error on HTTP 404")
	}
	if !IsNotFound(err) {
		t.Fatalf("expected IsNotFound(err) == true, got false (err=%v)", err)
	}
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusNotFound {
		t.Fatalf("expected *APIError with StatusCode 404, got %T %v", err, err)
	}
}

func TestZonalURLRejectsEmptyZone(t *testing.T) {
	var hits int
	c, _ := newMockGCPClient(t, func(w http.ResponseWriter, r *http.Request) {
		hits++
		w.WriteHeader(http.StatusOK)
	})
	c.Zone = ""
	if _, err := c.zonalURL("instances/%s", "cloudrig-box"); err == nil {
		t.Fatalf("expected error from zonalURL with empty zone")
	}
	if _, err := c.EnsureGamesDisk(context.Background(), "cloudrig-box", 100, "pd-balanced"); err == nil {
		t.Fatalf("expected EnsureGamesDisk to reject empty zone")
	}
	if hits != 0 {
		t.Fatalf("expected 0 HTTP requests when zone is empty, got %d", hits)
	}
}

func TestWaitOpAndWaitGlobalOpRejectEmptyNameAndFailFastOn404(t *testing.T) {
	var hits int
	c, _ := newMockGCPClient(t, func(w http.ResponseWriter, r *http.Request) {
		hits++
		http.Error(w, "operation not found", http.StatusNotFound)
	})
	c.Zone = "asia-southeast1-b"

	if err := c.waitOp(context.Background(), ""); err == nil {
		t.Fatalf("waitOp should reject empty operation name")
	}
	if err := c.waitGlobalOp(context.Background(), "   "); err == nil {
		t.Fatalf("waitGlobalOp should reject empty operation name")
	}
	if hits != 0 {
		t.Fatalf("expected 0 HTTP hits for empty operation names, got %d", hits)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	err := c.waitOp(ctx, "op-missing")
	if !IsNotFound(err) {
		t.Fatalf("waitOp on 404: expected typed 404 error, got %v", err)
	}
	err = c.waitGlobalOp(ctx, "global-op-missing")
	if !IsNotFound(err) {
		t.Fatalf("waitGlobalOp on 404: expected typed 404 error, got %v", err)
	}
	if hits != 2 {
		t.Fatalf("expected exactly 2 HTTP hits (no retry/polling on 404), got %d", hits)
	}
}

func TestMutatorsFailImmediatelyOn404(t *testing.T) {
	var hits int
	c, _ := newMockGCPClient(t, func(w http.ResponseWriter, r *http.Request) {
		hits++
		switch r.URL.Path {
		case "/projects/test-proj/zones/us-central1-a/instances/box":
			if r.Method == http.MethodGet {
				writeJSON(w, http.StatusOK, map[string]any{
					"name":   "box",
					"status": "TERMINATED",
				})
				return
			}
		case "/projects/test-proj/zones/us-central1-a/disks/box-games":
			if r.Method == http.MethodGet {
				writeJSON(w, http.StatusOK, map[string]any{
					"name":   "box-games",
					"sizeGb": "100",
				})
				return
			}
		}
		http.Error(w, "not found", http.StatusNotFound)
	})
	c.Zone = "us-central1-a"
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	if err := c.StartInstance(ctx, "box"); !IsNotFound(err) {
		t.Fatalf("StartInstance on 404: got %v, want typed 404", err)
	}
	if err := c.StopInstance(ctx, "box"); !IsNotFound(err) {
		t.Fatalf("StopInstance on 404: got %v, want typed 404", err)
	}

	env := &config.Env{Values: map[string]string{
		"GCP_INSTANCE_NAME": "box",
		"GCP_MACHINE_TYPE":  "g2-standard-4",
		"GCP_DISK_GB":       "60",
		"GCP_GAMES_DISK_GB": "100",
		"GCP_DISK_TYPE":     "pd-balanced",
		"GCP_NETWORK_TIER":  "STANDARD",
		"GCP_SPOT":          "1",
		"VM_OS_MODE":        "linux",
	}}
	if err := c.CreateInstance(ctx, env); !IsNotFound(err) {
		t.Fatalf("CreateInstance on 404: got %v, want typed 404", err)
	}
	if _, err := c.CreateImageFromBootDisk(ctx, "box", "img-test"); !IsNotFound(err) {
		t.Fatalf("CreateImageFromBootDisk on 404: got %v, want typed 404", err)
	}
}

func TestDeleteInstanceAndDiskWithEmptyZone(t *testing.T) {
	t.Run("resolves zone from aggregated inventory and deletes", func(t *testing.T) {
		var mu sync.Mutex
		var paths []string
		c, _ := newMockGCPClient(t, func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			paths = append(paths, r.Method+" "+r.URL.Path)
			mu.Unlock()
			if strings.Contains(r.URL.Path, "/zones//") {
				t.Errorf("malformed empty-zone URL sent: %s", r.URL.Path)
			}
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/projects/test-proj/aggregated/instances":
				writeJSON(w, http.StatusOK, map[string]any{
					"items": map[string]any{
						"zones/asia-southeast1-b": map[string]any{
							"instances": []map[string]any{{"name": "cloudrig-box", "status": "RUNNING"}},
						},
					},
				})
			case r.Method == http.MethodDelete && r.URL.Path == "/projects/test-proj/zones/asia-southeast1-b/instances/cloudrig-box":
				writeJSON(w, http.StatusOK, map[string]any{"name": "op-del-vm"})
			case r.Method == http.MethodGet && r.URL.Path == "/projects/test-proj/zones/asia-southeast1-b/operations/op-del-vm":
				writeJSON(w, http.StatusOK, map[string]any{"name": "op-del-vm", "status": "DONE"})
			case r.Method == http.MethodGet && r.URL.Path == "/projects/test-proj/aggregated/disks":
				writeJSON(w, http.StatusOK, map[string]any{
					"items": map[string]any{
						"zones/asia-southeast1-c": map[string]any{
							"disks": []map[string]any{{"name": "cloudrig-box-games", "sizeGb": "100"}},
						},
					},
				})
			case r.Method == http.MethodDelete && r.URL.Path == "/projects/test-proj/zones/asia-southeast1-c/disks/cloudrig-box-games":
				writeJSON(w, http.StatusOK, map[string]any{"name": "op-del-disk"})
			case r.Method == http.MethodGet && r.URL.Path == "/projects/test-proj/zones/asia-southeast1-c/operations/op-del-disk":
				writeJSON(w, http.StatusOK, map[string]any{"name": "op-del-disk", "status": "DONE"})
			default:
				http.Error(w, "unexpected request: "+r.Method+" "+r.URL.Path, http.StatusNotFound)
			}
		})

		c.Zone = ""
		if err := c.DeleteInstance(context.Background(), "cloudrig-box"); err != nil {
			t.Fatalf("DeleteInstance failed: %v", err)
		}
		if c.Zone != "asia-southeast1-b" {
			t.Fatalf("expected resolved VM zone asia-southeast1-b, got %q", c.Zone)
		}

		// Reset zone to test independent disk resolution
		c.Zone = ""
		if err := c.DeleteDisk(context.Background(), "cloudrig-box-games"); err != nil {
			t.Fatalf("DeleteDisk failed: %v", err)
		}
		if c.Zone != "asia-southeast1-c" {
			t.Fatalf("expected resolved disk zone asia-southeast1-c, got %q", c.Zone)
		}
	})

	t.Run("missing resource in any zone succeeds without malformed URL", func(t *testing.T) {
		var sawDelete bool
		c, _ := newMockGCPClient(t, func(w http.ResponseWriter, r *http.Request) {
			if strings.Contains(r.URL.Path, "/zones//") {
				t.Errorf("malformed empty-zone URL sent: %s", r.URL.Path)
			}
			if r.Method == http.MethodDelete {
				sawDelete = true
			}
			writeJSON(w, http.StatusOK, map[string]any{"items": map[string]any{}})
		})

		c.Zone = ""
		if err := c.DeleteInstance(context.Background(), "nonexistent"); err != nil {
			t.Fatalf("DeleteInstance missing resource returned error: %v", err)
		}
		if err := c.DeleteDisk(context.Background(), "nonexistent-games"); err != nil {
			t.Fatalf("DeleteDisk missing resource returned error: %v", err)
		}
		if sawDelete {
			t.Fatalf("expected no DELETE request when resource does not exist in inventory")
		}
	})
}

func TestEmptyZoneResolutionAcrossLifecycleMethods(t *testing.T) {
	c, _ := newMockGCPClient(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/zones//") {
			t.Errorf("malformed empty-zone URL sent: %s", r.URL.Path)
		}
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/projects/test-proj/aggregated/instances":
			writeJSON(w, http.StatusOK, map[string]any{
				"items": map[string]any{
					"zones/asia-southeast1-b": map[string]any{
						"instances": []map[string]any{{"name": "cloudrig-box", "status": "TERMINATED"}},
					},
				},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/projects/test-proj/aggregated/disks":
			writeJSON(w, http.StatusOK, map[string]any{
				"items": map[string]any{
					"zones/asia-southeast1-b": map[string]any{
						"disks": []map[string]any{{"name": "cloudrig-box-games", "sizeGb": "100"}},
					},
				},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/projects/test-proj/zones":
			writeJSON(w, http.StatusOK, map[string]any{
				"items": []map[string]any{
					{"name": "us-central1-a", "status": "UP"},
					{"name": "asia-southeast1-a", "status": "UP"},
				},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/projects/test-proj/zones/asia-southeast1-b/instances/cloudrig-box/start":
			writeJSON(w, http.StatusOK, map[string]any{"name": "op-start"})
		case r.Method == http.MethodPost && r.URL.Path == "/projects/test-proj/zones/asia-southeast1-b/instances/cloudrig-box/stop":
			writeJSON(w, http.StatusOK, map[string]any{"name": "op-stop"})
		case r.Method == http.MethodGet && r.URL.Path == "/projects/test-proj/zones/asia-southeast1-b/instances/cloudrig-box/serialPort":
			writeJSON(w, http.StatusOK, map[string]any{"contents": "boot log line"})
		case r.Method == http.MethodGet && r.URL.Path == "/projects/test-proj/zones/asia-southeast1-b/disks/cloudrig-box-games":
			writeJSON(w, http.StatusOK, map[string]any{"name": "cloudrig-box-games", "sizeGb": "100"})
		case r.Method == http.MethodPost && r.URL.Path == "/projects/test-proj/zones/asia-southeast1-b/disks/cloudrig-box-games/resize":
			writeJSON(w, http.StatusOK, map[string]any{"name": "op-resize"})
		case r.Method == http.MethodPost && r.URL.Path == "/projects/test-proj/zones/asia-southeast1-b/disks/cloudrig-box-games/createSnapshot":
			writeJSON(w, http.StatusOK, map[string]any{"name": "op-snap"})
		case r.Method == http.MethodPost && r.URL.Path == "/projects/test-proj/zones/asia-southeast1-a/disks":
			writeJSON(w, http.StatusOK, map[string]any{"name": "op-restore"})
		case r.Method == http.MethodGet && r.URL.Path == "/projects/test-proj/regions/asia-southeast1/resourcePolicies/cloudrig-box-daily-stop":
			http.Error(w, "not found", http.StatusNotFound)
		case r.Method == http.MethodPost && r.URL.Path == "/projects/test-proj/regions/asia-southeast1/resourcePolicies":
			writeJSON(w, http.StatusOK, map[string]any{"name": "op-policy"})
		case r.Method == http.MethodPost && r.URL.Path == "/projects/test-proj/zones/asia-southeast1-b/instances/cloudrig-box/addResourcePolicies":
			writeJSON(w, http.StatusOK, map[string]any{"name": "op-attach"})
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/operations/"):
			writeJSON(w, http.StatusOK, map[string]any{"name": "op", "status": "DONE"})
		default:
			http.Error(w, "unexpected request: "+r.Method+" "+r.URL.Path, http.StatusNotFound)
		}
	})
	ctx := context.Background()

	c.Zone = ""
	if err := c.StartInstance(ctx, "cloudrig-box"); err != nil || c.Zone != "asia-southeast1-b" {
		t.Fatalf("StartInstance: err=%v zone=%q", err, c.Zone)
	}

	c.Zone = ""
	if err := c.StopInstance(ctx, "cloudrig-box"); err != nil || c.Zone != "asia-southeast1-b" {
		t.Fatalf("StopInstance: err=%v zone=%q", err, c.Zone)
	}

	c.Zone = ""
	out, err := c.GetSerialPortOutput(ctx, "cloudrig-box")
	if err != nil || out != "boot log line" || c.Zone != "asia-southeast1-b" {
		t.Fatalf("GetSerialPortOutput: err=%v out=%q zone=%q", err, out, c.Zone)
	}

	c.Zone = ""
	if err := c.ResizeDisk(ctx, "cloudrig-box-games", 200); err != nil || c.Zone != "asia-southeast1-b" {
		t.Fatalf("ResizeDisk: err=%v zone=%q", err, c.Zone)
	}

	c.Zone = ""
	snap, err := c.CreateGamesSnapshot(ctx, "cloudrig-box")
	if err != nil || snap == "" || c.Zone != "asia-southeast1-b" {
		t.Fatalf("CreateGamesSnapshot: err=%v snap=%q zone=%q", err, snap, c.Zone)
	}

	c.Zone = ""
	c.Region = "asia-southeast1"
	ref, err := c.RestoreGamesDiskFromSnapshot(ctx, "cloudrig-box", "snap-1", 150, "pd-balanced")
	if err != nil || ref != "zones/asia-southeast1-a/disks/cloudrig-box-games" || c.Zone != "asia-southeast1-a" {
		t.Fatalf("RestoreGamesDiskFromSnapshot: err=%v ref=%q zone=%q", err, ref, c.Zone)
	}

	c.Zone = ""
	c.Region = ""
	if err := c.AttachDailyStopSchedule(ctx, "cloudrig-box", "0 4 * * *", "Asia/Kuala_Lumpur"); err != nil || c.Zone != "asia-southeast1-b" {
		t.Fatalf("AttachDailyStopSchedule: err=%v zone=%q", err, c.Zone)
	}
}

func TestRegionPreferenceAndMultiZoneAmbiguity(t *testing.T) {
	c, _ := newMockGCPClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/projects/test-proj/aggregated/instances":
			writeJSON(w, http.StatusOK, map[string]any{
				"items": map[string]any{
					"zones/us-central1-a": map[string]any{
						"instances": []map[string]any{{"name": "dup-vm", "status": "RUNNING"}},
					},
					"zones/asia-southeast1-b": map[string]any{
						"instances": []map[string]any{{"name": "dup-vm", "status": "RUNNING"}},
					},
				},
			})
		case "/projects/test-proj/aggregated/disks":
			writeJSON(w, http.StatusOK, map[string]any{
				"items": map[string]any{
					"zones/asia-southeast1-a": map[string]any{
						"disks": []map[string]any{{"name": "dup-disk", "sizeGb": "100"}},
					},
					"zones/asia-southeast1-b": map[string]any{
						"disks": []map[string]any{{"name": "dup-disk", "sizeGb": "100"}},
					},
				},
			})
		default:
			http.Error(w, "unexpected: "+r.URL.Path, http.StatusNotFound)
		}
	})

	// Region prefers matching zone across regions
	c.Zone = ""
	c.Region = "asia-southeast1"
	zone, found, err := c.resolveInstanceZone(context.Background(), "dup-vm")
	if err != nil || !found || zone != "asia-southeast1-b" {
		t.Fatalf("expected regional preference asia-southeast1-b, got zone=%q found=%v err=%v", zone, found, err)
	}

	// Without region disambiguation, duplicate instance across zones returns ambiguity error listing both zones
	c.Zone = ""
	c.Region = ""
	err = c.StopInstance(context.Background(), "dup-vm")
	if err == nil {
		t.Fatalf("expected ambiguity error for duplicate instance across zones")
	}
	if !strings.Contains(err.Error(), "asia-southeast1-b") || !strings.Contains(err.Error(), "us-central1-a") {
		t.Fatalf("ambiguity error should list matching zones, got: %v", err)
	}

	// Duplicate disk within the same region returns ambiguity error listing both zones
	c.Zone = ""
	c.Region = "asia-southeast1"
	err = c.DeleteDisk(context.Background(), "dup-disk")
	if err == nil {
		t.Fatalf("expected ambiguity error for duplicate disk in same region")
	}
	if !strings.Contains(err.Error(), "asia-southeast1-a") || !strings.Contains(err.Error(), "asia-southeast1-b") {
		t.Fatalf("ambiguity error should list matching zones, got: %v", err)
	}
}

func TestReadAndDeleteCallersHandleTyped404(t *testing.T) {
	var createdDisk, createdPolicy bool
	c, _ := newMockGCPClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/projects/test-proj/zones/us-central1-a/instances/missing":
			http.Error(w, "not found", http.StatusNotFound)
		case r.Method == http.MethodGet && r.URL.Path == "/projects/test-proj/zones/us-central1-a/disks/box-games":
			http.Error(w, "not found", http.StatusNotFound)
		case r.Method == http.MethodPost && r.URL.Path == "/projects/test-proj/zones/us-central1-a/disks":
			createdDisk = true
			writeJSON(w, http.StatusOK, map[string]any{"name": "op-create-disk"})
		case r.Method == http.MethodGet && r.URL.Path == "/projects/test-proj/zones/us-central1-a/operations/op-create-disk":
			writeJSON(w, http.StatusOK, map[string]any{"name": "op-create-disk", "status": "DONE"})
		case r.Method == http.MethodGet && r.URL.Path == "/projects/test-proj/regions/us-central1/resourcePolicies/box-daily-stop":
			http.Error(w, "not found", http.StatusNotFound)
		case r.Method == http.MethodPost && r.URL.Path == "/projects/test-proj/regions/us-central1/resourcePolicies":
			createdPolicy = true
			writeJSON(w, http.StatusOK, map[string]any{"name": "op-create-policy"})
		case r.Method == http.MethodDelete && r.URL.Path == "/projects/test-proj/zones/us-central1-a/instances/missing":
			http.Error(w, "not found", http.StatusNotFound)
		case r.Method == http.MethodDelete && r.URL.Path == "/projects/test-proj/zones/us-central1-a/disks/missing":
			http.Error(w, "not found", http.StatusNotFound)
		case r.Method == http.MethodDelete && r.URL.Path == "/projects/test-proj/global/snapshots/missing":
			http.Error(w, "not found", http.StatusNotFound)
		case r.Method == http.MethodDelete && r.URL.Path == "/projects/test-proj/regions/us-central1/resourcePolicies/missing-daily-stop":
			http.Error(w, "not found", http.StatusNotFound)
		default:
			http.Error(w, "unexpected: "+r.Method+" "+r.URL.Path, http.StatusInternalServerError)
		}
	})
	c.Zone = "us-central1-a"
	c.Region = "us-central1"
	ctx := context.Background()

	st, err := c.GetStatus(ctx, "missing")
	if err != nil || st.Exists || st.Status != "NOT_FOUND" {
		t.Fatalf("GetStatus on 404: st=%+v err=%v", st, err)
	}
	if _, err := c.EnsureGamesDisk(ctx, "box", 100, "pd-balanced"); err != nil || !createdDisk {
		t.Fatalf("EnsureGamesDisk on 404: err=%v createdDisk=%v", err, createdDisk)
	}
	if _, err := c.EnsureDailyStopSchedule(ctx, "box", "0 4 * * *", "UTC"); err != nil || !createdPolicy {
		t.Fatalf("EnsureDailyStopSchedule on 404: err=%v createdPolicy=%v", err, createdPolicy)
	}
	if err := c.DeleteInstance(ctx, "missing"); err != nil {
		t.Fatalf("DeleteInstance on 404: err=%v", err)
	}
	if err := c.DeleteDisk(ctx, "missing"); err != nil {
		t.Fatalf("DeleteDisk on 404: err=%v", err)
	}
	if err := c.DeleteSnapshot(ctx, "missing"); err != nil {
		t.Fatalf("DeleteSnapshot on 404: err=%v", err)
	}
	if err := c.DeleteDailyStopSchedule(ctx, "missing"); err != nil {
		t.Fatalf("DeleteDailyStopSchedule on 404: err=%v", err)
	}
}
