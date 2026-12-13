package gcp

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/skyzea1/cloudrig-slint/internal/config"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func jsonResponse(status int, body any) *http.Response {
	var data []byte
	if body != nil {
		data, _ = json.Marshal(body)
	}
	return &http.Response{
		StatusCode: status,
		Header:     make(http.Header),
		Body:       io.NopCloser(bytes.NewReader(data)),
	}
}

func newTestClient(fn roundTripFunc) *Client {
	c := &Client{
		Project:        "test-proj",
		Zone:           "us-central1-a",
		Region:         "us-central1",
		HTTP:           &http.Client{Transport: fn},
		opPollInterval: time.Millisecond,
	}
	c.setToken("test-token", time.Now().Add(time.Hour))
	return c
}

func TestBuildWindowsBootScriptEscaping(t *testing.T) {
	env := &config.Env{
		Values: map[string]string{
			"TAILSCALE_AUTH_KEY":     "tskey-auth-'evil'\nwhoami",
			"TAILSCALE_HOSTNAME":     "box'01\r\n",
			"GAME_IDLE_MIN":          "25'; calc.exe; '\nwhoami",
			"GAME_MAX_SESSION_HOURS": "8'\r\nRestart-Computer",
		},
	}
	script := BuildWindowsBootScript(env)
	if strings.Contains(script, "\nwhoami") || strings.Contains(script, "\nRestart-Computer") {
		t.Fatalf("newline injection was not stripped:\n%s", script)
	}
	if !strings.Contains(script, "--authkey='tskey-auth-''evil''whoami'") {
		t.Fatalf("expected single quotes escaped in authkey, got:\n%s", script)
	}
	if !strings.Contains(script, "--hostname='box''01'") {
		t.Fatalf("expected single quotes escaped in hostname, got:\n%s", script)
	}
	if !strings.Contains(script, "$wdIdleRaw = '25''; calc.exe; ''whoami'") {
		t.Fatalf("expected single quotes escaped in GAME_IDLE_MIN, got:\n%s", script)
	}
	if !strings.Contains(script, "$wdMaxRaw = '8''Restart-Computer'") {
		t.Fatalf("expected single quotes escaped in GAME_MAX_SESSION_HOURS, got:\n%s", script)
	}
	if !strings.Contains(script, "watchdog.json") {
		t.Fatalf("expected BuildWindowsBootScript to refresh watchdog.json, got:\n%s", script)
	}
}

func TestBuildWindowsBootstrapScriptWatchdog(t *testing.T) {
	env := &config.Env{
		Values: map[string]string{
			"TAILSCALE_AUTH_KEY":     "tskey-auth-123",
			"TAILSCALE_HOSTNAME":     "cloudrig-win",
			"SUNSHINE_USER":          "gamer",
			"SUNSHINE_PASS":          "secret",
			"GAME_IDLE_MIN":          "20'; evil\n",
			"GAME_MAX_SESSION_HOURS": "4'\r\n",
		},
	}
	script := BuildWindowsBootstrapScript(env)

	required := []string{
		"$wdIdleRaw = '20''; evil'",
		"$wdMaxRaw = '4'''",
		"BootGraceMin = 20",
		"watchdog.json",
		"watchdog.ps1",
		"schtasks /Create /TN 'CloudRigWatchdog' /SC MINUTE /MO 1 /RU SYSTEM /RL HIGHEST /F",
		"if ($maxHours -gt 0 -and $uptimeSec -ge ($maxHours * 3600))",
		"if ($uptimeMin -lt $bootGrace)",
		"Get-NetAdapterStatistics",
		"*Tailscale*",
		"shutdown.exe /s /t 0 /f /c 'cloudrig max session cap'",
		"shutdown.exe /s /t 0 /f /c 'cloudrig idle watchdog'",
	}
	for _, want := range required {
		if !strings.Contains(script, want) {
			t.Fatalf("expected Windows bootstrap script to contain %q", want)
		}
	}
	if strings.Contains(script, "20'; evil\n") {
		t.Fatalf("unescaped newline/quote found in bootstrap script")
	}
}

func TestWaitRegionalOpPollingAndErrors(t *testing.T) {
	t.Run("polls until DONE", func(t *testing.T) {
		polls := 0
		c := newTestClient(func(req *http.Request) (*http.Response, error) {
			if req.Method != http.MethodGet || req.URL.Path != "/compute/v1/projects/test-proj/regions/us-central1/operations/op-reg-1" {
				t.Fatalf("unexpected request: %s %s", req.Method, req.URL.Path)
			}
			polls++
			if polls < 3 {
				return jsonResponse(http.StatusOK, map[string]any{"name": "op-reg-1", "status": "RUNNING"}), nil
			}
			return jsonResponse(http.StatusOK, map[string]any{"name": "op-reg-1", "status": "DONE"}), nil
		})
		if err := c.waitRegionalOp(context.Background(), "op-reg-1"); err != nil {
			t.Fatalf("waitRegionalOp returned error: %v", err)
		}
		if polls != 3 {
			t.Fatalf("expected 3 polls, got %d", polls)
		}
	})

	t.Run("surfaces operation error", func(t *testing.T) {
		c := newTestClient(func(req *http.Request) (*http.Response, error) {
			return jsonResponse(http.StatusOK, map[string]any{
				"name":   "op-reg-err",
				"status": "DONE",
				"error": map[string]any{
					"errors": []map[string]string{
						{"code": "INVALID_SCHEDULE", "message": "cron expression is invalid"},
					},
				},
			}), nil
		})
		err := c.waitRegionalOp(context.Background(), "op-reg-err")
		if err == nil {
			t.Fatalf("expected error from failed regional operation")
		}
		if !strings.Contains(err.Error(), "INVALID_SCHEDULE") || !strings.Contains(err.Error(), "cron expression is invalid") {
			t.Fatalf("unexpected error: %v", err)
		}
	})
}

func TestAttachDailyStopScheduleDriftReconciliation(t *testing.T) {
	var calls []string
	var createdSchedule, createdTZ string
	createPolls := 0

	c := newTestClient(func(req *http.Request) (*http.Response, error) {
		calls = append(calls, req.Method+" "+req.URL.Path)
		switch {
		case req.Method == http.MethodGet && req.URL.Path == "/compute/v1/projects/test-proj/regions/us-central1/resourcePolicies/cloudrig-box-daily-stop":
			return jsonResponse(http.StatusOK, map[string]any{
				"name": "cloudrig-box-daily-stop",
				"instanceSchedulePolicy": map[string]any{
					"timeZone": "UTC",
					"vmStopSchedule": map[string]string{
						"schedule": "0 4 * * *",
					},
				},
			}), nil
		case req.Method == http.MethodPost && req.URL.Path == "/compute/v1/projects/test-proj/zones/us-central1-a/instances/cloudrig-box/removeResourcePolicies":
			return jsonResponse(http.StatusOK, map[string]any{"name": "op-detach", "status": "RUNNING"}), nil
		case req.Method == http.MethodGet && req.URL.Path == "/compute/v1/projects/test-proj/zones/us-central1-a/operations/op-detach":
			return jsonResponse(http.StatusOK, map[string]any{"name": "op-detach", "status": "DONE"}), nil
		case req.Method == http.MethodDelete && req.URL.Path == "/compute/v1/projects/test-proj/regions/us-central1/resourcePolicies/cloudrig-box-daily-stop":
			return jsonResponse(http.StatusOK, map[string]any{"name": "op-delete", "status": "RUNNING"}), nil
		case req.Method == http.MethodGet && req.URL.Path == "/compute/v1/projects/test-proj/regions/us-central1/operations/op-delete":
			return jsonResponse(http.StatusOK, map[string]any{"name": "op-delete", "status": "DONE"}), nil
		case req.Method == http.MethodPost && req.URL.Path == "/compute/v1/projects/test-proj/regions/us-central1/resourcePolicies":
			var body struct {
				InstanceSchedulePolicy struct {
					TimeZone       string `json:"timeZone"`
					VMStopSchedule struct {
						Schedule string `json:"schedule"`
					} `json:"vmStopSchedule"`
				} `json:"instanceSchedulePolicy"`
			}
			if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
				t.Fatalf("decode create policy payload: %v", err)
			}
			createdSchedule = body.InstanceSchedulePolicy.VMStopSchedule.Schedule
			createdTZ = body.InstanceSchedulePolicy.TimeZone
			return jsonResponse(http.StatusOK, map[string]any{"name": "op-create", "status": "RUNNING"}), nil
		case req.Method == http.MethodGet && req.URL.Path == "/compute/v1/projects/test-proj/regions/us-central1/operations/op-create":
			createPolls++
			if createPolls == 1 {
				return jsonResponse(http.StatusOK, map[string]any{"name": "op-create", "status": "RUNNING"}), nil
			}
			return jsonResponse(http.StatusOK, map[string]any{"name": "op-create", "status": "DONE"}), nil
		case req.Method == http.MethodPost && req.URL.Path == "/compute/v1/projects/test-proj/zones/us-central1-a/instances/cloudrig-box/addResourcePolicies":
			return jsonResponse(http.StatusOK, map[string]any{"name": "op-attach", "status": "RUNNING"}), nil
		case req.Method == http.MethodGet && req.URL.Path == "/compute/v1/projects/test-proj/zones/us-central1-a/operations/op-attach":
			return jsonResponse(http.StatusOK, map[string]any{"name": "op-attach", "status": "DONE"}), nil
		default:
			t.Fatalf("unexpected request: %s %s", req.Method, req.URL.Path)
			return nil, nil
		}
	})

	if err := c.AttachDailyStopSchedule(context.Background(), "cloudrig-box", "30 2 * * *", "Asia/Kuala_Lumpur"); err != nil {
		t.Fatalf("AttachDailyStopSchedule failed: %v", err)
	}
	if createdSchedule != "30 2 * * *" || createdTZ != "Asia/Kuala_Lumpur" {
		t.Fatalf("created policy mismatch: schedule=%q tz=%q", createdSchedule, createdTZ)
	}

	wantCalls := []string{
		"GET /compute/v1/projects/test-proj/regions/us-central1/resourcePolicies/cloudrig-box-daily-stop",
		"POST /compute/v1/projects/test-proj/zones/us-central1-a/instances/cloudrig-box/removeResourcePolicies",
		"GET /compute/v1/projects/test-proj/zones/us-central1-a/operations/op-detach",
		"DELETE /compute/v1/projects/test-proj/regions/us-central1/resourcePolicies/cloudrig-box-daily-stop",
		"GET /compute/v1/projects/test-proj/regions/us-central1/operations/op-delete",
		"POST /compute/v1/projects/test-proj/regions/us-central1/resourcePolicies",
		"GET /compute/v1/projects/test-proj/regions/us-central1/operations/op-create",
		"GET /compute/v1/projects/test-proj/regions/us-central1/operations/op-create",
		"POST /compute/v1/projects/test-proj/zones/us-central1-a/instances/cloudrig-box/addResourcePolicies",
		"GET /compute/v1/projects/test-proj/zones/us-central1-a/operations/op-attach",
	}
	if !slices.Equal(calls, wantCalls) {
		t.Fatalf("call sequence mismatch:\ngot:  %v\nwant: %v", calls, wantCalls)
	}
}

func TestEnsureDailyStopScheduleNoDriftAndMissingVMDetach(t *testing.T) {
	t.Run("no drift skips recreate", func(t *testing.T) {
		calls := 0
		c := newTestClient(func(req *http.Request) (*http.Response, error) {
			calls++
			if req.Method != http.MethodGet {
				t.Fatalf("unexpected write call when policy matches: %s %s", req.Method, req.URL.Path)
			}
			return jsonResponse(http.StatusOK, map[string]any{
				"name": "cloudrig-box-daily-stop",
				"instanceSchedulePolicy": map[string]any{
					"timeZone": "Asia/Kuala_Lumpur",
					"vmStopSchedule": map[string]string{
						"schedule": "0 4 * * *",
					},
				},
			}), nil
		})
		ref, err := c.EnsureDailyStopSchedule(context.Background(), "cloudrig-box", "0 4 * * *", "Asia/Kuala_Lumpur")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if ref != "projects/test-proj/regions/us-central1/resourcePolicies/cloudrig-box-daily-stop" {
			t.Fatalf("unexpected policyRef: %q", ref)
		}
		if calls != 1 {
			t.Fatalf("expected 1 call, got %d", calls)
		}
	})

	t.Run("drift with missing VM ignores 404 on removeResourcePolicies", func(t *testing.T) {
		recreated := false
		c := newTestClient(func(req *http.Request) (*http.Response, error) {
			switch {
			case req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/resourcePolicies/cloudrig-box-daily-stop"):
				return jsonResponse(http.StatusOK, map[string]any{
					"name": "cloudrig-box-daily-stop",
					"instanceSchedulePolicy": map[string]any{
						"timeZone":       "UTC",
						"vmStopSchedule": map[string]string{"schedule": "0 4 * * *"},
					},
				}), nil
			case req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, "/removeResourcePolicies"):
				return jsonResponse(http.StatusNotFound, nil), nil
			case req.Method == http.MethodDelete && strings.HasSuffix(req.URL.Path, "/resourcePolicies/cloudrig-box-daily-stop"):
				return jsonResponse(http.StatusOK, map[string]any{"name": "op-del", "status": "DONE"}), nil
			case req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/regions/us-central1/operations/op-del"):
				return jsonResponse(http.StatusOK, map[string]any{"name": "op-del", "status": "DONE"}), nil
			case req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, "/resourcePolicies"):
				recreated = true
				return jsonResponse(http.StatusOK, map[string]any{"name": "op-new", "status": "DONE"}), nil
			case req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/regions/us-central1/operations/op-new"):
				return jsonResponse(http.StatusOK, map[string]any{"name": "op-new", "status": "DONE"}), nil
			default:
				t.Fatalf("unexpected request: %s %s", req.Method, req.URL.Path)
				return nil, nil
			}
		})
		if _, err := c.EnsureDailyStopSchedule(context.Background(), "cloudrig-box", "0 1 * * *", "UTC"); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !recreated {
			t.Fatalf("expected policy to be recreated")
		}
	})
}

func TestAttachDailyStopScheduleRejectsEmptyCron(t *testing.T) {
	c := newTestClient(func(req *http.Request) (*http.Response, error) {
		t.Fatalf("expected no HTTP calls on empty cron, got %s %s", req.Method, req.URL.Path)
		return nil, nil
	})
	for _, cron := range []string{"", "   "} {
		err := c.AttachDailyStopSchedule(context.Background(), "cloudrig-box", cron, "UTC")
		if err == nil {
			t.Fatalf("expected error for empty cron %q", cron)
		}
		if !strings.Contains(err.Error(), "GCP_DAILY_STOP_CRON") {
			t.Fatalf("expected error to mention GCP_DAILY_STOP_CRON, got: %v", err)
		}
	}
}

func TestCreateInstancePropagatesScheduleError(t *testing.T) {
	instanceCreated := false
	c := newTestClient(func(req *http.Request) (*http.Response, error) {
		switch {
		case req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/resourcePolicies/cloudrig-box-daily-stop"):
			return jsonResponse(http.StatusNotFound, nil), nil
		case req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, "/resourcePolicies"):
			return jsonResponse(http.StatusBadRequest, map[string]any{"error": "invalid cron"}), nil
		case req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, "/instances"):
			instanceCreated = true
			return jsonResponse(http.StatusOK, map[string]any{"name": "op-inst", "status": "DONE"}), nil
		default:
			t.Fatalf("unexpected request: %s %s", req.Method, req.URL.Path)
			return nil, nil
		}
	})

	env := &config.Env{
		Values: map[string]string{
			"GCP_INSTANCE_NAME":   "cloudrig-box",
			"GCP_MACHINE_TYPE":    "g2-standard-4",
			"GCP_GPU_TYPE":        "nvidia-l4",
			"GCP_DISK_GB":         "60",
			"GCP_GAMES_DISK_GB":   "0",
			"GCP_DISK_TYPE":       "pd-balanced",
			"GCP_NETWORK_TIER":    "STANDARD",
			"GCP_SPOT":            "1",
			"VM_OS_MODE":          "windows",
			"GCP_DAILY_STOP_CRON": "bad-cron",
			"GCP_TIMEZONE":        "UTC",
		},
	}

	err := c.CreateInstance(context.Background(), env)
	if err == nil {
		t.Fatalf("expected CreateInstance to fail when EnsureDailyStopSchedule fails")
	}
	if !strings.Contains(err.Error(), "ensure daily stop schedule") {
		t.Fatalf("expected error to wrap schedule failure, got: %v", err)
	}
	if instanceCreated {
		t.Fatalf("expected CreateInstance to abort before creating VM")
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
