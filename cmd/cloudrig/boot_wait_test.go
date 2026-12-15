package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/skyzea1/cloudrig-slint/internal/config"
	"github.com/skyzea1/cloudrig-slint/internal/output"
)

type parsedEvent struct {
	T     string `json:"t"`
	ID    string `json:"id"`
	State string `json:"state"`
	Text  string `json:"text"`
}

func parseNDJSON(t *testing.T, raw string) []parsedEvent {
	t.Helper()
	var events []parsedEvent
	for _, line := range strings.Split(strings.TrimSpace(raw), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var ev parsedEvent
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			t.Fatalf("invalid NDJSON line %q: %v", line, err)
		}
		events = append(events, ev)
	}
	return events
}

func TestRefreshPostStartIPWaitsForFreshIP(t *testing.T) {
	var stderr bytes.Buffer
	out := &output.Out{Stderr: &stderr, JSON: true}

	calls := 0
	fetch := func(ctx context.Context) (vmStatusSnapshot, error) {
		calls++
		if calls < 3 {
			return vmStatusSnapshot{Exists: true, Status: "RUNNING", ExternalIP: ""}, nil
		}
		return vmStatusSnapshot{Exists: true, Status: "RUNNING", ExternalIP: "54.169.42.18"}, nil
	}

	ip, err := refreshPostStartIP(context.Background(), out, fetch, 5*time.Millisecond, 200*time.Millisecond)
	if err != nil {
		t.Fatalf("refreshPostStartIP() error: %v", err)
	}
	if ip != "54.169.42.18" {
		t.Fatalf("expected fresh IP 54.169.42.18, got %q", ip)
	}

	events := parseNDJSON(t, stderr.String())
	if len(events) != 2 {
		t.Fatalf("expected 2 NDJSON events, got %d: %+v", len(events), events)
	}
	if events[0].ID != "ip-refresh" || events[0].State != "running" {
		t.Fatalf("unexpected first event: %+v", events[0])
	}
	if events[1].ID != "ip-refresh" || events[1].State != "ok" || !strings.Contains(events[1].Text, "54.169.42.18") {
		t.Fatalf("unexpected second event: %+v", events[1])
	}
}

func TestWaitForStreamingReadyRetriesTailscaleAndSunshine(t *testing.T) {
	var stderr bytes.Buffer
	out := &output.Out{Stderr: &stderr, JSON: true}

	tsAttempts := 0
	probeAttempts := 0

	cfg := bootWaitConfig{
		Timeout:          2 * time.Second,
		PollInterval:     5 * time.Millisecond,
		ProbeTimeout:     10 * time.Millisecond,
		TailscaleHost:    "cloudrig-box",
		TailscaleAuthKey: "tskey-auth-test",
		ResolveTailscale: func(ctx context.Context, host string) string {
			tsAttempts++
			if tsAttempts >= 2 {
				return "100.88.14.9"
			}
			return ""
		},
		ProbeTCP: func(host, port string, timeout time.Duration) bool {
			if host == "100.88.14.9" && port == "47989" {
				probeAttempts++
				return probeAttempts >= 3
			}
			return false
		},
	}

	res, err := waitForStreamingReady(context.Background(), cfg, out, "AWS EC2 VM", "54.169.42.18")
	if err != nil {
		t.Fatalf("waitForStreamingReady() error: %v", err)
	}
	if res.TargetHost != "100.88.14.9" || !res.ViaTailscale {
		t.Fatalf("unexpected readiness result: %+v", res)
	}

	events := parseNDJSON(t, stderr.String())
	expectedStages := []struct {
		id    string
		state string
	}{
		{"network-wait", "running"},
		{"network-wait", "ok"},
		{"sunshine-probe", "running"},
		{"sunshine-probe", "ok"},
	}
	if len(events) != len(expectedStages) {
		t.Fatalf("expected %d stage events, got %d: %+v", len(expectedStages), len(events), events)
	}
	for i, exp := range expectedStages {
		if events[i].ID != exp.id || events[i].State != exp.state {
			t.Fatalf("event[%d] = %+v, want id=%s state=%s", i, events[i], exp.id, exp.state)
		}
	}
}

func TestWaitForStreamingReadyTimeoutNamesLastCompletedStage(t *testing.T) {
	var stderr bytes.Buffer
	out := &output.Out{Stderr: &stderr, JSON: true}

	cfg := bootWaitConfig{
		Timeout:          40 * time.Millisecond,
		PollInterval:     10 * time.Millisecond,
		ProbeTimeout:     10 * time.Millisecond,
		TailscaleHost:    "cloudrig-box",
		TailscaleAuthKey: "tskey-auth-test",
		ResolveTailscale: func(ctx context.Context, host string) string {
			return "100.88.14.9"
		},
		ProbeTCP: func(host, port string, timeout time.Duration) bool {
			return false
		},
	}

	res, err := waitForStreamingReady(context.Background(), cfg, out, "GCP VM cloudrig-box", "34.124.10.2")
	if err == nil {
		t.Fatal("expected timeout error, got nil")
	}
	if !strings.Contains(err.Error(), "last completed stage: Tailscale Online (100.88.14.9)") {
		t.Fatalf("expected last completed stage in error, got: %v", err)
	}
	if !strings.Contains(res.LastCompletedStage, "Tailscale Online") {
		t.Fatalf("expected Tailscale Online as last completed stage, got: %q", res.LastCompletedStage)
	}
}

func TestWaitForStreamingReadyHonorsCancellation(t *testing.T) {
	var stderr bytes.Buffer
	out := &output.Out{Stderr: &stderr, JSON: true}

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(25 * time.Millisecond)
		cancel()
	}()

	cfg := bootWaitConfig{
		Timeout:          5 * time.Second,
		PollInterval:     10 * time.Millisecond,
		ProbeTimeout:     10 * time.Millisecond,
		TailscaleHost:    "cloudrig-box",
		TailscaleAuthKey: "tskey-auth-test",
		ResolveTailscale: func(ctx context.Context, host string) string { return "" },
		ProbeTCP:         func(host, port string, timeout time.Duration) bool { return false },
	}

	_, err := waitForStreamingReady(ctx, cfg, out, "AWS EC2 VM", "54.169.42.18")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got: %v", err)
	}
}

func TestPopulateStreamingReadinessSkipsTailscaleForSecondaryVM(t *testing.T) {
	origResolve := resolveTailscaleIPFn
	origProbe := probeTCPContextFn
	t.Cleanup(func() {
		resolveTailscaleIPFn = origResolve
		probeTCPContextFn = origProbe
	})

	tsCalled := false
	resolveTailscaleIPFn = func(ctx context.Context, host string) string {
		tsCalled = true
		return "100.64.0.1"
	}
	var probedHost, probedPort string
	probeTCPContextFn = func(ctx context.Context, host, port string, timeout time.Duration) bool {
		probedHost = host
		probedPort = port
		return true
	}

	env := &config.Env{Values: map[string]string{
		"TAILSCALE_HOSTNAME": "vm-1-tailscale",
	}}
	tsIP, ready := populateStreamingReadiness(context.Background(), env, "34.124.88.19", false)
	if tsCalled {
		t.Fatal("expected ResolveTailscaleIP not to be called for secondary VM")
	}
	if tsIP != "" {
		t.Fatalf("expected empty tailscaleIP for secondary VM, got %q", tsIP)
	}
	if !ready {
		t.Fatal("expected sunshineReady=true when direct IP probe succeeds")
	}
	if probedHost != "34.124.88.19" || probedPort != "47989" {
		t.Fatalf("expected probe on 34.124.88.19:47989, got %s:%s", probedHost, probedPort)
	}
}

func TestPopulateStreamingReadinessUsesTailscaleForDefaultVM(t *testing.T) {
	origResolve := resolveTailscaleIPFn
	origProbe := probeTCPContextFn
	t.Cleanup(func() {
		resolveTailscaleIPFn = origResolve
		probeTCPContextFn = origProbe
	})

	var resolvedHost string
	resolveTailscaleIPFn = func(ctx context.Context, host string) string {
		resolvedHost = host
		return "100.64.0.1"
	}
	var probedHost string
	probeTCPContextFn = func(ctx context.Context, host, port string, timeout time.Duration) bool {
		probedHost = host
		return true
	}

	env := &config.Env{Values: map[string]string{
		"TAILSCALE_HOSTNAME": "vm-1-tailscale",
	}}
	tsIP, ready := populateStreamingReadiness(context.Background(), env, "34.124.88.19", true)
	if resolvedHost != "vm-1-tailscale" {
		t.Fatalf("expected ResolveTailscaleIP(vm-1-tailscale), got %q", resolvedHost)
	}
	if tsIP != "100.64.0.1" || !ready || probedHost != "100.64.0.1" {
		t.Fatalf("unexpected result: tsIP=%q ready=%v probedHost=%q", tsIP, ready, probedHost)
	}
}
