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
		ProbeTCPCtx: func(_ context.Context, host, port string, timeout time.Duration) bool {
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
		ProbeTCPCtx: func(_ context.Context, host, port string, timeout time.Duration) bool {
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
		ProbeTCPCtx:      func(_ context.Context, host, port string, timeout time.Duration) bool { return false },
	}

	_, err := waitForStreamingReady(ctx, cfg, out, "AWS EC2 VM", "54.169.42.18")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got: %v", err)
	}
}

func TestWaitForStreamingReadySkipsPublicIPProbeWhileWaitingForTailscale(t *testing.T) {
	var stderr bytes.Buffer
	out := &output.Out{Stderr: &stderr, JSON: true}

	tsAttempts := 0
	var probedHosts []string

	cfg := bootWaitConfig{
		Timeout:          2 * time.Second,
		PollInterval:     5 * time.Millisecond,
		ProbeTimeout:     10 * time.Millisecond,
		TailscaleHost:    "cloudrig-box",
		TailscaleAuthKey: "tskey-auth-test",
		ResolveTailscale: func(ctx context.Context, host string) string {
			tsAttempts++
			if tsAttempts >= 4 {
				return "100.88.14.9"
			}
			return ""
		},
		ProbeTCPCtx: func(ctx context.Context, host, port string, timeout time.Duration) bool {
			probedHosts = append(probedHosts, host)
			if host == "54.169.42.18" {
				t.Errorf("unexpected TCP probe against firewalled public IP %s before Tailscale resolved", host)
				return false
			}
			return host == "100.88.14.9" && port == "47989"
		},
	}

	res, err := waitForStreamingReady(context.Background(), cfg, out, "AWS EC2 VM", "54.169.42.18")
	if err != nil {
		t.Fatalf("waitForStreamingReady() error: %v", err)
	}
	if res.TargetHost != "100.88.14.9" || !res.ViaTailscale {
		t.Fatalf("unexpected readiness result: %+v", res)
	}
	if len(probedHosts) != 1 || probedHosts[0] != "100.88.14.9" {
		t.Fatalf("expected only Tailscale IP to be probed, got: %v", probedHosts)
	}
}

func TestWaitForStreamingReadyBoundsResolveTailscaleContext(t *testing.T) {
	t.Run("default budget bounds child context deadline", func(t *testing.T) {
		var stderr bytes.Buffer
		out := &output.Out{Stderr: &stderr, JSON: true}

		var gotHasDeadline bool
		var gotRemaining time.Duration

		cfg := bootWaitConfig{
			Timeout:          30 * time.Second,
			PollInterval:     5 * time.Millisecond,
			ProbeTimeout:     10 * time.Millisecond,
			TailscaleHost:    "cloudrig-box",
			TailscaleAuthKey: "tskey-auth-test",
			ResolveTailscale: func(ctx context.Context, host string) string {
				dl, ok := ctx.Deadline()
				gotHasDeadline = ok
				if ok {
					gotRemaining = time.Until(dl)
				}
				return "100.88.14.9"
			},
			ProbeTCPCtx: func(ctx context.Context, host, port string, timeout time.Duration) bool {
				return true
			},
		}

		res, err := waitForStreamingReady(context.Background(), cfg, out, "GCP VM cloudrig-box", "34.124.10.2")
		if err != nil {
			t.Fatalf("waitForStreamingReady() error: %v", err)
		}
		if res.TargetHost != "100.88.14.9" || !res.ViaTailscale {
			t.Fatalf("unexpected result: %+v", res)
		}
		if !gotHasDeadline {
			t.Fatal("expected ResolveTailscale context to have a bounded deadline")
		}
		if gotRemaining <= 0 || gotRemaining > defaultStatusTailscaleBudget+50*time.Millisecond {
			t.Fatalf("expected child deadline within ~%v, got %v", defaultStatusTailscaleBudget, gotRemaining)
		}
	})

	t.Run("child lookup timeout retries on next tick without cancelling loop", func(t *testing.T) {
		var stderr bytes.Buffer
		out := &output.Out{Stderr: &stderr, JSON: true}

		attempts := 0
		var firstCtxErr error

		cfg := bootWaitConfig{
			Timeout:                 2 * time.Second,
			PollInterval:            5 * time.Millisecond,
			ProbeTimeout:            10 * time.Millisecond,
			TailscaleResolveTimeout: 25 * time.Millisecond,
			TailscaleHost:           "cloudrig-box",
			TailscaleAuthKey:        "tskey-auth-test",
			ResolveTailscale: func(ctx context.Context, host string) string {
				attempts++
				if attempts == 1 {
					<-ctx.Done()
					firstCtxErr = ctx.Err()
					return ""
				}
				return "100.88.14.9"
			},
			ProbeTCPCtx: func(ctx context.Context, host, port string, timeout time.Duration) bool {
				return host == "100.88.14.9"
			},
		}

		res, err := waitForStreamingReady(context.Background(), cfg, out, "GCP VM cloudrig-box", "34.124.10.2")
		if err != nil {
			t.Fatalf("expected retry after child lookup timeout, got error: %v", err)
		}
		if !errors.Is(firstCtxErr, context.DeadlineExceeded) {
			t.Fatalf("expected first lookup child context to expire with DeadlineExceeded, got: %v", firstCtxErr)
		}
		if attempts != 2 {
			t.Fatalf("expected 2 ResolveTailscale attempts, got %d", attempts)
		}
		if res.TargetHost != "100.88.14.9" || !res.ViaTailscale {
			t.Fatalf("unexpected result: %+v", res)
		}
	})

	t.Run("caps lookup timeout to remaining boot deadline", func(t *testing.T) {
		var stderr bytes.Buffer
		out := &output.Out{Stderr: &stderr, JSON: true}

		fakeNow := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
		var gotRemaining time.Duration
		var gotHasDeadline bool

		cfg := bootWaitConfig{
			Timeout:                 100 * time.Millisecond,
			PollInterval:            5 * time.Millisecond,
			ProbeTimeout:            10 * time.Millisecond,
			TailscaleResolveTimeout: 500 * time.Millisecond,
			TailscaleHost:           "cloudrig-box",
			TailscaleAuthKey:        "tskey-auth-test",
			Now:                     func() time.Time { return fakeNow },
			ResolveTailscale: func(ctx context.Context, host string) string {
				dl, ok := ctx.Deadline()
				gotHasDeadline = ok
				if ok {
					gotRemaining = time.Until(dl)
				}
				return "100.88.14.9"
			},
			ProbeTCPCtx: func(ctx context.Context, host, port string, timeout time.Duration) bool {
				return true
			},
		}

		if _, err := waitForStreamingReady(context.Background(), cfg, out, "GCP VM cloudrig-box", "34.124.10.2"); err != nil {
			t.Fatalf("waitForStreamingReady() error: %v", err)
		}
		if !gotHasDeadline {
			t.Fatal("expected ResolveTailscale context to have a deadline")
		}
		if gotRemaining <= 0 || gotRemaining > 150*time.Millisecond {
			t.Fatalf("expected child deadline capped near 100ms remaining boot timeout, got %v", gotRemaining)
		}
	})
}

func TestWaitForStreamingReadyDirectIPFallbackWithoutTailscale(t *testing.T) {
	cases := []struct {
		name   string
		tsHost string
		tsKey  string
	}{
		{
			name:   "no tailscale host or auth key",
			tsHost: "",
			tsKey:  "",
		},
		{
			name:   "tailscale host without auth key",
			tsHost: "cloudrig-box",
			tsKey:  "",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var stderr bytes.Buffer
			out := &output.Out{Stderr: &stderr, JSON: true}

			var probedHosts []string
			cfg := bootWaitConfig{
				Timeout:          2 * time.Second,
				PollInterval:     5 * time.Millisecond,
				ProbeTimeout:     10 * time.Millisecond,
				TailscaleHost:    tc.tsHost,
				TailscaleAuthKey: tc.tsKey,
				ResolveTailscale: func(ctx context.Context, host string) string {
					return ""
				},
				ProbeTCPCtx: func(ctx context.Context, host, port string, timeout time.Duration) bool {
					probedHosts = append(probedHosts, host)
					return host == "34.87.1.2" && port == "47989"
				},
			}

			res, err := waitForStreamingReady(context.Background(), cfg, out, "GCP VM cloudrig-box", "34.87.1.2")
			if err != nil {
				t.Fatalf("waitForStreamingReady() error: %v", err)
			}
			if res.TargetHost != "34.87.1.2" || res.ViaTailscale {
				t.Fatalf("expected direct IP fallback result, got %+v", res)
			}
			if len(probedHosts) != 1 || probedHosts[0] != "34.87.1.2" {
				t.Fatalf("expected direct IP probe against 34.87.1.2, got %v", probedHosts)
			}

			events := parseNDJSON(t, stderr.String())
			hasDirectOK := false
			hasSunshineOK := false
			for _, ev := range events {
				if ev.ID == "network-wait" && ev.State == "ok" && strings.Contains(ev.Text, "Direct IP Ready (34.87.1.2)") {
					hasDirectOK = true
				}
				if ev.ID == "sunshine-probe" && ev.State == "ok" && strings.Contains(ev.Text, "34.87.1.2:47989") {
					hasSunshineOK = true
				}
			}
			if !hasDirectOK || !hasSunshineOK {
				t.Fatalf("expected Direct IP Ready and Sunshine Ready events, got: %+v", events)
			}
		})
	}
}

func TestWaitForStreamingReadyPollLatencyWithoutFirewalledProbe(t *testing.T) {
	var stderr bytes.Buffer
	out := &output.Out{Stderr: &stderr, JSON: true}

	const (
		pollInterval = 20 * time.Millisecond
		probeTimeout = 120 * time.Millisecond
		offlineTicks = 3
	)

	tsAttempts := 0
	publicProbeCalls := 0

	cfg := bootWaitConfig{
		Timeout:          5 * time.Second,
		PollInterval:     pollInterval,
		ProbeTimeout:     probeTimeout,
		TailscaleHost:    "cloudrig-box",
		TailscaleAuthKey: "tskey-auth-test",
		ResolveTailscale: func(ctx context.Context, host string) string {
			tsAttempts++
			if tsAttempts > offlineTicks {
				return "100.88.14.9"
			}
			return ""
		},
		ProbeTCPCtx: func(ctx context.Context, host, port string, timeout time.Duration) bool {
			if host == "54.169.42.18" {
				publicProbeCalls++
				// Simulate a firewalled public IP dropping packets for the full probe timeout.
				_ = sleepWithContext(ctx, timeout)
				return false
			}
			return host == "100.88.14.9"
		},
	}

	start := time.Now()
	res, err := waitForStreamingReady(context.Background(), cfg, out, "AWS EC2 VM", "54.169.42.18")
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("waitForStreamingReady() error: %v", err)
	}
	if res.TargetHost != "100.88.14.9" || !res.ViaTailscale {
		t.Fatalf("unexpected result: %+v", res)
	}
	if publicProbeCalls != 0 {
		t.Fatalf("expected 0 public IP probe calls, got %d", publicProbeCalls)
	}

	// Previously each offline tick blocked for probeTimeout + pollInterval (3 * 140ms = 420ms).
	// Skipping the firewalled public probe keeps total elapsed time close to 3 * pollInterval (60ms).
	beforeMinLatency := offlineTicks * (probeTimeout + pollInterval)
	maxExpectedLatency := beforeMinLatency / 2
	if elapsed >= maxExpectedLatency {
		t.Fatalf("expected poll loop to finish in <%v without firewalled probes (previous minimum %v), took %v", maxExpectedLatency, beforeMinLatency, elapsed)
	}
}

func TestDefaultBootWaitConfig(t *testing.T) {
	t.Parallel()

	t.Run("uses configured timeout and trims tailscale fields", func(t *testing.T) {
		t.Parallel()
		fixedNow := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)
		env := &config.Env{Values: map[string]string{
			"BOOT_WAIT_TIMEOUT_SEC": "90",
			"TAILSCALE_HOSTNAME":    "  cloudrig-box  ",
			"TAILSCALE_AUTH_KEY":    "  tskey-auth-xyz  ",
		}}
		deps := cliDeps{
			ResolveTailscaleIP: func(ctx context.Context, hostname string) string { return "100.64.0.1" },
			ProbeTCP:           func(ctx context.Context, host, port string, timeout time.Duration) bool { return true },
			Now:                func() time.Time { return fixedNow },
		}

		cfg := defaultBootWaitConfig(env, deps)
		if cfg.Timeout != 90*time.Second {
			t.Fatalf("Timeout = %v, want 90s", cfg.Timeout)
		}
		if cfg.PollInterval != defaultBootPollInterval || cfg.ProbeTimeout != defaultTCPProbeTimeout || cfg.TailscaleResolveTimeout != defaultStatusTailscaleBudget || cfg.ProgressInterval != defaultProgressInterval {
			t.Fatalf("unexpected default intervals: %+v", cfg)
		}
		if cfg.TailscaleHost != "cloudrig-box" || cfg.TailscaleAuthKey != "tskey-auth-xyz" {
			t.Fatalf("unexpected trimmed Tailscale fields: host=%q key=%q", cfg.TailscaleHost, cfg.TailscaleAuthKey)
		}
		if cfg.ResolveTailscale(context.Background(), "cloudrig-box") != "100.64.0.1" {
			t.Fatal("expected injected ResolveTailscaleIP to be wired")
		}
		if !cfg.ProbeTCPCtx(context.Background(), "100.64.0.1", "47989", time.Second) {
			t.Fatal("expected injected ProbeTCP to be wired")
		}
		if !cfg.Now().Equal(fixedNow) {
			t.Fatalf("Now() = %v, want %v", cfg.Now(), fixedNow)
		}
	})

	t.Run("non-positive timeout falls back to default", func(t *testing.T) {
		t.Parallel()
		for _, raw := range []string{"0", "-15", ""} {
			env := &config.Env{Values: map[string]string{"BOOT_WAIT_TIMEOUT_SEC": raw}}
			cfg := defaultBootWaitConfig(env, cliDeps{})
			if cfg.Timeout != defaultBootWaitTimeout {
				t.Errorf("BOOT_WAIT_TIMEOUT_SEC=%q: Timeout = %v, want %v", raw, cfg.Timeout, defaultBootWaitTimeout)
			}
		}
	})
}

func TestPopulateStreamingReadiness(t *testing.T) {
	t.Parallel()

	t.Run("prefers tailscale IP and applies status timeout budget", func(t *testing.T) {
		t.Parallel()
		env := &config.Env{Values: map[string]string{"TAILSCALE_HOSTNAME": "  cloudrig-box  "}}
		var tsHasDeadline bool
		var probedHost, probedPort string
		var probedTimeout time.Duration
		deps := cliDeps{
			ResolveTailscaleIP: func(ctx context.Context, hostname string) string {
				_, tsHasDeadline = ctx.Deadline()
				if hostname != "cloudrig-box" {
					t.Errorf("hostname = %q, want cloudrig-box", hostname)
				}
				return " 100.64.0.88 "
			},
			ProbeTCP: func(ctx context.Context, host, port string, timeout time.Duration) bool {
				probedHost, probedPort, probedTimeout = host, port, timeout
				return true
			},
		}

		tsIP, ready := populateStreamingReadiness(context.Background(), env, streamingTarget{IsDefault: true, ExternalIP: "34.1.2.3"}, deps)
		if tsIP != "100.64.0.88" || !ready {
			t.Fatalf("got tsIP=%q ready=%v, want 100.64.0.88 / true", tsIP, ready)
		}
		if !tsHasDeadline {
			t.Fatal("expected ResolveTailscaleIP context to have a deadline")
		}
		if probedHost != "100.64.0.88" || probedPort != "47989" || probedTimeout != defaultStatusTCPProbeBudget {
			t.Fatalf("unexpected ProbeTCP args: host=%q port=%q timeout=%v", probedHost, probedPort, probedTimeout)
		}
	})

	t.Run("skips tailscale for secondary VM", func(t *testing.T) {
		t.Parallel()
		env := &config.Env{Values: map[string]string{"TAILSCALE_HOSTNAME": "vm-1-tailscale"}}
		tsCalled := false
		var probedHost, probedPort string
		deps := cliDeps{
			ResolveTailscaleIP: func(ctx context.Context, hostname string) string {
				tsCalled = true
				return "100.64.0.1"
			},
			ProbeTCP: func(ctx context.Context, host, port string, timeout time.Duration) bool {
				probedHost, probedPort = host, port
				return true
			},
		}

		tsIP, ready := populateStreamingReadiness(context.Background(), env, streamingTarget{IsDefault: false, ExternalIP: "34.124.88.19"}, deps)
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
	})

	t.Run("falls back to externalIP when tailscale unresolved", func(t *testing.T) {
		t.Parallel()
		env := &config.Env{Values: map[string]string{"TAILSCALE_HOSTNAME": "cloudrig-box"}}
		var probedHost string
		deps := cliDeps{
			ResolveTailscaleIP: func(ctx context.Context, hostname string) string { return "" },
			ProbeTCP: func(ctx context.Context, host, port string, timeout time.Duration) bool {
				probedHost = host
				return false
			},
		}

		tsIP, ready := populateStreamingReadiness(context.Background(), env, streamingTarget{IsDefault: true, ExternalIP: " 54.10.20.30 "}, deps)
		if tsIP != "" || ready {
			t.Fatalf("got tsIP=%q ready=%v, want empty / false", tsIP, ready)
		}
		if probedHost != "54.10.20.30" {
			t.Fatalf("probedHost = %q, want 54.10.20.30", probedHost)
		}
	})

	t.Run("skips probe when both tailscale and externalIP are empty", func(t *testing.T) {
		t.Parallel()
		env := &config.Env{Values: map[string]string{}}
		deps := cliDeps{
			ResolveTailscaleIP: func(ctx context.Context, hostname string) string {
				t.Fatal("ResolveTailscaleIP should not be called when TAILSCALE_HOSTNAME is empty")
				return ""
			},
			ProbeTCP: func(ctx context.Context, host, port string, timeout time.Duration) bool {
				t.Fatal("ProbeTCP should not be called when target is empty")
				return false
			},
		}

		tsIP, ready := populateStreamingReadiness(context.Background(), env, streamingTarget{IsDefault: true}, deps)
		if tsIP != "" || ready {
			t.Fatalf("got tsIP=%q ready=%v, want empty / false", tsIP, ready)
		}
	})
}

func TestPopulateStreamingReadinessTargetIsolation(t *testing.T) {
	t.Parallel()

	env := &config.Env{Values: map[string]string{
		"TAILSCALE_HOSTNAME": "default-primary-ts",
		"TAILSCALE_AUTH_KEY": "tskey-auth-test",
	}}

	t.Run("default VM uses env TAILSCALE_HOSTNAME", func(t *testing.T) {
		t.Parallel()
		var resolvedHosts, probedHosts []string
		deps := cliDeps{
			ResolveTailscaleIP: func(_ context.Context, host string) string {
				resolvedHosts = append(resolvedHosts, host)
				if host == "default-primary-ts" {
					return "100.64.0.1"
				}
				return ""
			},
			ProbeTCP: func(_ context.Context, host, port string, _ time.Duration) bool {
				probedHosts = append(probedHosts, host+":"+port)
				return host == "100.64.0.1"
			},
		}

		tsIP, ready := populateStreamingReadiness(context.Background(), env, streamingTarget{
			IsDefault:  true,
			VMName:     "primary-vm",
			ExternalIP: "34.1.2.3",
		}, deps)
		if tsIP != "100.64.0.1" || !ready {
			t.Fatalf("got (%q, %v), want (100.64.0.1, true)", tsIP, ready)
		}
		if len(resolvedHosts) != 1 || resolvedHosts[0] != "default-primary-ts" {
			t.Fatalf("resolvedHosts = %v, want [default-primary-ts]", resolvedHosts)
		}
		if len(probedHosts) != 1 || probedHosts[0] != "100.64.0.1:47989" {
			t.Fatalf("probedHosts = %v, want [100.64.0.1:47989]", probedHosts)
		}
	})

	t.Run("secondary VM never probes default TAILSCALE_HOSTNAME and falls back to ExternalIP", func(t *testing.T) {
		t.Parallel()
		var resolvedHosts, probedHosts []string
		deps := cliDeps{
			ResolveTailscaleIP: func(_ context.Context, host string) string {
				resolvedHosts = append(resolvedHosts, host)
				if host == "default-primary-ts" {
					t.Fatalf("secondary VM must NEVER resolve default TAILSCALE_HOSTNAME %q", host)
				}
				return ""
			},
			ProbeTCP: func(_ context.Context, host, port string, _ time.Duration) bool {
				probedHosts = append(probedHosts, host+":"+port)
				return host == "54.200.1.2"
			},
		}

		tsIP, ready := populateStreamingReadiness(context.Background(), env, streamingTarget{
			IsDefault:  false,
			VMName:     "secondary-vm",
			ExternalIP: "54.200.1.2",
		}, deps)
		if tsIP != "" || !ready {
			t.Fatalf("got (%q, %v), want (\"\", true)", tsIP, ready)
		}
		if len(resolvedHosts) != 1 || resolvedHosts[0] != "secondary-vm" {
			t.Fatalf("resolvedHosts = %v, want [secondary-vm]", resolvedHosts)
		}
		if len(probedHosts) != 1 || probedHosts[0] != "54.200.1.2:47989" {
			t.Fatalf("probedHosts = %v, want [54.200.1.2:47989]", probedHosts)
		}
	})

	t.Run("secondary VM honors explicit --tailscale-host override", func(t *testing.T) {
		t.Parallel()
		var resolvedHosts, probedHosts []string
		deps := cliDeps{
			ResolveTailscaleIP: func(_ context.Context, host string) string {
				resolvedHosts = append(resolvedHosts, host)
				if host == "custom-sec-ts" {
					return "100.64.0.99"
				}
				return ""
			},
			ProbeTCP: func(_ context.Context, host, port string, _ time.Duration) bool {
				probedHosts = append(probedHosts, host+":"+port)
				return host == "100.64.0.99"
			},
		}

		tsIP, ready := populateStreamingReadiness(context.Background(), env, streamingTarget{
			IsDefault:     false,
			VMName:        "secondary-vm",
			TailscaleHost: "custom-sec-ts",
			ExternalIP:    "54.200.1.2",
		}, deps)
		if tsIP != "100.64.0.99" || !ready {
			t.Fatalf("got (%q, %v), want (100.64.0.99, true)", tsIP, ready)
		}
		if len(resolvedHosts) != 1 || resolvedHosts[0] != "custom-sec-ts" {
			t.Fatalf("resolvedHosts = %v, want [custom-sec-ts]", resolvedHosts)
		}
		if len(probedHosts) != 1 || probedHosts[0] != "100.64.0.99:47989" {
			t.Fatalf("probedHosts = %v, want [100.64.0.99:47989]", probedHosts)
		}
	})
}
