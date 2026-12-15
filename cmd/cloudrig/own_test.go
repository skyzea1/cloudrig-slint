package main

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/skyzea1/cloudrig-slint/internal/config"
	"github.com/skyzea1/cloudrig-slint/internal/output"
)

func newTestOwnEnv(vals map[string]string) *config.Env {
	m := map[string]string{
		"OWN_WOL_TIMEOUT_SEC": "60",
	}
	for k, v := range vals {
		m[k] = v
	}
	return &config.Env{Values: m}
}

func TestOwnOpenSkipsWoLWhenAlreadyReachableAndPrefersLAN(t *testing.T) {
	env := newTestOwnEnv(map[string]string{
		"OWN_HOST":   "home-rig.ts.net",
		"OWN_LAN_IP": "192.168.1.50",
		"OWN_MAC":    "AA:BB:CC:DD:EE:FF",
	})

	var wolCalled int
	var launchedTarget string
	var probed []string

	runner := ownRunner{
		ResolveTailscale: func(_ context.Context, host string) string {
			if host == "home-rig.ts.net" {
				return "100.64.0.10"
			}
			return ""
		},
		ProbeTCP: func(_ context.Context, host, port string, _ time.Duration) bool {
			if port != "47989" {
				t.Errorf("unexpected probe port %q, want 47989", port)
			}
			probed = append(probed, host)
			// Both LAN and Tailscale are reachable; LAN should be chosen first.
			return host == "192.168.1.50" || host == "100.64.0.10"
		},
		SendWoL: func(_ string) error {
			wolCalled++
			return nil
		},
		LaunchMoonlight: func(_ context.Context, _ *config.Env, target string, _ bool) error {
			launchedTarget = target
			return nil
		},
		PollInterval: 5 * time.Millisecond,
		ProbeTimeout: 50 * time.Millisecond,
	}

	var stdout, stderr bytes.Buffer
	out := &output.Out{Stdout: &stdout, Stderr: &stderr, JSON: true}

	rc := runner.run(context.Background(), env, []string{"open"}, out)
	if rc != 0 {
		t.Fatalf("rc = %d, want 0 (stderr: %s)", rc, stderr.String())
	}
	if wolCalled != 0 {
		t.Fatalf("SendWoL called %d times, want 0 when already reachable", wolCalled)
	}
	if launchedTarget != "192.168.1.50" {
		t.Fatalf("launched target = %q, want 192.168.1.50 (LAN preferred)", launchedTarget)
	}
	if len(probed) != 1 || probed[0] != "192.168.1.50" {
		t.Fatalf("probed = %v, want [192.168.1.50]", probed)
	}
}

func TestOwnOpenFallsBackFromUnreachableTailscaleToDirectLAN(t *testing.T) {
	env := newTestOwnEnv(map[string]string{
		"OWN_HOST": "home-rig.local",
		"OWN_MAC":  "AA:BB:CC:DD:EE:FF",
	})

	var wolCalled int
	var launchedTarget string
	var probed []string

	runner := ownRunner{
		ResolveTailscale: func(_ context.Context, _ string) string {
			return "100.64.0.99" // offline Tailscale peer IP
		},
		ProbeTCP: func(_ context.Context, host, port string, _ time.Duration) bool {
			probed = append(probed, host+":"+port)
			return host == "home-rig.local"
		},
		SendWoL: func(_ string) error {
			wolCalled++
			return nil
		},
		LaunchMoonlight: func(_ context.Context, _ *config.Env, target string, _ bool) error {
			launchedTarget = target
			return nil
		},
		PollInterval: 5 * time.Millisecond,
		ProbeTimeout: 50 * time.Millisecond,
	}

	var stdout, stderr bytes.Buffer
	out := &output.Out{Stdout: &stdout, Stderr: &stderr, JSON: true}

	rc := runner.run(context.Background(), env, []string{"open"}, out)
	if rc != 0 {
		t.Fatalf("rc = %d, want 0 (stderr: %s)", rc, stderr.String())
	}
	if wolCalled != 0 {
		t.Fatalf("SendWoL called %d times, want 0", wolCalled)
	}
	if launchedTarget != "home-rig.local" {
		t.Fatalf("launchedTarget = %q, want home-rig.local", launchedTarget)
	}
	if len(probed) != 2 || probed[0] != "100.64.0.99:47989" || probed[1] != "home-rig.local:47989" {
		t.Fatalf("probed = %v, want [100.64.0.99:47989 home-rig.local:47989]", probed)
	}
}

func TestOwnOpenFallsBackFromUnreachableLANToTailscale(t *testing.T) {
	env := newTestOwnEnv(map[string]string{
		"OWN_HOST":   "home-rig.ts.net",
		"OWN_LAN_IP": "192.168.1.50",
	})

	var launchedTarget string
	var probed []string

	runner := ownRunner{
		ResolveTailscale: func(_ context.Context, _ string) string {
			return "100.64.0.10"
		},
		ProbeTCP: func(_ context.Context, host, _ string, _ time.Duration) bool {
			probed = append(probed, host)
			return host == "100.64.0.10"
		},
		LaunchMoonlight: func(_ context.Context, _ *config.Env, target string, _ bool) error {
			launchedTarget = target
			return nil
		},
		PollInterval: 5 * time.Millisecond,
		ProbeTimeout: 50 * time.Millisecond,
	}

	var stdout, stderr bytes.Buffer
	out := &output.Out{Stdout: &stdout, Stderr: &stderr, JSON: true}

	rc := runner.run(context.Background(), env, []string{"open"}, out)
	if rc != 0 {
		t.Fatalf("rc = %d, want 0 (stderr: %s)", rc, stderr.String())
	}
	if launchedTarget != "100.64.0.10" {
		t.Fatalf("launchedTarget = %q, want 100.64.0.10", launchedTarget)
	}
	if len(probed) != 2 || probed[0] != "192.168.1.50" || probed[1] != "100.64.0.10" {
		t.Fatalf("probed = %v, want [192.168.1.50 100.64.0.10]", probed)
	}
}

func TestOwnOpenSendsWoLAndPollsUntilPortOpens(t *testing.T) {
	env := newTestOwnEnv(map[string]string{
		"OWN_HOST":            "192.168.1.50",
		"OWN_MAC":             "AA:BB:CC:DD:EE:FF",
		"OWN_WOL_TIMEOUT_SEC": "5",
	})

	var wolMAC string
	var probeCalls int32
	var launchedTarget string

	runner := ownRunner{
		ResolveTailscale: func(_ context.Context, _ string) string { return "" },
		ProbeTCP: func(_ context.Context, host, port string, _ time.Duration) bool {
			n := atomic.AddInt32(&probeCalls, 1)
			return host == "192.168.1.50" && port == "47989" && n >= 3
		},
		SendWoL: func(mac string) error {
			wolMAC = mac
			return nil
		},
		LaunchMoonlight: func(_ context.Context, _ *config.Env, target string, _ bool) error {
			launchedTarget = target
			return nil
		},
		PollInterval: 5 * time.Millisecond,
		ProbeTimeout: 50 * time.Millisecond,
	}

	var stdout, stderr bytes.Buffer
	out := &output.Out{Stdout: &stdout, Stderr: &stderr, JSON: true}

	rc := runner.run(context.Background(), env, []string{"open"}, out)
	if rc != 0 {
		t.Fatalf("rc = %d, want 0 (stderr: %s)", rc, stderr.String())
	}
	if wolMAC != "AA:BB:CC:DD:EE:FF" {
		t.Fatalf("wolMAC = %q, want AA:BB:CC:DD:EE:FF", wolMAC)
	}
	if launchedTarget != "192.168.1.50" {
		t.Fatalf("launchedTarget = %q, want 192.168.1.50", launchedTarget)
	}
	if got := atomic.LoadInt32(&probeCalls); got < 3 {
		t.Fatalf("probeCalls = %d, want >= 3", got)
	}

	// Verify expected NDJSON step events were emitted.
	events := stderr.String()
	for _, want := range []string{`"id":"own-probe"`, `"id":"own-wol"`, `"id":"own-wait"`, `"id":"own-moonlight"`} {
		if !strings.Contains(events, want) {
			t.Errorf("expected NDJSON stderr to contain %s, got:\n%s", want, events)
		}
	}
}

func TestOwnOpenUnreachableWithoutMACFailsWithoutLaunchingMoonlight(t *testing.T) {
	env := newTestOwnEnv(map[string]string{
		"OWN_HOST": "192.168.1.50",
	})

	launched := false
	runner := ownRunner{
		ResolveTailscale: func(_ context.Context, _ string) string { return "" },
		ProbeTCP:         func(_ context.Context, _, _ string, _ time.Duration) bool { return false },
		LaunchMoonlight: func(_ context.Context, _ *config.Env, _ string, _ bool) error {
			launched = true
			return nil
		},
		PollInterval: 5 * time.Millisecond,
		ProbeTimeout: 20 * time.Millisecond,
	}

	var stdout, stderr bytes.Buffer
	out := &output.Out{Stdout: &stdout, Stderr: &stderr, JSON: true}

	rc := runner.run(context.Background(), env, []string{"open"}, out)
	if rc != 1 {
		t.Fatalf("rc = %d, want 1", rc)
	}
	if launched {
		t.Fatalf("LaunchMoonlight was invoked for unreachable host")
	}
	if !strings.Contains(stderr.String(), `"t":"error"`) || !strings.Contains(stderr.String(), "OWN_MAC") {
		t.Fatalf("expected actionable error event mentioning OWN_MAC, got:\n%s", stderr.String())
	}
}

func TestOwnOpenTimeoutAfterWoLFailsWithoutLaunchingMoonlight(t *testing.T) {
	env := newTestOwnEnv(map[string]string{
		"OWN_HOST":            "192.168.1.50",
		"OWN_MAC":             "AA:BB:CC:DD:EE:FF",
		"OWN_WOL_TIMEOUT_SEC": "1",
	})

	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	wolSent := false
	launched := false

	runner := ownRunner{
		ResolveTailscale: func(_ context.Context, _ string) string { return "" },
		ProbeTCP: func(_ context.Context, _, _ string, _ time.Duration) bool {
			// Advance simulated clock past 1s deadline on poll checks.
			now = now.Add(600 * time.Millisecond)
			return false
		},
		SendWoL: func(_ string) error {
			wolSent = true
			return nil
		},
		LaunchMoonlight: func(_ context.Context, _ *config.Env, _ string, _ bool) error {
			launched = true
			return nil
		},
		Now:          func() time.Time { return now },
		PollInterval: 5 * time.Millisecond,
		ProbeTimeout: 20 * time.Millisecond,
	}

	var stdout, stderr bytes.Buffer
	out := &output.Out{Stdout: &stdout, Stderr: &stderr, JSON: true}

	rc := runner.run(context.Background(), env, []string{"open"}, out)
	if rc != 1 {
		t.Fatalf("rc = %d, want 1", rc)
	}
	if !wolSent {
		t.Fatalf("expected SendWoL to be called before polling")
	}
	if launched {
		t.Fatalf("LaunchMoonlight must not be called on timeout")
	}
	if !strings.Contains(stderr.String(), `"t":"error"`) || !strings.Contains(stderr.String(), "Timed out") {
		t.Fatalf("expected actionable timeout error event, got:\n%s", stderr.String())
	}
}

func TestOwnOpenHonorsContextCancellation(t *testing.T) {
	env := newTestOwnEnv(map[string]string{
		"OWN_HOST":            "192.168.1.50",
		"OWN_MAC":             "AA:BB:CC:DD:EE:FF",
		"OWN_WOL_TIMEOUT_SEC": "60",
	})

	ctx, cancel := context.WithCancel(context.Background())
	launched := false

	runner := ownRunner{
		ResolveTailscale: func(_ context.Context, _ string) string { return "" },
		ProbeTCP:         func(_ context.Context, _, _ string, _ time.Duration) bool { return false },
		SendWoL: func(_ string) error {
			cancel()
			return nil
		},
		LaunchMoonlight: func(_ context.Context, _ *config.Env, _ string, _ bool) error {
			launched = true
			return nil
		},
		PollInterval: 50 * time.Millisecond,
		ProbeTimeout: 50 * time.Millisecond,
	}

	var stdout, stderr bytes.Buffer
	out := &output.Out{Stdout: &stdout, Stderr: &stderr, JSON: true}

	rc := runner.run(ctx, env, []string{"open"}, out)
	if rc != 130 {
		t.Fatalf("rc = %d, want 130 on context cancel", rc)
	}
	if launched {
		t.Fatalf("LaunchMoonlight must not be called when cancelled")
	}
}

func TestOwnStatusJSONReportsLiveReachabilityAndVia(t *testing.T) {
	env := newTestOwnEnv(map[string]string{
		"OWN_HOST":   "home-rig.ts.net",
		"OWN_LAN_IP": "192.168.1.50",
		"OWN_MAC":    "AA:BB:CC:DD:EE:FF",
	})

	t.Run("reachable via tailscale when LAN is unreachable", func(t *testing.T) {
		runner := ownRunner{
			ResolveTailscale: func(_ context.Context, _ string) string { return "100.64.0.10" },
			ProbeTCP: func(_ context.Context, host, port string, _ time.Duration) bool {
				return host == "100.64.0.10" && port == "47989"
			},
			StatusProbeMax: 50 * time.Millisecond,
			StatusTSMax:    50 * time.Millisecond,
		}

		var stdout, stderr bytes.Buffer
		out := &output.Out{Stdout: &stdout, Stderr: &stderr, JSON: true}

		rc := runner.run(context.Background(), env, []string{"status"}, out)
		if rc != 0 {
			t.Fatalf("rc = %d, want 0", rc)
		}
		var payload map[string]any
		if err := json.Unmarshal(stdout.Bytes(), &payload); err != nil {
			t.Fatalf("unmarshal status JSON: %v (raw: %s)", err, stdout.String())
		}
		if payload["reachable"] != true {
			t.Fatalf("reachable = %v, want true", payload["reachable"])
		}
		if payload["via"] != "tailscale" || payload["active_via"] != "tailscale" {
			t.Fatalf("via=%v active_via=%v, want tailscale", payload["via"], payload["active_via"])
		}
		if payload["resolved_ip"] != "100.64.0.10" {
			t.Fatalf("resolved_ip = %v, want 100.64.0.10", payload["resolved_ip"])
		}
		if payload["wol_configured"] != true {
			t.Fatalf("wol_configured = %v, want true", payload["wol_configured"])
		}
	})

	t.Run("unreachable reports reachable=false and empty active_via", func(t *testing.T) {
		envNoMAC := newTestOwnEnv(map[string]string{
			"OWN_HOST": "192.168.1.50",
		})
		runner := ownRunner{
			ResolveTailscale: func(_ context.Context, _ string) string { return "" },
			ProbeTCP:         func(_ context.Context, _, _ string, _ time.Duration) bool { return false },
			StatusProbeMax:   50 * time.Millisecond,
			StatusTSMax:      50 * time.Millisecond,
		}

		var stdout, stderr bytes.Buffer
		out := &output.Out{Stdout: &stdout, Stderr: &stderr, JSON: true}

		rc := runner.run(context.Background(), envNoMAC, []string{"status"}, out)
		if rc != 0 {
			t.Fatalf("rc = %d, want 0", rc)
		}
		var payload map[string]any
		if err := json.Unmarshal(stdout.Bytes(), &payload); err != nil {
			t.Fatalf("unmarshal status JSON: %v", err)
		}
		if payload["reachable"] != false {
			t.Fatalf("reachable = %v, want false", payload["reachable"])
		}
		if payload["active_via"] != "" {
			t.Fatalf("active_via = %q, want empty", payload["active_via"])
		}
		if payload["wol_configured"] != false {
			t.Fatalf("wol_configured = %v, want false", payload["wol_configured"])
		}
	})
}
