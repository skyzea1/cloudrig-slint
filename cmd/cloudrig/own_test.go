package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/skyzea1/cloudrig-slint/internal/config"
	"github.com/skyzea1/cloudrig-slint/internal/output"
)

func testOwnEnv(host, mac string) *config.Env {
	return &config.Env{
		Values: map[string]string{
			"OWN_HOST":      host,
			"OWN_MAC":       mac,
			"SUNSHINE_USER": "cloudrig",
			"SUNSHINE_PASS": "StrongTestPass!2026",
		},
	}
}

func TestHandleOwnStatusJSON(t *testing.T) {
	var stdout, stderr bytes.Buffer
	out := &output.Out{Stdout: &stdout, Stderr: &stderr, JSON: true}

	deps := ownDeps{
		ResolveTailscale: func(context.Context, string) string { return "" },
		LookupIP:         func(context.Context, string) string { return "" },
		ProbeTCP: func(_ context.Context, host, port string, _ time.Duration) bool {
			return host == "192.168.1.50" && port == "47989"
		},
	}

	rc := handleOwnWithDeps(context.Background(), testOwnEnv("192.168.1.50", "AA:BB:CC:DD:EE:FF"), []string{"status"}, out, deps)
	if rc != 0 {
		t.Fatalf("rc = %d, want 0 (stderr=%s)", rc, stderr.String())
	}

	var got ownStatusPayload
	if err := json.Unmarshal(stdout.Bytes(), &got); err != nil {
		t.Fatalf("unmarshal own status JSON: %v (raw=%s)", err, stdout.String())
	}
	if !got.Reachable || !got.SunshineReady || got.Status != "ONLINE" {
		t.Fatalf("expected ONLINE reachable status, got %+v", got)
	}
	if got.ResolvedIP != "192.168.1.50" || got.Transport != "LAN" || !got.MACConfigured {
		t.Fatalf("unexpected own status fields: %+v", got)
	}
}

func TestHandleOwnStatusTailscaleOffline(t *testing.T) {
	var stdout, stderr bytes.Buffer
	out := &output.Out{Stdout: &stdout, Stderr: &stderr, JSON: true}

	deps := ownDeps{
		ResolveTailscale: func(context.Context, string) string { return "100.88.12.34" },
		ProbeTCP:         func(context.Context, string, string, time.Duration) bool { return false },
	}

	rc := handleOwnWithDeps(context.Background(), testOwnEnv("gaming-pc.ts.net", ""), []string{"status"}, out, deps)
	if rc != 0 {
		t.Fatalf("rc = %d, want 0", rc)
	}

	var got ownStatusPayload
	if err := json.Unmarshal(stdout.Bytes(), &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if got.Reachable || got.Status != "OFFLINE" {
		t.Fatalf("expected OFFLINE, got %+v", got)
	}
	if got.ResolvedIP != "100.88.12.34" || got.Transport != "Tailscale" || got.MACConfigured {
		t.Fatalf("unexpected tailscale status: %+v", got)
	}
}

func TestHandleOwnWakePollsUntilReady(t *testing.T) {
	var stdout, stderr bytes.Buffer
	out := &output.Out{Stdout: &stdout, Stderr: &stderr, JSON: true}

	var wolCalled atomic.Int32
	var probeCalls atomic.Int32

	deps := ownDeps{
		ResolveTailscale: func(context.Context, string) string { return "" },
		SendWakeOnLAN: func(_ context.Context, mac, targetIP string) ([]string, error) {
			wolCalled.Add(1)
			if mac != "AA:BB:CC:DD:EE:FF" {
				return nil, errors.New("unexpected mac")
			}
			return []string{"192.168.1.255:9", "255.255.255.255:9"}, nil
		},
		ProbeTCP: func(context.Context, string, string, time.Duration) bool {
			return probeCalls.Add(1) >= 2
		},
		WakeTimeout:       2 * time.Second,
		WakePollInterval:  10 * time.Millisecond,
		WakeProbeTimeout:  50 * time.Millisecond,
		WakeProgressEvery: 500 * time.Millisecond,
	}

	rc := handleOwnWithDeps(context.Background(), testOwnEnv("192.168.1.50", "AA:BB:CC:DD:EE:FF"), []string{"wake"}, out, deps)
	if rc != 0 {
		t.Fatalf("rc = %d, want 0 (stderr=%s)", rc, stderr.String())
	}
	if wolCalled.Load() != 1 {
		t.Fatalf("wolCalled = %d, want 1", wolCalled.Load())
	}
	if probeCalls.Load() < 2 {
		t.Fatalf("probeCalls = %d, want >= 2", probeCalls.Load())
	}
	if !strings.Contains(stderr.String(), `"id":"own-wol"`) || !strings.Contains(stderr.String(), `"id":"own-sunshine-probe"`) {
		t.Fatalf("expected NDJSON step events in stderr, got: %s", stderr.String())
	}

	var got ownWakePayload
	if err := json.Unmarshal(stdout.Bytes(), &got); err != nil {
		t.Fatalf("unmarshal wake payload: %v", err)
	}
	if !got.Reachable || got.Status != "ONLINE" || !got.Waited {
		t.Fatalf("unexpected wake payload: %+v", got)
	}
}

func TestHandleOwnWakeMissingMACFails(t *testing.T) {
	var stdout, stderr bytes.Buffer
	out := &output.Out{Stdout: &stdout, Stderr: &stderr, JSON: true}

	rc := handleOwnWithDeps(context.Background(), testOwnEnv("192.168.1.50", ""), []string{"wake"}, out, ownDeps{
		ResolveTailscale: func(context.Context, string) string { return "" },
	})
	if rc == 0 {
		t.Fatal("expected non-zero exit when OWN_MAC is empty")
	}
	if !strings.Contains(stderr.String(), "OWN_MAC") {
		t.Fatalf("expected OWN_MAC guidance in stderr, got %s", stderr.String())
	}
}

func TestHandleOwnOpenOfflineNoMACRefusesLaunch(t *testing.T) {
	var stdout, stderr bytes.Buffer
	out := &output.Out{Stdout: &stdout, Stderr: &stderr, JSON: true}
	launched := false

	deps := ownDeps{
		ResolveTailscale: func(context.Context, string) string { return "" },
		ProbeTCP:         func(context.Context, string, string, time.Duration) bool { return false },
		LaunchMoonlight: func(context.Context, *config.Env, string, bool) error {
			launched = true
			return nil
		},
	}

	rc := handleOwnWithDeps(context.Background(), testOwnEnv("192.168.1.50", ""), []string{"open"}, out, deps)
	if rc == 0 {
		t.Fatal("expected non-zero exit when Own PC is offline and OWN_MAC is empty")
	}
	if launched {
		t.Fatal("Moonlight must not be launched when port 47989 is unreachable")
	}
	if !strings.Contains(stderr.String(), "47989") {
		t.Fatalf("expected actionable error mentioning port 47989, got %s", stderr.String())
	}
}

func TestHandleOwnOpenOfflineAutoWakesAndLaunches(t *testing.T) {
	var stdout, stderr bytes.Buffer
	out := &output.Out{Stdout: &stdout, Stderr: &stderr, JSON: true}
	var probes atomic.Int32
	wolSent := false
	launchedHost := ""

	deps := ownDeps{
		ResolveTailscale: func(context.Context, string) string { return "" },
		ProbeTCP: func(context.Context, string, string, time.Duration) bool {
			// First probe (pre-check) fails; subsequent probe after WoL succeeds.
			return probes.Add(1) >= 2
		},
		SendWakeOnLAN: func(context.Context, string, string) ([]string, error) {
			wolSent = true
			return []string{"255.255.255.255:9"}, nil
		},
		LaunchMoonlight: func(_ context.Context, _ *config.Env, target string, _ bool) error {
			launchedHost = target
			return nil
		},
		WakeTimeout:      2 * time.Second,
		WakePollInterval: 10 * time.Millisecond,
		WakeProbeTimeout: 50 * time.Millisecond,
	}

	rc := handleOwnWithDeps(context.Background(), testOwnEnv("192.168.1.50", "AA:BB:CC:DD:EE:FF"), []string{"open"}, out, deps)
	if rc != 0 {
		t.Fatalf("rc = %d, want 0 (stderr=%s)", rc, stderr.String())
	}
	if !wolSent {
		t.Fatal("expected Wake-on-LAN to be sent")
	}
	if launchedHost != "192.168.1.50" {
		t.Fatalf("launchedHost = %q, want 192.168.1.50", launchedHost)
	}
}

func TestHandleOwnPairUsesOwnHostWithoutCloudVM(t *testing.T) {
	var stdout, stderr bytes.Buffer
	out := &output.Out{Stdout: &stdout, Stderr: &stderr, JSON: true}
	var gotHost, gotUser, gotPass, gotPin string

	deps := ownDeps{
		ResolveTailscale: func(context.Context, string) string { return "" },
		PairSunshine: func(_ context.Context, host, user, pass, pin string) error {
			gotHost, gotUser, gotPass, gotPin = host, user, pass, pin
			return nil
		},
	}

	rc := handleOwnWithDeps(context.Background(), testOwnEnv("192.168.1.50", ""), []string{"pair", "4321"}, out, deps)
	if rc != 0 {
		t.Fatalf("rc = %d, want 0 (stderr=%s)", rc, stderr.String())
	}
	if gotHost != "192.168.1.50" || gotUser != "cloudrig" || gotPass != "StrongTestPass!2026" || gotPin != "4321" {
		t.Fatalf("unexpected pair args: host=%q user=%q pass=%q pin=%q", gotHost, gotUser, gotPass, gotPin)
	}
}
