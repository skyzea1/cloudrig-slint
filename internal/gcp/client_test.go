package gcp

import (
	"context"
	"io"
	"net/http"
	"os"
	"strings"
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

func TestWindowsWatchdogInjectedInBootAndBootstrapScripts(t *testing.T) {
	env := &config.Env{
		Values: map[string]string{
			"TAILSCALE_AUTH_KEY":     "tskey-test",
			"TAILSCALE_HOSTNAME":     "win-box",
			"GAME_IDLE_MIN":          "25",
			"GAME_MAX_SESSION_HOURS": "8",
		},
	}
	for name, script := range map[string]string{
		"BuildWindowsBootScript":      BuildWindowsBootScript(env),
		"BuildWindowsBootstrapScript": BuildWindowsBootstrapScript(env),
	} {
		for _, want := range []string{
			"IDLE_LIMIT=25",
			"MAX_SESSION_HOURS=8",
			"BOOT_GRACE=20",
			"$txThreshold = 204800",
			"$rxThreshold = 10485760",
			"appmanifest_*.acf",
			"($flags -band 1024)",
			"CloudRigIdleWatchdog",
			"/SC MINUTE /MO 1",
			"shutdown.exe /s /t 0 /f",
		} {
			if !strings.Contains(script, want) {
				t.Errorf("%s missing expected watchdog fragment %q", name, want)
			}
		}
		if strings.Contains(script, "</powershell>") {
			t.Errorf("%s must not contain closing </powershell> tag", name)
		}
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestGetStatusPopulatesHourlyCostAndLastStartTime(t *testing.T) {
	region := "test-region-pricing"
	zone := region + "-b"
	defer os.Remove(billingCachePath(region))

	saveBillingCache(region,
		map[string]float64{
			"nvidia-l4": 0.25,
			"g2_cpu":    0.02,
			"g2_ram":    0.005,
		},
		map[string]float64{
			"nvidia-l4": 0.70,
			"g2_cpu":    0.05,
			"g2_ram":    0.01,
		},
	)

	mockBody := `{
		"name": "cloudrig-box",
		"status": "RUNNING",
		"machineType": "https://compute.googleapis.com/compute/v1/projects/p/zones/test-region-pricing-b/machineTypes/g2-standard-4",
		"lastStartTimestamp": "2026-12-12T10:15:30.123-08:00",
		"scheduling": { "provisioningModel": "SPOT", "preemptible": true },
		"guestAccelerators": [{ "acceleratorType": "projects/p/zones/test-region-pricing-b/acceleratorTypes/nvidia-l4", "acceleratorCount": 1 }],
		"networkInterfaces": [{ "networkIP": "10.0.0.2", "accessConfigs": [{ "natIP": "34.1.2.3", "networkTier": "STANDARD" }] }]
	}`

	c := &Client{
		Project: "test-proj",
		Zone:    zone,
		Region:  region,
		HTTP: &http.Client{
			Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(strings.NewReader(mockBody)),
					Header:     make(http.Header),
				}, nil
			}),
		},
	}
	c.setToken("test-token", time.Now().Add(time.Hour))

	st, err := c.GetStatus(context.Background(), "cloudrig-box")
	if err != nil {
		t.Fatalf("GetStatus failed: %v", err)
	}
	if !st.Exists || st.Status != "RUNNING" {
		t.Fatalf("unexpected status: %+v", st)
	}
	// Expected Spot hourly: 1*0.25 (L4) + 4*0.02 (CPU) + 16*0.005 (RAM) = 0.25 + 0.08 + 0.08 = 0.41
	if st.EstHourlyUSD != 0.41 {
		t.Fatalf("EstHourlyUSD = %.2f, want 0.41", st.EstHourlyUSD)
	}
	if st.LastStartTime != "2026-12-12T18:15:30Z" {
		t.Fatalf("LastStartTime = %q, want 2026-12-12T18:15:30Z", st.LastStartTime)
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
