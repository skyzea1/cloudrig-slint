package main

import (
	"bytes"
	"context"
	"encoding/json"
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
		"TAILSCALE_HOSTNAME":    "cloudrig-vm",
		"TAILSCALE_AUTH_KEY":    "tskey-test",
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
		"TAILSCALE_HOSTNAME":    "cloudrig-vm",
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
		"TAILSCALE_HOSTNAME":    "cloudrig-vm",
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
