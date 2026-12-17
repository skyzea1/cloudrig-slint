package main

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"time"

	"github.com/skyzea1/cloudrig-slint/internal/config"
	"github.com/skyzea1/cloudrig-slint/internal/output"
	"github.com/skyzea1/cloudrig-slint/internal/stream"
)

const (
	ownSunshinePort      = "47989"
	ownStatusProbeBudget = 1500 * time.Millisecond
	ownStatusTSBudget    = 1500 * time.Millisecond
	ownWakeTimeout       = 60 * time.Second
	ownWakePollInterval  = 2 * time.Second
	ownWakeProbeTimeout  = 2 * time.Second
	ownWakeProgressEvery = 10 * time.Second
)

var (
	ownTailscaleCGNAT = netip.MustParsePrefix("100.64.0.0/10")
	ownTailscaleIPv6  = netip.MustParsePrefix("fd7a:115c:a1e0::/48")
)

type ownStatusPayload struct {
	Provider      string  `json:"provider"`
	Host          string  `json:"host"`
	ResolvedIP    string  `json:"resolved_ip"`
	Via           string  `json:"via"`
	Transport     string  `json:"transport"`
	Reachable     bool    `json:"reachable"`
	SunshineReady bool    `json:"sunshine_ready"`
	Status        string  `json:"status"`
	MAC           string  `json:"mac"`
	MACConfigured bool    `json:"mac_configured"`
	Port          int     `json:"port"`
	EstHourly     float64 `json:"est_hourly"`
	BillingNote   string  `json:"billing_note"`
}

type ownWakePayload struct {
	Provider      string   `json:"provider"`
	Host          string   `json:"host"`
	ResolvedIP    string   `json:"resolved_ip"`
	Transport     string   `json:"transport"`
	MAC           string   `json:"mac"`
	SentTargets   []string `json:"sent_targets"`
	Waited        bool     `json:"waited"`
	Reachable     bool     `json:"reachable"`
	SunshineReady bool     `json:"sunshine_ready"`
	Status        string   `json:"status"`
}

type ownDeps struct {
	ResolveTailscale func(ctx context.Context, hostname string) string
	LookupIP         func(ctx context.Context, host string) string
	ProbeTCP         func(ctx context.Context, host, port string, timeout time.Duration) bool
	SendWakeOnLAN    func(ctx context.Context, mac, targetIP string) ([]string, error)
	LaunchMoonlight  func(ctx context.Context, env *config.Env, target string, waitForExit bool) error
	PairSunshine     func(ctx context.Context, host, user, pass, pin string) error

	StatusProbeTimeout time.Duration
	StatusTSBudget     time.Duration
	WakeTimeout        time.Duration
	WakePollInterval   time.Duration
	WakeProbeTimeout   time.Duration
	WakeProgressEvery  time.Duration
	Now                func() time.Time
}

func defaultOwnDeps() ownDeps {
	return ownDeps{
		ResolveTailscale: stream.ResolveTailscaleIP,
		LookupIP:         lookupOwnHostIP,
		ProbeTCP:         probeTCPContext,
		SendWakeOnLAN:    stream.SendWakeOnLAN,
		LaunchMoonlight: func(ctx context.Context, env *config.Env, target string, waitForExit bool) error {
			return launchMoonlightForEnv(ctx, env, nil, target, waitForExit, cliDeps{})
		},
		PairSunshine:       stream.PairSunshine,
		StatusProbeTimeout: ownStatusProbeBudget,
		StatusTSBudget:     ownStatusTSBudget,
		WakeTimeout:        ownWakeTimeout,
		WakePollInterval:   ownWakePollInterval,
		WakeProbeTimeout:   ownWakeProbeTimeout,
		WakeProgressEvery:  ownWakeProgressEvery,
		Now:                time.Now,
	}
}

func (d ownDeps) withDefaults() ownDeps {
	def := defaultOwnDeps()
	if d.ResolveTailscale == nil {
		d.ResolveTailscale = def.ResolveTailscale
	}
	if d.LookupIP == nil {
		d.LookupIP = def.LookupIP
	}
	if d.ProbeTCP == nil {
		d.ProbeTCP = def.ProbeTCP
	}
	if d.SendWakeOnLAN == nil {
		d.SendWakeOnLAN = def.SendWakeOnLAN
	}
	if d.LaunchMoonlight == nil {
		d.LaunchMoonlight = def.LaunchMoonlight
	}
	if d.PairSunshine == nil {
		d.PairSunshine = def.PairSunshine
	}
	if d.StatusProbeTimeout <= 0 {
		d.StatusProbeTimeout = def.StatusProbeTimeout
	}
	if d.StatusTSBudget <= 0 {
		d.StatusTSBudget = def.StatusTSBudget
	}
	if d.WakeTimeout <= 0 {
		d.WakeTimeout = def.WakeTimeout
	}
	if d.WakePollInterval <= 0 {
		d.WakePollInterval = def.WakePollInterval
	}
	if d.WakeProbeTimeout <= 0 {
		d.WakeProbeTimeout = def.WakeProbeTimeout
	}
	if d.WakeProgressEvery <= 0 {
		d.WakeProgressEvery = def.WakeProgressEvery
	}
	if d.Now == nil {
		d.Now = def.Now
	}
	return d
}

func lookupOwnHostIP(ctx context.Context, host string) string {
	lookupCtx, cancel := context.WithTimeout(ctx, 750*time.Millisecond)
	defer cancel()
	addrs, err := net.DefaultResolver.LookupIPAddr(lookupCtx, host)
	if err != nil || len(addrs) == 0 {
		return ""
	}
	for _, a := range addrs {
		if ip4 := a.IP.To4(); ip4 != nil {
			return ip4.String()
		}
	}
	return addrs[0].IP.String()
}

func isTailscaleAddressOrName(host string) bool {
	trimmed := strings.TrimSpace(host)
	trimmed = strings.TrimPrefix(trimmed, "[")
	trimmed = strings.TrimSuffix(trimmed, "]")
	if addr, err := netip.ParseAddr(trimmed); err == nil {
		return ownTailscaleCGNAT.Contains(addr) || ownTailscaleIPv6.Contains(addr)
	}
	return strings.HasSuffix(strings.ToLower(trimmed), ".ts.net")
}

func stripHostBrackets(host string) string {
	trimmed := strings.TrimSpace(host)
	if strings.HasPrefix(trimmed, "[") && strings.HasSuffix(trimmed, "]") {
		return trimmed[1 : len(trimmed)-1]
	}
	return trimmed
}

type resolvedOwnTarget struct {
	Target     string // normalized IP or host suitable for net.JoinHostPort and Moonlight
	Via        string // "tailscale" | "direct"
	Transport  string // "Tailscale" | "LAN"
	ResolvedIP string
}

func resolveOwnTarget(ctx context.Context, rawHost string, deps ownDeps) resolvedOwnTarget {
	cleanRaw := stripHostBrackets(rawHost)
	tsCtx, cancel := context.WithTimeout(ctx, deps.StatusTSBudget)
	resolvedTS := strings.TrimSpace(deps.ResolveTailscale(tsCtx, cleanRaw))
	cancel()

	if resolvedTS != "" {
		cleanTS := stripHostBrackets(resolvedTS)
		return resolvedOwnTarget{
			Target:     cleanTS,
			Via:        "tailscale",
			Transport:  "Tailscale",
			ResolvedIP: cleanTS,
		}
	}

	transport := "LAN"
	via := "direct"
	if isTailscaleAddressOrName(cleanRaw) {
		transport = "Tailscale"
		via = "tailscale"
	}

	resolvedIP := cleanRaw
	if _, err := netip.ParseAddr(cleanRaw); err != nil {
		if lookedUp := strings.TrimSpace(deps.LookupIP(ctx, cleanRaw)); lookedUp != "" {
			resolvedIP = lookedUp
			if isTailscaleAddressOrName(lookedUp) {
				transport = "Tailscale"
				via = "tailscale"
			}
		}
	}

	return resolvedOwnTarget{
		Target:     cleanRaw,
		Via:        via,
		Transport:  transport,
		ResolvedIP: resolvedIP,
	}
}

func waitForOwnSunshine(
	ctx context.Context,
	rawHost string,
	initial resolvedOwnTarget,
	timeout time.Duration,
	deps ownDeps,
	out *output.Out,
) (resolvedOwnTarget, bool, error) {
	if timeout <= 0 {
		timeout = deps.WakeTimeout
	}
	current := initial
	start := deps.Now()
	deadline := start.Add(timeout)
	lastProgress := start

	out.Step("own-sunshine-probe", fmt.Sprintf("Waiting for Own PC Sunshine on %s:%s (%s)...", current.Target, ownSunshinePort, current.Transport))

	for {
		if err := ctx.Err(); err != nil {
			return current, false, err
		}

		// Re-resolve in case Tailscale peer IP appears as the PC wakes up.
		if current.Via != "tailscale" || current.ResolvedIP == "" {
			updated := resolveOwnTarget(ctx, rawHost, deps)
			if updated.Target != "" {
				current = updated
			}
		}

		probeHost := current.ResolvedIP
		if probeHost == "" {
			probeHost = current.Target
		}
		if deps.ProbeTCP(ctx, probeHost, ownSunshinePort, deps.WakeProbeTimeout) {
			out.OK("own-sunshine-probe", fmt.Sprintf("Sunshine is online on %s:%s (%s)", probeHost, ownSunshinePort, current.Transport))
			return current, true, nil
		}

		now := deps.Now()
		if !now.Before(deadline) {
			return current, false, nil
		}
		if now.Sub(lastProgress) >= deps.WakeProgressEvery {
			elapsed := int(now.Sub(start).Seconds())
			out.Step("own-sunshine-probe", fmt.Sprintf("Still waiting for Sunshine on %s:%s (%ds/%ds)...", probeHost, ownSunshinePort, elapsed, int(timeout.Seconds())))
			lastProgress = now
		}

		if err := sleepWithContext(ctx, deps.WakePollInterval); err != nil {
			return current, false, err
		}
	}
}

func handleOwnWithDeps(ctx context.Context, env *config.Env, args []string, out *output.Out, rawDeps ownDeps) int {
	deps := rawDeps.withDefaults()
	sub := "status"
	if len(args) > 0 {
		sub = args[0]
	}

	rawHost := strings.TrimSpace(env.Get("OWN_HOST"))
	if rawHost == "" {
		out.Die("OWN_HOST is not set (configure your home PC's Tailscale name or LAN IP in Config -> Own PC or .env)")
		return 1
	}
	if err := stream.ValidateHost(rawHost); err != nil {
		out.Die(fmt.Sprintf("invalid OWN_HOST: %v", err))
		return 1
	}

	mac := strings.TrimSpace(env.Get("OWN_MAC"))
	if mac != "" {
		if msg := config.ValidateMAC(mac); msg != "" {
			out.Die(fmt.Sprintf("invalid OWN_MAC: %s", msg))
			return 1
		}
	}

	resolved := resolveOwnTarget(ctx, rawHost, deps)
	probeHost := resolved.ResolvedIP
	if probeHost == "" {
		probeHost = resolved.Target
	}

	switch sub {
	case "status":
		reachable := deps.ProbeTCP(ctx, probeHost, ownSunshinePort, deps.StatusProbeTimeout)
		statusStr := "OFFLINE"
		if reachable {
			statusStr = "ONLINE"
		}
		payload := ownStatusPayload{
			Provider:      "own",
			Host:          rawHost,
			ResolvedIP:    resolved.ResolvedIP,
			Via:           resolved.Via,
			Transport:     resolved.Transport,
			Reachable:     reachable,
			SunshineReady: reachable,
			Status:        statusStr,
			MAC:           mac,
			MACConfigured: mac != "",
			Port:          47989,
			EstHourly:     0.0,
			BillingNote:   "Zero cloud cost (home PC / LAN / Tailscale)",
		}
		if out.JSON {
			return printJSONOrFail(out, payload)
		}
		fmt.Fprintf(stdoutWriter(out), "Own PC %s -> %s (%s) | %s (port 47989) | $0.00/hr\n", rawHost, resolved.ResolvedIP, resolved.Transport, statusStr)
		return 0

	case "wake":
		noWait := false
		timeout := deps.WakeTimeout
		for i := 1; i < len(args); i++ {
			a := args[i]
			switch {
			case a == "--no-wait":
				noWait = true
			case a == "--timeout":
				if i+1 >= len(args) {
					out.Die("usage: cloudrig own wake [--no-wait] [--timeout <seconds>]")
					return 1
				}
				i++
				secs, err := strconv.Atoi(strings.TrimSpace(args[i]))
				if err != nil || secs < 1 {
					out.Die("invalid --timeout value: must be a positive integer number of seconds")
					return 1
				}
				timeout = time.Duration(secs) * time.Second
			case strings.HasPrefix(a, "--timeout="):
				val := strings.TrimPrefix(a, "--timeout=")
				secs, err := strconv.Atoi(strings.TrimSpace(val))
				if err != nil || secs < 1 {
					out.Die("invalid --timeout value: must be a positive integer number of seconds")
					return 1
				}
				timeout = time.Duration(secs) * time.Second
			default:
				out.Die(fmt.Sprintf("unknown flag %q (usage: cloudrig own wake [--no-wait] [--timeout <seconds>])", a))
				return 1
			}
		}

		if mac == "" {
			out.Die("OWN_MAC is not set (configure your home PC's Ethernet MAC address in Config -> Own PC; Wake-on-LAN requires the same local network)")
			return 1
		}

		out.Step("own-wol", fmt.Sprintf("Sending Wake-on-LAN magic packet to %s...", mac))
		sentTargets, err := deps.SendWakeOnLAN(ctx, mac, resolved.ResolvedIP)
		if err != nil {
			out.Fail(err)
			return 1
		}
		out.OK("own-wol", fmt.Sprintf("Wake-on-LAN packet sent to %s via %s", mac, strings.Join(sentTargets, ", ")))

		if noWait {
			payload := ownWakePayload{
				Provider:      "own",
				Host:          rawHost,
				ResolvedIP:    resolved.ResolvedIP,
				Transport:     resolved.Transport,
				MAC:           mac,
				SentTargets:   sentTargets,
				Waited:        false,
				Reachable:     false,
				SunshineReady: false,
				Status:        "WAKING",
			}
			if out.JSON {
				return printJSONOrFail(out, payload)
			}
			fmt.Fprintf(stdoutWriter(out), "Wake-on-LAN sent to %s (%s)\n", mac, strings.Join(sentTargets, ", "))
			return 0
		}

		updated, reachable, err := waitForOwnSunshine(ctx, rawHost, resolved, timeout, deps, out)
		if err != nil {
			if ctx.Err() != nil {
				return 130
			}
			out.Fail(err)
			return 1
		}
		if !reachable {
			out.Die(fmt.Sprintf("Own PC (%s) did not respond on Sunshine port %s within %ds after Wake-on-LAN. Ensure Wake-on-LAN is enabled in BIOS/NIC, both devices are on the same local network, and Sunshine starts automatically.", updated.ResolvedIP, ownSunshinePort, int(timeout.Seconds())))
			return 1
		}

		payload := ownWakePayload{
			Provider:      "own",
			Host:          rawHost,
			ResolvedIP:    updated.ResolvedIP,
			Transport:     updated.Transport,
			MAC:           mac,
			SentTargets:   sentTargets,
			Waited:        true,
			Reachable:     true,
			SunshineReady: true,
			Status:        "ONLINE",
		}
		if out.JSON {
			return printJSONOrFail(out, payload)
		}
		fmt.Fprintf(stdoutWriter(out), "Own PC %s (%s) is ONLINE on port 47989\n", rawHost, updated.ResolvedIP)
		return 0

	case "open", "start":
		out.Step("own-sunshine-probe", fmt.Sprintf("Checking Sunshine readiness on %s:%s (%s)...", probeHost, ownSunshinePort, resolved.Transport))
		ready := deps.ProbeTCP(ctx, probeHost, ownSunshinePort, deps.StatusProbeTimeout)
		if ready {
			out.OK("own-sunshine-probe", fmt.Sprintf("Sunshine ready on %s:%s (%s)", probeHost, ownSunshinePort, resolved.Transport))
		} else if mac != "" {
			out.Step("own-wol", fmt.Sprintf("Own PC offline — sending Wake-on-LAN magic packet to %s...", mac))
			sentTargets, err := deps.SendWakeOnLAN(ctx, mac, resolved.ResolvedIP)
			if err != nil {
				out.Fail(err)
				return 1
			}
			out.OK("own-wol", fmt.Sprintf("Wake-on-LAN packet sent to %s via %s", mac, strings.Join(sentTargets, ", ")))

			updated, wokeReady, err := waitForOwnSunshine(ctx, rawHost, resolved, deps.WakeTimeout, deps, out)
			if err != nil {
				if ctx.Err() != nil {
					return 130
				}
				out.Fail(err)
				return 1
			}
			if !wokeReady {
				out.Die(fmt.Sprintf("Own PC (%s) remained offline on Sunshine port %s after Wake-on-LAN. Check that your PC powered on, Sunshine is running, and LAN/Tailscale is connected.", updated.ResolvedIP, ownSunshinePort))
				return 1
			}
			resolved = updated
		} else {
			out.Die(fmt.Sprintf("Own PC (%s) is offline or unreachable on Sunshine port %s (%s). Start Sunshine on your PC, verify Tailscale/LAN connectivity, or configure a Wake-on-LAN MAC in Config.", probeHost, ownSunshinePort, resolved.Transport))
			return 1
		}

		launchTarget := resolved.Target
		if resolved.Via == "tailscale" && resolved.ResolvedIP != "" {
			launchTarget = resolved.ResolvedIP
		}
		out.Step("own-moonlight", fmt.Sprintf("Launching Moonlight -> %s (%s, zero cloud cost)", launchTarget, resolved.Transport))
		if err := deps.LaunchMoonlight(ctx, env, launchTarget, false); err != nil {
			out.Fail(err)
			return 1
		}
		out.OK("own-moonlight", "Moonlight launched for Own PC")
		return 0

	case "pair":
		if len(args) < 2 || strings.TrimSpace(args[1]) == "" {
			out.Die("usage: cloudrig own pair <4-digit-PIN>")
			return 1
		}
		pairTarget := resolved.Target
		if resolved.Via == "tailscale" && resolved.ResolvedIP != "" {
			pairTarget = resolved.ResolvedIP
		}
		out.Step("own-pair", fmt.Sprintf("Submitting Moonlight PIN to Own PC Sunshine on %s (%s)...", pairTarget, resolved.Transport))
		if err := deps.PairSunshine(ctx, pairTarget, env.Get("SUNSHINE_USER"), env.Get("SUNSHINE_PASS"), args[1]); err != nil {
			out.Fail(err)
			return 1
		}
		out.OK("own-pair", fmt.Sprintf("Moonlight paired with Own PC (%s)!", pairTarget))
		return 0

	default:
		out.Die("usage: cloudrig own [status|wake|open|pair <4-digit-PIN>]")
		return 1
	}
}
