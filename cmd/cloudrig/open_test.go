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
	tsAttempts := 0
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
			tsAttempts++
			// Tailscale comes up on the 3rd attempt
			if tsAttempts >= 3 {
				return "100.64.0.42"
			}
			fakeNow = fakeNow.Add(6 * time.Second)
			return ""
		},
		RefreshIP: func(ctx context.Context) (string, error) {
			refreshCalls++
			return "34.87.1.2", nil
		},
		ProbeTCP: func(ctx context.Context, host, port string, timeout time.Duration) bool {
			probeAttempts++
			probedHosts = append(probedHosts, host)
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
	if len(probedHosts) != 1 || probedHosts[0] != "100.64.0.42" {
		t.Fatalf("expected ProbeTCP only on Tailscale IP 100.64.0.42, got %v", probedHosts)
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
		name           string
		tsIP           string
		tsKey          string
		fallbackIP     string
		wantSubstr     string
		wantProbeCalls bool
	}{
		{
			name:           "tailscale peer not online yet",
			tsIP:           "",
			tsKey:          "tskey-auth-123",
			fallbackIP:     "34.87.1.2",
			wantSubstr:     "not online yet",
			wantProbeCalls: false,
		},
		{
			name:           "tailscale connected but sunshine not listening",
			tsIP:           "100.64.0.99",
			tsKey:          "tskey-auth-123",
			fallbackIP:     "34.87.1.2",
			wantSubstr:     "not listening on port 47989",
			wantProbeCalls: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out, stderr := newTestOut()
			stopCalled := false
			launchCalled := false
			probeCalls := 0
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
					if tc.tsIP == "" {
						fakeNow = fakeNow.Add(6 * time.Second)
					}
					return tc.tsIP
				},
				ProbeTCP: func(ctx context.Context, host, port string, timeout time.Duration) bool {
					probeCalls++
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
			if tc.wantProbeCalls && probeCalls == 0 {
				t.Fatal("expected ProbeTCP to be called when Tailscale is connected")
			}
			if !tc.wantProbeCalls && probeCalls != 0 {
				t.Fatalf("expected ProbeTCP not to be called before Tailscale resolves, got %d calls", probeCalls)
			}
			if !strings.Contains(stderr.String(), tc.wantSubstr) {
				t.Fatalf("expected stderr to contain %q for GUI error hint matching, got %s", tc.wantSubstr, stderr.String())
			}
		})
	}
}

func TestOpenSessionPreLaunchMoonlightErrorAutoStopsNewlyStartedVM(t *testing.T) {
	t.Run("stops VM when StartedVM and AutoStop are true", func(t *testing.T) {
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
		if !stopCalled {
			t.Fatal("auto-stop MUST run on pre-launch error when StartedVM and AutoStop are true")
		}
		if !strings.Contains(stderr.String(), "not found") {
			t.Fatalf("expected error message in stderr, got %s", stderr.String())
		}
	})

	t.Run("skips auto-stop when VM was already running (StartedVM=false)", func(t *testing.T) {
		out, _ := newTestOut()
		stopCalled := false

		rc := runOpenSession(context.Background(), out, openSessionConfig{
			VMLabel:            "AWS EC2 VM",
			FallbackIP:         "54.169.10.20",
			StartedVM:          false,
			AutoStop:           true,
			ResolveTailscaleIP: func(ctx context.Context, hostname string) string { return "100.64.0.10" },
			ProbeTCP:           func(ctx context.Context, host, port string, timeout time.Duration) bool { return true },
			LaunchMoonlight: func(ctx context.Context, target string, waitForExit bool) error {
				return errors.New("moonlight client not found")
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
			t.Fatal("auto-stop must NOT run when StartedVM is false")
		}
	})

	t.Run("skips auto-stop when AutoStop is false", func(t *testing.T) {
		out, _ := newTestOut()
		stopCalled := false

		rc := runOpenSession(context.Background(), out, openSessionConfig{
			VMLabel:            "GCP VM cloudrig",
			FallbackIP:         "34.87.1.2",
			StartedVM:          true,
			AutoStop:           false,
			ResolveTailscaleIP: func(ctx context.Context, hostname string) string { return "100.64.0.10" },
			ProbeTCP:           func(ctx context.Context, host, port string, timeout time.Duration) bool { return true },
			LaunchMoonlight: func(ctx context.Context, target string, waitForExit bool) error {
				return errors.New("moonlight client not found")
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
			t.Fatal("auto-stop must NOT run when AutoStop is false")
		}
	})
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

func TestOpenSessionUnpairedHostSkipsLaunchAndAutoStopAndEmitsPairingRequired(t *testing.T) {
	out, stderr := newTestOut()
	launchCalled := false
	stopCalled := false

	rc := runOpenSession(context.Background(), out, openSessionConfig{
		VMLabel:            "GCP VM cloudrig",
		FallbackIP:         "34.87.1.2",
		TailscaleHost:      "cloudrig-ts",
		StartedVM:          true,
		AutoStop:           true,
		ResolveTailscaleIP: func(ctx context.Context, hostname string) string { return "100.64.0.10" },
		ProbeTCP:           func(ctx context.Context, host, port string, timeout time.Duration) bool { return true },
		CheckPairing: func(ctx context.Context, host string) (stream.PairingStatus, error) {
			if host != "100.64.0.10" {
				t.Errorf("expected pairing check against 100.64.0.10, got %q", host)
			}
			return stream.PairingStatus{Host: host, Status: "unpaired", Paired: false, ClientCount: 0}, nil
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

	if rc != 0 {
		t.Fatalf("expected rc=0 for unpaired guided prompt, got %d (stderr=%s)", rc, stderr.String())
	}
	if launchCalled {
		t.Fatal("Moonlight must not launch when Sunshine reports 0 paired clients")
	}
	if stopCalled {
		t.Fatal("VM must stay running when pairing is required")
	}

	events := parseEvents(t, stderr)
	foundPairingRequired := false
	for _, ev := range events {
		if ev.Type == "step" && ev.ID == "pairing-required" && ev.State == "warn" {
			foundPairingRequired = true
			break
		}
	}
	if !foundPairingRequired {
		t.Fatalf("expected pairing-required stage event, got %+v", events)
	}
}

func TestOpenSessionPairedHostLaunchesDirectly(t *testing.T) {
	out, stderr := newTestOut()
	launchCalled := false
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
		CheckPairing: func(ctx context.Context, host string) (stream.PairingStatus, error) {
			return stream.PairingStatus{Host: host, Status: "paired", Paired: true, ClientCount: 1}, nil
		},
		LaunchMoonlight: func(ctx context.Context, target string, waitForExit bool) error {
			launchCalled = true
			fakeNow = fakeNow.Add(15 * time.Second)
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
	if !launchCalled {
		t.Fatal("expected Moonlight to launch directly when Sunshine is paired")
	}
	if !stopCalled {
		t.Fatal("expected auto-stop after >=5s paired session")
	}
	for _, ev := range parseEvents(t, stderr) {
		if ev.ID == "pairing-required" {
			t.Fatalf("unexpected pairing-required event for paired host: %+v", ev)
		}
	}
}

func TestOpenSessionPairingCheckErrorFallsBackAndEmitsPairingRequiredOnFastExit(t *testing.T) {
	out, stderr := newTestOut()
	launchCalled := false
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
		CheckPairing: func(ctx context.Context, host string) (stream.PairingStatus, error) {
			return stream.PairingStatus{Host: host, Status: "unknown"}, errors.New("connection timed out")
		},
		LaunchMoonlight: func(ctx context.Context, target string, waitForExit bool) error {
			launchCalled = true
			fakeNow = fakeNow.Add(1 * time.Second)
			return &stream.MoonlightExitError{Err: errors.New("exit status 1"), Cancelled: false}
		},
		StopVM: func(ctx context.Context) error {
			stopCalled = true
			return nil
		},
	})

	if rc != 1 {
		t.Fatalf("expected rc=1 for <5s non-zero exit, got %d", rc)
	}
	if !launchCalled {
		t.Fatal("pairing check error must NOT block Moonlight launch")
	}
	if stopCalled {
		t.Fatal("Layer 1 auto-stop must be skipped on <5s exit")
	}
	foundPairingRequired := false
	for _, ev := range parseEvents(t, stderr) {
		if ev.Type == "step" && ev.ID == "pairing-required" && ev.State == "warn" {
			foundPairingRequired = true
			break
		}
	}
	if !foundPairingRequired {
		t.Fatalf("expected pairing-required stage event on <5s exit, got stderr=%s", stderr.String())
	}
}

func TestOpenWithMoonlightUsesPerVMTailscaleHostname(t *testing.T) {
	t.Parallel()

	var resolvedHost, launchedTarget string
	deps := cliDeps{
		ResolveTailscaleIP: func(_ context.Context, host string) string {
			resolvedHost = host
			if host == "cloudrig-box-vm2" {
				return "100.64.0.22"
			}
			return "100.64.0.11"
		},
		ProbeTCP: func(_ context.Context, host, port string, _ time.Duration) bool {
			return host == "100.64.0.22" && port == "47989"
		},
		LaunchMoonlight: func(_ context.Context, opts stream.LaunchOptions) error {
			launchedTarget = opts.Host
			return nil
		},
	}

	env := &config.Env{Values: map[string]string{
		"TAILSCALE_HOSTNAME":     "cloudrig-box",
		"TAILSCALE_AUTH_KEY":     "tskey-auth-test",
		"GAME_AUTO_STOP_ON_EXIT": "0",
	}}
	out, _ := newTestOut()
	rc := openWithMoonlight(context.Background(), env, out, "GCP VM vm2", streamingTarget{VMName: "vm2", TailscaleHost: "cloudrig-box-vm2", ExternalIP: "34.1.2.2"}, false, 0, nil, nil, nil, deps)
	if rc != 0 {
		t.Fatalf("openWithMoonlight rc=%d, want 0", rc)
	}
	if resolvedHost != "cloudrig-box-vm2" {
		t.Fatalf("resolvedHost = %q, want %q", resolvedHost, "cloudrig-box-vm2")
	}
	if launchedTarget != "100.64.0.22" {
		t.Fatalf("launchedTarget = %q, want %q", launchedTarget, "100.64.0.22")
	}
}

func TestOpenWithMoonlightSkipsDefaultTailscaleForSecondaryVM(t *testing.T) {
	t.Parallel()
	tsCalled := false
	var probedHosts []string
	var launchedTarget string
	deps := cliDeps{
		ResolveTailscaleIP: func(ctx context.Context, host string) string {
			tsCalled = true
			return "100.64.0.1"
		},
		ProbeTCP: func(ctx context.Context, host, port string, timeout time.Duration) bool {
			probedHosts = append(probedHosts, host+":"+port)
			return host == "34.124.88.19" && port == "47989"
		},
		LaunchMoonlight: func(ctx context.Context, opts stream.LaunchOptions) error {
			launchedTarget = opts.Host
			return nil
		},
	}

	env := &config.Env{Values: map[string]string{
		"TAILSCALE_HOSTNAME":     "vm-1-tailscale",
		"TAILSCALE_AUTH_KEY":     "tskey-auth-123",
		"GAME_AUTO_STOP_ON_EXIT": "0",
	}}
	out, stderr := newTestOut()
	rc := openWithMoonlight(context.Background(), env, out, "GCP VM vm-2", streamingTarget{IsDefault: false, ExternalIP: "34.124.88.19"}, false, 0, nil, nil, nil, deps)
	if rc != 0 {
		t.Fatalf("expected rc=0, got %d (stderr=%s)", rc, stderr.String())
	}
	if tsCalled {
		t.Fatal("expected ResolveTailscaleIP not to be called when opening secondary VM")
	}
	if len(probedHosts) == 0 || probedHosts[0] != "34.124.88.19:47989" {
		t.Fatalf("expected probe against vm-2 IP 34.124.88.19:47989, got %v", probedHosts)
	}
	if launchedTarget != "34.124.88.19" {
		t.Fatalf("expected Moonlight launched against vm-2 IP 34.124.88.19, got %q", launchedTarget)
	}
}

func TestRunStartOrOpenVM(t *testing.T) {
	t.Run("start stopped VM refreshes IP and returns 0", func(t *testing.T) {
		out, stderr := newTestOut()
		startCalled := false
		fetchCount := 0

		rc := runStartOrOpenVM(context.Background(), &config.Env{Values: map[string]string{}}, out, startOrOpenVMConfig{
			VMLabel:          "GCP VM rig-1",
			NotExistsMsg:     "missing",
			PollInterval:     time.Millisecond,
			IPRefreshTimeout: 50 * time.Millisecond,
			FetchStatus: func(ctx context.Context) (vmStatusSnapshot, error) {
				fetchCount++
				if fetchCount == 1 {
					return vmStatusSnapshot{Exists: true, Status: "TERMINATED", Zone: "us-central1-a"}, nil
				}
				return vmStatusSnapshot{Exists: true, Status: "RUNNING", ExternalIP: "34.1.2.3", Zone: "us-central1-a"}, nil
			},
			StartVM: func(ctx context.Context) error {
				startCalled = true
				return nil
			},
		})
		if rc != 0 || !startCalled {
			t.Fatalf("rc=%d startCalled=%v stderr=%s", rc, startCalled, stderr.String())
		}
		events := parseEvents(t, stderr)
		if len(events) < 4 || events[0].ID != "vm-start" || events[1].ID != "vm-start" || events[2].ID != "ip-refresh" || events[3].ID != "ip-refresh" {
			t.Fatalf("unexpected events: %+v", events)
		}
	})

	t.Run("already running skips StartVM and invokes OpenSession", func(t *testing.T) {
		out, stderr := newTestOut()
		startCalled := false
		var gotLabel, gotIP string
		var gotStarted bool

		rc := runStartOrOpenVM(context.Background(), &config.Env{Values: map[string]string{}}, out, startOrOpenVMConfig{
			Open:             true,
			VMLabel:          "AWS EC2 VM",
			NotExistsMsg:     "missing",
			PollInterval:     time.Millisecond,
			IPRefreshTimeout: 50 * time.Millisecond,
			FetchStatus: func(ctx context.Context) (vmStatusSnapshot, error) {
				return vmStatusSnapshot{Exists: true, Status: "RUNNING", ExternalIP: "54.1.2.3", VMLabel: "AWS EC2 VM my-rig"}, nil
			},
			StartVM: func(ctx context.Context) error {
				startCalled = true
				return nil
			},
			OpenSession: func(_ context.Context, _ *config.Env, _ *output.Out, vmLabel, fallbackIP string, startedVM bool, _ func(context.Context) (string, error), _ func(context.Context) error) int {
				gotLabel, gotIP, gotStarted = vmLabel, fallbackIP, startedVM
				return 0
			},
		})
		if rc != 0 || startCalled || gotLabel != "AWS EC2 VM my-rig" || gotIP != "54.1.2.3" || gotStarted {
			t.Fatalf("unexpected result: rc=%d startCalled=%v label=%q ip=%q started=%v stderr=%s", rc, startCalled, gotLabel, gotIP, gotStarted, stderr.String())
		}
	})

	t.Run("cancellation during StartVM auto-stops with detached context and returns 130", func(t *testing.T) {
		out, _ := newTestOut()
		ctx, cancel := context.WithCancel(context.Background())
		stopCalled := false
		var stopCtxErr error

		rc := runStartOrOpenVM(ctx, &config.Env{Values: map[string]string{"GAME_AUTO_STOP_ON_EXIT": "1"}}, out, startOrOpenVMConfig{
			Open:        true,
			VMLabel:     "GCP VM rig-1",
			StopTimeout: time.Second,
			FetchStatus: func(ctx context.Context) (vmStatusSnapshot, error) {
				return vmStatusSnapshot{Exists: true, Status: "TERMINATED", Zone: "us-central1-a"}, nil
			},
			StartVM: func(ctx context.Context) error {
				cancel()
				return context.Canceled
			},
			StopVM: func(stopCtx context.Context) error {
				stopCalled = true
				stopCtxErr = stopCtx.Err()
				return nil
			},
		})
		if rc != 130 || !stopCalled || stopCtxErr != nil {
			t.Fatalf("rc=%d stopCalled=%v stopCtxErr=%v", rc, stopCalled, stopCtxErr)
		}
	})

	t.Run("cancellation during IP refresh auto-stops newly started VM and returns 130", func(t *testing.T) {
		out, _ := newTestOut()
		ctx, cancel := context.WithCancel(context.Background())
		stopCalled := false
		calls := 0

		rc := runStartOrOpenVM(ctx, &config.Env{Values: map[string]string{"GAME_AUTO_STOP_ON_EXIT": "1"}}, out, startOrOpenVMConfig{
			Open:             true,
			VMLabel:          "AWS EC2 VM rig-2",
			PollInterval:     time.Millisecond,
			IPRefreshTimeout: time.Second,
			StopTimeout:      time.Second,
			FetchStatus: func(fctx context.Context) (vmStatusSnapshot, error) {
				calls++
				if calls == 1 {
					return vmStatusSnapshot{Exists: true, Status: "STOPPED"}, nil
				}
				cancel()
				return vmStatusSnapshot{}, context.Canceled
			},
			StartVM: func(ctx context.Context) error { return nil },
			StopVM: func(stopCtx context.Context) error {
				stopCalled = true
				return nil
			},
		})
		if rc != 130 || !stopCalled {
			t.Fatalf("rc=%d stopCalled=%v", rc, stopCalled)
		}
	})

	t.Run("IP refresh failure returns 1", func(t *testing.T) {
		out, stderr := newTestOut()
		calls := 0

		rc := runStartOrOpenVM(context.Background(), &config.Env{Values: map[string]string{}}, out, startOrOpenVMConfig{
			VMLabel:          "GCP VM rig-1",
			PollInterval:     time.Millisecond,
			IPRefreshTimeout: 50 * time.Millisecond,
			FetchStatus: func(ctx context.Context) (vmStatusSnapshot, error) {
				calls++
				if calls == 1 {
					return vmStatusSnapshot{Exists: true, Status: "RUNNING", Zone: "us-central1-a"}, nil
				}
				return vmStatusSnapshot{}, errors.New("api unreachable")
			},
		})
		if rc != 1 || !strings.Contains(stderr.String(), "api unreachable") {
			t.Fatalf("rc=%d stderr=%s", rc, stderr.String())
		}
	})
}

func TestOpenWithMoonlightWiresEnvAndDeps(t *testing.T) {
	t.Parallel()

	t.Run("auto-stop enabled maps env options and stops VM after session", func(t *testing.T) {
		t.Parallel()
		out, stderr := newTestOut()
		env := &config.Env{Values: map[string]string{
			"TAILSCALE_HOSTNAME":     "cloudrig-box",
			"TAILSCALE_AUTH_KEY":     "tskey-auth-123",
			"GAME_AUTO_STOP_ON_EXIT": "1",
			"GAME_RES":               "2560x1440",
			"GAME_FPS":               "120",
			"GAME_BITRATE_KBPS":      "30000",
			"GAME_DISPLAY_MODE":      "fullscreen",
			"GAME_VIDEO_CODEC":       "HEVC",
			"GAME_PERF_OVERLAY":      "1",
			"BOOT_WAIT_TIMEOUT_SEC":  "45",
		}}

		fakeNow := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
		var gotOpts stream.LaunchOptions
		stopCalled := false

		deps := cliDeps{
			Now: func() time.Time { return fakeNow },
			ResolveTailscaleIP: func(ctx context.Context, hostname string) string {
				if hostname != "cloudrig-box" {
					t.Errorf("hostname = %q, want cloudrig-box", hostname)
				}
				return "100.64.0.55"
			},
			ProbeTCP: func(ctx context.Context, host, port string, timeout time.Duration) bool {
				return host == "100.64.0.55" && port == "47989"
			},
			CheckSunshinePairing: func(ctx context.Context, host, user, pass string) (stream.PairingStatus, error) {
				return stream.PairingStatus{Host: host, Status: "paired", Paired: true, ClientCount: 1}, nil
			},
			LaunchMoonlight: func(ctx context.Context, opts stream.LaunchOptions) error {
				gotOpts = opts
				fakeNow = fakeNow.Add(15 * time.Second)
				return nil
			},
		}

		rc := openWithMoonlight(
			context.Background(),
			env,
			out,
			"GCP VM cloudrig",
			streamingTarget{IsDefault: true, ExternalIP: "34.1.2.3"},
			true,
			0,
			nil,
			func(ctx context.Context) error {
				stopCalled = true
				return nil
			},
			nil,
			deps,
		)
		if rc != 0 {
			t.Fatalf("expected rc=0, got %d (stderr=%s)", rc, stderr.String())
		}
		if gotOpts.Host != "100.64.0.55" || gotOpts.Resolution != "2560x1440" || gotOpts.FPS != 120 ||
			gotOpts.BitrateKbps != 30000 || gotOpts.DisplayMode != "fullscreen" ||
			gotOpts.VideoCodec != "HEVC" || !gotOpts.PerfOverlay || !gotOpts.WaitForExit {
			t.Fatalf("unexpected LaunchOptions: %+v", gotOpts)
		}
		if !stopCalled {
			t.Fatal("expected StopVM to be called when GAME_AUTO_STOP_ON_EXIT=1")
		}
	})

	t.Run("auto-stop disabled launches detached and skips StopVM", func(t *testing.T) {
		t.Parallel()
		out, stderr := newTestOut()
		env := &config.Env{Values: map[string]string{
			"GAME_AUTO_STOP_ON_EXIT": "0",
			"GAME_RES":               "1920x1080",
		}}

		var gotWait bool
		stopCalled := false
		deps := cliDeps{
			ResolveTailscaleIP: func(ctx context.Context, hostname string) string { return "" },
			ProbeTCP:           func(ctx context.Context, host, port string, timeout time.Duration) bool { return host == "54.1.2.3" },
			CheckSunshinePairing: func(ctx context.Context, host, user, pass string) (stream.PairingStatus, error) {
				return stream.PairingStatus{Host: host, Status: "paired", Paired: true, ClientCount: 1}, nil
			},
			LaunchMoonlight: func(ctx context.Context, opts stream.LaunchOptions) error {
				gotWait = opts.WaitForExit
				return nil
			},
		}

		rc := openWithMoonlight(
			context.Background(),
			env,
			out,
			"AWS EC2 VM",
			streamingTarget{IsDefault: true, ExternalIP: "54.1.2.3"},
			false,
			0,
			nil,
			func(ctx context.Context) error {
				stopCalled = true
				return nil
			},
			nil,
			deps,
		)
		if rc != 0 {
			t.Fatalf("expected rc=0, got %d (stderr=%s)", rc, stderr.String())
		}
		if gotWait {
			t.Fatal("expected WaitForExit=false when GAME_AUTO_STOP_ON_EXIT=0")
		}
		if stopCalled {
			t.Fatal("expected StopVM not to be called when GAME_AUTO_STOP_ON_EXIT=0")
		}
	})
}

func TestOpenWithMoonlightSecondaryVMNeverUsesDefaultTailscaleHost(t *testing.T) {
	t.Parallel()

	env := &config.Env{Values: map[string]string{
		"TAILSCALE_HOSTNAME":     "default-primary-ts",
		"TAILSCALE_AUTH_KEY":     "tskey-auth-test",
		"GAME_AUTO_STOP_ON_EXIT": "0",
	}}

	t.Run("secondary VM falls back to ExternalIP when VM name is not on Tailscale", func(t *testing.T) {
		t.Parallel()
		out, stderr := newTestOut()
		var launchedTarget string
		deps := cliDeps{
			ResolveTailscaleIP: func(_ context.Context, host string) string {
				if host == "default-primary-ts" {
					t.Fatalf("openWithMoonlight must NEVER resolve default TAILSCALE_HOSTNAME %q for secondary VM", host)
				}
				return ""
			},
			ProbeTCP: func(_ context.Context, host, _ string, _ time.Duration) bool {
				return host == "34.124.99.88"
			},
			LaunchMoonlight: func(_ context.Context, opts stream.LaunchOptions) error {
				launchedTarget = opts.Host
				return nil
			},
		}

		rc := openWithMoonlight(context.Background(), env, out, "GCP VM secondary-vm", streamingTarget{
			IsDefault:  false,
			VMName:     "secondary-vm",
			ExternalIP: "34.124.99.88",
		}, false, 0, nil, nil, nil, deps)
		if rc != 0 {
			t.Fatalf("expected rc=0, got %d (stderr=%s)", rc, stderr.String())
		}
		if launchedTarget != "34.124.99.88" {
			t.Fatalf("launchedTarget = %q, want 34.124.99.88", launchedTarget)
		}
	})

	t.Run("secondary VM uses its own Tailscale name when resolvable", func(t *testing.T) {
		t.Parallel()
		out, stderr := newTestOut()
		var launchedTarget string
		deps := cliDeps{
			ResolveTailscaleIP: func(_ context.Context, host string) string {
				if host == "default-primary-ts" {
					t.Fatalf("openWithMoonlight must NEVER resolve default TAILSCALE_HOSTNAME %q for secondary VM", host)
				}
				if host == "secondary-vm" {
					return "100.64.0.77"
				}
				return ""
			},
			ProbeTCP: func(_ context.Context, host, _ string, _ time.Duration) bool {
				return host == "100.64.0.77"
			},
			LaunchMoonlight: func(_ context.Context, opts stream.LaunchOptions) error {
				launchedTarget = opts.Host
				return nil
			},
		}

		rc := openWithMoonlight(context.Background(), env, out, "GCP VM secondary-vm", streamingTarget{
			IsDefault:  false,
			VMName:     "secondary-vm",
			ExternalIP: "34.124.99.88",
		}, false, 0, nil, nil, nil, deps)
		if rc != 0 {
			t.Fatalf("expected rc=0, got %d (stderr=%s)", rc, stderr.String())
		}
		if launchedTarget != "100.64.0.77" {
			t.Fatalf("launchedTarget = %q, want 100.64.0.77", launchedTarget)
		}
	})

	t.Run("secondary VM honors explicit --tailscale-host override", func(t *testing.T) {
		t.Parallel()
		out, stderr := newTestOut()
		var launchedTarget string
		deps := cliDeps{
			ResolveTailscaleIP: func(_ context.Context, host string) string {
				if host == "override-sec-ts" {
					return "100.64.0.88"
				}
				return ""
			},
			ProbeTCP: func(_ context.Context, host, _ string, _ time.Duration) bool {
				return host == "100.64.0.88"
			},
			LaunchMoonlight: func(_ context.Context, opts stream.LaunchOptions) error {
				launchedTarget = opts.Host
				return nil
			},
		}

		rc := openWithMoonlight(context.Background(), env, out, "AWS EC2 VM sec", streamingTarget{
			IsDefault:     false,
			VMName:        "secondary-vm",
			TailscaleHost: "override-sec-ts",
			ExternalIP:    "54.200.1.2",
		}, false, 0, nil, nil, nil, deps)
		if rc != 0 {
			t.Fatalf("expected rc=0, got %d (stderr=%s)", rc, stderr.String())
		}
		if launchedTarget != "100.64.0.88" {
			t.Fatalf("launchedTarget = %q, want 100.64.0.88", launchedTarget)
		}
	})
}

func TestOpenSessionEmitsSessionLiveNDJSONEventAndPreservesCLIOutput(t *testing.T) {
	t.Run("json mode emits session-live before waiting on moonlight", func(t *testing.T) {
		out, stderr := newTestOut()
		fakeNow := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
		sawSessionLiveBeforeWait := false

		rc := runOpenSession(context.Background(), out, openSessionConfig{
			VMLabel:            "GCP VM cloudrig",
			FallbackIP:         "34.87.1.2",
			StartedVM:          true,
			TailscaleHost:      "cloudrig-ts",
			TailscaleKey:       "tskey-auth-123",
			AutoStop:           true,
			MinSessionDuration: 5 * time.Second,
			Now:                func() time.Time { return fakeNow },
			ResolveTailscaleIP: func(ctx context.Context, hostname string) string { return "100.84.12.9" },
			ProbeTCP:           func(ctx context.Context, host, port string, timeout time.Duration) bool { return true },
			LaunchMoonlight: func(ctx context.Context, target string, waitForExit bool) error {
				for _, ev := range parseEvents(t, stderr) {
					if ev.Type == "step" && ev.ID == "session-live" && ev.State == "running" && strings.Contains(ev.Text, "100.84.12.9") {
						sawSessionLiveBeforeWait = true
					}
				}
				fakeNow = fakeNow.Add(25 * time.Minute)
				return nil
			},
			StopVM: func(ctx context.Context) error { return nil },
		})

		if rc != 0 {
			t.Fatalf("expected rc=0, got %d (stderr=%s)", rc, stderr.String())
		}
		if !sawSessionLiveBeforeWait {
			t.Fatalf("expected session-live NDJSON step event before Moonlight blocks, got: %s", stderr.String())
		}
	})

	t.Run("non-json cli mode does not emit duplicate session-live step", func(t *testing.T) {
		buf := &bytes.Buffer{}
		out := &output.Out{Stdout: &bytes.Buffer{}, Stderr: buf, JSON: false}
		fakeNow := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)

		rc := runOpenSession(context.Background(), out, openSessionConfig{
			VMLabel:            "GCP VM cloudrig",
			FallbackIP:         "34.87.1.2",
			StartedVM:          false,
			AutoStop:           false,
			Now:                func() time.Time { return fakeNow },
			ResolveTailscaleIP: func(ctx context.Context, hostname string) string { return "100.84.12.9" },
			ProbeTCP:           func(ctx context.Context, host, port string, timeout time.Duration) bool { return true },
			LaunchMoonlight:    func(ctx context.Context, target string, waitForExit bool) error { return nil },
		})

		if rc != 0 {
			t.Fatalf("expected rc=0, got %d", rc)
		}
		if strings.Contains(buf.String(), "Moonlight streaming to") {
			t.Fatalf("expected non-JSON CLI mode to omit duplicate session-live line, got: %s", buf.String())
		}
	})
}
