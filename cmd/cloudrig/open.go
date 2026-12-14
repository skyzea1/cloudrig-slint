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
	defaultReadinessTimeout   = 2 * time.Minute
	defaultPollInterval       = 3 * time.Second
	defaultProbeTimeout       = 3 * time.Second
	defaultProgressInterval   = 15 * time.Second
	defaultMinSessionDuration = 5 * time.Second
	defaultStopTimeout        = 2 * time.Minute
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
		timeout = defaultStopTimeout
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

type openSessionConfig struct {
	VMLabel       string
	FallbackIP    string
	StartedVM     bool
	TailscaleHost string
	TailscaleKey  string
	AutoStop      bool

	ResolveTailscaleIP func(ctx context.Context, hostname string) string
	RefreshIP          func(ctx context.Context) (string, error)
	ProbeTCP           func(ctx context.Context, host, port string, timeout time.Duration) bool
	LaunchMoonlight    func(ctx context.Context, target string, waitForExit bool) error
	StopVM             func(ctx context.Context) error

	ReadinessTimeout   time.Duration
	PollInterval       time.Duration
	ProbeTimeout       time.Duration
	ProgressInterval   time.Duration
	MinSessionDuration time.Duration
	StopTimeout        time.Duration
	Now                func() time.Time
}

func (c *openSessionConfig) withDefaults() openSessionConfig {
	cfg := *c
	if cfg.ResolveTailscaleIP == nil {
		cfg.ResolveTailscaleIP = stream.ResolveTailscaleIP
	}
	if cfg.ProbeTCP == nil {
		cfg.ProbeTCP = probeTCPContext
	}
	if cfg.ReadinessTimeout <= 0 {
		cfg.ReadinessTimeout = defaultReadinessTimeout
	}
	if cfg.PollInterval <= 0 {
		cfg.PollInterval = defaultPollInterval
	}
	if cfg.ProbeTimeout <= 0 {
		cfg.ProbeTimeout = defaultProbeTimeout
	}
	if cfg.ProgressInterval <= 0 {
		cfg.ProgressInterval = defaultProgressInterval
	}
	if cfg.MinSessionDuration <= 0 {
		cfg.MinSessionDuration = defaultMinSessionDuration
	}
	if cfg.StopTimeout <= 0 {
		cfg.StopTimeout = defaultStopTimeout
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	cfg.TailscaleHost = strings.TrimSpace(cfg.TailscaleHost)
	cfg.TailscaleKey = strings.TrimSpace(cfg.TailscaleKey)
	cfg.FallbackIP = strings.TrimSpace(cfg.FallbackIP)
	return cfg
}

func openWithMoonlight(
	ctx context.Context,
	env *config.Env,
	out *output.Out,
	vmLabel, fallbackIP string,
	startedVM bool,
	refreshIP func(context.Context) (string, error),
	stopFn func(context.Context) error,
) int {
	return runOpenSession(ctx, out, openSessionConfig{
		VMLabel:       vmLabel,
		FallbackIP:    fallbackIP,
		StartedVM:     startedVM,
		TailscaleHost: env.Get("TAILSCALE_HOSTNAME"),
		TailscaleKey:  env.Get("TAILSCALE_AUTH_KEY"),
		AutoStop:      env.Get("GAME_AUTO_STOP_ON_EXIT") == "1",
		RefreshIP:     refreshIP,
		LaunchMoonlight: func(launchCtx context.Context, target string, waitForExit bool) error {
			return launchMoonlightForEnv(launchCtx, env, target, waitForExit)
		},
		StopVM: stopFn,
	})
}

func runOpenSession(ctx context.Context, out *output.Out, rawCfg openSessionConfig) int {
	cfg := rawCfg.withDefaults()

	cancelDuringBoot := func() int {
		if cfg.StartedVM && cfg.AutoStop && cfg.StopVM != nil {
			_ = stopVMDetached(
				ctx,
				out,
				cfg.VMLabel,
				cfg.StopTimeout,
				fmt.Sprintf("Startup cancelled — auto-stopping %s to halt GPU billing...", cfg.VMLabel),
				cfg.StopVM,
			)
		} else {
			out.Warn(fmt.Sprintf("Cancelled while waiting for %s.", cfg.VMLabel))
		}
		return 130
	}

	startTime := cfg.Now()
	deadline := startTime.Add(cfg.ReadinessTimeout)
	var lastProgress time.Time
	waited := false

	fallbackIP := cfg.FallbackIP
	var target string
	var viaTailscale bool

	for {
		if ctx.Err() != nil {
			return cancelDuringBoot()
		}

		tsIP := strings.TrimSpace(cfg.ResolveTailscaleIP(ctx, cfg.TailscaleHost))
		if ctx.Err() != nil {
			return cancelDuringBoot()
		}
		if tsIP != "" {
			target = tsIP
			viaTailscale = true
		} else {
			viaTailscale = false
			if fallbackIP == "" && cfg.RefreshIP != nil {
				if ip, err := cfg.RefreshIP(ctx); err == nil {
					fallbackIP = strings.TrimSpace(ip)
				}
				if ctx.Err() != nil {
					return cancelDuringBoot()
				}
			}
			target = fallbackIP
		}

		if target != "" && cfg.ProbeTCP(ctx, target, "47989", cfg.ProbeTimeout) {
			if waited {
				out.OK("readiness", fmt.Sprintf("Sunshine is ready on %s:47989", target))
			}
			break
		}
		if ctx.Err() != nil {
			return cancelDuringBoot()
		}

		now := cfg.Now()
		if !now.Before(deadline) {
			emitReadinessTimeout(out, cfg, target, fallbackIP, viaTailscale)
			return 1
		}

		if lastProgress.IsZero() || now.Sub(lastProgress) >= cfg.ProgressInterval {
			waited = true
			lastProgress = now
			elapsedSec := int(now.Sub(startTime).Seconds())
			emitReadinessProgress(out, cfg, target, viaTailscale, elapsedSec)
		}

		sleepDur := cfg.PollInterval
		if remaining := deadline.Sub(now); remaining < sleepDur {
			sleepDur = remaining
		}
		timer := time.NewTimer(sleepDur)
		select {
		case <-ctx.Done():
			timer.Stop()
			return cancelDuringBoot()
		case <-timer.C:
		}
	}

	if ctx.Err() != nil {
		return cancelDuringBoot()
	}

	if cfg.AutoStop {
		out.Step("moonlight", fmt.Sprintf("Launching Moonlight -> %s (VM will auto-stop when Moonlight closes)", target))
	} else {
		out.Step("moonlight", fmt.Sprintf("Launching Moonlight -> %s", target))
	}

	startedAt := cfg.Now()
	err := cfg.LaunchMoonlight(ctx, target, cfg.AutoStop)

	var exitErr *stream.MoonlightExitError
	isPostLaunchErr := errors.As(err, &exitErr)
	if err != nil && !isPostLaunchErr {
		// Pre-launch error (e.g. Moonlight binary not found or process failed to start).
		// Do not trigger auto-stop.
		out.Fail(err)
		return 1
	}

	cancelled := ctx.Err() != nil || (exitErr != nil && exitErr.Cancelled)
	elapsed := cfg.Now().Sub(startedAt)

	if err == nil {
		out.OK("moonlight", "Moonlight session ended")
	} else if cancelled {
		out.Warn("Signal received — closing Moonlight session.")
	} else {
		out.Warn(fmt.Sprintf("Moonlight exited with error: %v", exitErr.Err))
	}

	if !cfg.AutoStop {
		if cancelled {
			return 130
		}
		if exitErr != nil {
			out.Fail(exitErr)
			return 1
		}
		return 0
	}

	if !cancelled && elapsed < cfg.MinSessionDuration {
		out.Warn(fmt.Sprintf("Moonlight exited immediately (<5s) — skipping auto-stop so you can troubleshoot %s.", cfg.VMLabel))
		if exitErr != nil {
			out.Fail(exitErr)
			return 1
		}
		return 0
	}

	reason := fmt.Sprintf("Moonlight closed — auto-stopping %s to halt GPU billing...", cfg.VMLabel)
	if cancelled {
		reason = fmt.Sprintf("Session interrupted — auto-stopping %s to halt GPU billing...", cfg.VMLabel)
	}
	if cfg.StopVM != nil {
		if stopErr := stopVMDetached(ctx, out, cfg.VMLabel, cfg.StopTimeout, reason, cfg.StopVM); stopErr != nil {
			return 1
		}
	}
	if cancelled {
		return 130
	}
	return 0
}

func emitReadinessProgress(out *output.Out, cfg openSessionConfig, target string, viaTailscale bool, elapsedSec int) {
	switch {
	case viaTailscale && target != "":
		out.Step("readiness", fmt.Sprintf("Waiting for Sunshine on Tailscale %s:47989 (%ds elapsed)...", target, elapsedSec))
	case target != "" && cfg.TailscaleHost != "":
		out.Step("readiness", fmt.Sprintf("Waiting for Tailscale peer %q or Sunshine on %s:47989 (%ds elapsed)...", cfg.TailscaleHost, target, elapsedSec))
	case target != "":
		out.Step("readiness", fmt.Sprintf("Waiting for Sunshine on %s:47989 (%ds elapsed)...", target, elapsedSec))
	case cfg.TailscaleHost != "":
		out.Step("readiness", fmt.Sprintf("Waiting for %s IP and Tailscale peer %q (%ds elapsed)...", cfg.VMLabel, cfg.TailscaleHost, elapsedSec))
	default:
		out.Step("readiness", fmt.Sprintf("Waiting for %s to become reachable on port 47989 (%ds elapsed)...", cfg.VMLabel, elapsedSec))
	}
}

func emitReadinessTimeout(out *output.Out, cfg openSessionConfig, target, fallbackIP string, viaTailscale bool) {
	if !viaTailscale {
		if cfg.TailscaleKey == "" {
			hostDesc := target
			if hostDesc == "" {
				hostDesc = cfg.VMLabel
			}
			out.Die(fmt.Sprintf("Cannot reach Sunshine on %s:47989 and TAILSCALE_AUTH_KEY is not set. Add a Tailscale Auth Key in Config (or wait for first-boot setup) — %s was left running.", hostDesc, cfg.VMLabel))
			return
		}
		ipDesc := fallbackIP
		if ipDesc == "" {
			ipDesc = "no public IP yet"
		}
		out.Die(fmt.Sprintf("VM is running (%s), but Tailscale peer %q is not online yet. First-boot NVIDIA + Tailscale + Sunshine setup takes ~4-6 min (includes 1 reboot). Click 'Check Bootstrap' to monitor progress — %s was left running.", ipDesc, cfg.TailscaleHost, cfg.VMLabel))
		return
	}
	out.Die(fmt.Sprintf("Tailscale connected (%s), but Sunshine is not listening on port 47989 yet. Wait 1-2 min for first-boot setup to finish and click 'Check Bootstrap' — %s was left running.", target, cfg.VMLabel))
}
