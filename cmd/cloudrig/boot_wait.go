package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"time"

	"github.com/skyzea1/cloudrig-slint/internal/config"
	"github.com/skyzea1/cloudrig-slint/internal/output"
	"github.com/skyzea1/cloudrig-slint/internal/stream"
)

const (
	defaultBootWaitTimeout        = 180 * time.Second
	defaultBootPollInterval       = 3 * time.Second
	defaultIPRefreshTimeout       = 30 * time.Second
	defaultTCPProbeTimeout        = 3 * time.Second
	defaultStatusTailscaleBudget  = 500 * time.Millisecond
	defaultStatusTCPProbeBudget   = 500 * time.Millisecond
	defaultMinSessionDuration     = 5 * time.Second
	defaultDetachedStopTimeout    = 2 * time.Minute
)

// probeTCPContext checks whether host:port accepts a TCP connection within
// timeout, aborting immediately if ctx is cancelled.
func probeTCPContext(ctx context.Context, host, port string, timeout time.Duration) bool {
	if host == "" || ctx.Err() != nil {
		return false
	}
	dialCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var d net.Dialer
	conn, err := d.DialContext(dialCtx, "tcp", net.JoinHostPort(host, port))
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}

// stopVMDetached runs stopFn with a fresh bounded cleanup context derived from
// context.WithoutCancel(ctx) so Layer 1 auto-stop completes even after SIGINT/SIGTERM.
func stopVMDetached(ctx context.Context, out *output.Out, vmLabel string, timeout time.Duration, reason string, stopFn func(context.Context) error) error {
	if timeout <= 0 {
		timeout = defaultDetachedStopTimeout
	}
	out.Step("auto-stop", reason)
	stopCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), timeout)
	defer cancel()
	if err := stopFn(stopCtx); err != nil {
		out.Fail(err)
		return err
	}
	out.OK("auto-stop", fmt.Sprintf("%s stopped (GPU billing halted)", vmLabel))
	return nil
}

type vmStatusSnapshot struct {
	Exists     bool
	Status     string
	ExternalIP string
}

type bootWaitConfig struct {
	Timeout          time.Duration
	PollInterval     time.Duration
	ProbeTimeout     time.Duration
	TailscaleHost    string
	TailscaleAuthKey string
	ResolveTailscale func(ctx context.Context, host string) string
	ProbeTCP         func(host, port string, timeout time.Duration) bool
	ProbeTCPCtx      func(ctx context.Context, host, port string, timeout time.Duration) bool
}

func defaultBootWaitConfig(env *config.Env) bootWaitConfig {
	timeoutSec := env.GetInt("BOOT_WAIT_TIMEOUT_SEC", int(defaultBootWaitTimeout/time.Second))
	if timeoutSec <= 0 {
		timeoutSec = int(defaultBootWaitTimeout / time.Second)
	}
	return bootWaitConfig{
		Timeout:          time.Duration(timeoutSec) * time.Second,
		PollInterval:     defaultBootPollInterval,
		ProbeTimeout:     defaultTCPProbeTimeout,
		TailscaleHost:    strings.TrimSpace(env.Get("TAILSCALE_HOSTNAME")),
		TailscaleAuthKey: strings.TrimSpace(env.Get("TAILSCALE_AUTH_KEY")),
		ResolveTailscale: stream.ResolveTailscaleIP,
		ProbeTCPCtx:      probeTCPContext,
	}
}

// refreshPostStartIP fetches a fresh instance status and public IP after the VM
// has reached the running state, emitting structured ip-refresh stage events.
func refreshPostStartIP(
	ctx context.Context,
	out *output.Out,
	fetch func(context.Context) (vmStatusSnapshot, error),
	pollInterval time.Duration,
	maxWait time.Duration,
) (string, error) {
	if pollInterval <= 0 {
		pollInterval = defaultBootPollInterval
	}
	if maxWait <= 0 {
		maxWait = defaultIPRefreshTimeout
	}

	out.Step("ip-refresh", "Refreshing VM status and public IP...")

	deadline := time.Now().Add(maxWait)
	var lastIP string
	for {
		snap, err := fetch(ctx)
		if err != nil {
			return "", fmt.Errorf("refresh VM status/IP: %w", err)
		}
		if !snap.Exists {
			return "", fmt.Errorf("VM no longer exists after start")
		}
		lastIP = strings.TrimSpace(snap.ExternalIP)
		if strings.EqualFold(snap.Status, "RUNNING") && lastIP != "" {
			out.OK("ip-refresh", fmt.Sprintf("IP Assigned (%s)", lastIP))
			return lastIP, nil
		}
		if time.Now().After(deadline) {
			if lastIP != "" {
				out.OK("ip-refresh", fmt.Sprintf("IP Assigned (%s)", lastIP))
			} else {
				out.OK("ip-refresh", "VM running (waiting on Tailscale/private network)")
			}
			return lastIP, nil
		}
		if err := sleepWithContext(ctx, pollInterval); err != nil {
			return "", err
		}
	}
}

type readinessResult struct {
	TargetHost         string
	ViaTailscale       bool
	LastCompletedStage string
}

// waitForStreamingReady polls Tailscale peer resolution and Sunshine TCP 47989
// on a fixed interval until streaming is ready, ctx is cancelled, or the
// bounded timeout expires.
func waitForStreamingReady(
	ctx context.Context,
	cfg bootWaitConfig,
	out *output.Out,
	vmLabel string,
	fallbackIP string,
) (readinessResult, error) {
	if cfg.Timeout <= 0 {
		cfg.Timeout = defaultBootWaitTimeout
	}
	if cfg.PollInterval <= 0 {
		cfg.PollInterval = defaultBootPollInterval
	}
	if cfg.ProbeTimeout <= 0 {
		cfg.ProbeTimeout = defaultTCPProbeTimeout
	}
	if cfg.ResolveTailscale == nil {
		cfg.ResolveTailscale = stream.ResolveTailscaleIP
	}
	probeFn := cfg.ProbeTCPCtx
	if probeFn == nil {
		if cfg.ProbeTCP != nil {
			legacy := cfg.ProbeTCP
			probeFn = func(_ context.Context, host, port string, timeout time.Duration) bool {
				return legacy(host, port, timeout)
			}
		} else {
			probeFn = probeTCPContext
		}
	}

	waitCtx, cancel := context.WithTimeout(ctx, cfg.Timeout)
	defer cancel()

	tsHost := strings.TrimSpace(cfg.TailscaleHost)
	tsKey := strings.TrimSpace(cfg.TailscaleAuthKey)
	fallbackIP = strings.TrimSpace(fallbackIP)

	lastCompleted := "VM Started"
	if fallbackIP != "" {
		lastCompleted = fmt.Sprintf("IP Assigned (%s)", fallbackIP)
	}

	networkDone := false
	sunshineStepEmitted := false
	viaTailscale := false
	target := ""

	if tsHost != "" {
		out.Step("network-wait", fmt.Sprintf("Waiting for Tailscale peer %q...", tsHost))
	} else {
		out.Step("network-wait", "Checking direct network route...")
	}

	for {
		if waitCtx.Err() != nil {
			if errors.Is(ctx.Err(), context.Canceled) {
				return readinessResult{LastCompletedStage: lastCompleted}, ctx.Err()
			}
			return readinessResult{LastCompletedStage: lastCompleted}, formatBootTimeoutError(
				cfg.Timeout, vmLabel, target, fallbackIP, tsHost, tsKey, viaTailscale, lastCompleted,
			)
		}

		// 1. Resolve Tailscale IP if not yet resolved and a hostname is configured.
		if !viaTailscale && tsHost != "" {
			if resolved := strings.TrimSpace(cfg.ResolveTailscale(waitCtx, tsHost)); resolved != "" {
				target = resolved
				viaTailscale = true
				networkDone = true
				lastCompleted = fmt.Sprintf("Tailscale Online (%s)", target)
				out.OK("network-wait", lastCompleted)
			}
		}

		// 2. If Tailscale isn't configured (no auth key or no hostname), fall back to public IP.
		if !networkDone && fallbackIP != "" && (tsHost == "" || tsKey == "") {
			target = fallbackIP
			networkDone = true
			lastCompleted = fmt.Sprintf("Direct IP Ready (%s)", target)
			out.OK("network-wait", lastCompleted)
		}

		// 3. Probe Sunshine (TCP 47989) once we have a target, or also opportunistically
		// probe fallbackIP if Tailscale hasn't connected yet.
		probeTarget := target
		if probeTarget == "" {
			probeTarget = fallbackIP
		}

		if networkDone && !sunshineStepEmitted && probeTarget != "" {
			out.Step("sunshine-probe", fmt.Sprintf("Waiting for Sunshine (%s:47989)...", probeTarget))
			sunshineStepEmitted = true
		}

		if probeTarget != "" && probeFn(waitCtx, probeTarget, "47989", cfg.ProbeTimeout) {
			if !networkDone {
				target = probeTarget
				networkDone = true
				lastCompleted = fmt.Sprintf("Direct IP Ready (%s)", target)
				out.OK("network-wait", lastCompleted)
			}
			if !sunshineStepEmitted {
				out.Step("sunshine-probe", fmt.Sprintf("Waiting for Sunshine (%s:47989)...", probeTarget))
			}
			out.OK("sunshine-probe", fmt.Sprintf("Sunshine Ready (%s:47989)", probeTarget))
			return readinessResult{
				TargetHost:         probeTarget,
				ViaTailscale:       viaTailscale && probeTarget == target,
				LastCompletedStage: "Sunshine Ready",
			}, nil
		}

		if err := sleepWithContext(waitCtx, cfg.PollInterval); err != nil {
			if errors.Is(ctx.Err(), context.Canceled) {
				return readinessResult{LastCompletedStage: lastCompleted}, ctx.Err()
			}
			return readinessResult{LastCompletedStage: lastCompleted}, formatBootTimeoutError(
				cfg.Timeout, vmLabel, target, fallbackIP, tsHost, tsKey, viaTailscale, lastCompleted,
			)
		}
	}
}

func formatBootTimeoutError(
	timeout time.Duration,
	vmLabel, target, fallbackIP, tsHost, tsKey string,
	viaTailscale bool,
	lastCompleted string,
) error {
	secs := int(timeout.Seconds())
	if !viaTailscale {
		if tsKey == "" {
			host := target
			if host == "" {
				host = fallbackIP
			}
			return fmt.Errorf(
				"Timed out after %ds waiting for Sunshine on %s:47989 (last completed stage: %s). TAILSCALE_AUTH_KEY is not set — add a Tailscale Auth Key in Config, check bootstrap logs, or stop %s to avoid idle GPU charges.",
				secs, host, lastCompleted, vmLabel,
			)
		}
		return fmt.Errorf(
			"Timed out after %ds waiting for Tailscale peer %q (last completed stage: %s). First-boot NVIDIA + Tailscale + Sunshine setup takes ~4-6 min — click 'Check Bootstrap' to monitor progress or 'Stop VM' to halt GPU billing (%s was left running).",
			secs, tsHost, lastCompleted, vmLabel,
		)
	}
	return fmt.Errorf(
		"Timed out after %ds waiting for Sunshine on %s:47989 (last completed stage: %s). First-boot setup may still be finishing — click 'Check Bootstrap' to monitor progress or 'Stop VM' to halt GPU billing (%s was left running).",
		secs, target, lastCompleted, vmLabel,
	)
}

func sleepWithContext(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func populateStreamingReadiness(ctx context.Context, env *config.Env, externalIP string) (tailscaleIP string, sunshineReady bool) {
	tsHost := strings.TrimSpace(env.Get("TAILSCALE_HOSTNAME"))
	if tsHost != "" {
		tsCtx, cancel := context.WithTimeout(ctx, defaultStatusTailscaleBudget)
		tailscaleIP = strings.TrimSpace(stream.ResolveTailscaleIP(tsCtx, tsHost))
		cancel()
	}
	target := tailscaleIP
	if target == "" {
		target = strings.TrimSpace(externalIP)
	}
	if target != "" {
		sunshineReady = probeTCPContext(ctx, target, "47989", defaultStatusTCPProbeBudget)
	}
	return tailscaleIP, sunshineReady
}

type openSessionOptions struct {
	VMLabel            string
	FallbackIP         string
	StartedVM          bool
	AutoStop           bool
	BootCfg            bootWaitConfig
	LaunchMoonlight    func(ctx context.Context, target string, waitForExit bool) error
	StopVM             func(ctx context.Context) error
	MinSessionDuration time.Duration
	StopTimeout        time.Duration
	Now                func() time.Time
}

// runOpenSession coordinates the bounded NDJSON boot-wait loop, Moonlight launch,
// MoonlightExitError pre/post-launch classification, and detached Layer 1 auto-stop.
func runOpenSession(ctx context.Context, out *output.Out, opts openSessionOptions) int {
	if opts.MinSessionDuration <= 0 {
		opts.MinSessionDuration = defaultMinSessionDuration
	}
	if opts.StopTimeout <= 0 {
		opts.StopTimeout = defaultDetachedStopTimeout
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}

	res, err := waitForStreamingReady(ctx, opts.BootCfg, out, opts.VMLabel, opts.FallbackIP)
	if err != nil {
		if ctx.Err() != nil {
			if opts.StartedVM && opts.AutoStop && opts.StopVM != nil {
				_ = stopVMDetached(
					ctx,
					out,
					opts.VMLabel,
					opts.StopTimeout,
					fmt.Sprintf("Startup cancelled — auto-stopping %s to halt GPU billing...", opts.VMLabel),
					opts.StopVM,
				)
			} else {
				out.Warn("Boot wait cancelled — " + opts.VMLabel + " was left running.")
			}
			return 130
		}
		out.Die(err.Error())
		return 1
	}
	target := res.TargetHost

	if opts.AutoStop {
		out.Step("moonlight", fmt.Sprintf("Launching Moonlight -> %s (VM will auto-stop when Moonlight closes)", target))
	} else {
		out.Step("moonlight", fmt.Sprintf("Launching Moonlight -> %s", target))
	}

	startedAt := opts.Now()
	launchErr := opts.LaunchMoonlight(ctx, target, opts.AutoStop)

	var exitErr *stream.MoonlightExitError
	isPostLaunchErr := errors.As(launchErr, &exitErr)
	if launchErr != nil && !isPostLaunchErr {
		// Pre-launch error (e.g. Moonlight binary not found or process failed to start).
		// Do not trigger auto-stop.
		out.Fail(launchErr)
		return 1
	}

	cancelled := ctx.Err() != nil || (exitErr != nil && exitErr.Cancelled)
	elapsed := opts.Now().Sub(startedAt)

	if launchErr == nil {
		out.OK("moonlight", "Moonlight session ended")
	} else if cancelled {
		out.Warn("Signal received — closing Moonlight session.")
	} else {
		out.Warn(fmt.Sprintf("Moonlight exited with error: %v", exitErr.Err))
	}

	if !opts.AutoStop {
		if cancelled {
			return 130
		}
		if exitErr != nil {
			out.Fail(exitErr)
			return 1
		}
		return 0
	}

	if !cancelled && elapsed < opts.MinSessionDuration {
		out.Warn(fmt.Sprintf("Moonlight exited immediately (<5s) — skipping auto-stop so you can troubleshoot %s.", opts.VMLabel))
		if exitErr != nil {
			out.Fail(exitErr)
			return 1
		}
		return 0
	}

	reason := fmt.Sprintf("Moonlight closed — auto-stopping %s to halt GPU billing...", opts.VMLabel)
	if cancelled {
		reason = fmt.Sprintf("Session interrupted — auto-stopping %s to halt GPU billing...", opts.VMLabel)
	}
	if opts.StopVM != nil {
		if stopErr := stopVMDetached(ctx, out, opts.VMLabel, opts.StopTimeout, reason, opts.StopVM); stopErr != nil {
			return 1
		}
	}
	if cancelled {
		return 130
	}
	return 0
}
