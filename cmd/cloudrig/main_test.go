package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/skyzea1/cloudrig-slint/internal/aws"
	"github.com/skyzea1/cloudrig-slint/internal/config"
	"github.com/skyzea1/cloudrig-slint/internal/gcp"
	"github.com/skyzea1/cloudrig-slint/internal/output"
)

type fakeGCPController struct {
	statuses    []*gcp.InstanceStatus
	statusCalls int
	startCalls  int
	stopCalls   int
}

func (f *fakeGCPController) GetStatus(ctx context.Context, name string) (*gcp.InstanceStatus, error) {
	idx := f.statusCalls
	f.statusCalls++
	if idx >= len(f.statuses) {
		idx = len(f.statuses) - 1
	}
	return f.statuses[idx], nil
}

func (f *fakeGCPController) StartInstance(ctx context.Context, name string) error {
	f.startCalls++
	return nil
}

func (f *fakeGCPController) StopInstance(ctx context.Context, name string) error {
	f.stopCalls++
	return nil
}

func saveAndRestoreMainHooks(t *testing.T) {
	t.Helper()
	origResolve := resolveTailscaleIPFn
	origProbe := probeTCPFn
	origLaunch := launchMoonlightFn
	origWait := coldStartWaitTimeout
	origPoll := coldStartPollInterval
	origProbeTimeout := probeTimeout
	origNewGCP := newGCPVMController
	origAWSGet := awsGetStatusFn
	origAWSStart := awsStartInstanceFn
	origAWSStop := awsStopInstanceFn

	t.Cleanup(func() {
		resolveTailscaleIPFn = origResolve
		probeTCPFn = origProbe
		launchMoonlightFn = origLaunch
		coldStartWaitTimeout = origWait
		coldStartPollInterval = origPoll
		probeTimeout = origProbeTimeout
		newGCPVMController = origNewGCP
		awsGetStatusFn = origAWSGet
		awsStartInstanceFn = origAWSStart
		awsStopInstanceFn = origAWSStop
	})
}

func newTestOut() (*output.Out, *bytes.Buffer, *bytes.Buffer) {
	var stdout, stderr bytes.Buffer
	return &output.Out{Stdout: &stdout, Stderr: &stderr, JSON: true}, &stdout, &stderr
}

type ndjsonEvent struct {
	Type  string `json:"t"`
	ID    string `json:"id"`
	State string `json:"state"`
	Text  string `json:"text"`
}

func parseEvents(t *testing.T, raw string) []ndjsonEvent {
	t.Helper()
	var evs []ndjsonEvent
	for _, line := range strings.Split(strings.TrimSpace(raw), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var ev ndjsonEvent
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			t.Fatalf("unmarshal event %q: %v", line, err)
		}
		evs = append(evs, ev)
	}
	return evs
}

func TestHandleGCPColdStartRefreshesExternalIP(t *testing.T) {
	saveAndRestoreMainHooks(t)
	coldStartWaitTimeout = 200 * time.Millisecond
	coldStartPollInterval = 5 * time.Millisecond
	probeTimeout = 20 * time.Millisecond

	fake := &fakeGCPController{
		statuses: []*gcp.InstanceStatus{
			{Exists: true, Name: "rig-1", Status: "TERMINATED", ExternalIP: ""},
			{Exists: true, Name: "rig-1", Status: "RUNNING", ExternalIP: "34.10.20.30"},
		},
	}
	newGCPVMController = func(env *config.Env) (gcpVMController, error) {
		return fake, nil
	}
	resolveTailscaleIPFn = func(ctx context.Context, hostname string) string { return "" }

	var probedHosts []string
	probeTCPFn = func(ctx context.Context, host, port string, timeout time.Duration) bool {
		probedHosts = append(probedHosts, host)
		return len(probedHosts) >= 2 && host == "34.10.20.30" && port == "47989"
	}

	var launchedTarget string
	launchMoonlightFn = func(ctx context.Context, env *config.Env, target string, waitForExit bool) error {
		launchedTarget = target
		return nil
	}

	env := &config.Env{Values: map[string]string{"GCP_INSTANCE_NAME": "rig-1"}}
	out, _, _ := newTestOut()

	rc := handleGCP(context.Background(), env, []string{"open"}, out)
	if rc != 0 {
		t.Fatalf("handleGCP(open) rc = %d, want 0", rc)
	}
	if fake.startCalls != 1 {
		t.Fatalf("StartInstance calls = %d, want 1", fake.startCalls)
	}
	if fake.statusCalls != 2 {
		t.Fatalf("GetStatus calls = %d, want 2 (before and after StartInstance)", fake.statusCalls)
	}
	if launchedTarget != "34.10.20.30" {
		t.Fatalf("launched target = %q, want refreshed IP 34.10.20.30", launchedTarget)
	}
	if len(probedHosts) < 2 {
		t.Fatalf("expected cold-start polling retries, got %v", probedHosts)
	}
}

func TestHandleAWSColdStartRefreshesExternalIP(t *testing.T) {
	saveAndRestoreMainHooks(t)
	coldStartWaitTimeout = 200 * time.Millisecond
	coldStartPollInterval = 5 * time.Millisecond
	probeTimeout = 20 * time.Millisecond

	statusCalls := 0
	startCalls := 0
	awsGetStatusFn = func(ctx context.Context, env *config.Env) (*aws.InstanceStatus, error) {
		statusCalls++
		if statusCalls == 1 {
			return &aws.InstanceStatus{Exists: true, InstanceID: "i-abc", Status: "STOPPED", ExternalIP: ""}, nil
		}
		return &aws.InstanceStatus{Exists: true, InstanceID: "i-abc", Status: "RUNNING", ExternalIP: "54.11.22.33"}, nil
	}
	awsStartInstanceFn = func(ctx context.Context, env *config.Env) error {
		startCalls++
		return nil
	}
	resolveTailscaleIPFn = func(ctx context.Context, hostname string) string { return "" }

	probes := 0
	probeTCPFn = func(ctx context.Context, host, port string, timeout time.Duration) bool {
		probes++
		return probes >= 2 && host == "54.11.22.33" && port == "47989"
	}

	var launchedTarget string
	launchMoonlightFn = func(ctx context.Context, env *config.Env, target string, waitForExit bool) error {
		launchedTarget = target
		return nil
	}

	env := &config.Env{Values: map[string]string{"AWS_INSTANCE_NAME": "rig-aws", "AWS_REGION": "ap-southeast-1"}}
	out, _, _ := newTestOut()

	rc := handleAWS(context.Background(), env, []string{"open"}, out)
	if rc != 0 {
		t.Fatalf("handleAWS(open) rc = %d, want 0", rc)
	}
	if startCalls != 1 {
		t.Fatalf("aws.StartInstance calls = %d, want 1", startCalls)
	}
	if statusCalls != 2 {
		t.Fatalf("aws.GetStatus calls = %d, want 2", statusCalls)
	}
	if launchedTarget != "54.11.22.33" {
		t.Fatalf("launched target = %q, want refreshed IP 54.11.22.33", launchedTarget)
	}
}

func TestOpenWithMoonlightColdStartRetriesTailscaleAndEmitsProgress(t *testing.T) {
	saveAndRestoreMainHooks(t)
	coldStartWaitTimeout = 500 * time.Millisecond
	coldStartPollInterval = 5 * time.Millisecond
	probeTimeout = 20 * time.Millisecond

	tsCalls := 0
	resolveTailscaleIPFn = func(ctx context.Context, hostname string) string {
		tsCalls++
		if tsCalls >= 3 {
			return "100.64.0.42"
		}
		return ""
	}

	probeCalls := 0
	probeTCPFn = func(ctx context.Context, host, port string, timeout time.Duration) bool {
		probeCalls++
		return host == "100.64.0.42" && port == "47989"
	}

	var launchedTarget string
	launchMoonlightFn = func(ctx context.Context, env *config.Env, target string, waitForExit bool) error {
		launchedTarget = target
		return nil
	}

	env := &config.Env{Values: map[string]string{
		"TAILSCALE_HOSTNAME": "cloudrig-vm",
		"TAILSCALE_AUTH_KEY": "tskey-test",
	}}
	out, _, stderr := newTestOut()

	rc := openWithMoonlight(context.Background(), env, out, "GCP VM rig-1", "34.10.20.30", true, func(context.Context) error {
		t.Fatalf("stopFn should not be called")
		return nil
	})
	if rc != 0 {
		t.Fatalf("openWithMoonlight rc = %d, want 0", rc)
	}
	if tsCalls != 3 || probeCalls != 3 {
		t.Fatalf("expected 3 Tailscale lookups and 3 probes, got tsCalls=%d probeCalls=%d", tsCalls, probeCalls)
	}
	if launchedTarget != "100.64.0.42" {
		t.Fatalf("launched target = %q, want 100.64.0.42", launchedTarget)
	}

	evs := parseEvents(t, stderr.String())
	sawStep, sawInfo, sawOK := false, false, false
	for _, ev := range evs {
		if ev.Type == "step" && ev.ID == "wait-sunshine" && ev.State == "running" {
			sawStep = true
		}
		if ev.Type == "info" && strings.Contains(ev.Text, "47989") {
			sawInfo = true
		}
		if ev.Type == "step" && ev.ID == "wait-sunshine" && ev.State == "ok" {
			sawOK = true
		}
	}
	if !sawStep || !sawInfo || !sawOK {
		t.Fatalf("expected wait-sunshine step, info progress, and ok events; got %+v", evs)
	}
}

func TestOpenWithMoonlightColdStartTimeoutDoesNotAutoStop(t *testing.T) {
	saveAndRestoreMainHooks(t)
	coldStartWaitTimeout = 40 * time.Millisecond
	coldStartPollInterval = 10 * time.Millisecond
	probeTimeout = 10 * time.Millisecond

	resolveTailscaleIPFn = func(ctx context.Context, hostname string) string { return "" }
	probeTCPFn = func(ctx context.Context, host, port string, timeout time.Duration) bool { return false }

	launched := false
	launchMoonlightFn = func(ctx context.Context, env *config.Env, target string, waitForExit bool) error {
		launched = true
		return nil
	}

	stopCalled := false
	env := &config.Env{Values: map[string]string{
		"TAILSCALE_HOSTNAME":     "cloudrig-vm",
		"TAILSCALE_AUTH_KEY":     "tskey-test",
		"GAME_AUTO_STOP_ON_EXIT": "1",
	}}
	out, _, stderr := newTestOut()

	rc := openWithMoonlight(context.Background(), env, out, "GCP VM rig-1", "34.10.20.30", true, func(context.Context) error {
		stopCalled = true
		return nil
	})
	if rc != 1 {
		t.Fatalf("expected rc=1 on timeout, got %d", rc)
	}
	if launched {
		t.Fatalf("Moonlight must not launch after readiness timeout")
	}
	if stopCalled {
		t.Fatalf("GAME_AUTO_STOP_ON_EXIT must never trigger on readiness timeout")
	}
	if !strings.Contains(stderr.String(), "Check Bootstrap") || !strings.Contains(stderr.String(), "left running") {
		t.Fatalf("expected timeout error mentioning Check Bootstrap and left running, got: %s", stderr.String())
	}
}

func TestOpenWithMoonlightColdStartCancellationExitsPromptlyWithoutAutoStop(t *testing.T) {
	saveAndRestoreMainHooks(t)
	coldStartWaitTimeout = 10 * time.Second
	coldStartPollInterval = 500 * time.Millisecond
	probeTimeout = 10 * time.Millisecond

	resolveTailscaleIPFn = func(ctx context.Context, hostname string) string { return "" }
	probeTCPFn = func(ctx context.Context, host, port string, timeout time.Duration) bool { return false }
	launchMoonlightFn = func(ctx context.Context, env *config.Env, target string, waitForExit bool) error {
		t.Fatalf("Moonlight must not launch on cancellation")
		return nil
	}

	stopCalled := false
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(20 * time.Millisecond)
		cancel()
	}()

	env := &config.Env{Values: map[string]string{
		"TAILSCALE_HOSTNAME":     "cloudrig-vm",
		"GAME_AUTO_STOP_ON_EXIT": "1",
	}}
	out, _, _ := newTestOut()

	start := time.Now()
	rc := openWithMoonlight(ctx, env, out, "AWS EC2 VM", "54.11.22.33", true, func(context.Context) error {
		stopCalled = true
		return nil
	})
	elapsed := time.Since(start)
	if rc != 1 {
		t.Fatalf("expected rc=1 on cancellation, got %d", rc)
	}
	if stopCalled {
		t.Fatalf("GAME_AUTO_STOP_ON_EXIT must never trigger on cancellation")
	}
	if elapsed > 300*time.Millisecond {
		t.Fatalf("expected prompt exit on cancellation, took %v", elapsed)
	}
}

func TestOpenWithMoonlightWarmStartFailsFast(t *testing.T) {
	saveAndRestoreMainHooks(t)
	coldStartWaitTimeout = 10 * time.Second
	coldStartPollInterval = 500 * time.Millisecond
	probeTimeout = 3 * time.Second

	tsCalls := 0
	resolveTailscaleIPFn = func(ctx context.Context, hostname string) string {
		tsCalls++
		return "100.64.0.99"
	}

	probeCalls := 0
	probeTCPFn = func(ctx context.Context, host, port string, timeout time.Duration) bool {
		probeCalls++
		return false
	}

	env := &config.Env{Values: map[string]string{
		"TAILSCALE_HOSTNAME":     "cloudrig-vm",
		"GAME_AUTO_STOP_ON_EXIT": "1",
	}}
	out, _, stderr := newTestOut()

	start := time.Now()
	rc := openWithMoonlight(context.Background(), env, out, "GCP VM rig-1", "34.10.20.30", false, func(context.Context) error {
		t.Fatalf("stopFn should not be called on warm-start failure")
		return nil
	})
	elapsed := time.Since(start)

	if rc != 1 {
		t.Fatalf("expected rc=1 on warm-start failure, got %d", rc)
	}
	if tsCalls != 1 || probeCalls != 1 {
		t.Fatalf("warm start must probe only once, got tsCalls=%d probeCalls=%d", tsCalls, probeCalls)
	}
	if elapsed > 200*time.Millisecond {
		t.Fatalf("warm start should fail fast, took %v", elapsed)
	}
	if !strings.Contains(stderr.String(), "47989") {
		t.Fatalf("expected actionable error about port 47989, got: %s", stderr.String())
	}
}

func TestHandleConfigSetStdinKV(t *testing.T) {
	envPath := filepath.Join(t.TempDir(), ".env")
	env := config.Load(envPath)
	var stdout, stderr bytes.Buffer
	out := &output.Out{Stdout: &stdout, Stderr: &stderr, JSON: true}

	payload := strings.Join([]string{
		"# comment line",
		"",
		"SUNSHINE_PASS=super=secret=pass",
		"GITHUB_TOKEN=ghp_example_token_1234",
		"WIN_PASSWORD=WinPass!2026",
		"TAILSCALE_AUTH_KEY=tskey-auth-example-9999",
		"GCP_PROJECT=my-cloud-proj",
	}, "\r\n") + "\r\n"

	rc := handleConfigWithInput(env, []string{"set", "--stdin"}, strings.NewReader(payload), out)
	if rc != 0 {
		t.Fatalf("expected rc=0, got %d; stderr=%s", rc, stderr.String())
	}

	// Verify no secret value leaked to stdout or stderr
	combined := stdout.String() + stderr.String()
	for _, secret := range []string{"super=secret=pass", "ghp_example_token_1234", "WinPass!2026", "tskey-auth-example-9999"} {
		if strings.Contains(combined, secret) {
			t.Fatalf("secret %q leaked into output: %s", secret, combined)
		}
	}

	reloaded := config.Load(envPath)
	if got := reloaded.Get("SUNSHINE_PASS"); got != "super=secret=pass" {
		t.Fatalf("SUNSHINE_PASS = %q, want super=secret=pass", got)
	}
	if got := reloaded.Get("GITHUB_TOKEN"); got != "ghp_example_token_1234" {
		t.Fatalf("GITHUB_TOKEN = %q, want ghp_example_token_1234", got)
	}
	if got := reloaded.Get("WIN_PASSWORD"); got != "WinPass!2026" {
		t.Fatalf("WIN_PASSWORD = %q, want WinPass!2026", got)
	}
	if got := reloaded.Get("TAILSCALE_AUTH_KEY"); got != "tskey-auth-example-9999" {
		t.Fatalf("TAILSCALE_AUTH_KEY = %q, want tskey-auth-example-9999", got)
	}
	if got := reloaded.Get("GCP_PROJECT"); got != "my-cloud-proj" {
		t.Fatalf("GCP_PROJECT = %q, want my-cloud-proj", got)
	}
}

func TestHandleConfigSetStdinJSON(t *testing.T) {
	envPath := filepath.Join(t.TempDir(), ".env")
	env := config.Load(envPath)
	var stdout, stderr bytes.Buffer
	out := &output.Out{Stdout: &stdout, Stderr: &stderr, JSON: true}

	payload := `{"GITHUB_TOKEN":"ghp_json_token","SUNSHINE_PASS":"json-pass","GCP_PROJECT":"json-proj"}`
	rc := handleConfigWithInput(env, []string{"set", "--stdin"}, strings.NewReader(payload), out)
	if rc != 0 {
		t.Fatalf("expected rc=0, got %d; stderr=%s", rc, stderr.String())
	}

	reloaded := config.Load(envPath)
	if got := reloaded.Get("GITHUB_TOKEN"); got != "ghp_json_token" {
		t.Fatalf("GITHUB_TOKEN = %q, want ghp_json_token", got)
	}
	if got := reloaded.Get("SUNSHINE_PASS"); got != "json-pass" {
		t.Fatalf("SUNSHINE_PASS = %q, want json-pass", got)
	}
	if got := reloaded.Get("GCP_PROJECT"); got != "json-proj" {
		t.Fatalf("GCP_PROJECT = %q, want json-proj", got)
	}
}

func TestHandleConfigSetRejectsSecretsOnArgv(t *testing.T) {
	secretKeys := []string{"SUNSHINE_PASS", "GITHUB_TOKEN", "WIN_PASSWORD", "TAILSCALE_AUTH_KEY", "sunshine_pass"}
	for _, key := range secretKeys {
		t.Run("kv_"+key, func(t *testing.T) {
			envPath := filepath.Join(t.TempDir(), ".env")
			env := config.Load(envPath)
			var stdout, stderr bytes.Buffer
			out := &output.Out{Stdout: &stdout, Stderr: &stderr, JSON: true}

			rc := handleConfigWithInput(env, []string{"set", key + "=MARKER_SECRET_VALUE"}, strings.NewReader(""), out)
			if rc == 0 {
				t.Fatalf("expected non-zero exit for secret %s on argv", key)
			}
			if !strings.Contains(stderr.String(), "--stdin") {
				t.Fatalf("expected error directing user to --stdin, got: %s", stderr.String())
			}
			if strings.Contains(stderr.String(), "MARKER_SECRET_VALUE") {
				t.Fatalf("secret value leaked in error output: %s", stderr.String())
			}
			reloaded := config.Load(envPath)
			if reloaded.Get(strings.ToUpper(key)) == "MARKER_SECRET_VALUE" {
				t.Fatalf("secret %s should not have been written to .env", key)
			}
		})

		t.Run("pair_"+key, func(t *testing.T) {
			envPath := filepath.Join(t.TempDir(), ".env")
			env := config.Load(envPath)
			var stdout, stderr bytes.Buffer
			out := &output.Out{Stdout: &stdout, Stderr: &stderr, JSON: true}

			rc := handleConfigWithInput(env, []string{"set", key, "MARKER_SECRET_VALUE"}, strings.NewReader(""), out)
			if rc == 0 {
				t.Fatalf("expected non-zero exit for secret %s on argv", key)
			}
			if !strings.Contains(stderr.String(), "--stdin") {
				t.Fatalf("expected error directing user to --stdin, got: %s", stderr.String())
			}
			if strings.Contains(stderr.String(), "MARKER_SECRET_VALUE") {
				t.Fatalf("secret value leaked in error output: %s", stderr.String())
			}
			reloaded := config.Load(envPath)
			if reloaded.Get(strings.ToUpper(key)) == "MARKER_SECRET_VALUE" {
				t.Fatalf("secret %s should not have been written to .env", key)
			}
		})
	}
}

func TestHandleConfigSetNonSecretArgvBackwardCompat(t *testing.T) {
	envPath := filepath.Join(t.TempDir(), ".env")
	env := config.Load(envPath)
	var stdout, stderr bytes.Buffer
	out := &output.Out{Stdout: &stdout, Stderr: &stderr, JSON: false}

	// Single KEY VALUE mode
	if rc := handleConfigWithInput(env, []string{"set", "GCP_PROJECT", "compat-proj"}, strings.NewReader(""), out); rc != 0 {
		t.Fatalf("single KEY VALUE failed: rc=%d stderr=%s", rc, stderr.String())
	}
	// Batch KEY=VALUE mode
	if rc := handleConfigWithInput(env, []string{"set", "GAME_RES=2560x1440", "GAME_FPS=120"}, strings.NewReader(""), out); rc != 0 {
		t.Fatalf("batch KEY=VALUE failed: rc=%d stderr=%s", rc, stderr.String())
	}

	reloaded := config.Load(envPath)
	if got := reloaded.Get("GCP_PROJECT"); got != "compat-proj" {
		t.Fatalf("GCP_PROJECT = %q, want compat-proj", got)
	}
	if got := reloaded.Get("GAME_RES"); got != "2560x1440" {
		t.Fatalf("GAME_RES = %q, want 2560x1440", got)
	}
	if got := reloaded.Get("GAME_FPS"); got != "120" {
		t.Fatalf("GAME_FPS = %q, want 120", got)
	}
}

func TestExtractSerialBootstrapLines(t *testing.T) {
	t.Run("installing", func(t *testing.T) {
		raw := "[cloudrig] Downloading nvidia-driver...\n[cloudrig] Installing nvidia-driver...\n"
		ready, lines := extractSerialBootstrapLines(raw)
		if ready {
			t.Fatalf("expected ready=false while installing")
		}
		if len(lines) != 2 {
			t.Fatalf("expected 2 relevant lines, got %d: %v", len(lines), lines)
		}
	})

	t.Run("ready", func(t *testing.T) {
		raw := "[cloudrig] Installing steam...\n[cloudrig] Bootstrap complete\n"
		ready, failed, lines := parseSerialBootstrapStatus(raw)
		if !ready || failed {
			t.Fatalf("expected ready=true failed=false, got ready=%v failed=%v", ready, failed)
		}
		if len(lines) != 2 {
			t.Fatalf("expected 2 relevant lines, got %d", len(lines))
		}
	})

	t.Run("failed_marker_prevents_ready", func(t *testing.T) {
		raw := strings.Join([]string{
			"[cloudrig] Downloading virtual-display-driver...",
			"Remove-Item -Path 'C:\\cloudrig-ready' -Force",
			"[cloudrig] Bootstrap failed: step=virtual-display-driver exit_code=404 error=Download failed",
		}, "\n")
		ready, failed, lines := parseSerialBootstrapStatus(raw)
		if ready {
			t.Fatalf("expected ready=false on bootstrap failure")
		}
		if !failed {
			t.Fatalf("expected failed=true on bootstrap failure")
		}
		gotReady, _ := extractSerialBootstrapLines(raw)
		if gotReady {
			t.Fatalf("extractSerialBootstrapLines must return ready=false when bootstrap failed")
		}
		foundFailure := false
		for _, l := range lines {
			if strings.Contains(l, "Bootstrap failed") {
				foundFailure = true
			}
		}
		if !foundFailure {
			t.Fatalf("expected failure line to be included in extracted lines: %v", lines)
		}
	})

	t.Run("cloudrig_failed_file_prevents_ready", func(t *testing.T) {
		raw := "[cloudrig] Bootstrap complete\nWrote C:\\cloudrig-failed due to installer exit code 1603\n"
		ready, failed, _ := parseSerialBootstrapStatus(raw)
		if ready || !failed {
			t.Fatalf("expected ready=false failed=true when C:\\cloudrig-failed appears after ready, got ready=%v failed=%v", ready, failed)
		}
	})

	t.Run("cleanup_line_does_not_trigger_ready", func(t *testing.T) {
		raw := "if not exist \"C:\\cloudrig-ready\" (\n  powershell.exe -File bootstrap.ps1\n)\n"
		ready, failed, _ := parseSerialBootstrapStatus(raw)
		if ready || failed {
			t.Fatalf("expected ready=false failed=false for SetupComplete.cmd check, got ready=%v failed=%v", ready, failed)
		}
	})
}

func setupTestEnvFile(t *testing.T, initial map[string]string) string {
	t.Helper()
	envPath := filepath.Join(t.TempDir(), ".env")
	t.Setenv("CLOUDRIG_ENV", envPath)
	t.Setenv("CLOUDRIG_JSON", "")
	t.Setenv("AYIS_JSON", "")
	if len(initial) > 0 {
		env := config.Load(envPath)
		entries := make([][2]string, 0, len(initial))
		for k, v := range initial {
			entries = append(entries, [2]string{k, v})
		}
		if err := env.SetBatch(entries); err != nil {
			t.Fatalf("seed test .env: %v", err)
		}
	}
	return envPath
}

func stubCloudHandlers(t *testing.T) (*[][]string, *[][]string) {
	t.Helper()
	var gcpCalls, awsCalls [][]string
	origGCP, origAWS := gcpHandler, awsHandler
	gcpHandler = func(_ context.Context, _ *config.Env, args []string, _ *output.Out) int {
		gcpCalls = append(gcpCalls, slices.Clone(args))
		return 0
	}
	awsHandler = func(_ context.Context, _ *config.Env, args []string, _ *output.Out) int {
		awsCalls = append(awsCalls, slices.Clone(args))
		return 0
	}
	t.Cleanup(func() {
		gcpHandler = origGCP
		awsHandler = origAWS
	})
	return &gcpCalls, &awsCalls
}

func TestRunTopLevelStopAndDestroyForwardFlags(t *testing.T) {
	ctx := context.Background()

	t.Run("gcp stop forwards name and zone flags", func(t *testing.T) {
		setupTestEnvFile(t, map[string]string{"CLOUD_PROVIDER": "gcp"})
		gcpCalls, awsCalls := stubCloudHandlers(t)

		rc := run(ctx, []string{"stop", "--name", "gaming-vm", "--zone", "us-central1-a"})
		if rc != 0 {
			t.Fatalf("expected rc=0, got %d", rc)
		}
		if len(*awsCalls) != 0 {
			t.Fatalf("expected no AWS calls, got %v", *awsCalls)
		}
		want := []string{"stop", "--name", "gaming-vm", "--zone", "us-central1-a"}
		if len(*gcpCalls) != 1 || !slices.Equal((*gcpCalls)[0], want) {
			t.Fatalf("gcp stop args = %v, want %v", *gcpCalls, want)
		}
	})

	t.Run("aws stop forwards instance-id flag", func(t *testing.T) {
		setupTestEnvFile(t, map[string]string{"CLOUD_PROVIDER": "aws"})
		gcpCalls, awsCalls := stubCloudHandlers(t)

		rc := run(ctx, []string{"stop", "--instance-id", "i-0abc1234567890def"})
		if rc != 0 {
			t.Fatalf("expected rc=0, got %d", rc)
		}
		if len(*gcpCalls) != 0 {
			t.Fatalf("expected no GCP calls, got %v", *gcpCalls)
		}
		want := []string{"stop", "--instance-id", "i-0abc1234567890def"}
		if len(*awsCalls) != 1 || !slices.Equal((*awsCalls)[0], want) {
			t.Fatalf("aws stop args = %v, want %v", *awsCalls, want)
		}
	})

	t.Run("gcp destroy forwards include-disks name and zone flags", func(t *testing.T) {
		setupTestEnvFile(t, map[string]string{"CLOUD_PROVIDER": "gcp"})
		gcpCalls, _ := stubCloudHandlers(t)

		rc := run(ctx, []string{"destroy", "--include-disks", "--name", "gaming-vm", "--zone", "asia-southeast1-b"})
		if rc != 0 {
			t.Fatalf("expected rc=0, got %d", rc)
		}
		want := []string{"destroy", "--include-disks", "--name", "gaming-vm", "--zone", "asia-southeast1-b"}
		if len(*gcpCalls) != 1 || !slices.Equal((*gcpCalls)[0], want) {
			t.Fatalf("gcp destroy args = %v, want %v", *gcpCalls, want)
		}
	})

	t.Run("aws destroy forwards purge flag", func(t *testing.T) {
		setupTestEnvFile(t, map[string]string{"CLOUD_PROVIDER": "aws"})
		_, awsCalls := stubCloudHandlers(t)

		rc := run(ctx, []string{"destroy", "--purge"})
		if rc != 0 {
			t.Fatalf("expected rc=0, got %d", rc)
		}
		want := []string{"destroy", "--purge"}
		if len(*awsCalls) != 1 || !slices.Equal((*awsCalls)[0], want) {
			t.Fatalf("aws destroy args = %v, want %v", *awsCalls, want)
		}
	})
}

func TestRunDispatchAndBuiltins(t *testing.T) {
	ctx := context.Background()

	t.Run("version contract and help succeed", func(t *testing.T) {
		setupTestEnvFile(t, nil)
		for _, args := range [][]string{
			{"--version"},
			{"--contract"},
			{},
			{"help"},
			{"-h"},
			{"--help"},
		} {
			if rc := run(ctx, args); rc != 0 {
				t.Fatalf("run(%v) = %d, want 0", args, rc)
			}
		}
	})

	t.Run("unknown command returns 1", func(t *testing.T) {
		setupTestEnvFile(t, nil)
		if rc := run(ctx, []string{"--json", "not-a-command"}); rc != 1 {
			t.Fatalf("expected rc=1 for unknown command, got %d", rc)
		}
	})

	t.Run("explicit gcp aws status and open routing", func(t *testing.T) {
		setupTestEnvFile(t, map[string]string{"CLOUD_PROVIDER": "aws"})
		gcpCalls, awsCalls := stubCloudHandlers(t)

		if rc := run(ctx, []string{"gcp", "quota"}); rc != 0 {
			t.Fatalf("gcp quota rc=%d", rc)
		}
		if rc := run(ctx, []string{"aws", "discover"}); rc != 0 {
			t.Fatalf("aws discover rc=%d", rc)
		}
		if rc := run(ctx, []string{"status"}); rc != 0 {
			t.Fatalf("status rc=%d", rc)
		}
		if rc := run(ctx, []string{"open"}); rc != 0 {
			t.Fatalf("open rc=%d", rc)
		}

		if len(*gcpCalls) != 1 || !slices.Equal((*gcpCalls)[0], []string{"quota"}) {
			t.Fatalf("unexpected gcp calls: %v", *gcpCalls)
		}
		if len(*awsCalls) != 3 ||
			!slices.Equal((*awsCalls)[0], []string{"discover"}) ||
			!slices.Equal((*awsCalls)[1], []string{"status"}) ||
			!slices.Equal((*awsCalls)[2], []string{"open"}) {
			t.Fatalf("unexpected aws calls: %v", *awsCalls)
		}
	})
}

func TestHandleConfig(t *testing.T) {
	envPath := setupTestEnvFile(t, nil)
	env := config.Load(envPath)

	var stdout, stderr bytes.Buffer
	out := &output.Out{Stdout: &stdout, Stderr: &stderr, JSON: true}

	if rc := handleConfig(env, []string{"set", "CLOUD_PROVIDER", "aws"}, out); rc != 0 {
		t.Fatalf("config set single failed: rc=%d stderr=%s", rc, stderr.String())
	}
	if got := env.Get("CLOUD_PROVIDER"); got != "aws" {
		t.Fatalf("CLOUD_PROVIDER = %q, want aws", got)
	}

	if rc := handleConfig(env, []string{"set", "AWS_REGION=us-east-1", "AWS_INSTANCE_NAME=rig1"}, out); rc != 0 {
		t.Fatalf("config set batch failed: rc=%d stderr=%s", rc, stderr.String())
	}
	if env.Get("AWS_REGION") != "us-east-1" || env.Get("AWS_INSTANCE_NAME") != "rig1" {
		t.Fatalf("batch config values not persisted: region=%q name=%q", env.Get("AWS_REGION"), env.Get("AWS_INSTANCE_NAME"))
	}

	stdout.Reset()
	if rc := handleConfig(env, []string{"list"}, out); rc != 0 {
		t.Fatalf("config list JSON failed: rc=%d", rc)
	}
	var listed map[string]string
	if err := json.Unmarshal(stdout.Bytes(), &listed); err != nil {
		t.Fatalf("unmarshal config list JSON: %v", err)
	}
	if listed["AWS_REGION"] != "us-east-1" {
		t.Fatalf("listed AWS_REGION = %q, want us-east-1", listed["AWS_REGION"])
	}

	if rc := handleConfig(env, []string{"get"}, out); rc != 1 {
		t.Fatalf("config get without key should fail with rc=1, got %d", rc)
	}
	if rc := handleConfig(env, []string{"set"}, out); rc != 1 {
		t.Fatalf("config set without args should fail with rc=1, got %d", rc)
	}
	if rc := handleConfig(env, []string{"unknown"}, out); rc != 1 {
		t.Fatalf("config unknown subcommand should fail with rc=1, got %d", rc)
	}
	if !strings.Contains(stderr.String(), `"t":"error"`) {
		t.Fatalf("expected error NDJSON events in stderr, got: %s", stderr.String())
	}
}

func TestRunLatencyBypassesUnrelatedEnvValidation(t *testing.T) {
	envPath := setupTestEnvFile(t, nil)
	if err := os.WriteFile(envPath, []byte("AWS_DISK_TYPE=invalid-disk\n"), 0o600); err != nil {
		t.Fatalf("write invalid .env: %v", err)
	}

	// Operational commands must still fail fast on invalid .env.
	if rc := run(context.Background(), []string{"status"}); rc != 1 {
		t.Fatalf("expected status to fail on invalid .env, got rc=%d", rc)
	}

	// Latency command should bypass unrelated .env errors and reach handleLatency
	// flag validation (e.g., rejecting an unknown flag rather than failing on AWS_DISK_TYPE).
	var stdout, stderr bytes.Buffer
	env := config.Load(envPath)
	out := &output.Out{Stdout: &stdout, Stderr: &stderr, JSON: true}
	if rc := handleLatency(context.Background(), env, []string{"--provider", "invalid"}, out); rc != 1 {
		t.Fatalf("expected handleLatency to reject unsupported provider, got rc=%d", rc)
	}
	if !strings.Contains(stderr.String(), "unsupported provider") {
		t.Fatalf("expected unsupported provider error, got: %s", stderr.String())
	}
	if rc := run(context.Background(), []string{"latency", "--provider", "invalid"}); rc != 1 {
		t.Fatalf("expected latency with invalid provider to return rc=1, got %d", rc)
	}
}
