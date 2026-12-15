package main

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/skyzea1/cloudrig-slint/internal/config"
	"github.com/skyzea1/cloudrig-slint/internal/output"
	"github.com/skyzea1/cloudrig-slint/internal/stream"
)

const (
	defaultOwnWakeTimeout      = 60 * time.Second
	defaultOwnPollInterval     = 2 * time.Second
	defaultOwnProbeTimeout     = 2 * time.Second
	defaultOwnProgressInterval = 10 * time.Second
	sunshineTCPPort            = "47989"
)

type ownCandidate struct {
	Address string
	Via     string // "lan" | "tailscale" | "direct"
}

type ownRunner struct {
	ResolveTailscale func(ctx context.Context, host string) string
	ProbeTCP         func(ctx context.Context, host, port string, timeout time.Duration) bool
	SendWoL          func(mac string) error
	LaunchMoonlight  func(ctx context.Context, env *config.Env, target string, waitForExit bool) error
	Now              func() time.Time
	PollInterval     time.Duration
	ProbeTimeout     time.Duration
	StatusProbeMax   time.Duration
	StatusTSMax      time.Duration
	ProgressInterval time.Duration
}

func defaultOwnRunner() ownRunner {
	return ownRunner{
		ResolveTailscale: stream.ResolveTailscaleIP,
		ProbeTCP:         probeTCPContext,
		SendWoL:          stream.SendWakeOnLAN,
		LaunchMoonlight:  launchMoonlightForEnv,
		Now:              time.Now,
		PollInterval:     defaultOwnPollInterval,
		ProbeTimeout:     defaultOwnProbeTimeout,
		StatusProbeMax:   defaultStatusTCPProbeBudget,
		StatusTSMax:      defaultStatusTailscaleBudget,
		ProgressInterval: defaultOwnProgressInterval,
	}
}

func (r ownRunner) withDefaults() ownRunner {
	d := defaultOwnRunner()
	if r.ResolveTailscale == nil {
		r.ResolveTailscale = d.ResolveTailscale
	}
	if r.ProbeTCP == nil {
		r.ProbeTCP = d.ProbeTCP
	}
	if r.SendWoL == nil {
		r.SendWoL = d.SendWoL
	}
	if r.LaunchMoonlight == nil {
		r.LaunchMoonlight = d.LaunchMoonlight
	}
	if r.Now == nil {
		r.Now = d.Now
	}
	if r.PollInterval <= 0 {
		r.PollInterval = d.PollInterval
	}
	if r.ProbeTimeout <= 0 {
		r.ProbeTimeout = d.ProbeTimeout
	}
	if r.StatusProbeMax <= 0 {
		r.StatusProbeMax = d.StatusProbeMax
	}
	if r.StatusTSMax <= 0 {
		r.StatusTSMax = d.StatusTSMax
	}
	if r.ProgressInterval <= 0 {
		r.ProgressInterval = d.ProgressInterval
	}
	return r
}

// buildOwnCandidates constructs an ordered, deduplicated list of Own PC
// endpoints. When OWN_LAN_IP is configured, it is placed first so local LAN
// streaming is preferred over Tailscale when both are reachable.
func (r ownRunner) buildOwnCandidates(ctx context.Context, rawHost, lanIP string, tsBudget time.Duration) []ownCandidate {
	var candidates []ownCandidate
	seen := make(map[string]struct{}, 3)
	add := func(addr, via string) {
		addr = strings.TrimSpace(addr)
		if addr == "" {
			return
		}
		if _, dup := seen[addr]; dup {
			return
		}
		seen[addr] = struct{}{}
		candidates = append(candidates, ownCandidate{Address: addr, Via: via})
	}

	if lanIP != "" {
		add(lanIP, "lan")
	}

	if rawHost != "" {
		tsCtx := ctx
		var cancel context.CancelFunc
		if tsBudget > 0 {
			tsCtx, cancel = context.WithTimeout(ctx, tsBudget)
		}
		tsIP := strings.TrimSpace(r.ResolveTailscale(tsCtx, rawHost))
		if cancel != nil {
			cancel()
		}
		if tsIP != "" {
			add(tsIP, "tailscale")
		}
		add(rawHost, "direct")
	}

	return candidates
}

func (r ownRunner) probeCandidates(ctx context.Context, candidates []ownCandidate, timeout time.Duration) (ownCandidate, bool) {
	for _, c := range candidates {
		if ctx.Err() != nil {
			return ownCandidate{}, false
		}
		if r.ProbeTCP(ctx, c.Address, sunshineTCPPort, timeout) {
			return c, true
		}
	}
	return ownCandidate{}, false
}

func formatCandidateSummary(candidates []ownCandidate) string {
	parts := make([]string, 0, len(candidates))
	for _, c := range candidates {
		parts = append(parts, fmt.Sprintf("%s (%s)", c.Address, c.Via))
	}
	return strings.Join(parts, ", ")
}

func handleOwn(ctx context.Context, env *config.Env, args []string, out *output.Out) int {
	return defaultOwnRunner().run(ctx, env, args, out)
}

func (r ownRunner) run(ctx context.Context, env *config.Env, args []string, out *output.Out) int {
	r = r.withDefaults()

	sub := "status"
	if len(args) > 0 {
		sub = args[0]
	}

	rawHost := strings.TrimSpace(env.Get("OWN_HOST"))
	lanIP := strings.TrimSpace(env.Get("OWN_LAN_IP"))
	mac := strings.TrimSpace(env.Get("OWN_MAC"))

	if rawHost == "" && lanIP == "" {
		out.Die("OWN_HOST is not set (configure your home PC's Tailscale name or LAN IP in Cloud Config or .env)")
		return 1
	}
	if rawHost != "" {
		if err := stream.ValidateHost(rawHost); err != nil {
			out.Die(fmt.Sprintf("invalid OWN_HOST: %v", err))
			return 1
		}
	}
	if lanIP != "" {
		if err := stream.ValidateHost(lanIP); err != nil {
			out.Die(fmt.Sprintf("invalid OWN_LAN_IP: %v", err))
			return 1
		}
	}
	if mac != "" {
		if _, err := stream.ParseMAC(mac); err != nil {
			out.Die(fmt.Sprintf("invalid OWN_MAC: %v", err))
			return 1
		}
	}

	displayHost := rawHost
	if displayHost == "" {
		displayHost = lanIP
	}

	switch sub {
	case "status":
		candidates := r.buildOwnCandidates(ctx, rawHost, lanIP, r.StatusTSMax)
		matched, reachable := r.probeCandidates(ctx, candidates, r.StatusProbeMax)

		target := displayHost
		via := "direct"
		activeVia := ""
		if len(candidates) > 0 {
			target = candidates[0].Address
			via = candidates[0].Via
		}
		if reachable {
			target = matched.Address
			via = matched.Via
			activeVia = matched.Via
		}
		wolConfigured := mac != ""

		st := map[string]any{
			"provider":       "own",
			"host":           displayHost,
			"lan_ip":         lanIP,
			"resolved_ip":    target,
			"via":            via,
			"active_via":     activeVia,
			"reachable":      reachable,
			"wol_configured": wolConfigured,
			"mac":            mac,
			"est_hourly":     0.0,
			"billing_note":   "Zero cloud cost (home PC / LAN / Tailscale)",
		}
		if out.JSON {
			return printJSONOrFail(out, st)
		}
		activeLabel := activeVia
		if activeLabel == "" {
			activeLabel = "none"
		}
		fmt.Printf(
			"Own PC %s -> %s (%s) | reachable=%t | active_via=%s | wol_configured=%t | $0.00/hr\n",
			displayHost, target, via, reachable, activeLabel, wolConfigured,
		)
		return 0

	case "open", "start":
		return r.openOwn(ctx, env, rawHost, lanIP, mac, out)

	default:
		out.Die("usage: cloudrig own [status|open]")
		return 1
	}
}

func (r ownRunner) openOwn(ctx context.Context, env *config.Env, rawHost, lanIP, mac string, out *output.Out) int {
	candidates := r.buildOwnCandidates(ctx, rawHost, lanIP, 0)
	if len(candidates) == 0 {
		out.Die("OWN_HOST is not set (configure your home PC's Tailscale name or LAN IP in Cloud Config or .env)")
		return 1
	}

	out.Step("own-probe", fmt.Sprintf("Checking Sunshine on TCP %s (%s)...", sunshineTCPPort, formatCandidateSummary(candidates)))
	matched, reachable := r.probeCandidates(ctx, candidates, r.ProbeTimeout)
	if ctx.Err() != nil {
		out.Warn("Cancelled while checking Own PC readiness.")
		return 130
	}

	if reachable {
		out.OK("own-probe", fmt.Sprintf("Sunshine Ready (%s:%s via %s)", matched.Address, sunshineTCPPort, matched.Via))
	} else {
		if mac == "" {
			out.Die(fmt.Sprintf(
				"Own PC is unreachable on Sunshine TCP port %s (tried: %s). Ensure your PC is awake and Sunshine is running, configure OWN_MAC for Wake-on-LAN, or configure OWN_LAN_IP / Tailscale.",
				sunshineTCPPort, formatCandidateSummary(candidates),
			))
			return 1
		}

		out.Step("own-wol", fmt.Sprintf("Sunshine offline — sending Wake-on-LAN magic packet to %s...", mac))
		if err := r.SendWoL(mac); err != nil {
			out.Die(fmt.Sprintf("Failed to send Wake-on-LAN packet to %s: %v", mac, err))
			return 1
		}
		out.OK("own-wol", fmt.Sprintf("Wake-on-LAN packet sent to %s", mac))

		timeoutSec := env.GetInt("OWN_WOL_TIMEOUT_SEC", int(defaultOwnWakeTimeout/time.Second))
		if timeoutSec <= 0 {
			timeoutSec = int(defaultOwnWakeTimeout / time.Second)
		}
		timeout := time.Duration(timeoutSec) * time.Second
		startTime := r.Now()
		deadline := startTime.Add(timeout)
		lastProgress := startTime

		out.Step("own-wait", fmt.Sprintf("Waiting for Sunshine on TCP %s (timeout %ds)...", sunshineTCPPort, timeoutSec))

		for {
			if ctx.Err() != nil {
				out.Warn("Cancelled while waiting for Own PC to wake.")
				return 130
			}

			// Re-resolve candidates on each poll so Tailscale IPs that appear after wake are probed too.
			pollCandidates := r.buildOwnCandidates(ctx, rawHost, lanIP, r.ProbeTimeout)
			if len(pollCandidates) > 0 {
				candidates = pollCandidates
			}

			if hit, ok := r.probeCandidates(ctx, candidates, r.ProbeTimeout); ok {
				matched = hit
				reachable = true
				out.OK("own-wait", fmt.Sprintf("Sunshine Ready (%s:%s via %s)", matched.Address, sunshineTCPPort, matched.Via))
				break
			}
			if ctx.Err() != nil {
				out.Warn("Cancelled while waiting for Own PC to wake.")
				return 130
			}

			now := r.Now()
			if !now.Before(deadline) {
				out.Die(fmt.Sprintf(
					"Timed out after %ds waiting for Own PC Sunshine on TCP port %s after Wake-on-LAN to %s (tried: %s). Verify Wake-on-LAN is enabled in BIOS/NIC settings, your PC is on the same LAN, and Sunshine starts automatically.",
					timeoutSec, sunshineTCPPort, mac, formatCandidateSummary(candidates),
				))
				return 1
			}

			if now.Sub(lastProgress) >= r.ProgressInterval {
				lastProgress = now
				elapsedSec := int(now.Sub(startTime).Seconds())
				out.Step("own-wait", fmt.Sprintf("Still waiting for Own PC Sunshine on TCP %s (%ds/%ds)...", sunshineTCPPort, elapsedSec, timeoutSec))
			}

			sleepDur := r.PollInterval
			if remaining := deadline.Sub(now); remaining < sleepDur {
				sleepDur = remaining
			}
			if err := sleepWithContext(ctx, sleepDur); err != nil {
				out.Warn("Cancelled while waiting for Own PC to wake.")
				return 130
			}
		}
	}

	out.Step("own-moonlight", fmt.Sprintf("Launching Moonlight -> %s (%s, zero cloud cost)", matched.Address, matched.Via))
	if err := r.LaunchMoonlight(ctx, env, matched.Address, false); err != nil {
		out.Fail(err)
		return 1
	}
	out.OK("own-moonlight", "Moonlight launched for Own PC")
	return 0
}
