package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/skyzea1/cloudrig-slint/internal/config"
	"github.com/skyzea1/cloudrig-slint/internal/output"
	"github.com/skyzea1/cloudrig-slint/internal/stream"
)

const (
	defaultBootWaitTimeout       = 180 * time.Second
	defaultBootPollInterval      = 3 * time.Second
	defaultIPRefreshTimeout      = 30 * time.Second
	defaultTCPProbeTimeout       = 3 * time.Second
	defaultStatusTailscaleBudget = 500 * time.Millisecond
	defaultStatusTCPProbeBudget  = 500 * time.Millisecond
)

type vmStatusSnapshot struct {
	Exists            bool
	Status            string
	ExternalIP        string
	TailscaleHostname string
	VMLabel           string
	Zone              string
	VMName            string
	Name              string
	InstanceID        string
	MachineType       string
	EstHourlyUSD      float64
}

type bootWaitConfig struct {
	Timeout                 time.Duration
	PollInterval            time.Duration
	ProbeTimeout            time.Duration
	TailscaleResolveTimeout time.Duration
	ProgressInterval        time.Duration
	TailscaleHost           string
	TailscaleAuthKey        string
	ResolveTailscale        func(ctx context.Context, host string) string
	RefreshIP               func(ctx context.Context) (string, error)
	ProbeTCPCtx             func(ctx context.Context, host, port string, timeout time.Duration) bool
	Now                     func() time.Time
}

type streamingTarget struct {
	IsDefault     bool
	VMName        string
	TailscaleHost string
	ExternalIP    string
}

func resolveStreamingTailscaleConfig(env *config.Env, target streamingTarget) (tsHost string, tsKey string) {
	tsKey = strings.TrimSpace(env.Get("TAILSCALE_AUTH_KEY"))
	if explicit := strings.TrimSpace(target.TailscaleHost); explicit != "" {
		return explicit, tsKey
	}
	if target.IsDefault {
		return strings.TrimSpace(env.Get("TAILSCALE_HOSTNAME")), tsKey
	}
	// Secondary VM without explicit --tailscale-host: never use .env TAILSCALE_HOSTNAME.
	// Try the target VM's own name if resolvable on Tailscale, otherwise fall back to ExternalIP.
	return strings.TrimSpace(target.VMName), ""
}

func defaultBootWaitConfig(env *config.Env, deps cliDeps) bootWaitConfig {
	return defaultBootWaitConfigForTarget(env, true, deps)
}

func defaultBootWaitConfigForTarget(env *config.Env, useTailscale bool, deps cliDeps) bootWaitConfig {
	deps = deps.withDefaults()
	timeoutSec := env.GetInt("BOOT_WAIT_TIMEOUT_SEC", int(defaultBootWaitTimeout/time.Second))
	if timeoutSec <= 0 {
		timeoutSec = int(defaultBootWaitTimeout / time.Second)
	}
	tsHost := ""
	tsKey := ""
	if useTailscale {
		tsHost = strings.TrimSpace(env.Get("TAILSCALE_HOSTNAME"))
		tsKey = strings.TrimSpace(env.Get("TAILSCALE_AUTH_KEY"))
	}
	return bootWaitConfig{
		Timeout:                 time.Duration(timeoutSec) * time.Second,
		PollInterval:            defaultBootPollInterval,
		ProbeTimeout:            defaultTCPProbeTimeout,
		TailscaleResolveTimeout: defaultStatusTailscaleBudget,
		ProgressInterval:        defaultProgressInterval,
		TailscaleHost:           tsHost,
		TailscaleAuthKey:        tsKey,
		ResolveTailscale:        deps.ResolveTailscaleIP,
		ProbeTCPCtx:             deps.ProbeTCP,
		Now:                     deps.Now,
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
	if cfg.TailscaleResolveTimeout <= 0 {
		cfg.TailscaleResolveTimeout = defaultStatusTailscaleBudget
	}
	if cfg.ProgressInterval <= 0 {
		cfg.ProgressInterval = defaultProgressInterval
	}
	if cfg.ResolveTailscale == nil {
		cfg.ResolveTailscale = stream.ResolveTailscaleIP
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	probeFn := cfg.ProbeTCPCtx
	if probeFn == nil {
		probeFn = probeTCPContext
	}

	startTime := cfg.Now()
	deadline := startTime.Add(cfg.Timeout)
	var lastProgress time.Time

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
		if ctx.Err() != nil {
			return readinessResult{LastCompletedStage: lastCompleted}, ctx.Err()
		}

		// 1. Resolve Tailscale IP if not yet resolved and a hostname is configured.
		if !viaTailscale && tsHost != "" {
			resolveBudget := cfg.TailscaleResolveTimeout
			if remaining := deadline.Sub(cfg.Now()); remaining < resolveBudget {
				resolveBudget = remaining
			}
			if resolveBudget < 0 {
				resolveBudget = 0
			}
			tsCtx, cancel := context.WithTimeout(ctx, resolveBudget)
			resolved := strings.TrimSpace(cfg.ResolveTailscale(tsCtx, tsHost))
			cancel()
			if resolved != "" {
				target = resolved
				viaTailscale = true
				networkDone = true
				lastCompleted = fmt.Sprintf("Tailscale Online (%s)", target)
				out.OK("network-wait", lastCompleted)
			}
		}
		if ctx.Err() != nil {
			return readinessResult{LastCompletedStage: lastCompleted}, ctx.Err()
		}

		// 2. Refresh public IP if we don't have one yet and Tailscale isn't up yet.
		if !viaTailscale && fallbackIP == "" && cfg.RefreshIP != nil {
			if ip, err := cfg.RefreshIP(ctx); err == nil {
				fallbackIP = strings.TrimSpace(ip)
				if fallbackIP != "" && lastCompleted == "VM Started" {
					lastCompleted = fmt.Sprintf("IP Assigned (%s)", fallbackIP)
				}
			}
			if ctx.Err() != nil {
				return readinessResult{LastCompletedStage: lastCompleted}, ctx.Err()
			}
		}

		// 3. If Tailscale isn't configured (no auth key or no hostname), fall back to public IP.
		if !networkDone && fallbackIP != "" && (tsHost == "" || tsKey == "") {
			target = fallbackIP
			networkDone = true
			lastCompleted = fmt.Sprintf("Direct IP Ready (%s)", target)
			out.OK("network-wait", lastCompleted)
		}

		// 4. Probe Sunshine (TCP 47989) once we have a resolved target (Tailscale or direct IP).
		probeTarget := target

		if networkDone && !sunshineStepEmitted && probeTarget != "" {
			out.Step("sunshine-probe", fmt.Sprintf("Waiting for Sunshine (%s:47989)...", probeTarget))
			sunshineStepEmitted = true
			lastProgress = cfg.Now()
		}

		if probeTarget != "" && probeFn(ctx, probeTarget, "47989", cfg.ProbeTimeout) {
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
		if ctx.Err() != nil {
			return readinessResult{LastCompletedStage: lastCompleted}, ctx.Err()
		}

		now := cfg.Now()
		if !now.Before(deadline) {
			return readinessResult{LastCompletedStage: lastCompleted}, formatBootTimeoutError(
				cfg.Timeout, vmLabel, target, fallbackIP, tsHost, tsKey, viaTailscale, lastCompleted,
			)
		}

		if !lastProgress.IsZero() && now.Sub(lastProgress) >= cfg.ProgressInterval {
			lastProgress = now
			elapsedSec := int(now.Sub(startTime).Seconds())
			if networkDone && probeTarget != "" {
				out.Step("sunshine-probe", fmt.Sprintf("Waiting for Sunshine on %s:47989 (%ds elapsed)...", probeTarget, elapsedSec))
			} else if tsHost != "" {
				out.Step("network-wait", fmt.Sprintf("Waiting for Tailscale peer %q (%ds elapsed)...", tsHost, elapsedSec))
			}
		} else if lastProgress.IsZero() {
			lastProgress = now
		}

		sleepDur := cfg.PollInterval
		if remaining := deadline.Sub(now); remaining < sleepDur {
			sleepDur = remaining
		}
		if err := sleepWithContext(ctx, sleepDur); err != nil {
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
		if tsHost == "" || tsKey == "" {
			host := target
			if host == "" {
				host = fallbackIP
			}
			if host == "" {
				host = vmLabel
			}
			if tsHost == "" {
				return fmt.Errorf(
					"Timed out after %ds waiting for Sunshine on %s:47989 (last completed stage: %s). Check bootstrap logs or stop %s to avoid idle GPU charges.",
					secs, host, lastCompleted, vmLabel,
				)
			}
			return fmt.Errorf(
				"Timed out after %ds waiting for Sunshine on %s:47989 (last completed stage: %s). TAILSCALE_AUTH_KEY is not set — add a Tailscale Auth Key in Config, check bootstrap logs, or stop %s to avoid idle GPU charges.",
				secs, host, lastCompleted, vmLabel,
			)
		}
		return fmt.Errorf(
			"Timed out after %ds: Tailscale peer %q is not online yet (last completed stage: %s). First-boot NVIDIA + Tailscale + Sunshine setup takes ~4-6 min — click 'Check Bootstrap' to monitor progress or 'Stop VM' to halt GPU billing (%s was left running).",
			secs, tsHost, lastCompleted, vmLabel,
		)
	}
	return fmt.Errorf(
		"Timed out after %ds: Tailscale connected (%s), but Sunshine is not listening on port 47989 yet (last completed stage: %s). First-boot setup may still be finishing — click 'Check Bootstrap' to monitor progress or 'Stop VM' to halt GPU billing (%s was left running).",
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

func populateStreamingReadiness(ctx context.Context, env *config.Env, target streamingTarget, deps cliDeps) (tailscaleIP string, sunshineReady bool) {
	deps = deps.withDefaults()
	tsHost, _ := resolveStreamingTailscaleConfig(env, target)
	if tsHost != "" {
		tsCtx, cancel := context.WithTimeout(ctx, defaultStatusTailscaleBudget)
		tailscaleIP = strings.TrimSpace(deps.ResolveTailscaleIP(tsCtx, tsHost))
		cancel()
	}
	probeHost := tailscaleIP
	if probeHost == "" {
		probeHost = strings.TrimSpace(target.ExternalIP)
	}
	if probeHost != "" {
		sunshineReady = deps.ProbeTCP(ctx, probeHost, "47989", defaultStatusTCPProbeBudget)
	}
	return tailscaleIP, sunshineReady
}
