package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/skyzea1/cloudrig-slint/internal/config"
	"github.com/skyzea1/cloudrig-slint/internal/output"
	"github.com/skyzea1/cloudrig-slint/internal/stream"
)

type capturedEvent struct {
	Type  string `json:"t"`
	ID    string `json:"id"`
	State string `json:"state"`
	Text  string `json:"text"`
}

func parseEvents(t *testing.T, buf *bytes.Buffer) []capturedEvent {
	t.Helper()
	var events []capturedEvent
	for _, line := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var ev capturedEvent
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			t.Fatalf("invalid NDJSON event %q: %v", line, err)
		}
		events = append(events, ev)
	}
	return events
}

func newTestOut() (*output.Out, *bytes.Buffer) {
	buf := &bytes.Buffer{}
	return &output.Out{Stdout: &bytes.Buffer{}, Stderr: buf, JSON: true}, buf
}

func TestOpenSessionColdBootIPRefreshAndReadinessRetries(t *testing.T) {
	out, stderr := newTestOut()

	refreshCalls := 0
	probeAttempts := 0
	var probedHosts []string
	launchedTarget := ""
	stopCalled := false

	fakeNow := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)

	rc := runOpenSession(context.Background(), out, openSessionConfig{
		VMLabel:            "GCP VM cloudrig",
		FallbackIP:         "", // empty pre-boot IP
		StartedVM:          true,
		TailscaleHost:      "cloudrig-ts",
		TailscaleKey:       "tskey-auth-123",
		AutoStop:           true,
		ReadinessTimeout:   30 * time.Second,
		PollInterval:       5 * time.Millisecond,
		ProbeTimeout:       10 * time.Millisecond,
		ProgressInterval:   5 * time.Second,
		MinSessionDuration: 5 * time.Second,
		Now:                func() time.Time { return fakeNow },
		ResolveTailscaleIP: func(ctx context.Context, hostname string) string {
			// Tailscale comes up on the 3rd attempt
			if probeAttempts >= 2 {
				return "100.64.0.42"
			}
			return ""
		},
		RefreshIP: func(ctx context.Context) (string, error) {
			refreshCalls++
			return "34.87.1.2", nil
		},
		ProbeTCP: func(ctx context.Context, host, port string, timeout time.Duration) bool {
			probeAttempts++
			probedHosts = append(probedHosts, host)
			if probeAttempts < 3 {
				fakeNow = fakeNow.Add(6 * time.Second)
				return false
			}
			return true
		},
		LaunchMoonlight: func(ctx context.Context, target string, waitForExit bool) error {
			launchedTarget = target
			fakeNow = fakeNow.Add(10 * time.Second)
			return nil
		},
		StopVM: func(ctx context.Context) error {
			stopCalled = true
			return nil
		},
	})

	if rc != 0 {
		t.Fatalf("expected rc=0, got %d (stderr=%s)", rc, stderr.String())
	}
	if refreshCalls != 1 {
		t.Fatalf("expected 1 RefreshIP call, got %d", refreshCalls)
	}
	if len(probedHosts) != 3 || probedHosts[0] != "34.87.1.2" || probedHosts[2] != "100.64.0.42" {
		t.Fatalf("unexpected probed hosts: %v", probedHosts)
	}
	if launchedTarget != "100.64.0.42" {
		t.Fatalf("expected Moonlight to launch against 100.64.0.42, got %q", launchedTarget)
	}
	if !stopCalled {
		t.Fatal("expected StopVM to be called after >=5s session")
	}

	events := parseEvents(t, stderr)
	readinessSteps := 0
	for _, ev := range events {
		if ev.Type == "step" && (ev.ID == "network-wait" || ev.ID == "sunshine-probe") && ev.State == "running" {
			readinessSteps++
		}
	}
	if readinessSteps < 2 {
		t.Fatalf("expected periodic readiness step events, got %d (%v)", readinessSteps, events)
	}
}

func TestOpenSessionReadinessTimeoutLeavesVMRunningWithBootstrapHint(t *testing.T) {
	cases := []struct {
		name       string
		tsIP       string
		tsKey      string
		fallbackIP string
		wantSubstr string
	}{
		{
			name:       "tailscale peer not online yet",
			tsIP:       "",
			tsKey:      "tskey-auth-123",
			fallbackIP: "34.87.1.2",
			wantSubstr: "not online yet",
		},
		{
			name:       "tailscale connected but sunshine not listening",
			tsIP:       "100.64.0.99",
			tsKey:      "tskey-auth-123",
			fallbackIP: "34.87.1.2",
			wantSubstr: "not listening on port 47989",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out, stderr := newTestOut()
			stopCalled := false
			launchCalled := false
			fakeNow := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)

			rc := runOpenSession(context.Background(), out, openSessionConfig{
				VMLabel:          "GCP VM cloudrig",
				FallbackIP:       tc.fallbackIP,
				StartedVM:        true,
				TailscaleHost:    "cloudrig-ts",
				TailscaleKey:     tc.tsKey,
				AutoStop:         true,
				ReadinessTimeout: 10 * time.Second,
				PollInterval:     time.Millisecond,
				Now:              func() time.Time { return fakeNow },
				ResolveTailscaleIP: func(ctx context.Context, hostname string) string {
					return tc.tsIP
				},
				ProbeTCP: func(ctx context.Context, host, port string, timeout time.Duration) bool {
					fakeNow = fakeNow.Add(6 * time.Second)
					return false
				},
				LaunchMoonlight: func(ctx context.Context, target string, waitForExit bool) error {
					launchCalled = true
					return nil
				},
				StopVM: func(ctx context.Context) error {
					stopCalled = true
					return nil
				},
			})

			if rc != 1 {
				t.Fatalf("expected rc=1 on timeout, got %d", rc)
			}
			if launchCalled {
				t.Fatal("Moonlight must not be launched on readiness timeout")
			}
			if stopCalled {
				t.Fatal("VM must be left running on readiness timeout (first-boot bootstrap)")
			}
			if !strings.Contains(stderr.String(), tc.wantSubstr) {
				t.Fatalf("expected stderr to contain %q for GUI error hint matching, got %s", tc.wantSubstr, stderr.String())
			}
		})
	}
}

func TestOpenSessionPreLaunchMoonlightErrorSkipsAutoStop(t *testing.T) {
	out, stderr := newTestOut()
	stopCalled := false

	rc := runOpenSession(context.Background(), out, openSessionConfig{
		VMLabel:            "AWS EC2 VM",
		FallbackIP:         "54.169.10.20",
		StartedVM:          true,
		AutoStop:           true,
		ResolveTailscaleIP: func(ctx context.Context, hostname string) string { return "100.64.0.10" },
		ProbeTCP:           func(ctx context.Context, host, port string, timeout time.Duration) bool { return true },
		LaunchMoonlight: func(ctx context.Context, target string, waitForExit bool) error {
			return errors.New("moonlight client not found; install it from https://moonlight-stream.org")
		},
		StopVM: func(ctx context.Context) error {
			stopCalled = true
			return nil
		},
	})

	if rc != 1 {
		t.Fatalf("expected rc=1, got %d", rc)
	}
	if stopCalled {
		t.Fatal("auto-stop must NOT run on pre-launch error (missing Moonlight binary)")
	}
	if !strings.Contains(stderr.String(), "not found") {
		t.Fatalf("expected error message in stderr, got %s", stderr.String())
	}
}

func TestOpenSessionAbnormalMoonlightExitAfter5sTriggersAutoStop(t *testing.T) {
	out, _ := newTestOut()
	stopCalled := false
	fakeNow := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)

	rc := runOpenSession(context.Background(), out, openSessionConfig{
		VMLabel:            "GCP VM cloudrig",
		FallbackIP:         "34.87.1.2",
		StartedVM:          false,
		AutoStop:           true,
		MinSessionDuration: 5 * time.Second,
		Now:                func() time.Time { return fakeNow },
		ResolveTailscaleIP: func(ctx context.Context, hostname string) string { return "100.64.0.10" },
		ProbeTCP:           func(ctx context.Context, host, port string, timeout time.Duration) bool { return true },
		LaunchMoonlight: func(ctx context.Context, target string, waitForExit bool) error {
			fakeNow = fakeNow.Add(12 * time.Second)
			return &stream.MoonlightExitError{Err: errors.New("exit status 1"), Cancelled: false}
		},
		StopVM: func(ctx context.Context) error {
			stopCalled = true
			return nil
		},
	})

	if rc != 0 {
		t.Fatalf("expected rc=0 after successful auto-stop, got %d", rc)
	}
	if !stopCalled {
		t.Fatal("expected StopVM to be called after abnormal Moonlight exit lasting >= 5s")
	}
}

func TestOpenSessionImmediateMoonlightExitUnder5sSkipsAutoStop(t *testing.T) {
	out, _ := newTestOut()
	stopCalled := false
	fakeNow := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)

	rc := runOpenSession(context.Background(), out, openSessionConfig{
		VMLabel:            "GCP VM cloudrig",
		FallbackIP:         "34.87.1.2",
		StartedVM:          false,
		AutoStop:           true,
		MinSessionDuration: 5 * time.Second,
		Now:                func() time.Time { return fakeNow },
		ResolveTailscaleIP: func(ctx context.Context, hostname string) string { return "100.64.0.10" },
		ProbeTCP:           func(ctx context.Context, host, port string, timeout time.Duration) bool { return true },
		LaunchMoonlight: func(ctx context.Context, target string, waitForExit bool) error {
			fakeNow = fakeNow.Add(2 * time.Second)
			return &stream.MoonlightExitError{Err: errors.New("exit status 1"), Cancelled: false}
		},
		StopVM: func(ctx context.Context) error {
			stopCalled = true
			return nil
		},
	})

	if rc != 1 {
		t.Fatalf("expected rc=1 for immediate non-zero Moonlight failure, got %d", rc)
	}
	if stopCalled {
		t.Fatal("expected auto-stop to be skipped when non-signal Moonlight exit lasts <5s")
	}
}

func TestOpenSessionSignalCancelDuringMoonlightUsesDetachedStopContext(t *testing.T) {
	out, _ := newTestOut()
	ctx, cancel := context.WithCancel(context.Background())

	stopCalled := false
	var stopCtxErr error
	var stopHasDeadline bool
	fakeNow := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)

	rc := runOpenSession(ctx, out, openSessionConfig{
		VMLabel:            "AWS EC2 VM",
		FallbackIP:         "54.169.10.20",
		StartedVM:          false,
		AutoStop:           true,
		MinSessionDuration: 5 * time.Second,
		StopTimeout:        2 * time.Minute,
		Now:                func() time.Time { return fakeNow },
		ResolveTailscaleIP: func(ctx context.Context, hostname string) string { return "100.64.0.10" },
		ProbeTCP:           func(ctx context.Context, host, port string, timeout time.Duration) bool { return true },
		LaunchMoonlight: func(lctx context.Context, target string, waitForExit bool) error {
			// Cancel even before 5s: signal cancellation must still auto-stop.
			fakeNow = fakeNow.Add(1 * time.Second)
			cancel()
			return &stream.MoonlightExitError{Err: context.Canceled, Cancelled: true}
		},
		StopVM: func(stopCtx context.Context) error {
			stopCalled = true
			stopCtxErr = stopCtx.Err()
			_, stopHasDeadline = stopCtx.Deadline()
			return nil
		},
	})

	if rc != 130 {
		t.Fatalf("expected rc=130 on signal cancellation, got %d", rc)
	}
	if !stopCalled {
		t.Fatal("expected StopVM to be called on signal cancellation during Moonlight")
	}
	if stopCtxErr != nil {
		t.Fatalf("expected detached stopCtx to be active (nil Err), got %v", stopCtxErr)
	}
	if !stopHasDeadline {
		t.Fatal("expected detached stopCtx to have a bounded deadline")
	}
}

func TestOpenSessionSignalCancelDuringBootStopsNewlyStartedVM(t *testing.T) {
	out, _ := newTestOut()
	ctx, cancel := context.WithCancel(context.Background())

	stopCalled := false
	var stopCtxErr error

	rc := runOpenSession(ctx, out, openSessionConfig{
		VMLabel:            "GCP VM cloudrig",
		FallbackIP:         "34.87.1.2",
		StartedVM:          true,
		AutoStop:           true,
		ReadinessTimeout:   30 * time.Second,
		PollInterval:       50 * time.Millisecond,
		ResolveTailscaleIP: func(ctx context.Context, hostname string) string { return "" },
		ProbeTCP: func(pctx context.Context, host, port string, timeout time.Duration) bool {
			cancel()
			return false
		},
		LaunchMoonlight: func(ctx context.Context, target string, waitForExit bool) error {
			t.Fatal("Moonlight should not be launched after boot cancellation")
			return nil
		},
		StopVM: func(stopCtx context.Context) error {
			stopCalled = true
			stopCtxErr = stopCtx.Err()
			return nil
		},
	})

	if rc != 130 {
		t.Fatalf("expected rc=130 on signal cancellation during boot, got %d", rc)
	}
	if !stopCalled {
		t.Fatal("expected newly started VM to be auto-stopped on signal cancellation during boot")
	}
	if stopCtxErr != nil {
		t.Fatalf("expected detached stopCtx to be active, got %v", stopCtxErr)
	}
}

func TestOpenSessionSignalCancelDuringBootLeavesPreExistingVMRunning(t *testing.T) {
	out, _ := newTestOut()
	ctx, cancel := context.WithCancel(context.Background())

	stopCalled := false
	rc := runOpenSession(ctx, out, openSessionConfig{
		VMLabel:            "GCP VM cloudrig",
		FallbackIP:         "34.87.1.2",
		StartedVM:          false,
		AutoStop:           true,
		ReadinessTimeout:   30 * time.Second,
		PollInterval:       50 * time.Millisecond,
		ResolveTailscaleIP: func(ctx context.Context, hostname string) string { return "" },
		ProbeTCP: func(pctx context.Context, host, port string, timeout time.Duration) bool {
			cancel()
			return false
		},
		StopVM: func(stopCtx context.Context) error {
			stopCalled = true
			return nil
		},
	})

	if rc != 130 {
		t.Fatalf("expected rc=130, got %d", rc)
	}
	if stopCalled {
		t.Fatal("VM that was already running before open must not be auto-stopped on boot-wait cancel")
	}
}

func TestProbeTCPContextRespectsLiveListenerAndCancel(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()

	host, port, err := net.SplitHostPort(ln.Addr().String())
	if err != nil {
		t.Fatalf("split host/port: %v", err)
	}

	if !probeTCPContext(context.Background(), host, port, time.Second) {
		t.Fatal("expected probeTCPContext to succeed against active listener")
	}

	cancelledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if probeTCPContext(cancelledCtx, host, port, time.Second) {
		t.Fatal("expected probeTCPContext to return false for cancelled context")
	}
}

func TestBuildOpenSessionConfigTailscaleIsolation(t *testing.T) {
	env := &config.Env{Values: map[string]string{
		"TAILSCALE_HOSTNAME": "primary-box",
		"TAILSCALE_AUTH_KEY": "tskey-auth-primary",
	}}

	t.Run("secondary target skips TAILSCALE_HOSTNAME and launches Moonlight against fallback IP", func(t *testing.T) {
		out, stderr := newTestOut()
		cfg := buildOpenSessionConfig(env, "GCP VM secondary-l4", "34.87.99.2", true, false, nil, nil)
		if cfg.TailscaleHost != "" || cfg.TailscaleKey != "" {
			t.Fatalf("expected empty Tailscale config for secondary target, got host=%q key=%q", cfg.TailscaleHost, cfg.TailscaleKey)
		}

		tsCalled := false
		launchedTarget := ""
		cfg.ResolveTailscaleIP = func(ctx context.Context, hostname string) string {
			tsCalled = true
			return "100.64.0.1"
		}
		cfg.ProbeTCP = func(ctx context.Context, host, port string, timeout time.Duration) bool {
			return host == "34.87.99.2" && port == "47989"
		}
		cfg.LaunchMoonlight = func(ctx context.Context, target string, waitForExit bool) error {
			launchedTarget = target
			return nil
		}

		rc := runOpenSession(context.Background(), out, cfg)
		if rc != 0 {
			t.Fatalf("expected rc=0, got %d (stderr=%s)", rc, stderr.String())
		}
		if tsCalled {
			t.Fatal("ResolveTailscaleIP must not be called for secondary target")
		}
		if launchedTarget != "34.87.99.2" {
			t.Fatalf("Moonlight launched against %q, want secondary VM IP 34.87.99.2", launchedTarget)
		}
	})

	t.Run("primary target preserves TAILSCALE_HOSTNAME routing", func(t *testing.T) {
		out, stderr := newTestOut()
		cfg := buildOpenSessionConfig(env, "GCP VM cloudrig-box", "34.87.1.2", true, true, nil, nil)
		if cfg.TailscaleHost != "primary-box" || cfg.TailscaleKey != "tskey-auth-primary" {
			t.Fatalf("expected primary Tailscale config preserved, got host=%q key=%q", cfg.TailscaleHost, cfg.TailscaleKey)
		}

		launchedTarget := ""
		cfg.ResolveTailscaleIP = func(ctx context.Context, hostname string) string {
			if hostname == "primary-box" {
				return "100.64.0.1"
			}
			return ""
		}
		cfg.ProbeTCP = func(ctx context.Context, host, port string, timeout time.Duration) bool {
			return host == "100.64.0.1" && port == "47989"
		}
		cfg.LaunchMoonlight = func(ctx context.Context, target string, waitForExit bool) error {
			launchedTarget = target
			return nil
		}

		rc := runOpenSession(context.Background(), out, cfg)
		if rc != 0 {
			t.Fatalf("expected rc=0, got %d (stderr=%s)", rc, stderr.String())
		}
		if launchedTarget != "100.64.0.1" {
			t.Fatalf("Moonlight launched against %q, want primary Tailscale IP 100.64.0.1", launchedTarget)
		}
	})
}
