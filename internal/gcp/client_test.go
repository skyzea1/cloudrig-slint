package gcp

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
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

type fakeGCPOpts struct {
	zones             []string
	supportedZones    map[string]bool
	stockoutZones     map[string]bool
	existingDiskZone  string
	existingVMZone    string
	instanceName      string
}

type fakeGCPState struct {
	mu                     sync.Mutex
	createdInstancesZones  []string
	createdSchedulingModel []string
	createdDisks           []string
	deletedDisks           []string
	stoppedZones           []string
	deletedInstanceZones   []string
	snapshotZones          []string
	watchdogZones          []string
	disksPresent           map[string]bool // "zone/name" -> true
}

func newFakeGCPServer(t *testing.T, opts fakeGCPOpts) (*httptest.Server, *fakeGCPState) {
	t.Helper()
	st := &fakeGCPState{
		disksPresent: make(map[string]bool),
	}
	if opts.existingDiskZone != "" {
		st.disksPresent[opts.existingDiskZone+"/"+GamesDiskName(opts.instanceName)] = true
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		p := r.URL.Path
		st.mu.Lock()
		defer st.mu.Unlock()

		// List zones
		if r.Method == http.MethodGet && p == "/projects/test-proj/zones" {
			items := make([]map[string]string, 0, len(opts.zones))
			for _, z := range opts.zones {
				items = append(items, map[string]string{"name": z, "status": "UP"})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"items": items})
			return
		}

		// Machine types per zone
		if r.Method == http.MethodGet && strings.HasSuffix(p, "/machineTypes") {
			parts := strings.Split(p, "/")
			zone := parts[4]
			items := []map[string]any{}
			if opts.supportedZones == nil || opts.supportedZones[zone] {
				items = append(items, map[string]any{"name": "n1-standard-4", "guestCpus": 4, "memoryMb": 15360})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"items": items})
			return
		}

		// Accelerator types per zone
		if r.Method == http.MethodGet && strings.HasSuffix(p, "/acceleratorTypes") {
			parts := strings.Split(p, "/")
			zone := parts[4]
			items := []map[string]any{}
			if opts.supportedZones == nil || opts.supportedZones[zone] {
				items = append(items, map[string]any{"name": "nvidia-tesla-t4", "maximumCardsPerInstance": 4})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"items": items})
			return
		}

		// Aggregated disks
		if r.Method == http.MethodGet && p == "/projects/test-proj/aggregated/disks" {
			items := map[string]any{}
			for k := range st.disksPresent {
				z, dname, _ := strings.Cut(k, "/")
				items["zones/"+z] = map[string]any{
					"disks": []map[string]any{
						{"name": dname, "sizeGb": "100", "type": "zones/" + z + "/diskTypes/pd-balanced", "status": "READY"},
					},
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"items": items})
			return
		}

		// Aggregated instances
		if r.Method == http.MethodGet && p == "/projects/test-proj/aggregated/instances" {
			items := map[string]any{}
			if opts.existingVMZone != "" {
				items["zones/"+opts.existingVMZone] = map[string]any{
					"instances": []map[string]any{
						{
							"name":        opts.instanceName,
							"status":      "RUNNING",
							"machineType": "zones/" + opts.existingVMZone + "/machineTypes/n1-standard-4",
						},
					},
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"items": items})
			return
		}

		// Disks GET/POST/DELETE/createSnapshot
		if strings.Contains(p, "/disks") {
			parts := strings.Split(p, "/")
			zone := parts[4]
			if r.Method == http.MethodGet && len(parts) == 7 {
				diskName := parts[6]
				if st.disksPresent[zone+"/"+diskName] {
					_ = json.NewEncoder(w).Encode(map[string]any{"name": diskName, "sizeGb": "100", "status": "READY"})
					return
				}
				w.WriteHeader(http.StatusNotFound)
				return
			}
			if r.Method == http.MethodPost && len(parts) == 6 && parts[5] == "disks" {
				var body map[string]any
				_ = json.NewDecoder(r.Body).Decode(&body)
				diskName, _ := body["name"].(string)
				st.disksPresent[zone+"/"+diskName] = true
				st.createdDisks = append(st.createdDisks, zone+"/"+diskName)
				_ = json.NewEncoder(w).Encode(map[string]any{"name": "op-disk-create", "status": "DONE"})
				return
			}
			if r.Method == http.MethodDelete && len(parts) == 7 {
				diskName := parts[6]
				delete(st.disksPresent, zone+"/"+diskName)
				st.deletedDisks = append(st.deletedDisks, zone+"/"+diskName)
				_ = json.NewEncoder(w).Encode(map[string]any{"name": "op-disk-del", "status": "DONE"})
				return
			}
			if r.Method == http.MethodPost && strings.HasSuffix(p, "/createSnapshot") {
				st.snapshotZones = append(st.snapshotZones, zone)
				_ = json.NewEncoder(w).Encode(map[string]any{"name": "op-snap", "status": "DONE"})
				return
			}
		}

		// Resource policies (regional)
		if strings.Contains(p, "/resourcePolicies") {
			if r.Method == http.MethodGet {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"name": "op-policy", "status": "DONE"})
			return
		}

		// Instances POST/DELETE/stop/addResourcePolicies
		if strings.Contains(p, "/instances") {
			parts := strings.Split(p, "/")
			zone := parts[4]
			if r.Method == http.MethodPost && len(parts) == 6 && parts[5] == "instances" {
				var body map[string]any
				_ = json.NewDecoder(r.Body).Decode(&body)
				st.createdInstancesZones = append(st.createdInstancesZones, zone)
				if sched, ok := body["scheduling"].(map[string]any); ok {
					if pm, ok := sched["provisioningModel"].(string); ok {
						st.createdSchedulingModel = append(st.createdSchedulingModel, pm)
					}
				}
				if opts.stockoutZones[zone] {
					_ = json.NewEncoder(w).Encode(map[string]any{"name": "op-stockout-" + zone, "status": "RUNNING"})
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"name": "op-ok-" + zone, "status": "DONE"})
				return
			}
			if r.Method == http.MethodPost && strings.HasSuffix(p, "/stop") {
				st.stoppedZones = append(st.stoppedZones, zone)
				_ = json.NewEncoder(w).Encode(map[string]any{"name": "op-stop", "status": "DONE"})
				return
			}
			if r.Method == http.MethodDelete && len(parts) == 7 {
				st.deletedInstanceZones = append(st.deletedInstanceZones, zone)
				_ = json.NewEncoder(w).Encode(map[string]any{"name": "op-del", "status": "DONE"})
				return
			}
			if r.Method == http.MethodPost && strings.HasSuffix(p, "/addResourcePolicies") {
				st.watchdogZones = append(st.watchdogZones, zone)
				_ = json.NewEncoder(w).Encode(map[string]any{"name": "op-watchdog", "status": "DONE"})
				return
			}
		}

		// Operations polling
		if r.Method == http.MethodGet && strings.Contains(p, "/operations/") {
			opName := p[strings.LastIndex(p, "/")+1:]
			if strings.HasPrefix(opName, "op-stockout-") {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"name":   opName,
					"status": "DONE",
					"error": map[string]any{
						"errors": []map[string]string{
							{
								"code":    "ZONE_RESOURCE_POOL_EXHAUSTED",
								"message": "The zone does not have enough resources available to fulfill the request.",
							},
						},
					},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"name": opName, "status": "DONE"})
			return
		}

		w.WriteHeader(http.StatusNotFound)
	}))
	return srv, st
}

func newTestGCPClient(srv *httptest.Server, region, zone string) *Client {
	c := &Client{
		Project:      "test-proj",
		Region:       region,
		Zone:         zone,
		HTTP:         srv.Client(),
		BaseURL:      srv.URL,
		PollInterval: time.Millisecond,
	}
	c.setToken("fake-token", time.Now().Add(time.Hour))
	return c
}

func TestCreateInstanceMultiZoneFallbackAndEnvPersistence(t *testing.T) {
	srv, st := newFakeGCPServer(t, fakeGCPOpts{
		zones:        []string{"asia-southeast1-a", "asia-southeast1-b", "asia-southeast1-c"},
		stockoutZones: map[string]bool{"asia-southeast1-a": true},
		instanceName: "cloudrig-box",
	})
	defer srv.Close()

	envPath := filepath.Join(t.TempDir(), ".env")
	env := &config.Env{
		Path: envPath,
		Values: map[string]string{
			"GCP_PROJECT":       "test-proj",
			"GCP_REGION":        "asia-southeast1",
			"GCP_ZONE":          "",
			"GCP_INSTANCE_NAME": "cloudrig-box",
			"GCP_MACHINE_TYPE":  "n1-standard-4",
			"GCP_GPU_TYPE":      "nvidia-tesla-t4",
			"GCP_DISK_GB":       "60",
			"GCP_GAMES_DISK_GB": "100",
			"GCP_DISK_TYPE":     "pd-balanced",
			"GCP_NETWORK_TIER":  "STANDARD",
			"GCP_SPOT":          "1",
		},
	}

	c := newTestGCPClient(srv, "asia-southeast1", "")
	if err := c.CreateInstance(context.Background(), env); err != nil {
		t.Fatalf("CreateInstance failed: %v", err)
	}

	if c.Zone != "asia-southeast1-b" {
		t.Fatalf("expected winning zone asia-southeast1-b, got %q", c.Zone)
	}
	if len(st.createdInstancesZones) != 2 || st.createdInstancesZones[0] != "asia-southeast1-a" || st.createdInstancesZones[1] != "asia-southeast1-b" {
		t.Fatalf("unexpected creation attempts: %v", st.createdInstancesZones)
	}
	// Newly created empty games disk in failed zone asia-southeast1-a must be cleaned up.
	if len(st.deletedDisks) != 1 || st.deletedDisks[0] != "asia-southeast1-a/cloudrig-box-games" {
		t.Fatalf("expected cleanup of failed zone games disk, got deletedDisks=%v", st.deletedDisks)
	}
	// Winning zone must be persisted to .env.
	reloaded := config.Load(envPath)
	if got := reloaded.Get("GCP_ZONE"); got != "asia-southeast1-b" {
		t.Fatalf("expected persisted GCP_ZONE=asia-southeast1-b in .env, got %q", got)
	}
}

func TestCreateInstanceExistingGamesDiskZonePriorityAndWarning(t *testing.T) {
	srv, st := newFakeGCPServer(t, fakeGCPOpts{
		zones:            []string{"asia-southeast1-a", "asia-southeast1-b", "asia-southeast1-c"},
		stockoutZones:    map[string]bool{"asia-southeast1-c": true},
		existingDiskZone: "asia-southeast1-c",
		instanceName:     "cloudrig-box",
	})
	defer srv.Close()

	env := &config.Env{
		Values: map[string]string{
			"GCP_INSTANCE_NAME": "cloudrig-box",
			"GCP_MACHINE_TYPE":  "n1-standard-4",
			"GCP_GPU_TYPE":      "nvidia-tesla-t4",
			"GCP_DISK_GB":       "60",
			"GCP_GAMES_DISK_GB": "100",
			"GCP_DISK_TYPE":     "pd-balanced",
			"GCP_NETWORK_TIER":  "STANDARD",
			"GCP_SPOT":          "1",
		},
	}

	var warnings []string
	c := newTestGCPClient(srv, "asia-southeast1", "asia-southeast1-b")
	err := c.CreateInstanceWithOptions(context.Background(), env, CreateOptions{
		OnWarn: func(msg string) { warnings = append(warnings, msg) },
	})
	if err != nil {
		t.Fatalf("CreateInstanceWithOptions failed: %v", err)
	}
	// Existing games disk zone (c) must be tried first, then preferred zone (b).
	if len(st.createdInstancesZones) != 2 || st.createdInstancesZones[0] != "asia-southeast1-c" || st.createdInstancesZones[1] != "asia-southeast1-b" {
		t.Fatalf("expected [asia-southeast1-c, asia-southeast1-b], got %v", st.createdInstancesZones)
	}
	// Existing games disk in asia-southeast1-c must NOT be deleted!
	if len(st.deletedDisks) != 0 {
		t.Fatalf("existing games disk must not be deleted on stockout, got deletedDisks=%v", st.deletedDisks)
	}
	if len(warnings) == 0 || !strings.Contains(warnings[0], "asia-southeast1-c") {
		t.Fatalf("expected warning about existing games disk in asia-southeast1-c, got %v", warnings)
	}
}

func TestCreateInstanceAllZonesExhaustedNeverSwitchesToStandard(t *testing.T) {
	srv, st := newFakeGCPServer(t, fakeGCPOpts{
		zones: []string{"asia-southeast1-a", "asia-southeast1-b"},
		stockoutZones: map[string]bool{
			"asia-southeast1-a": true,
			"asia-southeast1-b": true,
		},
		instanceName: "cloudrig-box",
	})
	defer srv.Close()

	env := &config.Env{
		Values: map[string]string{
			"GCP_INSTANCE_NAME": "cloudrig-box",
			"GCP_MACHINE_TYPE":  "n1-standard-4",
			"GCP_GPU_TYPE":      "nvidia-tesla-t4",
			"GCP_DISK_GB":       "60",
			"GCP_GAMES_DISK_GB": "0",
			"GCP_DISK_TYPE":     "pd-balanced",
			"GCP_NETWORK_TIER":  "STANDARD",
			"GCP_SPOT":          "1",
		},
	}

	c := newTestGCPClient(srv, "asia-southeast1", "")
	err := c.CreateInstance(context.Background(), env)
	if err == nil {
		t.Fatalf("expected stockout error when all zones exhausted")
	}
	if !IsStockoutError(err) || !strings.Contains(err.Error(), "asia-southeast1-a") || !strings.Contains(err.Error(), "asia-southeast1-b") {
		t.Fatalf("expected exhausted zones in error, got: %v", err)
	}
	for _, m := range st.createdSchedulingModel {
		if m != "SPOT" {
			t.Fatalf("must never silently switch to STANDARD, got model %q", m)
		}
	}
}

func TestCreateInstanceForceOnDemandDoesNotMutateSpotSetting(t *testing.T) {
	srv, st := newFakeGCPServer(t, fakeGCPOpts{
		zones:        []string{"asia-southeast1-a"},
		instanceName: "cloudrig-box",
	})
	defer srv.Close()

	envPath := filepath.Join(t.TempDir(), ".env")
	env := &config.Env{
		Path: envPath,
		Values: map[string]string{
			"GCP_INSTANCE_NAME": "cloudrig-box",
			"GCP_MACHINE_TYPE":  "n1-standard-4",
			"GCP_GPU_TYPE":      "nvidia-tesla-t4",
			"GCP_DISK_GB":       "60",
			"GCP_GAMES_DISK_GB": "0",
			"GCP_DISK_TYPE":     "pd-balanced",
			"GCP_NETWORK_TIER":  "STANDARD",
			"GCP_SPOT":          "1",
		},
	}

	c := newTestGCPClient(srv, "asia-southeast1", "")
	err := c.CreateInstanceWithOptions(context.Background(), env, CreateOptions{ForceOnDemand: true})
	if err != nil {
		t.Fatalf("CreateInstanceWithOptions(ForceOnDemand) failed: %v", err)
	}
	if len(st.createdSchedulingModel) != 1 || st.createdSchedulingModel[0] != "STANDARD" {
		t.Fatalf("expected STANDARD scheduling model, got %v", st.createdSchedulingModel)
	}
	reloaded := config.Load(envPath)
	if got := reloaded.Get("GCP_SPOT"); got != "1" {
		t.Fatalf("GCP_SPOT in .env must remain 1 after one-shot --on-demand, got %q", got)
	}
}

func TestAnyZoneLifecycleCommandsResolveLiveZone(t *testing.T) {
	srv, st := newFakeGCPServer(t, fakeGCPOpts{
		zones:          []string{"asia-southeast1-a", "asia-southeast1-b"},
		existingVMZone: "asia-southeast1-b",
		instanceName:   "cloudrig-box",
	})
	defer srv.Close()

	// Stop with empty Zone (GCP_ZONE=Any)
	cStop := newTestGCPClient(srv, "asia-southeast1", "")
	if err := cStop.StopInstance(context.Background(), "cloudrig-box"); err != nil {
		t.Fatalf("StopInstance with empty zone failed: %v", err)
	}
	if len(st.stoppedZones) != 1 || st.stoppedZones[0] != "asia-southeast1-b" {
		t.Fatalf("expected stop in asia-southeast1-b, got %v", st.stoppedZones)
	}

	// Snapshot create with empty Zone
	cSnap := newTestGCPClient(srv, "asia-southeast1", "")
	if _, err := cSnap.CreateGamesSnapshot(context.Background(), "cloudrig-box"); err != nil {
		t.Fatalf("CreateGamesSnapshot with empty zone failed: %v", err)
	}
	if len(st.snapshotZones) != 1 || st.snapshotZones[0] != "asia-southeast1-b" {
		t.Fatalf("expected snapshot in asia-southeast1-b, got %v", st.snapshotZones)
	}

	// Watchdog attach with empty Zone
	cWatch := newTestGCPClient(srv, "asia-southeast1", "")
	if err := cWatch.AttachDailyStopSchedule(context.Background(), "cloudrig-box", "0 4 * * *", "Asia/Kuala_Lumpur"); err != nil {
		t.Fatalf("AttachDailyStopSchedule with empty zone failed: %v", err)
	}
	if len(st.watchdogZones) != 1 || st.watchdogZones[0] != "asia-southeast1-b" {
		t.Fatalf("expected watchdog attach in asia-southeast1-b, got %v", st.watchdogZones)
	}

	// Destroy with empty Zone
	cDel := newTestGCPClient(srv, "asia-southeast1", "")
	if err := cDel.DeleteInstance(context.Background(), "cloudrig-box"); err != nil {
		t.Fatalf("DeleteInstance with empty zone failed: %v", err)
	}
	if len(st.deletedInstanceZones) != 1 || st.deletedInstanceZones[0] != "asia-southeast1-b" {
		t.Fatalf("expected delete in asia-southeast1-b, got %v", st.deletedInstanceZones)
	}
}

