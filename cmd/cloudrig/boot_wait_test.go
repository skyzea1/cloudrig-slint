package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/skyzea1/cloudrig-slint/internal/output"
	"github.com/skyzea1/cloudrig-slint/internal/stream"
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

func readyBootCfg() bootWaitConfig {
	return bootWaitConfig{
		Timeout:          time.Second,
		PollInterval:     5 * time.Millisecond,
		ProbeTimeout:     10 * time.Millisecond,
		TailscaleHost:    "cloudrig-box",
		TailscaleAuthKey: "tskey-auth-test",
		ResolveTailscale: func(ctx context.Context, host string) string { return "100.88.14.9" },
		ProbeTCPCtx:      func(ctx context.Context, host, port string, timeout time.Duration) bool { return true },
	}
}

func TestRunOpenSessionDetachedAutoStopOnMoonlightCrash(t *testing.T) {
	var stderr bytes.Buffer
	out := &output.Out{Stderr: &stderr, JSON: true}

	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	stopped := false
	rc := runOpenSession(context.Background(), out, openSessionOptions{
		VMLabel:    "GCP VM cloudrig-box",
		FallbackIP: "34.124.10.2",
		StartedVM:  true,
		AutoStop:   true,
		BootCfg:    readyBootCfg(),
		Now:        func() time.Time { return now },
		LaunchMoonlight: func(ctx context.Context, target string, waitForExit bool) error {
			now = now.Add(30 * time.Second)
			return &stream.MoonlightExitError{Err: errors.New("exit status 1"), Cancelled: false}
		},
		StopVM: func(stopCtx context.Context) error {
			if stopCtx.Err() != nil {
				t.Fatalf("expected live detached stop context, got %v", stopCtx.Err())
			}
			stopped = true
			return nil
		},
	})
	if rc != 0 {
		t.Fatalf("expected rc=0 after detached auto-stop on crash, got %d", rc)
	}
	if !stopped {
		t.Fatal("expected detached Layer 1 auto-stop to run after Moonlight crash (>=5s)")
	}
}

func TestRunOpenSessionSkipsAutoStopOnPreLaunchError(t *testing.T) {
	var stderr bytes.Buffer
	out := &output.Out{Stderr: &stderr, JSON: true}

	stopped := false
	rc := runOpenSession(context.Background(), out, openSessionOptions{
		VMLabel:    "GCP VM cloudrig-box",
		FallbackIP: "34.124.10.2",
		StartedVM:  true,
		AutoStop:   true,
		BootCfg:    readyBootCfg(),
		LaunchMoonlight: func(ctx context.Context, target string, waitForExit bool) error {
			return errors.New("moonlight client not found")
		},
		StopVM: func(stopCtx context.Context) error {
			stopped = true
			return nil
		},
	})
	if rc != 1 {
		t.Fatalf("expected rc=1 on pre-launch error, got %d", rc)
	}
	if stopped {
		t.Fatal("pre-launch error must not trigger auto-stop")
	}
}

func TestRunOpenSessionDetachedAutoStopOnSignalDuringSessionAndBoot(t *testing.T) {
	// 1. Signal during Moonlight session (even <5s) triggers detached auto-stop.
	t.Run("signal during session", func(t *testing.T) {
		var stderr bytes.Buffer
		out := &output.Out{Stderr: &stderr, JSON: true}
		ctx, cancel := context.WithCancel(context.Background())

		stoppedWithLiveCtx := false
		rc := runOpenSession(ctx, out, openSessionOptions{
			VMLabel:    "AWS EC2 VM cloudrig-dev",
			FallbackIP: "54.169.42.18",
			StartedVM:  false,
			AutoStop:   true,
			BootCfg:    readyBootCfg(),
			LaunchMoonlight: func(launchCtx context.Context, target string, waitForExit bool) error {
				cancel()
				return &stream.MoonlightExitError{Err: context.Canceled, Cancelled: true}
			},
			StopVM: func(stopCtx context.Context) error {
				stoppedWithLiveCtx = stopCtx.Err() == nil
				return nil
			},
		})
		if rc != 130 {
			t.Fatalf("expected rc=130 on signal cancellation, got %d", rc)
		}
		if !stoppedWithLiveCtx {
			t.Fatal("expected detached auto-stop with non-cancelled context on session SIGINT/SIGTERM")
		}
	})

	// 2. Signal during cold-start boot wait (StartedVM=true) triggers detached auto-stop.
	t.Run("signal during cold-start boot wait", func(t *testing.T) {
		var stderr bytes.Buffer
		out := &output.Out{Stderr: &stderr, JSON: true}
		ctx, cancel := context.WithCancel(context.Background())
		go func() {
			time.Sleep(20 * time.Millisecond)
			cancel()
		}()

		stoppedWithLiveCtx := false
		cfg := bootWaitConfig{
			Timeout:          2 * time.Second,
			PollInterval:     10 * time.Millisecond,
			ProbeTimeout:     10 * time.Millisecond,
			TailscaleHost:    "cloudrig-box",
			TailscaleAuthKey: "tskey-auth-test",
			ResolveTailscale: func(ctx context.Context, host string) string { return "" },
			ProbeTCPCtx:      func(ctx context.Context, host, port string, timeout time.Duration) bool { return false },
		}
		rc := runOpenSession(ctx, out, openSessionOptions{
			VMLabel:    "AWS EC2 VM cloudrig-dev",
			FallbackIP: "54.169.42.18",
			StartedVM:  true,
			AutoStop:   true,
			BootCfg:    cfg,
			LaunchMoonlight: func(launchCtx context.Context, target string, waitForExit bool) error {
				t.Fatal("should not launch Moonlight when cancelled during boot wait")
				return nil
			},
			StopVM: func(stopCtx context.Context) error {
				stoppedWithLiveCtx = stopCtx.Err() == nil
				return nil
			},
		})
		if rc != 130 {
			t.Fatalf("expected rc=130 on boot-wait cancellation, got %d", rc)
		}
		if !stoppedWithLiveCtx {
			t.Fatal("expected detached auto-stop with non-cancelled context on cold-start boot SIGINT/SIGTERM")
		}
	})
}

func TestParseTargetFlags(t *testing.T) {
	f := parseTargetFlags([]string{"--name", "dev-l4", "--zone", "asia-east1-a", "--instance-id", "i-0abc123", "--include-disks"})
	if f.Name != "dev-l4" || f.Zone != "asia-east1-a" || f.InstanceID != "i-0abc123" || !f.IncludeAll {
		t.Fatalf("unexpected parsed flags: %+v", f)
	}
}
