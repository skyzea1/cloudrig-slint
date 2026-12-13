package gcp

import (
	"context"
	"net/http"
	"net/http/httptest"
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

func TestDoJSONParsesMultilineGCEError(t *testing.T) {
	prettyErr := `{
  "error": {
    "code": 403,
    "message": "Required 'compute.instances.start' permission for 'projects/demo/zones/asia-southeast1-b/instances/box'",
    "errors": [
      {
        "message": "Required 'compute.instances.start' permission for 'projects/demo/zones/asia-southeast1-b/instances/box'",
        "domain": "global",
        "reason": "forbidden"
      }
    ],
    "status": "PERMISSION_DENIED"
  }
}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(prettyErr))
	}))
	defer srv.Close()

	c := &Client{
		Project: "demo",
		Zone:    "asia-southeast1-b",
		HTTP:    srv.Client(),
	}
	c.setToken("test-token", time.Now().Add(time.Hour))

	code, err := c.doJSON(context.Background(), http.MethodPost, srv.URL+"/start", nil, nil)
	if code != http.StatusForbidden {
		t.Fatalf("status code = %d, want 403", code)
	}
	if err == nil {
		t.Fatalf("expected error for 403 response")
	}
	msg := err.Error()
	if strings.Contains(msg, "\n") {
		t.Fatalf("expected single-line error, got:\n%s", msg)
	}
	for _, want := range []string{"403", "PERMISSION_DENIED", "forbidden", "compute.instances.start"} {
		if !strings.Contains(msg, want) {
			t.Fatalf("expected error %q to contain %q", msg, want)
		}
	}
}

func TestFormatGCEAPIErrorNonJSON(t *testing.T) {
	err := formatGCEAPIError(http.MethodGet, "https://compute.googleapis.com/x", 503, []byte("service\n  temporarily\n\tunavailable"))
	msg := err.Error()
	if strings.Contains(msg, "\n") {
		t.Fatalf("expected single-line error, got %q", msg)
	}
	if !strings.Contains(msg, "503") || !strings.Contains(msg, "service temporarily unavailable") {
		t.Fatalf("unexpected formatted error: %q", msg)
	}
}

