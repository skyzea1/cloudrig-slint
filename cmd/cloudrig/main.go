// Command cloudrig is the native Windows/cross-platform Go backend CLI for
// CloudRig. It manages GCP Compute Engine Spot and AWS EC2 Spot GPU VMs (plus
// zero-cost Own PC streaming) and emits JSON/NDJSON events for the Rust Slint
// desktop frontend.
package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/skyzea1/cloudrig-slint/internal/aws"
	"github.com/skyzea1/cloudrig-slint/internal/cloudutil"
	"github.com/skyzea1/cloudrig-slint/internal/config"
	"github.com/skyzea1/cloudrig-slint/internal/contract"
	"github.com/skyzea1/cloudrig-slint/internal/gcp"
	"github.com/skyzea1/cloudrig-slint/internal/latency"
	"github.com/skyzea1/cloudrig-slint/internal/ledger"
	"github.com/skyzea1/cloudrig-slint/internal/output"
	"github.com/skyzea1/cloudrig-slint/internal/stream"
)

// version can be overridden at build time with -ldflags "-X main.version=v0.5.0".
var version = "v0.5.0"

var (
	gcpHandler               = handleGCP
	awsHandler               = handleAWS
	newGCPClient             = gcp.NewClient
	awsDeleteInstanceFunc    = aws.DeleteInstance
	awsDeleteInstanceByIDFn  = aws.DeleteInstanceByID
	attachAWSDailyStopByIDFn = aws.AttachDailyStopScheduleByID
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	rc := run(ctx, os.Args[1:])
	stop()
	os.Exit(rc)
}

func run(ctx context.Context, rawArgs []string) (rc int) {
	jsonMode := os.Getenv("CLOUDRIG_JSON") == "1" || os.Getenv("AYIS_JSON") == "1"
	var args []string
	for _, a := range rawArgs {
		switch a {
		case "--json":
			jsonMode = true
		case "--version":
			fmt.Printf("cloudrig %s\nevents %d\n", version, contract.EventsVersion)
			return 0
		case "--contract":
			b, err := contract.JSON()
			if err != nil {
				fmt.Fprintf(os.Stderr, "encode contract: %v\n", err)
				return 1
			}
			fmt.Println(string(b))
			return 0
		default:
			args = append(args, a)
		}
	}

	out := &output.Out{Stdout: os.Stdout, Stderr: os.Stderr, JSON: jsonMode}
	defer func() {
		if ctx.Err() != nil {
			rc = 130
		}
		out.End(rc)
	}()

	if len(args) == 0 || args[0] == "help" || args[0] == "-h" || args[0] == "--help" {
		printHelp()
		return 0
	}

	env := config.Load("")
	cmd, rest := args[0], args[1:]

	if err := validateCommandConfig(env, cmd, rest, out); err != nil {
		out.Fail(err)
		return 1
	}

	deps := defaultCLIDeps()

	switch cmd {
	case "gcp":
		return gcpHandler(ctx, env, rest, out)
	case "aws":
		return awsHandler(ctx, env, rest, out)
	case "preflight":
		return handlePreflight(ctx, env, rest, out)
	case "latency":
		return handleLatency(ctx, env, rest, out)
	case "own":
		return handleOwn(ctx, env, rest, out, deps)
	case "status":
		subArgs := append([]string{"status"}, rest...)
		if env.Get("CLOUD_PROVIDER") == "aws" {
			return awsHandler(ctx, env, subArgs, out)
		}
		return gcpHandler(ctx, env, subArgs, out)
	case "open":
		subArgs := append([]string{"open"}, rest...)
		if env.Get("CLOUD_PROVIDER") == "aws" {
			return awsHandler(ctx, env, subArgs, out)
		}
		return gcpHandler(ctx, env, subArgs, out)
	case "stop":
		subArgs := append([]string{"stop"}, rest...)
		if env.Get("CLOUD_PROVIDER") == "aws" {
			return awsHandler(ctx, env, subArgs, out)
		}
		return gcpHandler(ctx, env, subArgs, out)
	case "destroy":
		subArgs := append([]string{"destroy"}, rest...)
		if env.Get("CLOUD_PROVIDER") == "aws" {
			return awsHandler(ctx, env, subArgs, out)
		}
		return gcpHandler(ctx, env, subArgs, out)
	case "pair":
		return handlePair(ctx, env, rest, out, deps)
	case "moonlight":
		return handleMoonlight(out, deps)
	case "logs", "bootstrap-log":
		return handleLogs(ctx, env, rest, out, deps)
	case "ssh":
		return handleSSH(ctx, env, rest, out, deps)
	case "config":
		return handleConfig(env, rest, out)
	case "deps":
		return handleDeps(ctx, out, deps)
	default:
		out.Die(fmt.Sprintf("unknown command %q (run `cloudrig help`)", cmd))
		return 1
	}
}

var (
	gcpTargetIdentityKeys = []string{
		"GCP_PROJECT",
		"GCP_REGION",
		"GCP_ZONE",
		"GCP_INSTANCE_NAME",
		"GCP_CREDENTIALS_FILE",
	}
	awsTargetIdentityKeys = []string{
		"AWS_REGION",
		"AWS_INSTANCE_NAME",
	}
	sharedGuardKeys = []string{
		"GAME_AUTO_STOP_ON_EXIT",
		"GAME_IDLE_MIN",
		"GAME_MAX_SESSION_HOURS",
	}
	gcpGuardKeys = append([]string{"GCP_DAILY_STOP_CRON", "GCP_TIMEZONE"}, sharedGuardKeys...)
	awsGuardKeys = append([]string{"AWS_DAILY_STOP_CRON", "AWS_TIMEZONE"}, sharedGuardKeys...)
)

func commandValidationScope(env *config.Env, cmd string, rest []string) (keys []string, strictCronKey, strictTZKey string, warnUnrelated bool) {
	switch cmd {
	case "config", "deps", "latency", "moonlight":
		return nil, "", "", false
	case "gcp":
		sub := "status"
		if len(rest) > 0 {
			sub = rest[0]
		}
		switch sub {
		case "stop", "destroy", "delete", "status", "discover", "machines", "regions", "quota", "test":
			return slices.Clone(gcpTargetIdentityKeys), "", "", false
		case "init", "create", "start", "open":
			keys := append(config.KeysForGroups("GCP", "General", "Streaming"), gcpGuardKeys...)
			return keys, "", "", true
		case "watchdog":
			keys := append(config.KeysForGroups("GCP", "General"), gcpGuardKeys...)
			return keys, "GCP_DAILY_STOP_CRON", "GCP_TIMEZONE", true
		case "disk", "snapshot", "image":
			keys := append(config.KeysForGroups("GCP", "General"), gcpGuardKeys...)
			return keys, "", "", true
		default:
			return slices.Clone(gcpTargetIdentityKeys), "", "", false
		}
	case "aws":
		sub := "status"
		if len(rest) > 0 {
			sub = rest[0]
		}
		switch sub {
		case "stop", "destroy", "delete", "status", "discover", "quota", "spend":
			return slices.Clone(awsTargetIdentityKeys), "", "", false
		case "init", "create", "start", "open":
			keys := append(config.KeysForGroups("AWS", "General", "Streaming"), awsGuardKeys...)
			return keys, "", "", true
		case "watchdog":
			keys := append(config.KeysForGroups("AWS", "General"), awsGuardKeys...)
			return keys, "AWS_DAILY_STOP_CRON", "AWS_TIMEZONE", true
		default:
			return slices.Clone(awsTargetIdentityKeys), "", "", false
		}
	case "own":
		sub := "status"
		if len(rest) > 0 {
			sub = rest[0]
		}
		switch sub {
		case "open", "start":
			return config.KeysForGroups("Own PC", "Streaming"), "", "", true
		default:
			return config.KeysForGroups("Own PC"), "", "", false
		}
	case "stop", "destroy", "status":
		keys := []string{"CLOUD_PROVIDER"}
		if env.Get("CLOUD_PROVIDER") == "aws" {
			keys = append(keys, awsTargetIdentityKeys...)
		} else {
			keys = append(keys, gcpTargetIdentityKeys...)
		}
		return keys, "", "", false
	case "open":
		if env.Get("CLOUD_PROVIDER") == "aws" {
			keys := append(config.KeysForGroups("AWS", "General", "Streaming"), awsGuardKeys...)
			return keys, "", "", true
		}
		keys := append(config.KeysForGroups("GCP", "General", "Streaming"), gcpGuardKeys...)
		return keys, "", "", true
	case "logs", "bootstrap-log":
		flags, err := parseTargetFlags(rest)
		if err != nil {
			return nil, "", "", false
		}
		if flags.InstanceID != "" {
			return []string{"AWS_REGION", "VM_OS_MODE"}, "", "", false
		}
		if flags.Name != "" || flags.ZoneSet {
			return append(slices.Clone(gcpTargetIdentityKeys), "VM_OS_MODE"), "", "", false
		}
		keys := []string{"CLOUD_PROVIDER", "VM_OS_MODE", "TAILSCALE_HOSTNAME"}
		if env.Get("CLOUD_PROVIDER") == "aws" {
			keys = append(keys, awsTargetIdentityKeys...)
		} else {
			keys = append(keys, gcpTargetIdentityKeys...)
		}
		return keys, "", "", false
	case "pair":
		keys := []string{"CLOUD_PROVIDER", "TAILSCALE_HOSTNAME", "SUNSHINE_USER", "SUNSHINE_PASS"}
		if env.Get("CLOUD_PROVIDER") == "aws" {
			keys = append(keys, awsTargetIdentityKeys...)
		} else {
			keys = append(keys, gcpTargetIdentityKeys...)
		}
		return keys, "", "", true
	case "ssh":
		keys := []string{"CLOUD_PROVIDER", "TAILSCALE_HOSTNAME"}
		if env.Get("CLOUD_PROVIDER") == "aws" {
			keys = append(keys, awsTargetIdentityKeys...)
		} else {
			keys = append(keys, gcpTargetIdentityKeys...)
		}
		return keys, "", "", true
	default:
		return nil, "", "", false
	}
}

func validateCommandConfig(env *config.Env, cmd string, rest []string, out *output.Out) error {
	keys, strictCronKey, strictTZKey, warnUnrelated := commandValidationScope(env, cmd, rest)
	if len(keys) == 0 && strictCronKey == "" && strictTZKey == "" {
		return nil
	}
	if err := env.ValidateKeys(keys...); err != nil {
		return err
	}
	var strictErrs []string
	if strictCronKey != "" {
		if msg := config.ValidateCron(env.Get(strictCronKey)); msg != "" {
			strictErrs = append(strictErrs, fmt.Sprintf("%s: %s", strictCronKey, msg))
		}
	}
	if strictTZKey != "" {
		if msg := config.ValidateTimezone(env.Get(strictTZKey)); msg != "" {
			strictErrs = append(strictErrs, fmt.Sprintf("%s: %s", strictTZKey, msg))
		}
	}
	if len(strictErrs) > 0 {
		return fmt.Errorf("invalid configuration: %s", strings.Join(strictErrs, "; "))
	}
	if warnUnrelated && out != nil && len(env.LoadErrors) > 0 {
		validatedSet := make(map[string]bool, len(keys))
		for _, k := range keys {
			validatedSet[strings.ToUpper(strings.TrimSpace(k))] = true
		}
		var unrelated []string
		for _, k := range slices.Sorted(maps.Keys(env.LoadErrors)) {
			if !validatedSet[k] {
				unrelated = append(unrelated, fmt.Sprintf("%s: %s", k, env.LoadErrors[k]))
			}
		}
		if len(unrelated) > 0 {
			out.Warn("ignoring unrelated config validation issue(s): " + strings.Join(unrelated, "; "))
		}
	}
	return nil
}

func printJSONOrFail(out *output.Out, v any) int {
	if err := out.PrintJSON(v); err != nil {
		out.Fail(fmt.Errorf("write JSON output: %w", err))
		return 1
	}
	return 0
}

func resolveLaunchDisplay(env *config.Env, detect func() (stream.DisplayMode, error)) (res string, fps int, warn string) {
	rawRes := strings.TrimSpace(env.Get("GAME_RES"))
	rawFPS := strings.TrimSpace(env.Get("GAME_FPS"))
	autoRes := strings.EqualFold(rawRes, "auto")
	autoFPS := strings.EqualFold(rawFPS, "auto")

	res = config.SanitizeResolution(rawRes, "1920x1080")
	fps = config.SanitizeFPS(rawFPS, 60)

	if !autoRes && !autoFPS {
		return res, fps, ""
	}
	if detect == nil {
		return res, fps, fmt.Sprintf("display auto-match: primary display detector unavailable; falling back to %s@%dHz", res, fps)
	}
	mode, err := detect()
	if err != nil {
		return res, fps, fmt.Sprintf("display auto-match: primary display detection failed (%v); falling back to %s@%dHz", err, res, fps)
	}
	var warns []string
	if autoRes {
		if w, h, valid := config.ParseResolution(fmt.Sprintf("%dx%d", mode.Width, mode.Height)); valid {
			res = fmt.Sprintf("%dx%d", w, h)
		} else {
			warns = append(warns, fmt.Sprintf("detected resolution %dx%d is unsupported; falling back to %s", mode.Width, mode.Height, res))
		}
	}
	if autoFPS {
		if mode.RefreshHz >= config.MinGameFPS && mode.RefreshHz <= config.MaxGameFPS {
			fps = mode.RefreshHz
		} else {
			warns = append(warns, fmt.Sprintf("detected refresh rate %dHz is unsupported; falling back to %dHz", mode.RefreshHz, fps))
		}
	}
	if len(warns) > 0 {
		warn = "display auto-match: " + strings.Join(warns, "; ")
	}
	return res, fps, warn
}

func handleDeps(ctx context.Context, out *output.Out, deps cliDeps) int {
	deps = deps.withDefaults()
	statuses := deps.CheckDeps(ctx)
	if out.JSON {
		return printJSONOrFail(out, statuses)
	}
	w := stdoutWriter(out)
	for _, d := range statuses {
		mark := "MISSING"
		note := d.Required
		if d.Broken {
			mark = "BROKEN"
			if d.Error != "" {
				note = d.Error
			}
		} else if d.Installed {
			mark = "OK"
		}
		fmt.Fprintf(w, "%-10s %-8s %s\n", d.Name, mark, note)
	}
	return 0
}

func launchMoonlightForEnv(ctx context.Context, env *config.Env, out *output.Out, target string, waitForExit bool, deps cliDeps) error {
	deps = deps.withDefaults()
	perfRaw := strings.ToLower(strings.TrimSpace(env.Get("GAME_PERF_OVERLAY")))
	res, fps, warn := resolveLaunchDisplay(env, deps.DetectPrimaryDisplay)
	if warn != "" && out != nil {
		out.Warn(warn)
	}
	return deps.LaunchMoonlight(ctx, stream.LaunchOptions{
		Host:        target,
		Resolution:  res,
		FPS:         fps,
		BitrateKbps: config.SanitizeBitrateKbps(env.Get("GAME_BITRATE_KBPS"), config.DefaultGameBitrateKbps),
		DisplayMode: strings.TrimSpace(env.Get("GAME_DISPLAY_MODE")),
		VideoCodec:  strings.TrimSpace(env.Get("GAME_VIDEO_CODEC")),
		PerfOverlay: perfRaw == "1" || perfRaw == "true" || perfRaw == "yes",
		WaitForExit: waitForExit,
	})
}

// parseProviderFlag extracts an optional --provider / -p <gcp|aws> (or --provider=<gcp|aws>)
// flag from args, falling back to env.Get("CLOUD_PROVIDER") when omitted.
func parseProviderFlag(env *config.Env, args []string) (provider string, explicit bool, rest []string, err error) {
	provider = strings.ToLower(strings.TrimSpace(env.Get("CLOUD_PROVIDER")))
	if provider != "aws" {
		provider = "gcp"
	}

	rest = make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch {
		case arg == "--provider" || arg == "-p":
			if i+1 >= len(args) {
				return "", false, nil, fmt.Errorf("missing value for %s (expected gcp or aws)", arg)
			}
			i++
			provider = strings.ToLower(strings.TrimSpace(args[i]))
			explicit = true
		case strings.HasPrefix(arg, "--provider="):
			provider = strings.ToLower(strings.TrimSpace(strings.TrimPrefix(arg, "--provider=")))
			explicit = true
		case strings.HasPrefix(arg, "-p="):
			provider = strings.ToLower(strings.TrimSpace(strings.TrimPrefix(arg, "-p=")))
			explicit = true
		default:
			rest = append(rest, arg)
		}
	}

	if explicit && provider != "gcp" && provider != "aws" {
		return "", false, nil, fmt.Errorf("unsupported provider %q (expected gcp or aws)", provider)
	}
	return provider, explicit, rest, nil
}

func applyGCPZoneFlag(c *gcp.Client, flagZone string) {
	z := strings.TrimSpace(flagZone)
	if z == "" {
		return
	}
	if strings.EqualFold(z, "any") {
		c.Zone = ""
		return
	}
	c.Zone = z
	if r := gcp.RegionFromZone(z); r != "" {
		c.Region = r
	}
}

func applyGCPTargetZone(c *gcp.Client, flags targetFlags) {
	if !flags.ZoneSet {
		return
	}
	if strings.TrimSpace(flags.Zone) == "" {
		c.Zone = ""
		return
	}
	applyGCPZoneFlag(c, flags.Zone)
}

func resolveTargetProvider(env *config.Env, flags targetFlags) string {
	if flags.Provider != "" {
		return flags.Provider
	}
	if flags.InstanceID != "" {
		return "aws"
	}
	if flags.Name != "" || flags.Zone != "" || flags.ZoneSet {
		return "gcp"
	}
	if env != nil {
		p := strings.ToLower(strings.TrimSpace(env.Get("CLOUD_PROVIDER")))
		if p == "aws" || p == "own" {
			return p
		}
	}
	return "gcp"
}

func lookupTargetAWSStatus(ctx context.Context, env *config.Env, instanceID string, deps cliDeps) (*aws.InstanceStatus, error) {
	if instanceID != "" {
		st, err := deps.GetAWSStatusByID(ctx, env.Get("AWS_REGION"), instanceID)
		if err != nil {
			return nil, err
		}
		if st != nil && st.Exists && strings.TrimSpace(st.TailscaleHostname) == "" && isDefaultAWSTarget(env, targetFlags{InstanceID: instanceID}, st) {
			st.TailscaleHostname = strings.TrimSpace(env.Get("TAILSCALE_HOSTNAME"))
		}
		return st, nil
	}
	return deps.GetAWSStatus(ctx, env)
}

func resolveTargetHost(ctx context.Context, env *config.Env, flags targetFlags, deps cliDeps) string {
	deps = deps.withDefaults()
	hasExplicitTarget := flags.Provider != "" || flags.Name != "" || flags.Zone != "" || flags.ZoneSet || flags.InstanceID != ""
	globalTSHost := strings.TrimSpace(env.Get("TAILSCALE_HOSTNAME"))

	if !hasExplicitTarget && globalTSHost != "" {
		if ip := strings.TrimSpace(deps.ResolveTailscaleIP(ctx, globalTSHost)); ip != "" {
			return ip
		}
	}

	provider := resolveTargetProvider(env, flags)
	if provider == "own" {
		rawOwn := strings.TrimSpace(env.Get("OWN_HOST"))
		if rawOwn == "" {
			return ""
		}
		if ip := strings.TrimSpace(deps.ResolveTailscaleIP(ctx, rawOwn)); ip != "" {
			return ip
		}
		return rawOwn
	}
	if provider == "aws" {
		if st, err := lookupTargetAWSStatus(ctx, env, flags.InstanceID, deps); err == nil && st != nil {
			if !st.Exists {
				return ""
			}
			tsHost := strings.TrimSpace(st.TailscaleHostname)
			if tsHost == "" && isDefaultAWSTarget(env, flags, st) {
				tsHost = globalTSHost
			}
			if tsHost != "" && (hasExplicitTarget || tsHost != globalTSHost) {
				if ip := strings.TrimSpace(deps.ResolveTailscaleIP(ctx, tsHost)); ip != "" {
					return ip
				}
			}
			return strings.TrimSpace(st.ExternalIP)
		}
	} else {
		name := cmp.Or(flags.Name, env.Get("GCP_INSTANCE_NAME"))
		zoneArg := flags.Zone
		if flags.ZoneSet && zoneArg == "" {
			zoneArg = "any"
		}
		if st, err := deps.GetGCPStatus(ctx, env, name, zoneArg); err == nil && st != nil {
			if !st.Exists {
				return ""
			}
			tsHost := strings.TrimSpace(st.TailscaleHostname)
			if tsHost == "" && isDefaultGCPTarget(env, name, st.Zone, flags) {
				tsHost = globalTSHost
			}
			if tsHost != "" && (hasExplicitTarget || tsHost != globalTSHost) {
				if ip := strings.TrimSpace(deps.ResolveTailscaleIP(ctx, tsHost)); ip != "" {
					return ip
				}
			}
			return strings.TrimSpace(st.ExternalIP)
		}
	}

	return ""
}

func resolveActiveHost(ctx context.Context, env *config.Env, provider string, deps cliDeps) string {
	return resolveTargetHost(ctx, env, targetFlags{Provider: strings.ToLower(strings.TrimSpace(provider))}, deps)
}

func handleOwn(ctx context.Context, env *config.Env, args []string, out *output.Out, deps cliDeps) int {
	deps = deps.withDefaults()
	own := defaultOwnDeps()
	own.ResolveTailscale = deps.ResolveTailscaleIP
	own.ProbeTCP = deps.ProbeTCP
	own.PairSunshine = deps.PairSunshine
	own.Now = deps.Now
	own.LaunchMoonlight = func(ctx context.Context, env *config.Env, target string, waitForExit bool) error {
		return launchMoonlightForEnv(ctx, env, out, target, waitForExit, deps)
	}
	return handleOwnWithDeps(ctx, env, args, out, own)
}

func handleMoonlight(out *output.Out, deps cliDeps) int {
	deps = deps.withDefaults()
	out.Step("moonlight-gui", "Opening Moonlight desktop app...")
	if err := deps.LaunchMoonlightGUI(); err != nil {
		out.Fail(err)
		return 1
	}
	out.OK("moonlight-gui", "Opened Moonlight desktop app")
	return 0
}

func extractPositionalArgs(args []string) []string {
	var pos []string
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--provider", "--name", "--zone", "--instance-id", "--image-name":
			i++
		case "--include-disks", "--all", "--purge":
			// boolean flag
		default:
			if strings.HasPrefix(args[i], "--provider=") ||
				strings.HasPrefix(args[i], "--name=") ||
				strings.HasPrefix(args[i], "--zone=") ||
				strings.HasPrefix(args[i], "--instance-id=") ||
				strings.HasPrefix(args[i], "--image-name=") {
				continue
			}
			pos = append(pos, args[i])
		}
	}
	return pos
}

func handlePair(ctx context.Context, env *config.Env, args []string, out *output.Out, deps cliDeps) int {
	deps = deps.withDefaults()
	flags, pos, err := parseTargetFlagsWithPositionals(args)
	if err != nil {
		out.Die(err.Error())
		return 1
	}
	provider := resolveTargetProvider(env, flags)
	if len(pos) < 1 {
		out.Die("usage: cloudrig pair [--provider <gcp|aws|own>] [--name <vm-name>] [--zone <zone>] [--instance-id <id>] <4-digit-PIN> | status")
		return 1
	}
	if pos[0] == "status" {
		return handlePairStatus(ctx, env, flags, out, deps)
	}
	pin, err := stream.ValidatePairPIN(pos[0])
	if err != nil {
		out.Fail(err)
		return 1
	}

	hasExplicitTarget := flags.Name != "" || flags.Zone != "" || flags.ZoneSet || flags.InstanceID != "" || flags.TailscaleHost != ""
	var host string
	if strings.EqualFold(provider, "own") {
		rawOwn := strings.TrimSpace(env.Get("OWN_HOST"))
		if rawOwn == "" {
			out.Die("OWN_HOST is not set (configure your home PC's Tailscale name or LAN IP in Cloud Config or .env)")
			return 1
		}
		if err := stream.ValidateHost(rawOwn); err != nil {
			out.Die(fmt.Sprintf("invalid OWN_HOST: %v", err))
			return 1
		}
		tsCtx, cancel := context.WithTimeout(ctx, defaultTCPProbeTimeout)
		resolved := strings.TrimSpace(deps.ResolveTailscaleIP(tsCtx, rawOwn))
		cancel()
		if resolved != "" {
			host = resolved
		} else {
			host = rawOwn
		}
	} else if hasExplicitTarget {
		if flags.TailscaleHost != "" {
			tsCtx, cancel := context.WithTimeout(ctx, defaultTCPProbeTimeout)
			host = strings.TrimSpace(deps.ResolveTailscaleIP(tsCtx, flags.TailscaleHost))
			cancel()
		}
		if host == "" {
			host = resolveTargetHost(ctx, env, flags, deps)
		}
		if ctx.Err() != nil {
			out.Fail(ctx.Err())
			return 130
		}
		if host == "" {
			out.Die("target VM is not reachable yet — ensure the VM is running and Tailscale is connected before pairing.")
			return 1
		}
	} else {
		tsHost := strings.TrimSpace(env.Get("TAILSCALE_HOSTNAME"))
		tsKey := strings.TrimSpace(env.Get("TAILSCALE_AUTH_KEY"))
		if tsHost == "" {
			out.Die("TAILSCALE_HOSTNAME is not set — configure Tailscale in Config before pairing Moonlight with Sunshine.")
			return 1
		}
		tsCtx, cancel := context.WithTimeout(ctx, defaultTCPProbeTimeout)
		tsIP := strings.TrimSpace(deps.ResolveTailscaleIP(tsCtx, tsHost))
		cancel()
		if ctx.Err() != nil {
			out.Fail(ctx.Err())
			return 130
		}
		if tsIP == "" {
			if targetHost := resolveTargetHost(ctx, env, flags, deps); targetHost != "" {
				tsIP = targetHost
			}
		}
		if tsIP == "" {
			if tsKey == "" {
				out.Die(fmt.Sprintf(
					"Tailscale peer %q is not online yet and TAILSCALE_AUTH_KEY is not set. Add a Tailscale Auth Key in Config, wait for bootstrap, or click 'Check Bootstrap' to monitor progress.",
					tsHost,
				))
				return 1
			}
			out.Die(fmt.Sprintf(
				"Tailscale peer %q is not online yet. Ensure your VM is running and Tailscale is connected — first-boot setup takes ~4-6 min (click 'Check Bootstrap' to monitor progress).",
				tsHost,
			))
			return 1
		}
		host = tsIP
	}

	if !deps.ProbeTCP(ctx, host, "47990", defaultTCPProbeTimeout) {
		if ctx.Err() != nil {
			out.Fail(ctx.Err())
			return 130
		}
		out.Die(fmt.Sprintf(
			"Sunshine is not listening on port 47990 at %s yet. First-boot VM setup may still be finishing — wait for bootstrap or click 'Check Bootstrap' to monitor progress.",
			host,
		))
		return 1
	}

	out.Step("pair", fmt.Sprintf("Submitting Moonlight PIN to Sunshine on %s...", host))
	if err := deps.PairSunshine(ctx, host, env.Get("SUNSHINE_USER"), env.Get("SUNSHINE_PASS"), pin); err != nil {
		out.Fail(err)
		return 1
	}
	if strings.TrimSpace(host) == "" {
		out.Die("could not resolve target VM host for pairing")
		return 1
	}
	out.Step("pair", fmt.Sprintf("Submitting Moonlight PIN to Sunshine on %s...", host))
	if err := deps.PairSunshine(ctx, host, env.Get("SUNSHINE_USER"), env.Get("SUNSHINE_PASS"), pin); err != nil {
		out.Fail(err)
		return 1
	}
	out.OK("pair", fmt.Sprintf("Moonlight paired with Sunshine on %s!", host))
	return 0
}

func handlePairStatus(ctx context.Context, env *config.Env, flags targetFlags, out *output.Out, deps cliDeps) int {
	deps = deps.withDefaults()
	host := resolveTargetHost(ctx, env, flags, deps)
	st, err := deps.CheckSunshinePairing(ctx, host, env.Get("SUNSHINE_USER"), env.Get("SUNSHINE_PASS"))
	if err != nil {
		st.Status = "unknown"
		st.Paired = false
		st.Error = err.Error()
	}
	if out.JSON {
		return printJSONOrFail(out, st)
	}
	w := stdoutWriter(out)
	switch st.Status {
	case "paired":
		fmt.Fprintf(w, "Sunshine pairing (%s): PAIRED (%d client(s))\n", st.Host, st.ClientCount)
	case "unpaired":
		fmt.Fprintf(w, "Sunshine pairing (%s): PAIRING NEEDED (0 clients)\n", st.Host)
	default:
		if st.Error != "" {
			fmt.Fprintf(w, "Sunshine pairing: UNKNOWN (%s)\n", st.Error)
		} else {
			fmt.Fprintln(w, "Sunshine pairing: UNKNOWN")
		}
	}
	return 0
}

func handleSSH(ctx context.Context, env *config.Env, args []string, out *output.Out, deps cliDeps) int {
	deps = deps.withDefaults()
	flags, _, err := parseTargetFlagsWithPositionals(args)
	if err != nil {
		out.Die(err.Error())
		return 1
	}
	host := resolveTargetHost(ctx, env, flags, deps)
	if err := deps.OpenSSH(ctx, host, env.Get("VM_OS_MODE")); err != nil {
		out.Fail(err)
		return 1
	}
	return 0
}

func containsASCIIFold(s, lowerNeedle string) bool {
	n := len(lowerNeedle)
	if n == 0 {
		return true
	}
	if n > len(s) {
		return false
	}
	first := lowerNeedle[0]
	firstUpper := first
	if first >= 'a' && first <= 'z' {
		firstUpper = first - ('a' - 'A')
	}
	limit := len(s) - n
	for i := 0; i <= limit; i++ {
		b := s[i]
		if b != first && b != firstUpper {
			continue
		}
		matched := true
		for j := 1; j < n; j++ {
			c := s[i+j]
			if c >= 'A' && c <= 'Z' {
				c += 'a' - 'A'
			}
			if c != lowerNeedle[j] {
				matched = false
				break
			}
		}
		if matched {
			return true
		}
	}
	return false
}

func parseSerialBootstrapStatus(raw string) (ready bool, failed bool, lines []string) {
	bs := stream.ParseConsoleBootstrapStatus("", "", raw)
	return bs.Ready, bs.Failed, bs.Lines
}

type targetFlags struct {
	Provider         string
	Name             string
	Zone             string
	ZoneSet          bool
	Disk             string
	InstanceID       string
	ImageName        string
	SizeGB           int
	TailscaleHost    string
	IncludeAll       bool
	Force            bool
	IncludeSnapshots bool
	SyncLimits       bool
	SkipPreflight    bool
	OverrideBudget   bool
}

func normalizeZoneFlag(raw string) string {
	z := strings.TrimSpace(raw)
	if strings.EqualFold(z, "any") {
		return ""
	}
	return z
}

func parseTargetFlagsInternal(args []string, allowPositionals bool) (targetFlags, []string, error) {
	var f targetFlags
	var pos []string
	readValue := func(flagName string, idx *int, hasEq bool, eqVal string) (string, error) {
		var raw string
		if hasEq {
			raw = eqVal
		} else {
			if *idx+1 >= len(args) {
				return "", fmt.Errorf("%s requires a value", flagName)
			}
			*idx++
			raw = args[*idx]
		}
		val := strings.TrimSpace(raw)
		if val == "" || strings.HasPrefix(val, "-") {
			return "", fmt.Errorf("%s requires a non-empty value", flagName)
		}
		return val, nil
	}

	for i := 0; i < len(args); i++ {
		arg := args[i]
		name, eqVal, hasEq := strings.Cut(arg, "=")
		switch name {
		case "--provider", "-p":
			val, err := readValue(name, &i, hasEq, eqVal)
			if err != nil {
				return targetFlags{}, nil, fmt.Errorf("%s requires a value (gcp or aws)", name)
			}
			p := strings.ToLower(val)
			if p != "gcp" && p != "aws" && p != "own" {
				return targetFlags{}, nil, fmt.Errorf("unsupported provider %q (expected gcp or aws)", p)
			}
			f.Provider = p
		case "--name":
			val, err := readValue("--name", &i, hasEq, eqVal)
			if err != nil {
				return targetFlags{}, nil, err
			}
			f.Name = val
		case "--zone":
			val, err := readValue("--zone", &i, hasEq, eqVal)
			if err != nil {
				return targetFlags{}, nil, err
			}
			f.Zone = normalizeZoneFlag(val)
			f.ZoneSet = true
		case "--disk":
			val, err := readValue("--disk", &i, hasEq, eqVal)
			if err != nil {
				return targetFlags{}, nil, err
			}
			f.Disk = val
		case "--size":
			val, err := readValue("--size", &i, hasEq, eqVal)
			if err != nil {
				return targetFlags{}, nil, err
			}
			parsedSize, err := strconv.Atoi(val)
			if err != nil {
				return targetFlags{}, nil, fmt.Errorf("invalid --size %q: expected integer GB", val)
			}
			f.SizeGB = parsedSize
		case "--instance-id":
			val, err := readValue("--instance-id", &i, hasEq, eqVal)
			if err != nil {
				return targetFlags{}, nil, fmt.Errorf("--instance-id requires a valid EC2 instance ID (e.g. i-0123456789abcdef0)")
			}
			if err := aws.ValidateInstanceID(val); err != nil {
				return targetFlags{}, nil, err
			}
			f.InstanceID = val
		case "--image-name":
			val, err := readValue("--image-name", &i, hasEq, eqVal)
			if err != nil {
				return targetFlags{}, nil, err
			}
			f.ImageName = val
		case "--tailscale-host":
			val, err := readValue("--tailscale-host", &i, hasEq, eqVal)
			if err != nil {
				return targetFlags{}, nil, err
			}
			if err := stream.ValidateHost(val); err != nil {
				return targetFlags{}, nil, fmt.Errorf("invalid --tailscale-host: %w", err)
			}
			f.TailscaleHost = val
		case "--include-disks", "--all", "--purge":
			if hasEq {
				return targetFlags{}, nil, fmt.Errorf("unknown flag %q", arg)
			}
			f.IncludeAll = true
		case "--sync-limits":
			if hasEq {
				return targetFlags{}, nil, fmt.Errorf("unknown flag %q", arg)
			}
			f.SyncLimits = true
		case "--force":
			if hasEq {
				return targetFlags{}, nil, fmt.Errorf("unknown flag %q", arg)
			}
			f.Force = true
		case "--include-snapshots":
			if hasEq {
				return targetFlags{}, nil, fmt.Errorf("unknown flag %q", arg)
			}
			f.IncludeSnapshots = true
		case "--skip-preflight":
			if hasEq {
				return targetFlags{}, nil, fmt.Errorf("unknown flag %q", arg)
			}
			f.SkipPreflight = true
		case "--override-budget":
			if hasEq {
				return targetFlags{}, nil, fmt.Errorf("unknown flag %q", arg)
			}
			f.OverrideBudget = true
		default:
			if allowPositionals && !strings.HasPrefix(arg, "-") {
				pos = append(pos, arg)
				continue
			}
			return targetFlags{}, nil, fmt.Errorf("unknown flag %q", arg)
		}
	}
	return f, pos, nil
}

func parseTargetFlagsWithPositionals(args []string) (targetFlags, []string, error) {
	return parseTargetFlagsInternal(args, true)
}

func parseTargetFlags(args []string) (targetFlags, error) {
	f, _, err := parseTargetFlagsInternal(args, false)
	return f, err
}

func isDefaultGCPTarget(env *config.Env, targetName, resolvedZone string, flags targetFlags) bool {
	defaultName := strings.TrimSpace(env.Get("GCP_INSTANCE_NAME"))
	if !strings.EqualFold(strings.TrimSpace(targetName), defaultName) {
		return false
	}
	defaultZone := normalizeZoneFlag(env.Get("GCP_ZONE"))
	if defaultZone != "" {
		if flags.ZoneSet && flags.Zone != "" && !strings.EqualFold(flags.Zone, defaultZone) {
			return false
		}
		if z := normalizeZoneFlag(resolvedZone); z != "" && !strings.EqualFold(z, defaultZone) {
			return false
		}
	}
	return true
}

func isDefaultAWSTarget(env *config.Env, flags targetFlags, st *aws.InstanceStatus) bool {
	if flags.InstanceID == "" {
		return true
	}
	defaultName := strings.TrimSpace(env.Get("AWS_INSTANCE_NAME"))
	if st == nil || strings.TrimSpace(st.Name) == "" || defaultName == "" {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(st.Name), defaultName)
}

func renderBootstrapStatus(out *output.Out, bs *stream.BootstrapStatus, sourceLabel string) int {
	if out.JSON {
		return printJSONOrFail(out, bs)
	}
	state := bootstrapStatusLabel(bs, sourceLabel)
	w := stdoutWriter(out)
	fmt.Fprintf(w, "Bootstrap status (%s): %s\n", bs.Host, state)
	for _, l := range bs.Lines {
		fmt.Fprintln(w, l)
	}
	return 0
}

func handleLogs(ctx context.Context, env *config.Env, args []string, out *output.Out, deps cliDeps) int {
	deps = deps.withDefaults()
	flags, err := parseTargetFlags(args)
	if err != nil {
		out.Die(err.Error())
		return 1
	}
	osMode := env.Get("VM_OS_MODE")
	hasExplicitTarget := flags.Provider != "" || flags.Name != "" || flags.Zone != "" || flags.ZoneSet || flags.InstanceID != ""
	globalTSHost := cmp.Or(flags.TailscaleHost, strings.TrimSpace(env.Get("TAILSCALE_HOSTNAME")))
	provider := resolveTargetProvider(env, flags)

	tryTailscaleLog := func(tsHost string) (*stream.BootstrapStatus, bool) {
		tsHost = strings.TrimSpace(tsHost)
		if tsHost == "" {
			return nil, false
		}
		tsIP := strings.TrimSpace(deps.ResolveTailscaleIP(ctx, tsHost))
		if tsIP == "" {
			return nil, false
		}
		bs, err := deps.FetchBootstrapLog(ctx, tsIP, osMode)
		if err != nil {
			return nil, false
		}
		return bs, true
	}

	if !hasExplicitTarget && globalTSHost != "" {
		if bs, ok := tryTailscaleLog(globalTSHost); ok {
			return renderBootstrapStatus(out, bs, "")
		}
	}

	if provider == "aws" {
		st, err := lookupTargetAWSStatus(ctx, env, flags.InstanceID, deps)
		if err != nil {
			out.Fail(err)
			return 1
		}
		if !st.Exists {
			if flags.InstanceID != "" {
				out.Die(fmt.Sprintf("AWS instance %q does not exist", flags.InstanceID))
			} else {
				out.Die(fmt.Sprintf("AWS VM %q does not exist yet — create a VM first", env.Get("AWS_INSTANCE_NAME")))
			}
			return 1
		}
		tsHost := cmp.Or(flags.TailscaleHost, strings.TrimSpace(st.TailscaleHostname), globalTSHost)
		if tsHost != "" && (hasExplicitTarget || tsHost != globalTSHost) {
			if bs, ok := tryTailscaleLog(tsHost); ok {
				return renderBootstrapStatus(out, bs, "")
			}
		}
		if consoleRaw, err := deps.GetAWSConsoleOutput(ctx, st.Region, st.InstanceID); err == nil {
			host := cmp.Or(st.ExternalIP, st.InstanceID)
			bs := stream.ParseConsoleBootstrapStatus(host, "AWS Console", consoleRaw)
			return renderBootstrapStatus(out, bs, "AWS EC2 Console")
		}
		host := strings.TrimSpace(st.ExternalIP)
		if host == "" {
			out.Die(fmt.Sprintf("AWS instance %q has no public IP yet", cmp.Or(flags.InstanceID, st.InstanceID, st.Name)))
			return 1
		}
		bs, err := deps.FetchBootstrapLog(ctx, host, osMode)
		if err != nil {
			out.Fail(err)
			return 1
		}
		return renderBootstrapStatus(out, bs, "")
	}

	// GCP target (explicit or default provider)
	name := cmp.Or(flags.Name, env.Get("GCP_INSTANCE_NAME"))
	zoneArg := flags.Zone
	if flags.ZoneSet && zoneArg == "" {
		zoneArg = "any"
	}
	st, err := deps.GetGCPStatus(ctx, env, name, zoneArg)
	if err != nil {
		out.Fail(err)
		return 1
	}
	if !st.Exists {
		out.Die(fmt.Sprintf("GCP VM %q does not exist yet — create a VM first", name))
		return 1
	}
	tsHost := cmp.Or(flags.TailscaleHost, strings.TrimSpace(st.TailscaleHostname), globalTSHost)
	if tsHost != "" && (hasExplicitTarget || tsHost != globalTSHost) {
		if bs, ok := tryTailscaleLog(tsHost); ok {
			return renderBootstrapStatus(out, bs, "")
		}
	}
	serialRaw, err := deps.GetGCPSerialPortOutput(ctx, env, cmp.Or(st.Name, name), cmp.Or(st.Zone, zoneArg))
	if err != nil {
		out.Fail(err)
		return 1
	}
	bs := stream.ParseConsoleBootstrapStatus(st.ExternalIP, "GCP Serial", serialRaw)
	return renderBootstrapStatus(out, bs, "GCP Serial Console")
}

func bootstrapStatusLabel(bs *stream.BootstrapStatus, source string) string {
	if bs != nil && bs.Failed {
		if source != "" {
			return fmt.Sprintf("FAILED (%s)", source)
		}
		return "FAILED"
	}
	if bs != nil && bs.Ready {
		return "READY"
	}
	if source != "" {
		return fmt.Sprintf("INSTALLING (%s)", source)
	}
	return "INSTALLING"
}

func buildFallbackGCPQuotaReport(env *config.Env, fallbackWarning string) gcp.QuotaReport {
	var project, region string
	if env != nil {
		project = strings.TrimSpace(env.Get("GCP_PROJECT"))
		region = strings.TrimSpace(env.Get("GCP_REGION"))
		if region == "" {
			if zone := strings.TrimSpace(env.Get("GCP_ZONE")); zone != "" && !strings.EqualFold(zone, "any") {
				region = gcp.RegionFromZone(zone)
			}
		}
	}
	regionScope := region
	if regionScope == "" {
		regionScope = "region"
	}
	consoleURL := "https://console.cloud.google.com/iam-admin/quotas"
	if project != "" {
		consoleURL = fmt.Sprintf("%s?project=%s", consoleURL, project)
	}
	rep := gcp.QuotaReport{
		Provider:   "gcp",
		Project:    project,
		Region:     region,
		AllOK:      false,
		ConsoleURL: consoleURL,
		Quotas: []gcp.QuotaItem{
			{
				Metric: "GPUS_ALL_REGIONS",
				Scope:  "global",
				Limit:  0,
				Usage:  0,
				OK:     false,
				Note:   "Required >= 1 for any GPU VM in any region (live check unavailable)",
			},
			{
				Metric: "PREEMPTIBLE_NVIDIA_T4_GPUS",
				Scope:  regionScope,
				Limit:  0,
				Usage:  0,
				OK:     false,
				Note:   "Spot T4 (n1-standard-*) — verify limit >= 1 in Cloud Console",
			},
			{
				Metric: "PREEMPTIBLE_NVIDIA_L4_GPUS",
				Scope:  regionScope,
				Limit:  0,
				Usage:  0,
				OK:     false,
				Note:   "Spot L4 (g2-standard-*) — verify limit >= 1 in Cloud Console",
			},
		},
	}
	if strings.TrimSpace(fallbackWarning) != "" {
		rep.Warnings = []string{strings.TrimSpace(fallbackWarning)}
	}
	return rep
}

func parseGCPCreateFlags(args []string) (onDemand, allowNewGamesDisk bool) {
	for _, arg := range args {
		switch arg {
		case "--on-demand":
			onDemand = true
		case "--allow-new-games-disk":
			allowNewGamesDisk = true
		}
	}
	return onDemand, allowNewGamesDisk
}

func handleGCPDiskResize(
	ctx context.Context,
	zone *string,
	resizeDisk func(context.Context, string, int) error,
	env *config.Env,
	name string,
	args []string,
	out *output.Out,
) int {
	if len(args) < 1 {
		out.Die("usage: cloudrig gcp disk resize <size-gb> [--games|--boot|--name <disk>] [--zone <zone>]")
		return 1
	}
	newSize, err := strconv.Atoi(strings.TrimSpace(args[0]))
	if err != nil || newSize <= 0 {
		out.Die(fmt.Sprintf("invalid disk size %q (expected positive integer GB)", args[0]))
		return 1
	}
	diskName := cloudutil.GamesStorageName(name)
	configKey := "GCP_GAMES_DISK_GB"
	for i := 1; i < len(args); i++ {
		switch args[i] {
		case "--boot":
			diskName = name
			configKey = "GCP_DISK_GB"
		case "--games":
			diskName = cloudutil.GamesStorageName(name)
			configKey = "GCP_GAMES_DISK_GB"
		case "--name":
			if i+1 < len(args) {
				diskName = strings.TrimSpace(args[i+1])
				configKey = ""
				i++
			}
		case "--zone":
			if i+1 < len(args) {
				*zone = strings.TrimSpace(args[i+1])
				i++
			}
		}
	}
	if *zone != "" {
		out.Step("gcp-disk-resize", fmt.Sprintf("Resizing GCP disk %s in %s to %d GB...", diskName, *zone, newSize))
	} else {
		out.Step("gcp-disk-resize", fmt.Sprintf("Resizing GCP disk %s (resolving zone) to %d GB...", diskName, newSize))
	}
	if err := resizeDisk(ctx, diskName, newSize); err != nil {
		out.Fail(err)
		return 1
	}
	if configKey != "" {
		if err := env.Set(configKey, strconv.Itoa(newSize)); err != nil {
			out.Fail(fmt.Errorf("GCP disk %s in %s resized to %d GB, but failed to persist %s to .env: %w", diskName, *zone, newSize, configKey, err))
			return 1
		}
	}
	out.OK("gcp-disk-resize", fmt.Sprintf("Disk %s in %s resized to %d GB (expand filesystem inside guest OS if already running; auto-expanded on next boot)", diskName, *zone, newSize))
	return 0
}

func handleGCP(ctx context.Context, env *config.Env, args []string, out *output.Out) int {
	return handleGCPWithDeps(ctx, env, args, out, defaultCLIDeps())
}

func handleGCPWithDeps(ctx context.Context, env *config.Env, args []string, out *output.Out, deps cliDeps) int {
	deps = deps.withDefaults()
	sub := "status"
	if len(args) > 0 {
		sub = args[0]
	}
	switch sub {
	case "discover":
		disc := gcp.Discover(ctx, env)
		if out.JSON {
			return printJSONOrFail(out, disc)
		}
		fmt.Printf("GCP Projects: %d | Zones: %d | VMs: %d | Disks: %d | Snapshots: %d\n",
			len(disc.Projects), len(disc.Zones), len(disc.Instances), len(disc.Disks), len(disc.Snapshots))
		return 0
	case "spend":
		rep := ledger.BuildSpendReport(ctx, env, "gcp", time.Now().UTC())
		if out.JSON {
			return printJSONOrFail(out, rep)
		}
		fmt.Printf("GCP Estimated Month-to-Date Spend (%s .. %s): $%.2f (~RM %.2f) [Compute: $%.2f, Storage MTD: $%.2f, Ongoing Storage: $%.2f/mo]\n",
			rep.PeriodStart, rep.PeriodEnd, rep.TotalUSD, rep.TotalMYR, rep.ComputeUSD, rep.StorageUSD, rep.MonthlyStorageBurnUSD)
		return 0
	case "machines":
		disc := gcp.Discover(ctx, env)
		if out.JSON {
			return printJSONOrFail(out, disc.Presets)
		}
		for _, p := range disc.Presets {
			fmt.Printf("%-15s %-24s $%.2f/h  %s\n", p.MachineType, p.GPULabel, p.EstSpotHour, p.Description)
		}
		return 0
	case "regions":
		disc := gcp.Discover(ctx, env)
		if out.JSON {
			return printJSONOrFail(out, disc.Zones)
		}
		for _, z := range disc.Zones {
			fmt.Println(z)
		}
		return 0
	case "quota":
		var fallbackWarning string
		if c, err := gcp.NewClient(env); err == nil {
			rep, qErr := c.CheckGPUQuotas(ctx)
			if qErr == nil {
				if out.JSON {
					return printJSONOrFail(out, rep)
				}
				fmt.Printf("GCP GPU Quotas (project=%s, region=%s, ready=%v):\n", rep.Project, rep.Region, rep.AllOK)
				for _, q := range rep.Quotas {
					mark := "FAIL"
					if q.OK {
						mark = "OK  "
					}
					fmt.Printf("  [%s] %-30s %-16s limit=%.0f usage=%.0f (%s)\n", mark, q.Metric, q.Scope, q.Limit, q.Usage, q.Note)
				}
				fmt.Println("  Console:", rep.ConsoleURL)
				return 0
			}
			fallbackWarning = qErr.Error()
			out.Warn("live GCP quota check failed: " + fallbackWarning)
		} else {
			fallbackWarning = err.Error()
		}
		rep := buildFallbackGCPQuotaReport(env, fallbackWarning)
		if out.JSON {
			return printJSONOrFail(out, rep)
		}
		fmt.Println("Request GPU quotas in Google Cloud Console:")
		fmt.Printf("  %s\n", rep.ConsoleURL)
		fmt.Println("  - GPUS_ALL_REGIONS (limit >= 1)")
		fmt.Println("  - PREEMPTIBLE_NVIDIA_T4_GPUS or PREEMPTIBLE_NVIDIA_L4_GPUS")
		return 0
	}

	if sub == "open" {
		flags, err := parseTargetFlags(args[1:])
		if err != nil {
			out.Fail(err)
			return 1
		}
		if !flags.SkipPreflight {
			if !checkOpenPreflight(ctx, env, "gcp", out) {
				return 1
			}
		}
	}

	c, err := deps.NewGCPClient(env)
	if err != nil {
		out.Fail(err)
		return 1
	}
	name := env.Get("GCP_INSTANCE_NAME")

	switch sub {
	case "test":
		loc := cmp.Or(c.Zone, c.Region, "any zone")
		out.Step("gcp-test", fmt.Sprintf("Testing GCP auth & location %s in project %s...", loc, c.Project))
		if err := c.TestConnection(ctx); err != nil {
			out.Fail(err)
			return 1
		}
		out.OK("gcp-test", fmt.Sprintf("GCP connection OK (project=%s, location=%s)", c.Project, loc))
		return 0
	case "status":
		flags, err := parseTargetFlags(args[1:])
		if err != nil {
			out.Fail(err)
			return 1
		}
		targetName := name
		if flags.Name != "" {
			targetName = flags.Name
		}
		applyGCPTargetZone(c, flags)
		st, err := c.GetStatus(ctx, targetName)
		if err != nil {
			out.Fail(err)
			return 1
		}
		if st.Exists && strings.EqualFold(st.Status, "RUNNING") {
			st.TailscaleIP, st.SunshineReady = populateStreamingReadiness(ctx, env, streamingTarget{
				IsDefault:     isDefaultGCPTarget(env, targetName, st.Zone, flags),
				VMName:        cmp.Or(st.Name, targetName),
				TailscaleHost: cmp.Or(flags.TailscaleHost, st.TailscaleHostname),
				ExternalIP:    st.ExternalIP,
			}, deps)
		}
		if out.JSON {
			return printJSONOrFail(out, st)
		}
		fmt.Printf("GCP %s (%s): %s | %s (%s) | IP: %s | ~$%.2f/h\n",
			st.Name, cmp.Or(st.Zone, c.Region, "any zone"), st.Status, st.MachineType, st.GPUType, st.ExternalIP, st.EstHourlyUSD)
		return 0
	case "init", "create":
		onDemand, allowNewGamesDisk := parseGCPCreateFlags(args[1:])
		targetLoc := c.Zone
		if targetLoc == "" {
			if r := c.EffectiveRegion(); r != "" {
				targetLoc = r + " (auto-zone)"
			} else {
				targetLoc = "auto-zone"
			}
		}
		modeLabel := "Spot"
		if onDemand || env.Get("GCP_SPOT") == "0" {
			modeLabel = "Standard (On-Demand)"
		}
		out.Step("gcp-create", fmt.Sprintf("Creating GCP %s GPU VM %s (%s) in %s...", modeLabel, name, env.Get("GCP_MACHINE_TYPE"), targetLoc))
		err := c.CreateInstanceWithOptions(ctx, env, gcp.CreateOptions{
			ForceOnDemand:     onDemand,
			AllowNewGamesDisk: allowNewGamesDisk,
			OnProgress: func(msg string) {
				out.Step("gcp-create", msg)
			},
			OnWarn: func(msg string) {
				out.Warn(msg)
			},
		})
		if err != nil {
			out.Fail(err)
			return 1
		}
		out.OK("gcp-create", fmt.Sprintf("GCP GPU VM created in %s! First-boot NVIDIA + Tailscale + Sunshine + Steam setup takes ~4-6 min.", c.Zone))
		return 0
	case "start", "open":
		flags, err := parseTargetFlags(args[1:])
		if err != nil {
			out.Fail(err)
			return 1
		}
		targetName := name
		if flags.Name != "" {
			targetName = flags.Name
		}
		applyGCPTargetZone(c, flags)
		return runStartOrOpenVM(ctx, env, out, startOrOpenVMConfig{
			Open:           sub == "open",
			VMLabel:        "GCP VM " + targetName,
			NotExistsMsg:   fmt.Sprintf("GCP instance %q does not exist yet — run `cloudrig gcp init` first", targetName),
			Provider:       "gcp",
			OverrideBudget: flags.OverrideBudget,
			FetchStatus: func(fetchCtx context.Context) (vmStatusSnapshot, error) {
				cur, err := c.GetStatus(fetchCtx, targetName)
				if err != nil {
					return vmStatusSnapshot{}, err
				}
				return vmStatusSnapshot{
					Exists:            cur.Exists,
					Status:            cur.Status,
					ExternalIP:        cur.ExternalIP,
					TailscaleHostname: cur.TailscaleHostname,
					Zone:              cmp.Or(c.Zone, cur.Zone),
					VMName:            cmp.Or(cur.Name, targetName),
					Name:              targetName,
					MachineType:       cur.MachineType,
					EstHourlyUSD:      cur.EstHourlyUSD,
				}, nil
			},
			StartVM: func(startCtx context.Context) error { return c.StartInstance(startCtx, targetName) },
			StopVM:  func(stopCtx context.Context) error { return c.StopInstance(stopCtx, targetName) },
			BuildTarget: func(snap vmStatusSnapshot, externalIP string) streamingTarget {
				return streamingTarget{
					IsDefault:     isDefaultGCPTarget(env, targetName, cmp.Or(c.Zone, snap.Zone), flags),
					VMName:        cmp.Or(snap.VMName, targetName),
					TailscaleHost: flags.TailscaleHost,
					ExternalIP:    externalIP,
				}
			},
			OnStartLedger: func(st vmStatusSnapshot) {
				ledger.RecordStartBestEffort("gcp", targetName, cmp.Or(c.Zone, st.Zone), "", st.MachineType, st.EstHourlyUSD, time.Now().UTC())
			},
			OnStopLedger: func(_ vmStatusSnapshot, reason string) {
				ledger.RecordStopBestEffort("gcp", targetName, "", time.Now().UTC(), reason)
			},
			Deps: deps,
		})
	case "stop":
		flags, err := parseTargetFlags(args[1:])
		if err != nil {
			out.Fail(err)
			return 1
		}
		targetName := name
		if flags.Name != "" {
			targetName = flags.Name
		}
		if flags.ZoneSet {
			c.Zone = flags.Zone
		}
		if c.Zone != "" {
			out.Step("gcp-stop", fmt.Sprintf("Stopping GCP VM %s in %s (halts GPU billing)...", targetName, c.Zone))
		} else {
			out.Step("gcp-stop", fmt.Sprintf("Stopping GCP VM %s (resolving zone; halts GPU billing)...", targetName))
		}
		if err := c.StopInstance(ctx, targetName); err != nil {
			out.Fail(err)
			return 1
		}
		ledger.RecordStopBestEffort("gcp", targetName, "", time.Now().UTC(), "manual-stop")
		out.OK("gcp-stop", fmt.Sprintf("GCP VM %s stopped in %s", targetName, c.Zone))
		return 0
	case "destroy", "delete":
		flags, err := parseTargetFlags(args[1:])
		if err != nil {
			out.Fail(err)
			return 1
		}
		includeResources := flags.IncludeAll
		includeSnapshots := flags.IncludeSnapshots
		targetName := name
		if flags.Name != "" {
			targetName = flags.Name
		}
		if flags.ZoneSet {
			c.Zone = flags.Zone
		}
		if c.Zone == "" {
			if _, err := c.ResolveInstanceZone(ctx, targetName); err != nil {
				if !includeResources && !includeSnapshots {
					out.Fail(err)
					return 1
				}
				if _, diskErr := c.ResolveDiskZone(ctx, cloudutil.GamesStorageName(targetName)); diskErr != nil {
					out.Fail(err)
					return 1
				}
			}
		}
		switch {
		case includeResources && includeSnapshots:
			out.Step("gcp-destroy", fmt.Sprintf("Deleting GCP VM %s in %s and related disks/schedules/snapshots...", targetName, c.Zone))
		case includeResources:
			out.Step("gcp-destroy", fmt.Sprintf("Deleting GCP VM %s in %s and related disks/schedules (global snapshots are kept)...", targetName, c.Zone))
		case includeSnapshots:
			out.Step("gcp-destroy", fmt.Sprintf("Deleting GCP VM %s in %s and matching snapshots (persistent games disk is kept)...", targetName, c.Zone))
		default:
			out.Step("gcp-destroy", fmt.Sprintf("Deleting GCP VM %s in %s (persistent games disk and snapshots are kept)...", targetName, c.Zone))
		}
		if err := c.DeleteInstance(ctx, targetName); err != nil {
			out.Fail(err)
			return 1
		}
		if includeResources || includeSnapshots {
			gamesDisk := cloudutil.GamesStorageName(targetName)
			var cleanupErrs []error
			if includeResources {
				out.Step("gcp-destroy-disk", fmt.Sprintf("Deleting persistent games disk %s...", gamesDisk))
				if err := c.DeleteDisk(ctx, gamesDisk); err != nil {
					out.Warn("Could not delete games disk: " + err.Error())
					cleanupErrs = append(cleanupErrs, fmt.Errorf("delete games disk %s: %w", gamesDisk, err))
				}
			}
			if includeSnapshots {
				out.Step("gcp-destroy-snapshots", fmt.Sprintf("Deleting snapshots for %s in %s...", gamesDisk, c.Zone))
				if strings.TrimSpace(c.Zone) == "" {
					err := fmt.Errorf("cannot delete snapshots for %s: resolved GCP zone is empty", gamesDisk)
					out.Warn(err.Error())
					cleanupErrs = append(cleanupErrs, err)
				} else if snaps, err := c.ListSnapshots(ctx); err != nil {
					out.Warn("Could not list snapshots: " + err.Error())
					cleanupErrs = append(cleanupErrs, fmt.Errorf("list snapshots: %w", err))
				} else {
					for _, s := range snaps {
						if s.MatchesSourceDisk(c.Project, c.Zone, gamesDisk) {
							if err := c.DeleteSnapshot(ctx, s.Name); err != nil {
								out.Warn(fmt.Sprintf("Could not delete snapshot %s: %v", s.Name, err))
								cleanupErrs = append(cleanupErrs, fmt.Errorf("delete snapshot %s: %w", s.Name, err))
							}
						}
					}
				}
			}
			if includeResources {
				out.Step("gcp-destroy-schedule", fmt.Sprintf("Removing daily stop schedule %s...", gcp.SchedulePolicyName(targetName)))
				if err := c.DeleteDailyStopSchedule(ctx, targetName); err != nil {
					out.Warn("Could not delete daily stop schedule: " + err.Error())
					cleanupErrs = append(cleanupErrs, fmt.Errorf("delete daily stop schedule: %w", err))
				}
			}
			if len(cleanupErrs) > 0 {
				out.Fail(errors.Join(cleanupErrs...))
				return 1
			}
			if c.Zone != "" {
				out.OK("gcp-destroy", fmt.Sprintf("GCP VM %s and related resources deleted (zone %s)", targetName, c.Zone))
			} else {
				out.OK("gcp-destroy", fmt.Sprintf("GCP VM %s and related resources deleted", targetName))
			}
		} else {
			if c.Zone != "" {
				out.OK("gcp-destroy", fmt.Sprintf("GCP VM %s deleted in %s", targetName, c.Zone))
			} else {
				out.OK("gcp-destroy", fmt.Sprintf("GCP VM %s deleted", targetName))
			}
		}
		return 0
	case "image":
		action := ""
		if len(args) > 1 {
			action = args[1]
		}
		if action != "create" {
			out.Die("usage: cloudrig gcp image create [--name <vm-name>] [--zone <zone>] [--image-name <image-name>] [--force]")
			return 1
		}
		flags, err := parseTargetFlags(args[2:])
		if err != nil {
			out.Fail(err)
			return 1
		}
		targetName := name
		if flags.Name != "" {
			targetName = flags.Name
		}
		if flags.ZoneSet {
			c.Zone = flags.Zone
		}
		imgName := flags.ImageName
		out.Step("gcp-image", fmt.Sprintf("Validating %s and baking reusable GCP Custom Image from boot disk...", targetName))
		created, err := c.CreateImageFromBootDiskWithOptions(ctx, targetName, imgName, gcp.CreateImageOptions{
			Force: flags.Force,
		})
		if err != nil {
			out.Fail(err)
			return 1
		}
		_ = env.Set("GCP_CUSTOM_IMAGE", created)
		out.OK("gcp-image", fmt.Sprintf("Custom image %q created and saved to GCP_CUSTOM_IMAGE! Future VMs will boot it in ~1-2 min.", created))
		return 0
	case "disk":
		action := ""
		if len(args) > 1 {
			action = args[1]
		}
		switch action {
		case "resize":
			return handleGCPDiskResize(ctx, &c.Zone, c.ResizeDisk, env, name, args[2:], out)
		case "restore":
			return runGCPDiskRestore(ctx, c, env, out, name, args, c.RestoreGamesDiskFromSnapshot)
		case "attach":
			sizeGB := env.GetInt("GCP_GAMES_DISK_GB", 100)
			targetArgs := make([]string, 0, len(args)-2)
			for i := 2; i < len(args); i++ {
				if args[i] == "--size" && i+1 < len(args) {
					parsed, err := strconv.Atoi(strings.TrimSpace(args[i+1]))
					if err != nil || parsed <= 0 {
						out.Die(fmt.Sprintf("invalid disk size %q (expected positive integer GB)", args[i+1]))
						return 1
					}
					sizeGB = parsed
					i++
				} else if strings.HasPrefix(args[i], "--size=") {
					raw := strings.TrimSpace(strings.TrimPrefix(args[i], "--size="))
					parsed, err := strconv.Atoi(raw)
					if err != nil || parsed <= 0 {
						out.Die(fmt.Sprintf("invalid disk size %q (expected positive integer GB)", raw))
						return 1
					}
					sizeGB = parsed
				} else {
					targetArgs = append(targetArgs, args[i])
				}
			}
			flags, err := parseTargetFlags(targetArgs)
			if err != nil {
				out.Fail(err)
				return 1
			}
			targetName := name
			if flags.Name != "" {
				targetName = flags.Name
			}
			if flags.ZoneSet {
				c.Zone = flags.Zone
			}
			if c.Zone != "" {
				out.Step("gcp-disk-attach", fmt.Sprintf("Attaching persistent games disk %s to %s in %s...", cloudutil.GamesStorageName(targetName), targetName, c.Zone))
			} else {
				out.Step("gcp-disk-attach", fmt.Sprintf("Attaching persistent games disk %s to %s (resolving zone)...", cloudutil.GamesStorageName(targetName), targetName))
			}
			if err := c.AttachGamesDisk(ctx, targetName, sizeGB, env.Get("GCP_DISK_TYPE")); err != nil {
				out.Fail(err)
				return 1
			}
			out.OK("gcp-disk-attach", fmt.Sprintf("Attached persistent games disk %s (cloudrig-games) to %s in %s", cloudutil.GamesStorageName(targetName), targetName, c.Zone))
			return 0
		case "delete":
			if len(args) < 3 {
				out.Die("usage: cloudrig gcp disk delete <disk-name> [--zone <zone>]")
				return 1
			}
			diskName := strings.TrimSpace(args[2])
			flags, err := parseTargetFlags(args[3:])
			if err != nil {
				out.Fail(err)
				return 1
			}
			if flags.Zone != "" {
				c.Zone = flags.Zone
			}
			if c.Zone != "" {
				out.Step("gcp-disk-del", fmt.Sprintf("Deleting GCP disk %s in %s...", diskName, c.Zone))
			} else {
				out.Step("gcp-disk-del", fmt.Sprintf("Deleting GCP disk %s (resolving zone)...", diskName))
			}
			if err := c.DeleteDisk(ctx, diskName); err != nil {
				out.Fail(err)
				return 1
			}
			out.OK("gcp-disk-del", fmt.Sprintf("Deleted GCP disk %s", diskName))
			return 0
		default:
			out.Die("usage: cloudrig gcp disk [attach [--name <vm-name>] [--zone <zone>] [--size <gb>] | resize <size-gb> [--games|--boot|--name <disk>] [--zone <zone>] | restore <snapshot-name> [--size <gb>] [--name <vm>] [--zone <zone>] | delete <disk-name> [--zone <zone>]]")
			return 1
		}
	case "snapshot":
		action := "list"
		if len(args) > 1 {
			action = args[1]
		}
		switch action {
		case "list":
			snaps, err := c.ListSnapshots(ctx)
			if err != nil {
				out.Fail(err)
				return 1
			}
			if out.JSON {
				return printJSONOrFail(out, snaps)
			}
			for _, s := range snaps {
				fmt.Printf("%-32s %-8s %s GB (%d MB stored)\n", s.Name, s.Status, s.DiskSizeGB, s.StorageMB)
			}
			return 0
		case "create":
			flags, err := parseTargetFlags(args[2:])
			if err != nil {
				out.Fail(err)
				return 1
			}
			targetName := name
			if flags.Name != "" {
				targetName = flags.Name
			}
			applyGCPTargetZone(c, flags)
			targetDisk := flags.Disk
			if targetDisk == "" {
				targetDisk = cloudutil.GamesStorageName(targetName)
			}
			if c.Zone == "" {
				if flags.Disk != "" {
					if _, diskErr := c.ResolveDiskZone(ctx, targetDisk); diskErr != nil {
						out.Fail(diskErr)
						return 1
					}
				} else if _, err := c.ResolveInstanceZone(ctx, targetName); err != nil {
					if _, diskErr := c.ResolveDiskZone(ctx, targetDisk); diskErr != nil {
						out.Fail(err)
						return 1
					}
				}
			}
			out.Step("gcp-snap", fmt.Sprintf("Creating snapshot of GCP disk %s in %s...", targetDisk, c.Zone))
			var snapName string
			if flags.Disk != "" {
				snapName, err = c.CreateDiskSnapshot(ctx, targetDisk)
			} else {
				snapName, err = c.CreateGamesSnapshot(ctx, targetName)
			}
			if err != nil {
				out.Fail(err)
				return 1
			}
			out.OK("gcp-snap", fmt.Sprintf("Created snapshot %s (zone %s)", snapName, c.Zone))
			return 0
		case "delete":
			if len(args) < 3 {
				out.Die("usage: cloudrig gcp snapshot delete <snapshot-name>")
				return 1
			}
			out.Step("gcp-snap-del", "Deleting snapshot "+args[2]+"...")
			if err := c.DeleteSnapshot(ctx, args[2]); err != nil {
				out.Fail(err)
				return 1
			}
			out.OK("gcp-snap-del", "Deleted snapshot "+args[2])
			return 0
		default:
			out.Die("usage: cloudrig gcp snapshot [list|create [--name <vm>] [--zone <zone>] [--disk <disk>]|delete <name>]")
			return 1
		}
	case "watchdog":
		flags, err := parseTargetFlags(args[1:])
		if err != nil {
			out.Fail(err)
			return 1
		}
		targetName := name
		if flags.Name != "" {
			targetName = flags.Name
		}
		applyGCPTargetZone(c, flags)
		if flags.SyncLimits {
			out.Step("gcp-watchdog-sync", fmt.Sprintf("Syncing Layer 2 watchdog limits to GCP VM %s metadata...", targetName))
			if err := c.SyncWatchdogMetadata(ctx, targetName, env); err != nil {
				out.Fail(err)
				return 1
			}
			idleMin := env.GetInt("GAME_IDLE_MIN", 15)
			maxHours := env.GetInt("GAME_MAX_SESSION_HOURS", 6)
			out.OK("gcp-watchdog-sync", fmt.Sprintf("Synced Layer 2 watchdog limits to GCP VM %s in %s (idle=%dm, max=%dh)", targetName, c.Zone, idleMin, maxHours))
			return 0
		}
		if c.Zone == "" {
			if _, err := c.ResolveInstanceZone(ctx, targetName); err != nil {
				out.Fail(err)
				return 1
			}
		}
		out.Step("gcp-watchdog", fmt.Sprintf("Attaching GCP cloud-side daily stop schedule for %s in %s...", targetName, c.Zone))
		if err := c.AttachDailyStopSchedule(ctx, targetName, env.Get("GCP_DAILY_STOP_CRON"), env.Get("GCP_TIMEZONE")); err != nil {
			out.Fail(err)
			return 1
		}
		out.OK("gcp-watchdog", fmt.Sprintf("Cloud-side daily stop armed for %s in %s (%s %s)", targetName, c.Zone, env.Get("GCP_DAILY_STOP_CRON"), env.Get("GCP_TIMEZONE")))
		return 0
	default:
		out.Die("usage: cloudrig gcp [discover|init|status|start|open|stop|destroy|test|disk|snapshot|watchdog|machines|regions|quota]")
		return 1
	}
}

func parseDiskRestoreSizeFlag(args []string) (int, error) {
	sizeGB := 0
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--size" {
			if i+1 >= len(args) {
				return 0, fmt.Errorf("--size requires a positive integer GB value")
			}
			v, err := strconv.Atoi(strings.TrimSpace(args[i+1]))
			if err != nil || v <= 0 {
				return 0, fmt.Errorf("invalid --size %q (expected positive integer GB)", args[i+1])
			}
			sizeGB = v
			i++
		} else if val, ok := strings.CutPrefix(arg, "--size="); ok {
			v, err := strconv.Atoi(strings.TrimSpace(val))
			if err != nil || v <= 0 {
				return 0, fmt.Errorf("invalid --size %q (expected positive integer GB)", val)
			}
			sizeGB = v
		}
	}
	return sizeGB, nil
}

func runGCPDiskRestore(
	ctx context.Context,
	c *gcp.Client,
	env *config.Env,
	out *output.Out,
	name string,
	args []string,
	restoreFn func(ctx context.Context, instanceName, snapName string, sizeGB int, diskType string) (string, int, error),
) int {
	if len(args) < 3 {
		out.Die("usage: cloudrig gcp disk restore <snapshot-name> [--size <gb>] [--name <vm>] [--zone <zone>]")
		return 1
	}
	snapName := strings.TrimSpace(args[2])
	sizeGB, err := parseDiskRestoreSizeFlag(args[3:])
	if err != nil {
		out.Die(err.Error())
		return 1
	}
	flags, err := parseTargetFlags(args[3:])
	if err != nil {
		out.Fail(err)
		return 1
	}
	targetName := name
	if flags.Name != "" {
		targetName = flags.Name
	}
	if flags.ZoneSet {
		c.Zone = flags.Zone
	}
	if c.Zone == "" {
		if _, err := c.ResolveInstanceZone(ctx, targetName); err != nil {
			if _, zoneErr := c.ResolveZoneForMachine(ctx, env.Get("GCP_MACHINE_TYPE"), env.Get("GCP_GPU_TYPE")); zoneErr != nil {
				out.Fail(zoneErr)
				return 1
			}
		}
	}
	diskType := env.Get("GCP_DISK_TYPE")
	if c.Zone == "" {
		if _, err := c.ResolveZoneForMachine(ctx, env.Get("GCP_MACHINE_TYPE"), env.Get("GCP_GPU_TYPE")); err != nil {
			out.Fail(err)
			return 1
		}
	}
	out.Step("gcp-disk-restore", fmt.Sprintf("Restoring %s in %s from snapshot %s...", cloudutil.GamesStorageName(targetName), c.Zone, snapName))
	ref, restoredSizeGB, err := restoreFn(ctx, targetName, snapName, sizeGB, diskType)
	if err != nil {
		out.Fail(err)
		return 1
	}
	if restoredSizeGB > 0 && targetName == name {
		_ = env.Set("GCP_GAMES_DISK_GB", strconv.Itoa(restoredSizeGB))
	}
	out.OK("gcp-disk-restore", fmt.Sprintf("Restored persistent games disk %s in %s", ref, c.Zone))
	return 0
}

func handleAWS(ctx context.Context, env *config.Env, args []string, out *output.Out) int {
	sub := "status"
	if len(args) > 0 {
		sub = args[0]
	}
	switch sub {
	case "discover":
		disc := aws.Discover(ctx, env)
		if out.JSON {
			return printJSONOrFail(out, disc)
		}
		fmt.Printf("AWS Regions: %d | GPU Presets: %d | Instances: %d | Volumes: %d | Snapshots: %d\n",
			len(disc.Regions), len(disc.Presets), len(disc.Instances), len(disc.Disks), len(disc.Snapshots))
		return 0
	case "quota":
		rep := aws.CheckGPUQuotas(ctx, env)
		if out.JSON {
			return printJSONOrFail(out, rep)
		}
		fmt.Printf("AWS EC2 GPU Quotas (region=%s, ready=%v):\n", rep.Region, rep.AllOK)
		for _, q := range rep.Quotas {
			mark := "FAIL"
			if q.OK {
				mark = "OK  "
			}
			fmt.Printf("  [%s] %-12s %-38s limit=%.0f %s (%s)\n", mark, q.Code, q.Name, q.Limit, q.Unit, q.Note)
		}
		fmt.Println("  Console:", rep.ConsoleURL)
		return 0
	case "spend":
		rep := aws.GetMonthSpend(ctx, env)
		if out.JSON {
			return printJSONOrFail(out, rep)
		}
		if rep.Available {
			fmt.Printf("AWS Month-to-Date Spend (%s .. %s): $%.2f (~RM %.2f)\n",
				rep.PeriodStart, rep.PeriodEnd, rep.TotalUSD, rep.TotalMYR)
		} else {
			fmt.Println(rep.Note)
		}
		return 0
	case "test":
		region := cmp.Or(strings.TrimSpace(env.Get("AWS_REGION")), "us-east-1")
		out.Step("aws-test", fmt.Sprintf("Testing AWS credentials via STS (region=%s)...", region))
		id, err := aws.TestConnection(ctx, env)
		if err != nil {
			out.Fail(err)
			return 1
		}
		out.OK("aws-test", fmt.Sprintf("AWS credentials OK (account=%s, arn=%s)", id.Account, id.ARN))
		return 0
	case "status":
		flags, err := parseTargetFlags(args[1:])
		if err != nil {
			out.Fail(err)
			return 1
		}
		var st *aws.InstanceStatus
		if flags.InstanceID != "" {
			st, err = aws.GetStatusByID(ctx, env.Get("AWS_REGION"), flags.InstanceID)
		} else {
			st, err = aws.GetStatus(ctx, env)
		}
		if err != nil {
			out.Fail(err)
			return 1
		}
		if st.Exists && strings.TrimSpace(st.TailscaleHostname) == "" && isDefaultAWSTarget(env, flags, st) {
			st.TailscaleHostname = strings.TrimSpace(env.Get("TAILSCALE_HOSTNAME"))
		}
		if st.Exists && strings.EqualFold(st.Status, "RUNNING") {
			vmName := strings.TrimSpace(st.Name)
			if vmName == strings.TrimSpace(st.InstanceID) {
				vmName = ""
			}
			st.TailscaleIP, st.SunshineReady = populateStreamingReadiness(ctx, env, streamingTarget{
				IsDefault:     isDefaultAWSTarget(env, flags, st),
				VMName:        vmName,
				TailscaleHost: cmp.Or(flags.TailscaleHost, st.TailscaleHostname),
				ExternalIP:    st.ExternalIP,
			}, defaultCLIDeps())
		}
		if out.JSON {
			return printJSONOrFail(out, st)
		}
		fmt.Printf("AWS %s (%s): %s | %s | IP: %s | ~$%.2f/h\n", st.Name, st.Region, st.Status, st.MachineType, st.ExternalIP, st.EstHourlyUSD)
		return 0
	case "init", "create":
		onDemand := false
		for i := 1; i < len(args); i++ {
			if args[i] == "--on-demand" {
				onDemand = true
			}
		}
		modeLabel := "Spot"
		if onDemand || env.Get("AWS_SPOT") == "0" {
			modeLabel = "On-Demand"
		}
		out.Step("aws-create", fmt.Sprintf("Launching AWS %s GPU VM %s (%s) in %s...", modeLabel, env.Get("AWS_INSTANCE_NAME"), env.Get("AWS_INSTANCE_TYPE"), env.Get("AWS_REGION")))
		err := aws.CreateInstanceWithOptions(ctx, env, aws.CreateOptions{
			ForceOnDemand: onDemand,
			OnProgress: func(msg string) {
				out.Step("aws-create", msg)
			},
		})
		if err != nil {
			out.Fail(err)
			return 1
		}
		out.OK("aws-create", "AWS EC2 GPU VM launched")
		return 0
	case "start", "open":
		flags, err := parseTargetFlags(args[1:])
		if err != nil {
			out.Fail(err)
			return 1
		}
		if sub == "open" && !flags.SkipPreflight {
			if !checkOpenPreflight(ctx, env, "aws", out) {
				return 1
			}
		}
		region := env.Get("AWS_REGION")
		vmLabel := "AWS EC2 VM"
		notExistsMsg := "AWS instance does not exist yet — run `cloudrig aws init` first"
		if flags.InstanceID != "" {
			vmLabel = "AWS EC2 VM " + flags.InstanceID
			notExistsMsg = fmt.Sprintf("AWS instance %q does not exist", flags.InstanceID)
		}
		var lastAWSCur *aws.InstanceStatus
		return runStartOrOpenVM(ctx, env, out, startOrOpenVMConfig{
			Open:           sub == "open",
			VMLabel:        vmLabel,
			NotExistsMsg:   notExistsMsg,
			Provider:       "aws",
			OverrideBudget: flags.OverrideBudget,
			FetchStatus: func(fetchCtx context.Context) (vmStatusSnapshot, error) {
				var (
					cur *aws.InstanceStatus
					err error
				)
				if flags.InstanceID != "" {
					cur, err = aws.GetStatusByIDWithoutPricing(fetchCtx, region, flags.InstanceID)
				} else {
					cur, err = aws.GetStatusWithoutPricing(fetchCtx, env)
				}
				if err != nil {
					return vmStatusSnapshot{}, err
				}
				lastAWSCur = cur
				label := vmLabel
				if cur.Name != "" {
					label = "AWS EC2 VM " + cur.Name
				}
				return vmStatusSnapshot{
					Exists:            cur.Exists,
					Status:            cur.Status,
					ExternalIP:        cur.ExternalIP,
					TailscaleHostname: strings.TrimSpace(cur.TailscaleHostname),
					VMLabel:           label,
					VMName:            cur.Name,
					Name:              cur.Name,
					InstanceID:        cmp.Or(flags.InstanceID, cur.InstanceID),
					MachineType:       cur.MachineType,
					EstHourlyUSD:      cur.EstHourlyUSD,
				}, nil
			},
			StartVM: func(startCtx context.Context) error {
				if flags.InstanceID != "" {
					if err := aws.SyncWatchdogMetadataByID(startCtx, env, flags.InstanceID); err != nil {
						return err
					}
					return aws.StartInstanceByID(startCtx, region, flags.InstanceID)
				}
				return aws.StartInstance(startCtx, env)
			},
			StopVM: func(stopCtx context.Context) error {
				if flags.InstanceID != "" {
					return aws.StopInstanceByID(stopCtx, region, flags.InstanceID)
				}
				return aws.StopInstance(stopCtx, env)
			},
			BuildTarget: func(snap vmStatusSnapshot, externalIP string) streamingTarget {
				vmName := strings.TrimSpace(snap.VMName)
				if lastAWSCur != nil && vmName == strings.TrimSpace(lastAWSCur.InstanceID) {
					vmName = ""
				}
				return streamingTarget{
					IsDefault:     isDefaultAWSTarget(env, flags, lastAWSCur),
					VMName:        vmName,
					TailscaleHost: flags.TailscaleHost,
					ExternalIP:    externalIP,
				}
			},
			OnStartLedger: func(st vmStatusSnapshot) {
				ledger.RecordStartBestEffort("aws", st.Name, region, cmp.Or(flags.InstanceID, st.InstanceID), st.MachineType, st.EstHourlyUSD, time.Now().UTC())
			},
			OnStopLedger: func(st vmStatusSnapshot, reason string) {
				ledger.RecordStopBestEffort("aws", st.Name, cmp.Or(flags.InstanceID, st.InstanceID), time.Now().UTC(), reason)
			},
			Deps: defaultCLIDeps(),
		})
	case "stop":
		flags, err := parseTargetFlags(args[1:])
		if err != nil {
			out.Fail(err)
			return 1
		}
		out.Step("aws-stop", "Stopping AWS EC2 VM...")
		var stopErr error
		if flags.InstanceID != "" {
			stopErr = aws.StopInstanceByID(ctx, env.Get("AWS_REGION"), flags.InstanceID)
		} else {
			stopErr = aws.StopInstance(ctx, env)
		}
		if stopErr != nil {
			out.Fail(stopErr)
			return 1
		}
		ledger.RecordStopBestEffort("aws", env.Get("AWS_INSTANCE_NAME"), flags.InstanceID, time.Now().UTC(), "manual-stop")
		out.OK("aws-stop", "AWS EC2 VM stopped")
		return 0
	case "destroy", "delete":
		flags, err := parseTargetFlags(args[1:])
		if err != nil {
			out.Fail(err)
			return 1
		}
		if flags.IncludeAll {
			out.Step("aws-destroy", "Terminating AWS EC2 VM and waiting for volumes to detach...")
		} else {
			out.Step("aws-destroy", "Terminating AWS EC2 VM...")
		}
		var delErr error
		if flags.InstanceID != "" {
			delErr = awsDeleteInstanceByIDFn(ctx, env.Get("AWS_REGION"), flags.InstanceID, flags.IncludeAll)
		} else {
			delErr = awsDeleteInstanceFunc(ctx, env, flags.IncludeAll)
		}
		if delErr != nil {
			out.Fail(delErr)
			return 1
		}
		if flags.IncludeAll {
			n, err := aws.DeleteRelatedVolumes(ctx, env)
			if n > 0 {
				out.OK("aws-destroy-vol", fmt.Sprintf("Deleted %d detached CloudRig EBS volume(s)", n))
			}
			if err != nil {
				out.Warn("Could not delete related EBS volumes: " + err.Error())
			}
		}
		out.OK("aws-destroy", "AWS EC2 VM terminated")
		return 0
	case "disk", "volume":
		action := ""
		if len(args) > 1 {
			action = args[1]
		}
		region := strings.TrimSpace(env.Get("AWS_REGION"))
		switch action {
		case "resize":
			if len(args) < 4 {
				out.Die("usage: cloudrig aws disk resize <volume-id> <size-gb>")
				return 1
			}
			volID := strings.TrimSpace(args[2])
			newSize, err := strconv.Atoi(strings.TrimSpace(args[3]))
			if err != nil || newSize <= 0 {
				out.Die(fmt.Sprintf("invalid volume size %q (expected positive integer GB)", args[3]))
				return 1
			}
			out.Step("aws-disk-resize", fmt.Sprintf("Resizing AWS EBS volume %s in %s to %d GB...", volID, region, newSize))
			if err := aws.ResizeVolume(ctx, region, volID, newSize); err != nil {
				out.Fail(err)
				return 1
			}
			out.OK("aws-disk-resize", fmt.Sprintf("EBS volume %s in %s resized to %d GB — guest OS filesystem expands automatically on next boot (or extend live in Windows Disk Management).", volID, region, newSize))
			return 0
		case "delete":
			if len(args) < 3 {
				out.Die("usage: cloudrig aws disk delete <volume-id>")
				return 1
			}
			volID := strings.TrimSpace(args[2])
			out.Step("aws-disk-del", fmt.Sprintf("Deleting AWS EBS volume %s in %s...", volID, region))
			if err := aws.DeleteVolume(ctx, region, volID); err != nil {
				out.Fail(err)
				return 1
			}
			out.OK("aws-disk-del", fmt.Sprintf("Deleted AWS EBS volume %s", volID))
			return 0
		default:
			out.Die("usage: cloudrig aws disk [resize <volume-id> <size-gb> | delete <volume-id>]")
			return 1
		}
	case "snapshot":
		action := "list"
		if len(args) > 1 {
			action = args[1]
		}
		region := strings.TrimSpace(env.Get("AWS_REGION"))
		switch action {
		case "list":
			snaps, err := aws.ListSnapshots(ctx, region)
			if err != nil {
				out.Fail(err)
				return 1
			}
			if out.JSON {
				return printJSONOrFail(out, snaps)
			}
			for _, s := range snaps {
				fmt.Printf("%-24s %-10s %s GB  %s\n", s.Name, s.Status, s.DiskSizeGB, s.CreatedAt)
			}
			return 0
		case "create":
			if len(args) < 3 {
				out.Die("usage: cloudrig aws snapshot create <volume-id> [--description <text>]")
				return 1
			}
			volID := strings.TrimSpace(args[2])
			desc := ""
			for i := 3; i < len(args); i++ {
				if args[i] == "--description" && i+1 < len(args) {
					desc = strings.TrimSpace(args[i+1])
					i++
				}
			}
			out.Step("aws-snap", fmt.Sprintf("Creating AWS EBS snapshot of volume %s in %s...", volID, region))
			snapID, err := aws.CreateSnapshot(ctx, region, volID, desc)
			if err != nil {
				out.Fail(err)
				return 1
			}
			out.OK("aws-snap", fmt.Sprintf("Created AWS EBS snapshot %s (region %s)", snapID, region))
			return 0
		case "delete":
			if len(args) < 3 {
				out.Die("usage: cloudrig aws snapshot delete <snapshot-id>")
				return 1
			}
			snapID := strings.TrimSpace(args[2])
			out.Step("aws-snap-del", fmt.Sprintf("Deleting AWS EBS snapshot %s in %s...", snapID, region))
			if err := aws.DeleteSnapshot(ctx, region, snapID); err != nil {
				out.Fail(err)
				return 1
			}
			out.OK("aws-snap-del", fmt.Sprintf("Deleted AWS EBS snapshot %s", snapID))
			return 0
		default:
			out.Die("usage: cloudrig aws snapshot [list | create <volume-id> [--description <text>] | delete <snapshot-id>]")
			return 1
		}
	case "watchdog":
		flags, err := parseTargetFlags(args[1:])
		if err != nil {
			out.Fail(err)
			return 1
		}
		if flags.SyncLimits {
			out.Step("aws-watchdog-sync", "Syncing Layer 2 watchdog limits to AWS EC2 instance metadata tags...")
			var syncErr error
			if flags.InstanceID != "" {
				syncErr = aws.SyncWatchdogMetadataByID(ctx, env, flags.InstanceID)
			} else {
				syncErr = aws.SyncWatchdogMetadata(ctx, env)
			}
			if syncErr != nil {
				out.Fail(syncErr)
				return 1
			}
			idleMin := env.GetInt("GAME_IDLE_MIN", 15)
			maxHours := env.GetInt("GAME_MAX_SESSION_HOURS", 6)
			out.OK("aws-watchdog-sync", fmt.Sprintf("Synced Layer 2 watchdog limits to AWS EC2 metadata tags (idle=%dm, max=%dh)", idleMin, maxHours))
			return 0
		}
		if flags.InstanceID != "" {
			out.Step("aws-watchdog", fmt.Sprintf("Arming AWS EventBridge Scheduler daily stop for %s...", flags.InstanceID))
			if err := attachAWSDailyStopByIDFn(ctx, env, flags.InstanceID); err != nil {
				out.Fail(err)
				return 1
			}
			out.OK("aws-watchdog", fmt.Sprintf("AWS cloud-side daily stop armed for %s (%s %s)", flags.InstanceID, env.Get("AWS_DAILY_STOP_CRON"), env.Get("AWS_TIMEZONE")))
			return 0
		}
		out.Step("aws-watchdog", "Arming AWS EventBridge Scheduler daily stop...")
		if err := aws.AttachDailyStopSchedule(ctx, env); err != nil {
			out.Fail(err)
			return 1
		}
		out.OK("aws-watchdog", fmt.Sprintf("AWS cloud-side daily stop armed (%s %s)", env.Get("AWS_DAILY_STOP_CRON"), env.Get("AWS_TIMEZONE")))
		return 0
	default:
		out.Die("usage: cloudrig aws [discover|init|status|start|open|stop|destroy|disk|snapshot|watchdog|quota|spend]")
		return 1
	}
}

func handleConfig(env *config.Env, args []string, out *output.Out) int {
	return handleConfigWithInput(env, args, os.Stdin, out)
}

func parseConfigSetStdin(r io.Reader) ([][2]string, error) {
	const maxStdinBytes = 1 << 20 // 1 MiB
	raw, err := io.ReadAll(io.LimitReader(r, maxStdinBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read config from stdin: %w", err)
	}
	if len(raw) > maxStdinBytes {
		return nil, fmt.Errorf("config stdin input exceeds %d bytes", maxStdinBytes)
	}
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" {
		return nil, fmt.Errorf("no config entries provided on stdin")
	}

	// Support JSON object payload: {"KEY": "VALUE", ...}
	if strings.HasPrefix(trimmed, "{") {
		var obj map[string]string
		if err := json.Unmarshal([]byte(trimmed), &obj); err != nil {
			return nil, fmt.Errorf("invalid JSON object on stdin: %w", err)
		}
		if len(obj) == 0 {
			return nil, fmt.Errorf("no config entries provided on stdin")
		}
		entries := make([][2]string, 0, len(obj))
		for _, k := range slices.Sorted(maps.Keys(obj)) {
			norm := strings.ToUpper(strings.TrimSpace(k))
			if norm == "" {
				return nil, fmt.Errorf("invalid stdin JSON: empty config key")
			}
			entries = append(entries, [2]string{norm, obj[k]})
		}
		return entries, nil
	}

	// Line-by-line KEY=VALUE payload
	lines := strings.Split(strings.ReplaceAll(string(raw), "\r\n", "\n"), "\n")
	entries := make([][2]string, 0, len(lines))
	for _, line := range lines {
		line = strings.TrimSuffix(line, "\r")
		if strings.TrimSpace(line) == "" || strings.HasPrefix(strings.TrimSpace(line), "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			return nil, fmt.Errorf("invalid stdin line: expected KEY=VALUE")
		}
		k = strings.ToUpper(strings.TrimSpace(k))
		if k == "" {
			return nil, fmt.Errorf("invalid stdin line: empty config key")
		}
		entries = append(entries, [2]string{k, v})
	}
	if len(entries) == 0 {
		return nil, fmt.Errorf("no config entries provided on stdin")
	}
	return entries, nil
}

func handleConfigWithInput(env *config.Env, args []string, stdin io.Reader, out *output.Out) int {
	w := out.Stdout
	if w == nil {
		w = os.Stdout
	}
	sub := "list"
	subArgs := []string{}
	if len(args) > 0 {
		if args[0] == "--reveal-secrets" {
			sub = "list"
			subArgs = args
		} else {
			sub = args[0]
			subArgs = args[1:]
		}
	}
	switch sub {
	case "list":
		revealSecrets := false
		for _, a := range subArgs {
			if a == "--reveal-secrets" {
				revealSecrets = true
				continue
			}
			out.Die("usage: cloudrig config list [--json] [--reveal-secrets]")
			return 1
		}
		if out.JSON {
			if revealSecrets {
				return printJSONOrFail(out, env.Values)
			}
			masked := make(map[string]string, len(env.Values))
			for k, v := range env.Values {
				if config.IsSecretKey(k) && v != "" {
					v = "********"
				}
				masked[k] = v
			}
			return printJSONOrFail(out, masked)
		}
		for _, s := range config.Registry {
			val := env.Get(s.Key)
			if !revealSecrets && s.Kind == "secret" && val != "" {
				val = "********"
			}
			fmt.Fprintf(w, "%-24s = %s\n", s.Key, val)
		}
		return 0
	case "path":
		absPath, err := filepath.Abs(env.Path)
		if err != nil {
			absPath = env.Path
		}
		fmt.Fprintln(w, absPath)
		return 0
	case "get":
		revealSecrets := false
		var pos []string
		for _, a := range subArgs {
			if a == "--reveal-secrets" {
				revealSecrets = true
				continue
			}
			if strings.HasPrefix(a, "-") {
				out.Die("usage: cloudrig config get [--reveal-secrets] <KEY>")
				return 1
			}
			pos = append(pos, a)
		}
		if len(pos) != 1 {
			out.Die("usage: cloudrig config get [--reveal-secrets] <KEY>")
			return 1
		}
		key := strings.ToUpper(strings.TrimSpace(pos[0]))
		val := env.Get(key)
		if !revealSecrets && config.IsSecretKey(key) && val != "" {
			val = "********"
		}
		fmt.Fprintln(w, val)
		return 0
	case "set":
		if len(args) < 2 {
			out.Die("usage: cloudrig config set [--stdin | <KEY> <VALUE> | <KEY>=<VALUE> ...]")
			return 1
		}
		absPath, err := filepath.Abs(env.Path)
		if err != nil {
			absPath = env.Path
		}
		if args[1] == "--stdin" {
			if len(args) > 2 {
				out.Die("usage: cloudrig config set --stdin (pass KEY=VALUE lines or JSON object on stdin without positional arguments)")
				return 1
			}
			entries, err := parseConfigSetStdin(stdin)
			if err != nil {
				out.Fail(err)
				return 1
			}
			if err := env.SetBatch(entries); err != nil {
				out.Fail(err)
				return 1
			}
			out.OK("config-set", fmt.Sprintf("Saved %d setting(s) to %s", len(entries), absPath))
			return 0
		}
		// Batch mode: one or more KEY=VALUE arguments
		allKV := true
		for _, a := range args[1:] {
			if !strings.Contains(a, "=") {
				allKV = false
				break
			}
		}
		if allKV {
			entries := make([][2]string, 0, len(args)-1)
			for _, a := range args[1:] {
				k, v, _ := strings.Cut(a, "=")
				k = strings.ToUpper(strings.TrimSpace(k))
				if k == "" {
					out.Die("usage: cloudrig config set [--stdin | <KEY> <VALUE> | <KEY>=<VALUE> ...]")
					return 1
				}
				if config.IsSecretKey(k) {
					out.Die(fmt.Sprintf("secret key %s cannot be passed via command-line arguments; pass it via `cloudrig config set --stdin` instead", k))
					return 1
				}
				entries = append(entries, [2]string{k, v})
			}
			if err := env.SetBatch(entries); err != nil {
				out.Fail(err)
				return 1
			}
			out.OK("config-set", fmt.Sprintf("Saved %d setting(s) to %s", len(entries), absPath))
			return 0
		}
		if len(args) < 3 {
			out.Die("usage: cloudrig config set [--stdin | <KEY> <VALUE> | <KEY>=<VALUE> ...]")
			return 1
		}
		key := strings.ToUpper(strings.TrimSpace(args[1]))
		val := args[2]
		if key == "" {
			out.Die("usage: cloudrig config set [--stdin | <KEY> <VALUE> | <KEY>=<VALUE> ...]")
			return 1
		}
		if config.IsSecretKey(key) {
			out.Die(fmt.Sprintf("secret key %s cannot be passed via command-line arguments; pass it via `cloudrig config set --stdin` instead", key))
			return 1
		}
		if err := env.Set(key, val); err != nil {
			out.Fail(err)
			return 1
		}
		out.OK("config-set", fmt.Sprintf("Saved %s to %s", key, absPath))
		return 0
	default:
		out.Die("usage: cloudrig config [list|path|get <KEY>|set [--stdin|<KEY> <VALUE>]]")
		return 1
	}
}

func handleLatency(ctx context.Context, env *config.Env, args []string, out *output.Out) int {
	provider, _, rest, err := parseProviderFlag(env, args)
	if err != nil {
		out.Die(err.Error())
		return 1
	}
	var customRegions []string

	for i := 0; i < len(rest); i++ {
		arg := rest[i]
		switch {
		case arg == "--regions":
			if i+1 >= len(rest) {
				out.Die("usage: cloudrig latency --provider <gcp|aws> [--regions r1,r2,...] [--json]")
				return 1
			}
			i++
			for _, r := range strings.Split(rest[i], ",") {
				if trimmed := strings.TrimSpace(r); trimmed != "" {
					customRegions = append(customRegions, trimmed)
				}
			}
		case strings.HasPrefix(arg, "--regions="):
			raw := strings.TrimPrefix(arg, "--regions=")
			for _, r := range strings.Split(raw, ",") {
				if trimmed := strings.TrimSpace(r); trimmed != "" {
					customRegions = append(customRegions, trimmed)
				}
			}
		case arg == "gcp" || arg == "aws":
			provider = arg
		default:
			out.Die(fmt.Sprintf("unknown latency flag %q (usage: cloudrig latency --provider <gcp|aws> [--regions r1,r2,...] [--json])", arg))
			return 1
		}
	}

	rep, err := latency.Measure(ctx, latency.Options{
		Provider:       provider,
		Regions:        customRegions,
		Samples:        latency.DefaultSamples,
		SampleTimeout:  latency.DefaultSampleTimeout,
		OverallTimeout: latency.DefaultOverallTimeout,
		MaxConcurrency: latency.DefaultMaxConcurrency,
	})
	if err != nil {
		out.Fail(err)
		return 1
	}
	if out.JSON {
		return printJSONOrFail(out, rep)
	}
	fmt.Print(latency.FormatTable(rep))
	return 0
}

func printHelp() {
	fmt.Printf("cloudrig %s - Native Windows Cloud Gaming Controller (GCP + AWS Spot GPU + Own PC)\n\n", version)
	for _, c := range contract.Registry {
		fmt.Printf("  cloudrig %-10s %s\n", c.Path[0], c.Summary)
	}
}
