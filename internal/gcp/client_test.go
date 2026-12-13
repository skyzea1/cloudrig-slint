package gcp

import (
	"context"
	"encoding/json"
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
			"TAILSCALE_AUTH_KEY":     "tskey-auth-'evil'\nwhoami",
			"TAILSCALE_HOSTNAME":     "box'01\r\n",
			"GAME_IDLE_MIN":          "25",
			"GAME_MAX_SESSION_HOURS": "8",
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
	if !strings.Contains(script, `"IDLE_LIMIT":25,"MAX_SESSION_HOURS":8,"BOOT_GRACE":20`) {
		t.Fatalf("expected BuildWindowsBootScript to write updated watchdog.json, got:\n%s", script)
	}
}

func TestBuildWindowsBootstrapScriptInstallsWatchdog(t *testing.T) {
	env := &config.Env{
		Values: map[string]string{
			"TAILSCALE_AUTH_KEY":     "tskey-auth-test",
			"TAILSCALE_HOSTNAME":     "cloudrig-win",
			"SUNSHINE_USER":          "cloudrig",
			"SUNSHINE_PASS":          "pass",
			"GAME_IDLE_MIN":          "20",
			"GAME_MAX_SESSION_HOURS": "4",
		},
	}
	script := BuildWindowsBootstrapScript(env)
	required := []string{
		`watchdog.json`,
		`"IDLE_LIMIT":20,"MAX_SESSION_HOURS":4,"BOOT_GRACE":20`,
		`watchdog.ps1`,
		`schtasks /Create /TN 'CloudRigWatchdog' /SC MINUTE /MO 1 /RU SYSTEM /RL HIGHEST /F`,
		`$txThreshold = [int64]204800`,
		`$rxThreshold = [int64]10485760`,
		`-band 1024`,
		`$bootGrace = 20`,
		`shutdown.exe /s /t 0 /f`,
	}
	for _, want := range required {
		if !strings.Contains(script, want) {
			t.Errorf("BuildWindowsBootstrapScript missing %q", want)
		}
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

func newTestGCPClient(t *testing.T, handler http.HandlerFunc) *Client {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)

	origBase := computeBaseURL
	computeBaseURL = srv.URL
	t.Cleanup(func() { computeBaseURL = origBase })

	c := &Client{
		Project:        "demo-proj",
		Zone:           "asia-southeast1-b",
		Region:         "asia-southeast1",
		HTTP:           srv.Client(),
		opPollInterval: 5 * time.Millisecond,
	}
	c.setToken("test-token", time.Now().Add(time.Hour))
	return c
}

func TestEnsureDailyStopSchedulePollsRegionalOp(t *testing.T) {
	var mu sync.Mutex
	opPolls := 0
	created := false

	c := newTestGCPClient(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/projects/demo-proj/regions/asia-southeast1/resourcePolicies/cloudrig-box-daily-stop":
			w.WriteHeader(http.StatusNotFound)
		case r.Method == http.MethodPost && r.URL.Path == "/projects/demo-proj/regions/asia-southeast1/resourcePolicies":
			created = true
			_ = json.NewEncoder(w).Encode(map[string]any{"name": "op-create-1", "status": "RUNNING"})
		case r.Method == http.MethodGet && r.URL.Path == "/projects/demo-proj/regions/asia-southeast1/operations/op-create-1":
			opPolls++
			status := "RUNNING"
			if opPolls >= 2 {
				status = "DONE"
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"name": "op-create-1", "status": status})
		default:
			http.Error(w, "unexpected request: "+r.Method+" "+r.URL.Path, http.StatusBadRequest)
		}
	})

	ref, err := c.EnsureDailyStopSchedule(context.Background(), "cloudrig-box", "0 4 * * *", "Asia/Kuala_Lumpur")
	if err != nil {
		t.Fatalf("EnsureDailyStopSchedule failed: %v", err)
	}
	if !created {
		t.Fatalf("expected resourcePolicy POST")
	}
	if opPolls < 2 {
		t.Fatalf("expected regional operation to be polled until DONE, got %d polls", opPolls)
	}
	wantRef := "projects/demo-proj/regions/asia-southeast1/resourcePolicies/cloudrig-box-daily-stop"
	if ref != wantRef {
		t.Fatalf("got ref %q, want %q", ref, wantRef)
	}
}

func TestEnsureDailyStopScheduleRecreatesOnDrift(t *testing.T) {
	var calls []string
	c := newTestGCPClient(t, func(w http.ResponseWriter, r *http.Request) {
		calls = append(calls, r.Method+" "+r.URL.Path)
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/projects/demo-proj/regions/asia-southeast1/resourcePolicies/cloudrig-box-daily-stop":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"name": "cloudrig-box-daily-stop",
				"instanceSchedulePolicy": map[string]any{
					"timeZone":       "UTC",
					"vmStopSchedule": map[string]string{"schedule": "0 3 * * *"},
				},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/projects/demo-proj/zones/asia-southeast1-b/instances/cloudrig-box/removeResourcePolicies":
			_ = json.NewEncoder(w).Encode(map[string]any{"name": "op-detach-1", "status": "DONE"})
		case r.Method == http.MethodGet && r.URL.Path == "/projects/demo-proj/zones/asia-southeast1-b/operations/op-detach-1":
			_ = json.NewEncoder(w).Encode(map[string]any{"name": "op-detach-1", "status": "DONE"})
		case r.Method == http.MethodDelete && r.URL.Path == "/projects/demo-proj/regions/asia-southeast1/resourcePolicies/cloudrig-box-daily-stop":
			_ = json.NewEncoder(w).Encode(map[string]any{"name": "op-del-1", "status": "RUNNING"})
		case r.Method == http.MethodGet && r.URL.Path == "/projects/demo-proj/regions/asia-southeast1/operations/op-del-1":
			_ = json.NewEncoder(w).Encode(map[string]any{"name": "op-del-1", "status": "DONE"})
		case r.Method == http.MethodPost && r.URL.Path == "/projects/demo-proj/regions/asia-southeast1/resourcePolicies":
			_ = json.NewEncoder(w).Encode(map[string]any{"name": "op-create-2", "status": "RUNNING"})
		case r.Method == http.MethodGet && r.URL.Path == "/projects/demo-proj/regions/asia-southeast1/operations/op-create-2":
			_ = json.NewEncoder(w).Encode(map[string]any{"name": "op-create-2", "status": "DONE"})
		default:
			http.Error(w, "unexpected request: "+r.Method+" "+r.URL.Path, http.StatusBadRequest)
		}
	})

	if _, err := c.EnsureDailyStopSchedule(context.Background(), "cloudrig-box", "0 4 * * *", "Asia/Kuala_Lumpur"); err != nil {
		t.Fatalf("EnsureDailyStopSchedule drift recreate failed: %v", err)
	}
	joined := strings.Join(calls, "\n")
	for _, want := range []string{
		"POST /projects/demo-proj/zones/asia-southeast1-b/instances/cloudrig-box/removeResourcePolicies",
		"DELETE /projects/demo-proj/regions/asia-southeast1/resourcePolicies/cloudrig-box-daily-stop",
		"GET /projects/demo-proj/regions/asia-southeast1/operations/op-del-1",
		"POST /projects/demo-proj/regions/asia-southeast1/resourcePolicies",
		"GET /projects/demo-proj/regions/asia-southeast1/operations/op-create-2",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("expected call %q in sequence:\n%s", want, joined)
		}
	}
}

func TestCreateInstanceSurfacesScheduleError(t *testing.T) {
	c := newTestGCPClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/resourcePolicies/"):
			w.WriteHeader(http.StatusNotFound)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/resourcePolicies"):
			http.Error(w, `{"error":{"message":"permission denied"}}`, http.StatusForbidden)
		default:
			http.Error(w, "unexpected request: "+r.Method+" "+r.URL.Path, http.StatusBadRequest)
		}
	})

	env := &config.Env{
		Values: map[string]string{
			"GCP_INSTANCE_NAME":      "cloudrig-box",
			"GCP_MACHINE_TYPE":       "g2-standard-4",
			"GCP_GPU_TYPE":           "nvidia-l4",
			"GCP_DISK_GB":            "60",
			"GCP_GAMES_DISK_GB":      "0",
			"GCP_DISK_TYPE":          "pd-balanced",
			"GCP_NETWORK_TIER":       "STANDARD",
			"GCP_SPOT":               "1",
			"VM_OS_MODE":             "linux",
			"GAME_IDLE_MIN":          "15",
			"GAME_MAX_SESSION_HOURS": "6",
			"GCP_DAILY_STOP_CRON":    "0 4 * * *",
			"GCP_TIMEZONE":           "Asia/Kuala_Lumpur",
		},
	}

	err := c.CreateInstance(context.Background(), env)
	if err == nil {
		t.Fatalf("expected CreateInstance to surface schedule creation failure, got nil")
	}
	if !strings.Contains(err.Error(), "configure GCP daily stop schedule") {
		t.Fatalf("unexpected error: %v", err)
	}
}

