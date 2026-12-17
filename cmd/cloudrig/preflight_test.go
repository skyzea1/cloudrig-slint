package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/skyzea1/cloudrig-slint/internal/config"
	"github.com/skyzea1/cloudrig-slint/internal/contract"
	"github.com/skyzea1/cloudrig-slint/internal/output"
	"github.com/skyzea1/cloudrig-slint/internal/stream"
)

func TestContractIncludesPreflightAndAWSTest(t *testing.T) {
	raw, err := contract.JSON()
	if err != nil {
		t.Fatalf("contract.JSON() failed: %v", err)
	}
	var payload struct {
		EventsVersion int                `json:"events_version"`
		Commands      []contract.Command `json:"commands"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		t.Fatalf("unmarshal contract JSON: %v", err)
	}
	if payload.EventsVersion != contract.EventsVersion {
		t.Fatalf("events_version = %d, want %d", payload.EventsVersion, contract.EventsVersion)
	}
	foundPreflight := false
	foundAWSTest := false
	for _, cmd := range payload.Commands {
		if len(cmd.Path) > 0 && cmd.Path[0] == "preflight" && cmd.JSON {
			foundPreflight = true
		}
		if len(cmd.Path) > 0 && cmd.Path[0] == "aws" && strings.Contains(cmd.Summary, "test") {
			foundAWSTest = true
		}
	}
	if !foundPreflight {
		t.Fatal("expected contract to list 'preflight' with json=true")
	}
	if !foundAWSTest {
		t.Fatal("expected contract aws summary to include 'test'")
	}
}

func TestHandlePreflightJSONPassAndFail(t *testing.T) {
	origGCP := preflightCheckGCPCreds
	origAWS := preflightCheckAWSCreds
	origTS := preflightCheckTailscale
	origMoon := preflightFindMoonlight
	t.Cleanup(func() {
		preflightCheckGCPCreds = origGCP
		preflightCheckAWSCreds = origAWS
		preflightCheckTailscale = origTS
		preflightFindMoonlight = origMoon
	})

	t.Run("all checks pass for gcp", func(t *testing.T) {
		preflightCheckGCPCreds = func(ctx context.Context, env *config.Env) error { return nil }
		preflightCheckTailscale = func(ctx context.Context) stream.DepStatus {
			return stream.DepStatus{Name: "tailscale", Installed: true}
		}
		preflightFindMoonlight = func() string { return "/usr/bin/moonlight" }

		env := &config.Env{Values: map[string]string{
			"TAILSCALE_AUTH_KEY": "tskey-auth-super-secret-value-12345",
		}}
		stdout := &bytes.Buffer{}
		stderr := &bytes.Buffer{}
		out := &output.Out{Stdout: stdout, Stderr: stderr, JSON: true}

		rc := handlePreflight(context.Background(), env, []string{"--provider", "gcp"}, out)
		if rc != 0 {
			t.Fatalf("expected rc=0, got %d (stdout=%s stderr=%s)", rc, stdout.String(), stderr.String())
		}
		if strings.Contains(stdout.String(), "tskey-auth-super-secret-value-12345") {
			t.Fatal("preflight output must NEVER expose TAILSCALE_AUTH_KEY")
		}
		var rep PreflightReport
		if err := json.Unmarshal(stdout.Bytes(), &rep); err != nil {
			t.Fatalf("unmarshal preflight report: %v", err)
		}
		if !rep.OK || rep.Provider != "gcp" || len(rep.Checks) != 4 {
			t.Fatalf("unexpected report: %+v", rep)
		}
	})

	t.Run("missing moonlight and signed-out tailscale fail and redact secrets", func(t *testing.T) {
		preflightCheckAWSCreds = func(ctx context.Context, env *config.Env) error {
			return errors.New("auth failed with AWS_SECRET_ACCESS_KEY=SuperSecretAWSKey1234567890")
		}
		preflightCheckTailscale = func(ctx context.Context) stream.DepStatus {
			return stream.DepStatus{
				Name:      "tailscale",
				Installed: true,
				Broken:    true,
				Error:     "Tailscale is not signed in (state: NeedsLogin) — open Tailscale and sign in",
			}
		}
		preflightFindMoonlight = func() string { return "" }

		env := &config.Env{Values: map[string]string{
			"TAILSCALE_AUTH_KEY": "",
		}}
		stdout := &bytes.Buffer{}
		stderr := &bytes.Buffer{}
		out := &output.Out{Stdout: stdout, Stderr: stderr, JSON: true}

		rc := handlePreflight(context.Background(), env, []string{"--provider", "aws"}, out)
		if rc != 1 {
			t.Fatalf("expected rc=1, got %d", rc)
		}
		if strings.Contains(stdout.String(), "SuperSecretAWSKey1234567890") {
			t.Fatal("preflight output must redact AWS secret keys")
		}
		var rep PreflightReport
		if err := json.Unmarshal(stdout.Bytes(), &rep); err != nil {
			t.Fatalf("unmarshal preflight report: %v", err)
		}
		if rep.OK {
			t.Fatalf("expected rep.OK=false, got true")
		}
		for _, chk := range rep.Checks {
			if chk.OK {
				t.Errorf("expected check %q to fail, got ok=true", chk.ID)
			}
			if chk.Hint == "" {
				t.Errorf("expected actionable hint for failed check %q", chk.ID)
			}
		}
	})
}

func TestOpenPreflightBlocksBeforeVMStart(t *testing.T) {
	origRunner := preflightRunner
	t.Cleanup(func() { preflightRunner = origRunner })

	preflightCalled := 0
	preflightRunner = func(ctx context.Context, env *config.Env, provider string) PreflightReport {
		preflightCalled++
		return PreflightReport{
			Provider: provider,
			OK:       false,
			Checks: []PreflightCheck{
				{ID: "moonlight", Label: "Moonlight Client", OK: false, Detail: "Moonlight client not found", Hint: "Install Moonlight"},
			},
		}
	}

	t.Run("gcp open blocks before StartInstance", func(t *testing.T) {
		preflightCalled = 0
		env := &config.Env{Values: map[string]string{
			"GCP_PROJECT":       "demo-proj",
			"GCP_INSTANCE_NAME": "cloudrig-box",
		}}
		stderr := &bytes.Buffer{}
		out := &output.Out{Stdout: &bytes.Buffer{}, Stderr: stderr, JSON: false}

		rc := handleGCP(context.Background(), env, []string{"open"}, out)
		if rc != 1 {
			t.Fatalf("expected rc=1, got %d", rc)
		}
		if preflightCalled != 1 {
			t.Fatalf("expected preflightRunner called once, got %d", preflightCalled)
		}
		if !strings.Contains(stderr.String(), "Moonlight client not found") {
			t.Fatalf("expected failed check details in stderr, got %q", stderr.String())
		}
	})

	t.Run("aws open blocks before StartInstance", func(t *testing.T) {
		preflightCalled = 0
		env := &config.Env{Values: map[string]string{
			"AWS_REGION":        "ap-southeast-1",
			"AWS_INSTANCE_NAME": "cloudrig-box",
		}}
		stderr := &bytes.Buffer{}
		out := &output.Out{Stdout: &bytes.Buffer{}, Stderr: stderr, JSON: false}

		rc := handleAWS(context.Background(), env, []string{"open"}, out)
		if rc != 1 {
			t.Fatalf("expected rc=1, got %d", rc)
		}
		if preflightCalled != 1 {
			t.Fatalf("expected preflightRunner called once, got %d", preflightCalled)
		}
		if !strings.Contains(stderr.String(), "Moonlight client not found") {
			t.Fatalf("expected failed check details in stderr, got %q", stderr.String())
		}
	})

	t.Run("skip-preflight bypasses preflight check", func(t *testing.T) {
		preflightCalled = 0
		flags, err := parseTargetFlags([]string{"--skip-preflight", "--name", "box-1"})
		if err != nil {
			t.Fatalf("parseTargetFlags error: %v", err)
		}
		if !flags.SkipPreflight || flags.Name != "box-1" {
			t.Fatalf("unexpected parsed flags: %+v", flags)
		}
		env := &config.Env{Values: map[string]string{
			// Missing GCP_PROJECT causes NewClient to fail AFTER preflight would have run
			"GCP_INSTANCE_NAME": "cloudrig-box",
		}}
		out := &output.Out{Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}, JSON: false}
		_ = handleGCP(context.Background(), env, []string{"open", "--skip-preflight"}, out)
		if preflightCalled != 0 {
			t.Fatalf("expected preflightRunner NOT called with --skip-preflight, got %d", preflightCalled)
		}
	})

	t.Run("gcp start does not run local Moonlight preflight", func(t *testing.T) {
		preflightCalled = 0
		env := &config.Env{Values: map[string]string{
			"GCP_INSTANCE_NAME": "cloudrig-box",
		}}
		out := &output.Out{Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}, JSON: false}
		_ = handleGCP(context.Background(), env, []string{"start"}, out)
		if preflightCalled != 0 {
			t.Fatalf("expected gcp start NOT to run preflight, got %d calls", preflightCalled)
		}
	})
}
