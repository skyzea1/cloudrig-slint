package gcp

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/skyzea1/cloudrig-slint/internal/config"
)

type captureTransport struct {
	reqs []*http.Request
	resp func(*http.Request) *http.Response
}

func (t *captureTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	t.reqs = append(t.reqs, req)
	if t.resp != nil {
		return t.resp(req), nil
	}
	return &http.Response{
		StatusCode: http.StatusOK,
		Body:       io.NopCloser(strings.NewReader(`{}`)),
		Header:     make(http.Header),
		Request:    req,
	}, nil
}

func newTestClient(project, zone, region string) (*Client, *captureTransport) {
	tr := &captureTransport{}
	c := &Client{
		Project: project,
		Zone:    zone,
		Region:  region,
		HTTP:    &http.Client{Transport: tr},
	}
	c.setToken("dummy-oauth-token", time.Now().Add(time.Hour))
	return c, tr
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
}

func TestPathTraversalRejectedBeforeHTTP(t *testing.T) {
	ctx := context.Background()

	// Exact acceptance-criteria scenarios
	c, tr := newTestClient("demo-proj", "us-central1-a", "us-central1")
	if err := c.DeleteSnapshot(ctx, "../../zones/us-central1-a/instances/target-vm"); err == nil {
		t.Fatalf("expected DeleteSnapshot to reject path traversal")
	}
	if len(tr.reqs) != 0 {
		t.Fatalf("expected 0 HTTP requests on DeleteSnapshot traversal, got %d", len(tr.reqs))
	}

	if err := c.DeleteInstance(ctx, "../../../../other-proj/zones/us-central1-a/instances/other-vm"); err == nil {
		t.Fatalf("expected DeleteInstance to reject path traversal")
	}
	if len(tr.reqs) != 0 {
		t.Fatalf("expected 0 HTTP requests on DeleteInstance traversal, got %d", len(tr.reqs))
	}

	badValues := []string{
		"../other",
		"foo/bar",
		"foo?bar=1",
		"foo#frag",
		`foo\bar`,
		"..",
		"",
	}
	for _, bad := range badValues {
		c, tr := newTestClient("demo-proj", "us-central1-a", "us-central1")
		if _, err := c.GetStatus(ctx, bad); err == nil {
			t.Errorf("GetStatus(%q): expected error", bad)
		}
		if err := c.StartInstance(ctx, bad); err == nil {
			t.Errorf("StartInstance(%q): expected error", bad)
		}
		if err := c.StopInstance(ctx, bad); err == nil {
			t.Errorf("StopInstance(%q): expected error", bad)
		}
		if err := c.DeleteInstance(ctx, bad); err == nil {
			t.Errorf("DeleteInstance(%q): expected error", bad)
		}
		if _, err := c.GetSerialPortOutput(ctx, bad); err == nil {
			t.Errorf("GetSerialPortOutput(%q): expected error", bad)
		}
		if err := c.ResizeDisk(ctx, bad, 200); err == nil {
			t.Errorf("ResizeDisk(%q): expected error", bad)
		}
		if err := c.DeleteDisk(ctx, bad); err == nil {
			t.Errorf("DeleteDisk(%q): expected error", bad)
		}
		if _, err := c.CreateGamesSnapshot(ctx, bad); err == nil {
			t.Errorf("CreateGamesSnapshot(%q): expected error", bad)
		}
		if _, err := c.RestoreGamesDiskFromSnapshot(ctx, "cloudrig-box", bad, 100, "pd-balanced"); err == nil {
			t.Errorf("RestoreGamesDiskFromSnapshot(snap=%q): expected error", bad)
		}
		if err := c.DeleteSnapshot(ctx, bad); err == nil {
			t.Errorf("DeleteSnapshot(%q): expected error", bad)
		}
		if err := c.DeleteDailyStopSchedule(ctx, bad); err == nil {
			t.Errorf("DeleteDailyStopSchedule(%q): expected error", bad)
		}
		if err := c.AttachDailyStopSchedule(ctx, bad, "0 4 * * *", "UTC"); err == nil {
			t.Errorf("AttachDailyStopSchedule(%q): expected error", bad)
		}
		if err := c.waitOp(ctx, bad); err == nil {
			t.Errorf("waitOp(%q): expected error", bad)
		}
		if err := c.waitGlobalOp(ctx, bad); err == nil {
			t.Errorf("waitGlobalOp(%q): expected error", bad)
		}
		if len(tr.reqs) != 0 {
			t.Fatalf("expected 0 HTTP requests for malicious identifier %q, got %d", bad, len(tr.reqs))
		}
	}
}

func TestValidRequestsSucceedAndBuildExpectedURLs(t *testing.T) {
	ctx := context.Background()
	c, tr := newTestClient("demo-proj", "us-central1-a", "us-central1")
	tr.resp = func(req *http.Request) *http.Response {
		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader(`{"name":"op-1","status":"DONE"}`)),
			Header:     make(http.Header),
			Request:    req,
		}
	}

	if err := c.DeleteSnapshot(ctx, "cloudrig-box-games-20261212-120000"); err != nil {
		t.Fatalf("DeleteSnapshot valid failed: %v", err)
	}
	if len(tr.reqs) != 1 {
		t.Fatalf("expected 1 request, got %d", len(tr.reqs))
	}
	want := "https://compute.googleapis.com/compute/v1/projects/demo-proj/global/snapshots/cloudrig-box-games-20261212-120000"
	if got := tr.reqs[0].URL.String(); got != want {
		t.Fatalf("DeleteSnapshot URL = %q, want %q", got, want)
	}

	// Operation names with uppercase/underscores/dots are accepted
	if err := c.waitOp(ctx, "operation_1700000000.ABC-123"); err != nil {
		t.Fatalf("waitOp with valid API operation name failed: %v", err)
	}

	// Legacy domain-scoped project IDs are accepted
	cLegacy, trLegacy := newTestClient("example.com:demo-proj", "us-central1-a", "us-central1")
	if err := cLegacy.TestConnection(ctx); err != nil {
		t.Fatalf("TestConnection with legacy domain project failed: %v", err)
	}
	if len(trLegacy.reqs) != 1 {
		t.Fatalf("expected 1 request for legacy project, got %d", len(trLegacy.reqs))
	}
}

func TestNewClientValidation(t *testing.T) {
	validCases := []map[string]string{
		{"GCP_PROJECT": "demo-proj", "GCP_ZONE": "us-central1-a", "GCP_REGION": "us-central1"},
		{"GCP_PROJECT": "demo-proj", "GCP_ZONE": "any", "GCP_REGION": "us-central1"},
		{"GCP_PROJECT": "demo-proj", "GCP_ZONE": "", "GCP_REGION": ""},
		{"GCP_PROJECT": "example.com:my-proj", "GCP_ZONE": "asia-southeast1-b", "GCP_REGION": ""},
	}
	for _, vals := range validCases {
		if _, err := NewClient(&config.Env{Values: vals}); err != nil {
			t.Errorf("NewClient(%v) unexpected error: %v", vals, err)
		}
	}

	invalidCases := []map[string]string{
		{"GCP_PROJECT": "../other-proj", "GCP_ZONE": "us-central1-a"},
		{"GCP_PROJECT": "demo-proj/zones", "GCP_ZONE": "us-central1-a"},
		{"GCP_PROJECT": "demo-proj", "GCP_ZONE": "../../other"},
		{"GCP_PROJECT": "demo-proj", "GCP_ZONE": "us-central1-a?x=1"},
		{"GCP_PROJECT": "demo-proj", "GCP_REGION": "us-central1#frag"},
		{"GCP_PROJECT": "demo-proj", "GCP_REGION": "../europe-west1"},
	}
	for _, vals := range invalidCases {
		if _, err := NewClient(&config.Env{Values: vals}); err == nil {
			t.Errorf("NewClient(%v) expected error, got nil", vals)
		}
	}
}

func TestDoJSONDefenseInDepth(t *testing.T) {
	ctx := context.Background()
	c, tr := newTestClient("demo-proj", "us-central1-a", "us-central1")

	badURLs := []string{
		"https://evil.example.com/compute/v1/projects/demo-proj/zones",
		"http://compute.googleapis.com/compute/v1/projects/demo-proj/zones",
		"https://compute.googleapis.com/compute/v1/projects/demo-proj/global/snapshots/../../zones/us-central1-a/instances/vm",
		"https://compute.googleapis.com/compute/v1/projects/demo-proj/global/snapshots/%2e%2e/instances/vm",
		"https://compute.googleapis.com/compute/v1/projects/demo-proj/zones#fragment",
		"https://user@compute.googleapis.com/compute/v1/projects/demo-proj/zones",
		"https://compute.googleapis.com/other/v1/projects/demo-proj/zones",
	}
	for _, raw := range badURLs {
		if _, err := c.doJSON(ctx, http.MethodGet, raw, nil, nil); err == nil {
			t.Errorf("doJSON(%q): expected error, got nil", raw)
		}
	}
	if len(tr.reqs) != 0 {
		t.Fatalf("expected 0 HTTP requests from rejected doJSON URLs, got %d", len(tr.reqs))
	}
}

