package main

import (
	"cmp"
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/skyzea1/cloudrig-slint/internal/aws"
	"github.com/skyzea1/cloudrig-slint/internal/config"
	"github.com/skyzea1/cloudrig-slint/internal/gcp"
	"github.com/skyzea1/cloudrig-slint/internal/output"
	"github.com/skyzea1/cloudrig-slint/internal/stream"
)

const preflightTimeout = 5 * time.Second

// PreflightCheck describes a single pre-launch readiness check.
type PreflightCheck struct {
	ID     string `json:"id"`
	Label  string `json:"label"`
	OK     bool   `json:"ok"`
	Detail string `json:"detail"`
	Hint   string `json:"hint,omitempty"`
}

// PreflightReport is the structured JSON output for `cloudrig preflight --json`.
type PreflightReport struct {
	Provider string           `json:"provider"`
	OK       bool             `json:"ok"`
	Checks   []PreflightCheck `json:"checks"`
}

var (
	preflightRunner         = runPreflight
	preflightCheckGCPCreds  = defaultCheckGCPCreds
	preflightCheckAWSCreds  = defaultCheckAWSCreds
	preflightCheckTailscale = stream.CheckTailscaleStatus
	preflightFindMoonlight  = stream.FindMoonlight
)

func defaultCheckGCPCreds(ctx context.Context, env *config.Env) error {
	c, err := gcp.NewClient(env)
	if err != nil {
		return err
	}
	return c.TestConnection(ctx)
}

func defaultCheckAWSCreds(ctx context.Context, env *config.Env) error {
	_, err := aws.TestConnection(ctx, env)
	return err
}

func runPreflight(ctx context.Context, env *config.Env, provider string) PreflightReport {
	if ctx == nil {
		ctx = context.Background()
	}
	pctx, cancel := context.WithTimeout(ctx, preflightTimeout)
	defer cancel()

	provider = strings.ToLower(strings.TrimSpace(provider))
	if provider != "aws" {
		provider = "gcp"
	}

	checks := make([]PreflightCheck, 4)

	var wg sync.WaitGroup
	wg.Add(3)

	// 1. Cloud credentials
	go func() {
		defer wg.Done()
		if provider == "aws" {
			if err := preflightCheckAWSCreds(pctx, env); err != nil {
				checks[0] = PreflightCheck{
					ID:     "cloud_credentials",
					Label:  "AWS Credentials",
					OK:     false,
					Detail: stream.RedactSecrets(err.Error()),
					Hint:   "Configure AWS credentials in Setup tab Step 2 (run `aws configure`) and click Test AWS Credentials.",
				}
				return
			}
			checks[0] = PreflightCheck{
				ID:     "cloud_credentials",
				Label:  "AWS Credentials",
				OK:     true,
				Detail: "AWS credentials verified",
			}
			return
		}

		if err := preflightCheckGCPCreds(pctx, env); err != nil {
			checks[0] = PreflightCheck{
				ID:     "cloud_credentials",
				Label:  "GCP Credentials",
				OK:     false,
				Detail: stream.RedactSecrets(err.Error()),
				Hint:   "Configure your GCP Service Account JSON in Setup tab Step 2 and click Test GCP Connection.",
			}
			return
		}
		checks[0] = PreflightCheck{
			ID:     "cloud_credentials",
			Label:  "GCP Credentials",
			OK:     true,
			Detail: "GCP credentials verified",
		}
	}()

	// 2. TAILSCALE_AUTH_KEY (never expose the key value in details or logs)
	tsKey := ""
	if env != nil {
		tsKey = strings.TrimSpace(env.Get("TAILSCALE_AUTH_KEY"))
	}
	if tsKey == "" {
		checks[1] = PreflightCheck{
			ID:     "tailscale_auth_key",
			Label:  "Tailscale Auth Key",
			OK:     false,
			Detail: "TAILSCALE_AUTH_KEY is not configured",
			Hint:   "Paste a reusable Tailscale auth key in Setup tab Step 3 and save.",
		}
	} else {
		checks[1] = PreflightCheck{
			ID:     "tailscale_auth_key",
			Label:  "Tailscale Auth Key",
			OK:     true,
			Detail: "Configured",
		}
	}

	// 3. Local Tailscale login
	go func() {
		defer wg.Done()
		dep := preflightCheckTailscale(pctx)
		switch {
		case !dep.Installed:
			checks[2] = PreflightCheck{
				ID:     "tailscale_login",
				Label:  "Tailscale Login",
				OK:     false,
				Detail: "Tailscale is not installed",
				Hint:   "Install Tailscale in Setup tab Step 1 and sign in.",
			}
		case dep.Broken:
			checks[2] = PreflightCheck{
				ID:     "tailscale_login",
				Label:  "Tailscale Login",
				OK:     false,
				Detail: stream.RedactSecrets(cmp.Or(dep.Error, "Tailscale is not connected")),
				Hint:   "Open Tailscale on this PC and sign in before starting a VM.",
			}
		default:
			checks[2] = PreflightCheck{
				ID:     "tailscale_login",
				Label:  "Tailscale Login",
				OK:     true,
				Detail: "Connected",
			}
		}
	}()

	// 4. Moonlight client presence
	go func() {
		defer wg.Done()
		if moonPath := preflightFindMoonlight(); moonPath == "" {
			checks[3] = PreflightCheck{
				ID:     "moonlight",
				Label:  "Moonlight Client",
				OK:     false,
				Detail: "Moonlight client not found",
				Hint:   "Install Moonlight in Setup tab Step 1 (or from https://moonlight-stream.org).",
			}
		} else {
			checks[3] = PreflightCheck{
				ID:     "moonlight",
				Label:  "Moonlight Client",
				OK:     true,
				Detail: "Installed",
			}
		}
	}()

	wg.Wait()

	allOK := true
	for _, chk := range checks {
		if !chk.OK {
			allOK = false
			break
		}
	}
	return PreflightReport{
		Provider: provider,
		OK:       allOK,
		Checks:   checks,
	}
}

func formatPreflightFailureSummary(rep PreflightReport) string {
	var parts []string
	for _, chk := range rep.Checks {
		if chk.OK {
			continue
		}
		entry := fmt.Sprintf("%s: %s", chk.Label, chk.Detail)
		if chk.Hint != "" {
			entry += " — " + chk.Hint
		}
		parts = append(parts, entry)
	}
	if len(parts) == 0 {
		return "preflight check failed"
	}
	return "preflight failed (VM was not started): " + strings.Join(parts, "; ")
}

func checkOpenPreflight(ctx context.Context, env *config.Env, provider string, out *output.Out) bool {
	out.Step("preflight", fmt.Sprintf("Running %s preflight checks...", strings.ToUpper(provider)))
	rep := preflightRunner(ctx, env, provider)
	if rep.OK {
		out.OK("preflight", "Preflight checks passed")
		return true
	}
	if !out.JSON {
		for _, chk := range rep.Checks {
			if chk.OK {
				continue
			}
			fmt.Fprintf(out.Stderr, "[FAIL] %s: %s\n", chk.Label, chk.Detail)
			if chk.Hint != "" {
				fmt.Fprintf(out.Stderr, "       Fix: %s\n", chk.Hint)
			}
		}
	}
	out.Die(formatPreflightFailureSummary(rep))
	return false
}

func handlePreflight(ctx context.Context, env *config.Env, args []string, out *output.Out) int {
	provider := strings.ToLower(strings.TrimSpace(env.Get("CLOUD_PROVIDER")))
	if provider != "aws" {
		provider = "gcp"
	}

	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch {
		case arg == "--provider" || arg == "-p":
			if i+1 >= len(args) {
				out.Die("usage: cloudrig preflight --provider <gcp|aws> [--json]")
				return 1
			}
			i++
			provider = strings.ToLower(strings.TrimSpace(args[i]))
		case strings.HasPrefix(arg, "--provider="):
			provider = strings.ToLower(strings.TrimSpace(strings.TrimPrefix(arg, "--provider=")))
		case arg == "gcp" || arg == "aws":
			provider = arg
		default:
			out.Die(fmt.Sprintf("unknown preflight flag %q (usage: cloudrig preflight --provider <gcp|aws> [--json])", arg))
			return 1
		}
	}

	if provider != "gcp" && provider != "aws" {
		out.Die(fmt.Sprintf("unsupported provider %q (expected gcp or aws)", provider))
		return 1
	}

	rep := preflightRunner(ctx, env, provider)
	if out.JSON {
		if rc := printJSONOrFail(out, rep); rc != 0 {
			return rc
		}
		if !rep.OK {
			return 1
		}
		return 0
	}

	fmt.Fprintf(out.Stdout, "Preflight (%s): ready=%v\n", strings.ToUpper(rep.Provider), rep.OK)
	for _, chk := range rep.Checks {
		mark := "OK  "
		if !chk.OK {
			mark = "FAIL"
		}
		fmt.Fprintf(out.Stdout, "  [%s] %-20s %s\n", mark, chk.Label, chk.Detail)
		if !chk.OK && chk.Hint != "" {
			fmt.Fprintf(out.Stdout, "         Fix: %s\n", chk.Hint)
		}
	}
	if !rep.OK {
		return 1
	}
	return 0
}
