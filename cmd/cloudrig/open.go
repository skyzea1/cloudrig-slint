package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"time"

	"github.com/skyzea1/cloudrig-slint/internal/config"
	"github.com/skyzea1/cloudrig-slint/internal/ledger"
	"github.com/skyzea1/cloudrig-slint/internal/output"
	"github.com/skyzea1/cloudrig-slint/internal/stream"
)

const (
	defaultReadinessTimeout   = defaultBootWaitTimeout
	defaultPollInterval       = defaultBootPollInterval
	defaultProbeTimeout       = defaultTCPProbeTimeout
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

type startOrOpenVMConfig struct {
	Open bool

	VMLabel           string
	NotExistsMsg      string
	StartingMsg       string
	StartedMsg        string
	AlreadyRunningMsg string

	Provider       string
	OverrideBudget bool
	OnStartLedger  func(st vmStatusSnapshot)
	OnStopLedger   func(st vmStatusSnapshot, reason string)

	FetchStatus func(ctx context.Context) (vmStatusSnapshot, error)
	StartVM     func(ctx context.Context) error
	StopVM      func(ctx context.Context) error
	BuildTarget func(st vmStatusSnapshot, externalIP string) streamingTarget
	Deps        cliDeps

	// Optional overrides for unit tests.
	PollInterval     time.Duration
	IPRefreshTimeout time.Duration
	StopTimeout      time.Duration
	OpenSession      func(
		ctx context.Context,
		env *config.Env,
		out *output.Out,
		vmLabel, fallbackIP string,
		startedVM bool,
		refreshIP func(context.Context) (string, error),
		stopFn func(context.Context) error,
	) int
}

func runStartOrOpenVM(ctx context.Context, env *config.Env, out *output.Out, cfg startOrOpenVMConfig) int {
	st, err := cfg.FetchStatus(ctx)
	if err != nil {
		out.Fail(err)
		return 1
	}
	if !st.Exists {
		out.Die(cfg.NotExistsMsg)
		return 1
	}

	vmLabel := cmp.Or(st.VMLabel, cfg.VMLabel)
	autoStop := env != nil && env.Get("GAME_AUTO_STOP_ON_EXIT") == "1"
	pollInterval := cmp.Or(cfg.PollInterval, defaultBootPollInterval)
	ipRefreshTimeout := cmp.Or(cfg.IPRefreshTimeout, defaultIPRefreshTimeout)
	stopTimeout := cmp.Or(cfg.StopTimeout, defaultStopTimeout)

	startingMsg := cfg.StartingMsg
	startedMsg := cfg.StartedMsg
	alreadyRunningMsg := cfg.AlreadyRunningMsg
	if st.Zone != "" {
		startingMsg = cmp.Or(startingMsg, fmt.Sprintf("Starting %s in %s...", vmLabel, st.Zone))
		startedMsg = cmp.Or(startedMsg, fmt.Sprintf("%s is running in %s", vmLabel, st.Zone))
		alreadyRunningMsg = cmp.Or(alreadyRunningMsg, fmt.Sprintf("%s is already running in %s", vmLabel, st.Zone))
	} else {
		startingMsg = cmp.Or(startingMsg, fmt.Sprintf("Starting %s and waiting for running state...", vmLabel))
		startedMsg = cmp.Or(startedMsg, fmt.Sprintf("%s is running", vmLabel))
		alreadyRunningMsg = cmp.Or(alreadyRunningMsg, fmt.Sprintf("%s is already running", vmLabel))
	}

	startedVM := false
	if st.Status != "RUNNING" {
		if cfg.Provider != "" && env != nil {
			if err := checkMonthlyBudgetBeforeLaunch(env, out, cfg.Provider, cfg.OverrideBudget, time.Now().UTC()); err != nil {
				out.Die(err.Error())
				return 1
			}
		}
		out.Step("vm-start", startingMsg)
		if err := cfg.StartVM(ctx); err != nil {
			if cfg.Open && ctx.Err() != nil && autoStop && cfg.StopVM != nil {
				_ = stopVMDetached(ctx, out, vmLabel, stopTimeout,
					fmt.Sprintf("Startup cancelled — auto-stopping %s to halt GPU billing...", vmLabel),
					cfg.StopVM)
				return 130
			}
			out.Fail(err)
			return 1
		}
		startedVM = true
		if cfg.OnStartLedger != nil {
			cfg.OnStartLedger(st)
		}
		out.OK("vm-start", startedMsg)
	} else {
		out.OK("vm-start", alreadyRunningMsg)
	}

	freshIP, err := refreshPostStartIP(ctx, out, cfg.FetchStatus, pollInterval, ipRefreshTimeout)
	if err != nil {
		if ctx.Err() != nil {
			if cfg.Open && startedVM && autoStop && cfg.StopVM != nil {
				_ = stopVMDetached(ctx, out, vmLabel, stopTimeout,
					fmt.Sprintf("Startup cancelled — auto-stopping %s to halt GPU billing...", vmLabel),
					cfg.StopVM)
			}
			return 130
		}
		out.Fail(err)
		return 1
	}

	if cfg.Open {
		refreshIP := func(rctx context.Context) (string, error) {
			refreshed, err := cfg.FetchStatus(rctx)
			if err != nil {
				return "", err
			}
			return refreshed.ExternalIP, nil
		}
		stopWithLedger := cfg.StopVM
		if cfg.StopVM != nil && cfg.OnStopLedger != nil {
			baseStop := cfg.StopVM
			stopWithLedger = func(stopCtx context.Context) error {
				err := baseStop(stopCtx)
				if err == nil {
					cfg.OnStopLedger(st, "auto-stop")
				}
				return err
			}
		}
		var onBudgetStop func(reason string)
		if cfg.OnStopLedger != nil {
			onBudgetStop = func(reason string) {
				cfg.OnStopLedger(st, reason)
			}
		}
		openFn := cfg.OpenSession
		if openFn == nil {
			openFn = func(
				ctx context.Context,
				env *config.Env,
				out *output.Out,
				vmLabel, fallbackIP string,
				startedVM bool,
				refreshIP func(context.Context) (string, error),
				stopFn func(context.Context) error,
			) int {
				target := streamingTarget{IsDefault: true, ExternalIP: fallbackIP, TailscaleHost: st.TailscaleHostname}
				if cfg.BuildTarget != nil {
					target = cfg.BuildTarget(st, fallbackIP)
					if strings.TrimSpace(target.TailscaleHost) == "" {
						target.TailscaleHost = strings.TrimSpace(st.TailscaleHostname)
					}
				}
				return openWithMoonlight(ctx, env, out, vmLabel, target, startedVM, st.EstHourlyUSD, refreshIP, stopFn, onBudgetStop, cfg.Deps)
			}
		}
		return openFn(ctx, env, out, vmLabel, freshIP, startedVM, refreshIP, stopWithLedger)
	}
	return 0
}

type openSessionConfig struct {
	VMLabel       string
	FallbackIP    string
	StartedVM     bool
	TailscaleHost string
	TailscaleKey  string
	AutoStop      bool

	HourlyUSD        float64
	SessionBudgetUSD float64
	BudgetAlertPct   float64
	OnBudgetStop     func(reason string)

	ResolveTailscaleIP func(ctx context.Context, hostname string) string
	RefreshIP          func(ctx context.Context) (string, error)
	ProbeTCP           func(ctx context.Context, host, port string, timeout time.Duration) bool
	CheckPairing       func(ctx context.Context, host string) (stream.PairingStatus, error)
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

// checkMonthlyBudget evaluates month-to-date spend against MONTHLY_BUDGET_USD
// and BUDGET_ALERT_PCT. It warns at the alert threshold and returns an error
// blocking launch when the monthly cap is reached unless overrideBudget is true.
func checkMonthlyBudget(out *output.Out, provider string, mtdSpend, monthlyCap, alertPct float64, overrideBudget bool) error {
	if monthlyCap <= 0 {
		return nil
	}
	prov := strings.ToUpper(strings.TrimSpace(provider))
	if mtdSpend >= monthlyCap {
		out.Warn(fmt.Sprintf("Monthly budget cap reached for %s: $%.2f spent vs $%.2f cap.", prov, mtdSpend, monthlyCap))
		if overrideBudget {
			out.Warn("Monthly budget override confirmed (--override-budget) — continuing launch.")
			return nil
		}
		return fmt.Errorf("monthly budget cap reached ($%.2f / $%.2f for %s); pass --override-budget to launch anyway", mtdSpend, monthlyCap, prov)
	}
	if alertPct > 0 {
		pct := (mtdSpend / monthlyCap) * 100.0
		if pct >= alertPct {
			out.Warn(fmt.Sprintf("Monthly budget alert for %s: $%.2f / $%.2f (%.0f%% of monthly cap).", prov, mtdSpend, monthlyCap, pct))
		}
	}
	return nil
}

func checkMonthlyBudgetBeforeLaunch(env *config.Env, out *output.Out, provider string, overrideBudget bool, now time.Time) error {
	monthlyCap := env.GetFloat("MONTHLY_BUDGET_USD", 0)
	if monthlyCap <= 0 {
		return nil
	}
	alertPct := env.GetFloat("BUDGET_ALERT_PCT", 80)
	l, err := ledger.Load(ledger.DefaultPath())
	if err != nil {
		return nil
	}
	summary := l.MonthToDateSummary(provider, now)
	return checkMonthlyBudget(out, provider, summary.TotalUSD, monthlyCap, alertPct, overrideBudget)
}

func openWithMoonlight(
	ctx context.Context,
	env *config.Env,
	out *output.Out,
	vmLabel string,
	target streamingTarget,
	startedVM bool,
	hourlyUSD float64,
	refreshIP func(context.Context) (string, error),
	stopFn func(context.Context) error,
	onBudgetStop func(reason string),
	deps cliDeps,
) int {
	deps = deps.withDefaults()
	bootCfg := defaultBootWaitConfig(env, deps)
	tsHost, tsKey := resolveStreamingTailscaleConfig(env, target)
	return runOpenSession(ctx, out, openSessionConfig{
		VMLabel:            vmLabel,
		FallbackIP:         target.ExternalIP,
		StartedVM:          startedVM,
		TailscaleHost:      tsHost,
		TailscaleKey:       tsKey,
		AutoStop:           env.Get("GAME_AUTO_STOP_ON_EXIT") == "1",
		HourlyUSD:          hourlyUSD,
		SessionBudgetUSD:   env.GetFloat("SESSION_BUDGET_USD", 0),
		BudgetAlertPct:     env.GetFloat("BUDGET_ALERT_PCT", 80),
		OnBudgetStop:       onBudgetStop,
		ResolveTailscaleIP: bootCfg.ResolveTailscale,
		ProbeTCP:           bootCfg.ProbeTCPCtx,
		ReadinessTimeout:   bootCfg.Timeout,
		PollInterval:       bootCfg.PollInterval,
		ProbeTimeout:       bootCfg.ProbeTimeout,
		Now:                bootCfg.Now,
		RefreshIP:          refreshIP,
		CheckPairing: func(checkCtx context.Context, target string) (stream.PairingStatus, error) {
			return deps.CheckSunshinePairing(checkCtx, target, env.Get("SUNSHINE_USER"), env.Get("SUNSHINE_PASS"))
		},
		LaunchMoonlight: func(launchCtx context.Context, targetHost string, waitForExit bool) error {
			return launchMoonlightForEnv(launchCtx, env, out, targetHost, waitForExit, deps)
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

	res, err := waitForStreamingReady(ctx, bootWaitConfig{
		Timeout:          cfg.ReadinessTimeout,
		PollInterval:     cfg.PollInterval,
		ProbeTimeout:     cfg.ProbeTimeout,
		ProgressInterval: cfg.ProgressInterval,
		TailscaleHost:    cfg.TailscaleHost,
		TailscaleAuthKey: cfg.TailscaleKey,
		ResolveTailscale: cfg.ResolveTailscaleIP,
		RefreshIP:        cfg.RefreshIP,
		ProbeTCPCtx:      cfg.ProbeTCP,
		Now:              cfg.Now,
	}, out, cfg.VMLabel, cfg.FallbackIP)
	if err != nil {
		if ctx.Err() != nil {
			return cancelDuringBoot()
		}
		out.Die(err.Error())
		return 1
	}

	if ctx.Err() != nil {
		return cancelDuringBoot()
	}

	target := res.TargetHost
	if cfg.CheckPairing != nil {
		out.Step("pairing-check", fmt.Sprintf("Checking Sunshine pairing status on %s...", target))
		pairStatus, pairErr := cfg.CheckPairing(ctx, target)
		if ctx.Err() != nil {
			return cancelDuringBoot()
		}
		if pairErr == nil && pairStatus.Status == "unpaired" {
			out.Stage(
				"pairing-required",
				"warn",
				fmt.Sprintf("Moonlight pairing required for %s (%s) — VM left running. Copy the Tailscale IP, click Open Moonlight, and submit the 4-digit PIN.", cfg.VMLabel, target),
			)
			return 0
		}
		if pairErr == nil && pairStatus.Status == "paired" {
			out.OK("pairing-check", fmt.Sprintf("Sunshine paired (%d client(s))", pairStatus.ClientCount))
		} else if pairErr != nil {
			out.Warn(fmt.Sprintf("Could not verify Sunshine pairing status (%v) — launching Moonlight anyway.", pairErr))
		} else {
			out.Warn("Sunshine pairing status is unknown — launching Moonlight anyway.")
		}
	}

	hasSessionCap := cfg.SessionBudgetUSD > 0 && cfg.HourlyUSD > 0
	waitForExit := cfg.AutoStop || hasSessionCap
	if cfg.AutoStop {
		out.Step("moonlight", fmt.Sprintf("Launching Moonlight -> %s (VM will auto-stop when Moonlight closes)", target))
	} else if hasSessionCap {
		out.Step("moonlight", fmt.Sprintf("Launching Moonlight -> %s (session budget cap: $%.2f)", target, cfg.SessionBudgetUSD))
	} else {
		out.Step("moonlight", fmt.Sprintf("Launching Moonlight -> %s", target))
	}
	if out.JSON {
		if cfg.AutoStop {
			out.Step("session-live", fmt.Sprintf("Moonlight streaming to %s — VM will auto-stop when Moonlight closes", target))
		} else {
			out.Step("session-live", fmt.Sprintf("Moonlight streaming to %s", target))
		}
	}

	sessionCtx, cancelSession := context.WithCancel(ctx)
	defer cancelSession()

	budgetStopCh := make(chan string, 1)
	if hasSessionCap {
		capDuration := time.Duration((cfg.SessionBudgetUSD / cfg.HourlyUSD) * float64(time.Hour))
		if capDuration < time.Millisecond {
			capDuration = time.Millisecond
		}
		go func() {
			var alertTimer *time.Timer
			if cfg.BudgetAlertPct > 0 && cfg.BudgetAlertPct < 100 {
				alertDur := time.Duration(float64(capDuration) * (cfg.BudgetAlertPct / 100.0))
				if alertDur > 0 && alertDur < capDuration {
					alertTimer = time.NewTimer(alertDur)
					defer alertTimer.Stop()
					select {
					case <-sessionCtx.Done():
						return
					case <-alertTimer.C:
						out.Warn(fmt.Sprintf("Session budget alert: reached %.0f%% of $%.2f session cap for %s.", cfg.BudgetAlertPct, cfg.SessionBudgetUSD, cfg.VMLabel))
					}
					capDuration -= alertDur
				}
			}
			capTimer := time.NewTimer(capDuration)
			defer capTimer.Stop()
			select {
			case <-sessionCtx.Done():
				return
			case <-capTimer.C:
				reason := fmt.Sprintf("Session budget cap reached ($%.2f) — auto-stopping %s to halt GPU billing...", cfg.SessionBudgetUSD, cfg.VMLabel)
				select {
				case budgetStopCh <- reason:
				default:
				}
				cancelSession()
			}
		}()
	}

	startedAt := cfg.Now()
	err = cfg.LaunchMoonlight(sessionCtx, target, waitForExit)
	cancelSession()

	var budgetReason string
	select {
	case budgetReason = <-budgetStopCh:
	default:
	}

	if budgetReason != "" {
		out.Warn(budgetReason)
		if cfg.StopVM != nil {
			if stopErr := stopVMDetached(ctx, out, cfg.VMLabel, cfg.StopTimeout, budgetReason, cfg.StopVM); stopErr != nil {
				return 1
			}
		}
		if cfg.OnBudgetStop != nil {
			cfg.OnBudgetStop(budgetReason)
		}
		return 0
	}

	var exitErr *stream.MoonlightExitError
	isPostLaunchErr := errors.As(err, &exitErr)
	if err != nil && !isPostLaunchErr {
		// Pre-launch error (e.g. Moonlight binary not found or process failed to start).
		out.Fail(err)
		if cfg.StartedVM && cfg.AutoStop && cfg.StopVM != nil {
			_ = stopVMDetached(
				ctx,
				out,
				cfg.VMLabel,
				cfg.StopTimeout,
				fmt.Sprintf("Moonlight failed to launch — auto-stopping %s to halt GPU billing...", cfg.VMLabel),
				cfg.StopVM,
			)
		}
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
		out.Stage(
			"pairing-required",
			"warn",
			fmt.Sprintf("Moonlight exited in under 5s on %s (%s) — if this is a new VM, open Moonlight and pair using the 4-digit PIN. VM left running.", cfg.VMLabel, target),
		)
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
