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

	"github.com/skyzea1/cloudrig-slint/internal/aws"
	"github.com/skyzea1/cloudrig-slint/internal/cloudutil"
	"github.com/skyzea1/cloudrig-slint/internal/config"
	"github.com/skyzea1/cloudrig-slint/internal/contract"
	"github.com/skyzea1/cloudrig-slint/internal/gcp"
	"github.com/skyzea1/cloudrig-slint/internal/latency"
	"github.com/skyzea1/cloudrig-slint/internal/output"
	"github.com/skyzea1/cloudrig-slint/internal/stream"
)

// version can be overridden at build time with -ldflags "-X main.version=v0.5.0".
var version = "v0.5.0"

var (
	gcpHandler               = handleGCP
	awsHandler               = handleAWS
	newGCPClient             = gcp.NewClient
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
	case "latency":
		return handleLatency(ctx, env, rest, out)
	case "own":
		return handleOwn(ctx, env, rest, out, deps)
	case "status":
		if env.Get("CLOUD_PROVIDER") == "aws" {
			return awsHandler(ctx, env, []string{"status"}, out)
		}
		return gcpHandler(ctx, env, []string{"status"}, out)
	case "open":
		if env.Get("CLOUD_PROVIDER") == "aws" {
			return awsHandler(ctx, env, []string{"open"}, out)
		}
		return gcpHandler(ctx, env, []string{"open"}, out)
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
	case "logs", "bootstrap-log":
		return handleLogs(ctx, env, rest, out, deps)
	case "ssh":
		return handleSSH(ctx, env, out, deps)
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
	case "config", "deps", "latency":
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
		flags := parseTargetFlags(rest)
		if flags.InstanceID != "" {
			return []string{"AWS_REGION", "VM_OS_MODE"}, "", "", false
		}
		if flags.Name != "" || flags.Zone != "" {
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

func resolveLaunchDisplay(env *config.Env, detect func() (stream.DisplayMode, bool)) (res string, fps int) {
	rawRes := strings.TrimSpace(env.Get("GAME_RES"))
	fps = config.SanitizeFPS(env.Get("GAME_FPS"), 60)
	if strings.EqualFold(rawRes, "auto") {
		if detect != nil {
			if mode, ok := detect(); ok {
				if w, h, valid := config.ParseResolution(fmt.Sprintf("%dx%d", mode.Width, mode.Height)); valid {
					res = fmt.Sprintf("%dx%d", w, h)
				}
				if mode.RefreshHz >= config.MinGameFPS && mode.RefreshHz <= config.MaxGameFPS {
					fps = mode.RefreshHz
				}
			}
		}
		if res == "" {
			res = "1920x1080"
		}
		return res, fps
	}
	return config.SanitizeResolution(rawRes, "1920x1080"), fps
}

func handleSSH(ctx context.Context, env *config.Env, out *output.Out, deps cliDeps) int {
	deps = deps.withDefaults()
	host := resolveActiveHost(ctx, env, deps)
	if err := deps.OpenSSH(ctx, host); err != nil {
		out.Fail(err)
		return 1
	}
	return 0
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

func launchMoonlightForEnv(ctx context.Context, env *config.Env, target string, waitForExit bool, deps cliDeps) error {
	deps = deps.withDefaults()
	perfRaw := strings.ToLower(strings.TrimSpace(env.Get("GAME_PERF_OVERLAY")))
	res, fps := resolveLaunchDisplay(env, deps.DetectPrimaryDisplay)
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

func isDefaultGCPTarget(env *config.Env, flagName, flagZone string) bool {
	defaultName := strings.TrimSpace(env.Get("GCP_INSTANCE_NAME"))
	name := strings.TrimSpace(flagName)
	if name != "" && defaultName != "" && !strings.EqualFold(name, defaultName) {
		return false
	}
	defaultZone := strings.TrimSpace(env.Get("GCP_ZONE"))
	zone := strings.TrimSpace(flagZone)
	if strings.EqualFold(zone, "any") {
		zone = ""
	}
	if zone != "" && defaultZone != "" && !strings.EqualFold(defaultZone, "any") && !strings.EqualFold(zone, defaultZone) {
		return false
	}
	return true
}

func isDefaultAWSTarget(env *config.Env, st *aws.InstanceStatus, flagInstanceID string) bool {
	if strings.TrimSpace(flagInstanceID) == "" {
		return true
	}
	if st == nil {
		return false
	}
	defaultName := strings.TrimSpace(env.Get("AWS_INSTANCE_NAME"))
	return defaultName != "" && strings.EqualFold(strings.TrimSpace(st.Name), defaultName)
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
	if !flags.HasZone {
		return
	}
	if strings.TrimSpace(flags.Zone) == "" {
		c.Zone = ""
		return
	}
	applyGCPZoneFlag(c, flags.Zone)
}

func resolveActiveHost(ctx context.Context, env *config.Env, deps cliDeps) string {
	host, _ := resolveTargetHost(ctx, env, targetFlags{}, deps)
	return host
}

func resolveTargetHost(ctx context.Context, env *config.Env, flags targetFlags, deps cliDeps) (string, error) {
	deps = deps.withDefaults()
	provider := strings.ToLower(strings.TrimSpace(flags.Provider))
	if provider == "" {
		switch {
		case flags.InstanceID != "":
			provider = "aws"
		case flags.Name != "" || flags.Zone != "":
			provider = "gcp"
		default:
			provider = strings.ToLower(strings.TrimSpace(env.Get("CLOUD_PROVIDER")))
			if provider != "aws" {
				provider = "gcp"
			}
		}
	}

	switch provider {
	case "aws":
		if flags.InstanceID != "" {
			st, err := deps.GetAWSStatusByID(ctx, env.Get("AWS_REGION"), flags.InstanceID)
			if err != nil {
				return "", err
			}
			if st == nil || !st.Exists {
				return "", fmt.Errorf("AWS instance %q does not exist", flags.InstanceID)
			}
			if isDefaultAWSTarget(env, st, flags.InstanceID) {
				if ip := deps.ResolveTailscaleIP(ctx, env.Get("TAILSCALE_HOSTNAME")); ip != "" {
					return ip, nil
				}
			}
			if strings.TrimSpace(st.ExternalIP) == "" {
				return "", fmt.Errorf("AWS instance %q has no public IP yet", flags.InstanceID)
			}
			return strings.TrimSpace(st.ExternalIP), nil
		}
		if ip := deps.ResolveTailscaleIP(ctx, env.Get("TAILSCALE_HOSTNAME")); ip != "" {
			return ip, nil
		}
		st, err := deps.GetAWSStatus(ctx, env)
		if err != nil {
			return "", err
		}
		if st == nil || !st.Exists || strings.TrimSpace(st.ExternalIP) == "" {
			return "", fmt.Errorf("AWS instance has no reachable IP")
		}
		return strings.TrimSpace(st.ExternalIP), nil
	case "gcp":
		useTailscale := isDefaultGCPTarget(env, flags.Name, flags.Zone)
		if useTailscale {
			if ip := deps.ResolveTailscaleIP(ctx, env.Get("TAILSCALE_HOSTNAME")); ip != "" {
				return ip, nil
			}
		}
		targetName := env.Get("GCP_INSTANCE_NAME")
		if flags.Name != "" {
			targetName = flags.Name
		}
		st, err := deps.GetGCPStatus(ctx, env, targetName, flags.Zone)
		if err != nil {
			return "", err
		}
		if st == nil || !st.Exists {
			return "", fmt.Errorf("GCP instance %q does not exist", targetName)
		}
		if strings.TrimSpace(st.ExternalIP) == "" {
			return "", fmt.Errorf("GCP instance %q has no public IP yet", targetName)
		}
		return strings.TrimSpace(st.ExternalIP), nil
	default:
		return "", fmt.Errorf("unsupported provider %q (expected gcp or aws)", provider)
	}
}

func handleOwn(ctx context.Context, env *config.Env, args []string, out *output.Out, deps cliDeps) int {
	deps = deps.withDefaults()
	sub := "status"
	if len(args) > 0 {
		sub = args[0]
	}
	rawHost := strings.TrimSpace(env.Get("OWN_HOST"))
	if rawHost == "" {
		out.Die("OWN_HOST is not set (configure your home PC's Tailscale name or LAN IP in Cloud Config or .env)")
		return 1
	}
	if err := stream.ValidateHost(rawHost); err != nil {
		out.Die(fmt.Sprintf("invalid OWN_HOST: %v", err))
		return 1
	}
	resolved := deps.ResolveTailscaleIP(ctx, rawHost)
	target := rawHost
	via := "direct"
	if resolved != "" {
		target = resolved
		via = "tailscale"
	}

	switch sub {
	case "status":
		st := map[string]any{
			"provider":     "own",
			"host":         rawHost,
			"resolved_ip":  target,
			"via":          via,
			"mac":          strings.TrimSpace(env.Get("OWN_MAC")),
			"est_hourly":   0.0,
			"billing_note": "Zero cloud cost (home PC / LAN / Tailscale)",
		}
		if out.JSON {
			return printJSONOrFail(out, st)
		}
		fmt.Fprintf(stdoutWriter(out), "Own PC %s -> %s (%s) | $0.00/hr\n", rawHost, target, via)
		return 0
	case "open", "start":
		out.Step("own-moonlight", fmt.Sprintf("Launching Moonlight -> %s (%s, zero cloud cost)", target, via))
		if err := launchMoonlightForEnv(ctx, env, target, false, deps); err != nil {
			out.Fail(err)
			return 1
		}
		out.OK("own-moonlight", "Moonlight launched for Own PC")
		return 0
	default:
		out.Die("usage: cloudrig own [status|open]")
		return 1
	}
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
	flags := parseTargetFlags(args)
	pos := extractPositionalArgs(args)
	if len(pos) < 1 {
		out.Die("usage: cloudrig pair <4-digit-PIN> [--provider gcp|aws] [--name <vm>] [--zone <zone>] [--instance-id <id>]")
		return 1
	}
	pin := strings.TrimSpace(pos[0])
	host, err := resolveTargetHost(ctx, env, flags, deps)
	if err != nil {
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
	const maxLines = 40
	var relevant []string
	var nonEmpty []string
	statusKnown := false

	rem := raw
	for {
		var line string
		if idx := strings.LastIndexByte(rem, '\n'); idx >= 0 {
			line = rem[idx+1:]
			rem = rem[:idx]
		} else {
			line = rem
			rem = ""
		}

		t := strings.TrimSpace(line)
		if t != "" {
			if strings.IndexByte(t, '\r') >= 0 {
				t = strings.ReplaceAll(t, "\r", "")
			}

			if !statusKnown && containsASCIIFold(t, "cloudrig") {
				isFailureLine := containsASCIIFold(t, "[cloudrig] bootstrap failed") ||
					containsASCIIFold(t, "cloudrig-failed")
				isReadyLine := !isFailureLine && (containsASCIIFold(t, "[cloudrig] bootstrap complete") ||
					(containsASCIIFold(t, "cloudrig-ready") &&
						!containsASCIIFold(t, "remove-item") &&
						!containsASCIIFold(t, "if not exist") &&
						!containsASCIIFold(t, "not created") &&
						!containsASCIIFold(t, "skipping")))
				if isFailureLine {
					failed = true
					statusKnown = true
				} else if isReadyLine {
					ready = true
					statusKnown = true
				}
			}

			if len(relevant) < maxLines {
				if containsASCIIFold(t, "[cloudrig]") ||
					containsASCIIFold(t, "cloudrig-failed") ||
					containsASCIIFold(t, "startup-script") ||
					containsASCIIFold(t, "reinstall") ||
					containsASCIIFold(t, "setupcomplete") ||
					containsASCIIFold(t, "tailscale") ||
					containsASCIIFold(t, "sunshine") ||
					containsASCIIFold(t, "nvidia") ||
					containsASCIIFold(t, "gcemetadatascripts") ||
					containsASCIIFold(t, "cloud-init") ||
					containsASCIIFold(t, "ec2launch") {
					if relevant == nil {
						relevant = make([]string, 0, maxLines)
					}
					relevant = append(relevant, t)
				} else if len(relevant) == 0 && len(nonEmpty) < maxLines {
					if nonEmpty == nil {
						nonEmpty = make([]string, 0, maxLines)
					}
					nonEmpty = append(nonEmpty, t)
				}
			}

			if len(relevant) == maxLines && statusKnown {
				break
			}
		}

		if len(rem) == 0 {
			break
		}
	}

	chosen := relevant
	if len(chosen) == 0 {
		chosen = nonEmpty
	}
	if len(chosen) == 0 {
		chosen = []string{"VM is booting — waiting for first-boot startup script output on Serial Port 1..."}
	} else {
		slices.Reverse(chosen)
	}
	for i, line := range chosen {
		chosen[i] = stream.RedactSecrets(line)
	}
	if failed {
		ready = false
	}
	return ready, failed, chosen
}

type targetFlags struct {
	Provider          string
	Name              string
	Zone              string
	HasZone           bool
	InstanceID        string
	HasInstanceID     bool
	MissingInstanceID bool
	ImageName         string
	IncludeAll        bool
	Force             bool
	IncludeSnapshots  bool
}

func parseTargetFlags(args []string) targetFlags {
	var f targetFlags
	for i := 0; i < len(args); i++ {
		switch {
		case args[i] == "--provider":
			if i+1 < len(args) {
				f.Provider = strings.TrimSpace(args[i+1])
				i++
			}
		case strings.HasPrefix(args[i], "--provider="):
			f.Provider = strings.TrimSpace(strings.TrimPrefix(args[i], "--provider="))
		case args[i] == "--name":
			if i+1 < len(args) {
				f.Name = strings.TrimSpace(args[i+1])
				i++
			}
		case strings.HasPrefix(args[i], "--name="):
			f.Name = strings.TrimSpace(strings.TrimPrefix(args[i], "--name="))
		case args[i] == "--zone":
			if i+1 < len(args) {
				z := strings.TrimSpace(args[i+1])
				if strings.EqualFold(z, "any") {
					z = ""
				}
				f.Zone = z
				f.HasZone = true
				i++
			}
		case strings.HasPrefix(args[i], "--zone="):
			z := strings.TrimSpace(strings.TrimPrefix(args[i], "--zone="))
			if strings.EqualFold(z, "any") {
				z = ""
			}
			f.Zone = z
			f.HasZone = true
		case args[i] == "--instance-id":
			f.HasInstanceID = true
			if i+1 >= len(args) {
				f.MissingInstanceID = true
				f.InstanceID = ""
			} else {
				f.MissingInstanceID = false
				f.InstanceID = strings.TrimSpace(args[i+1])
				i++
			}
		case strings.HasPrefix(args[i], "--instance-id="):
			f.HasInstanceID = true
			f.MissingInstanceID = false
			f.InstanceID = strings.TrimSpace(strings.TrimPrefix(args[i], "--instance-id="))
		case args[i] == "--image-name":
			if i+1 < len(args) {
				f.ImageName = strings.TrimSpace(args[i+1])
				i++
			}
		case strings.HasPrefix(args[i], "--image-name="):
			f.ImageName = strings.TrimSpace(strings.TrimPrefix(args[i], "--image-name="))
		case args[i] == "--include-disks" || args[i] == "--all" || args[i] == "--purge":
			f.IncludeAll = true
		case args[i] == "--force":
			f.Force = true
		case args[i] == "--include-snapshots":
			f.IncludeSnapshots = true
		}
	}
	return f
}

func renderBootstrapStatus(out *output.Out, bs *stream.BootstrapStatus, sourceLabel string) int {
	if out.JSON {
		return printJSONOrFail(out, bs)
	}
	state := "INSTALLING"
	if bs.Failed {
		state = "FAILED"
	} else if bs.Ready {
		state = "READY"
	}
	if sourceLabel != "" && state != "READY" {
		state = fmt.Sprintf("%s (%s)", state, sourceLabel)
	}
	w := stdoutWriter(out)
	fmt.Fprintf(w, "Bootstrap status (%s): %s\n", bs.Host, state)
	for _, l := range bs.Lines {
		fmt.Fprintln(w, l)
	}
	return 0
}

func handleLogs(ctx context.Context, env *config.Env, args []string, out *output.Out, deps cliDeps) int {
	deps = deps.withDefaults()
	flags := parseTargetFlags(args)
	osMode := env.Get("VM_OS_MODE")
	explicitGCP := flags.Name != "" || flags.Zone != ""
	explicitAWS := flags.InstanceID != ""

	if !explicitGCP && !explicitAWS {
		tsIP := deps.ResolveTailscaleIP(ctx, strings.TrimSpace(env.Get("TAILSCALE_HOSTNAME")))
		if tsIP != "" {
			if bs, err := deps.FetchBootstrapLog(ctx, tsIP, osMode); err == nil {
				return renderBootstrapStatus(out, bs, "")
			}
		}
	}

	// AWS explicit instance target
	if explicitAWS {
		st, err := deps.GetAWSStatusByID(ctx, env.Get("AWS_REGION"), flags.InstanceID)
		if err != nil {
			out.Fail(err)
			return 1
		}
		if !st.Exists {
			out.Die(fmt.Sprintf("AWS instance %q does not exist", flags.InstanceID))
			return 1
		}
		if consoleRaw, err := deps.GetAWSConsoleOutput(ctx, st.Region, st.InstanceID); err == nil {
			ready, failed, lines := parseSerialBootstrapStatus(consoleRaw)
			host := st.ExternalIP
			if host == "" {
				host = st.InstanceID
			}
			bs := &stream.BootstrapStatus{
				Host:   host,
				Ready:  ready && !failed,
				Failed: failed,
				Lines:  lines,
			}
			return renderBootstrapStatus(out, bs, "AWS EC2 Console")
		}
		host := st.ExternalIP
		if host == "" {
			out.Die(fmt.Sprintf("AWS instance %q has no public IP yet", flags.InstanceID))
			return 1
		}
		bs, err := deps.FetchBootstrapLog(ctx, host, osMode)
		if err != nil {
			out.Fail(err)
			return 1
		}
		return renderBootstrapStatus(out, bs, "")
	}

	// Fallback (or explicit GCP target) to GCP Serial Port 1 console output (works immediately without SSH keys or Tailscale)
	if explicitGCP || env.Get("CLOUD_PROVIDER") != "aws" {
		name := env.Get("GCP_INSTANCE_NAME")
		if flags.Name != "" {
			name = flags.Name
		}
		st, err := deps.GetGCPStatus(ctx, env, name, flags.Zone)
		if err != nil {
			out.Fail(err)
			return 1
		}
		if !st.Exists {
			out.Die(fmt.Sprintf("GCP VM %q does not exist yet — create a VM first", name))
			return 1
		}
		serialRaw, err := deps.GetGCPSerialPortOutput(ctx, env, name, flags.Zone)
		if err != nil {
			out.Fail(err)
			return 1
		}
		ready, failed, lines := parseSerialBootstrapStatus(serialRaw)
		bs := &stream.BootstrapStatus{
			Host:   st.ExternalIP,
			Ready:  ready && !failed,
			Failed: failed,
			Lines:  lines,
		}
		return renderBootstrapStatus(out, bs, "GCP Serial Console")
	}

	// Fallback to AWS EC2 console output when SSH is unavailable.
	st, err := deps.GetAWSStatus(ctx, env)
	if err != nil {
		out.Fail(err)
		return 1
	}
	if !st.Exists {
		out.Die(fmt.Sprintf("AWS VM %q does not exist yet — create a VM first", env.Get("AWS_INSTANCE_NAME")))
		return 1
	}
	if consoleRaw, err := deps.GetAWSConsoleOutput(ctx, st.Region, st.InstanceID); err == nil {
		ready, failed, lines := parseSerialBootstrapStatus(consoleRaw)
		host := st.ExternalIP
		if host == "" {
			host = st.InstanceID
		}
		bs := &stream.BootstrapStatus{
			Host:   host,
			Ready:  ready && !failed,
			Failed: failed,
			Lines:  lines,
		}
		return renderBootstrapStatus(out, bs, "AWS EC2 Console")
	}

	host := resolveActiveHost(ctx, env, deps)
	bs, err := deps.FetchBootstrapLog(ctx, host, osMode)
	if err != nil {
		out.Fail(err)
		return 1
	}
	return renderBootstrapStatus(out, bs, "")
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
		out.Die("usage: cloudrig gcp disk resize <size-gb> [--games|--boot|--name <disk>]")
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
				diskName = args[i+1]
				configKey = ""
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

	c, err := newGCPClient(env)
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
		flags := parseTargetFlags(args[1:])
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
			useTailscale := isDefaultGCPTarget(env, flags.Name, flags.Zone)
			st.TailscaleIP, st.SunshineReady = populateStreamingReadiness(ctx, env, st.ExternalIP, useTailscale, defaultCLIDeps())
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
		flags := parseTargetFlags(args[1:])
		targetName := name
		if flags.Name != "" {
			targetName = flags.Name
		}
		applyGCPTargetZone(c, flags)
		return runStartOrOpenVM(ctx, env, out, startOrOpenVMConfig{
			Open:             sub == "open",
			DisableTailscale: !isDefaultGCPTarget(env, flags.Name, flags.Zone),
			VMLabel:          "GCP VM " + targetName,
			NotExistsMsg:     fmt.Sprintf("GCP instance %q does not exist yet — run `cloudrig gcp init` first", targetName),
			FetchStatus: func(fetchCtx context.Context) (vmStatusSnapshot, error) {
				cur, err := c.GetStatus(fetchCtx, targetName)
				if err != nil {
					return vmStatusSnapshot{}, err
				}
				return vmStatusSnapshot{
					Exists:     cur.Exists,
					Status:     cur.Status,
					ExternalIP: cur.ExternalIP,
					Zone:       cmp.Or(c.Zone, cur.Zone),
				}, nil
			},
			StartVM: func(startCtx context.Context) error { return c.StartInstance(startCtx, targetName) },
			StopVM:  func(stopCtx context.Context) error { return c.StopInstance(stopCtx, targetName) },
			Deps:    defaultCLIDeps(),
		})
	case "stop":
		flags := parseTargetFlags(args[1:])
		targetName := name
		if flags.Name != "" {
			targetName = flags.Name
		}
		if flags.HasZone {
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
		out.OK("gcp-stop", fmt.Sprintf("GCP VM %s stopped in %s", targetName, c.Zone))
		return 0
	case "destroy", "delete":
		flags := parseTargetFlags(args[1:])
		includeResources := flags.IncludeAll
		includeSnapshots := flags.IncludeSnapshots
		targetName := name
		if flags.Name != "" {
			targetName = flags.Name
		}
		if flags.HasZone {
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
		flags := parseTargetFlags(args[2:])
		targetName := name
		if flags.Name != "" {
			targetName = flags.Name
		}
		if flags.HasZone {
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
			flags := parseTargetFlags(args[2:])
			targetName := name
			if flags.Name != "" {
				targetName = flags.Name
			}
			if flags.Zone != "" {
				if strings.EqualFold(flags.Zone, "any") {
					c.Zone = ""
				} else {
					c.Zone = flags.Zone
				}
			}
			sizeGB := env.GetInt("GCP_GAMES_DISK_GB", 100)
			for i := 2; i < len(args); i++ {
				if args[i] == "--size" && i+1 < len(args) {
					parsed, err := strconv.Atoi(strings.TrimSpace(args[i+1]))
					if err != nil || parsed <= 0 {
						out.Die(fmt.Sprintf("invalid disk size %q (expected positive integer GB)", args[i+1]))
						return 1
					}
					sizeGB = parsed
					i++
				}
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
		default:
			out.Die("usage: cloudrig gcp disk [attach [--name <vm-name>] [--zone <zone>] [--size <gb>] | resize <size-gb> [--games|--boot|--name <disk>] | restore <snapshot-name> [--size <gb>]]")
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
			flags := parseTargetFlags(args[2:])
			targetName := name
			if flags.Name != "" {
				targetName = flags.Name
			}
			applyGCPTargetZone(c, flags)
			if c.Zone == "" {
				if _, err := c.ResolveInstanceZone(ctx, targetName); err != nil {
					if _, diskErr := c.ResolveDiskZone(ctx, cloudutil.GamesStorageName(targetName)); diskErr != nil {
						out.Fail(err)
						return 1
					}
				}
			}
			out.Step("gcp-snap", fmt.Sprintf("Creating snapshot of persistent games disk %s in %s...", cloudutil.GamesStorageName(targetName), c.Zone))
			snapName, err := c.CreateGamesSnapshot(ctx, targetName)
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
			out.Die("usage: cloudrig gcp snapshot [list|create|delete <name>]")
			return 1
		}
	case "watchdog":
		flags := parseTargetFlags(args[1:])
		targetName := name
		if flags.Name != "" {
			targetName = flags.Name
		}
		applyGCPTargetZone(c, flags)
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
		out.Die("usage: cloudrig gcp disk restore <snapshot-name> [--size <gb>]")
		return 1
	}
	snapName := strings.TrimSpace(args[2])
	sizeGB, err := parseDiskRestoreSizeFlag(args[3:])
	if err != nil {
		out.Die(err.Error())
		return 1
	}
	if c.Zone == "" {
		if _, err := c.ResolveInstanceZone(ctx, name); err != nil {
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
	out.Step("gcp-disk-restore", fmt.Sprintf("Restoring %s in %s from snapshot %s...", cloudutil.GamesStorageName(name), c.Zone, snapName))
	ref, restoredSizeGB, err := restoreFn(ctx, name, snapName, sizeGB, diskType)
	if err != nil {
		out.Fail(err)
		return 1
	}
	if restoredSizeGB > 0 {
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
		fmt.Printf("AWS Regions: %d | GPU Presets: %d | Instances: %d | Volumes: %d\n",
			len(disc.Regions), len(disc.Presets), len(disc.Instances), len(disc.Disks))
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
	case "status":
		flags := parseTargetFlags(args[1:])
		var (
			st  *aws.InstanceStatus
			err error
		)
		if flags.InstanceID != "" {
			st, err = aws.GetStatusByID(ctx, env.Get("AWS_REGION"), flags.InstanceID)
		} else {
			st, err = aws.GetStatus(ctx, env)
		}
		if err != nil {
			out.Fail(err)
			return 1
		}
		if st.Exists && strings.EqualFold(st.Status, "RUNNING") {
			useTailscale := isDefaultAWSTarget(env, st, flags.InstanceID)
			st.TailscaleIP, st.SunshineReady = populateStreamingReadiness(ctx, env, st.ExternalIP, useTailscale, defaultCLIDeps())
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
		flags := parseTargetFlags(args[1:])
		region := env.Get("AWS_REGION")
		vmLabel := "AWS EC2 VM"
		notExistsMsg := "AWS instance does not exist yet — run `cloudrig aws init` first"
		if flags.InstanceID != "" {
			vmLabel = "AWS EC2 VM " + flags.InstanceID
			notExistsMsg = fmt.Sprintf("AWS instance %q does not exist", flags.InstanceID)
		}
		return runStartOrOpenVM(ctx, env, out, startOrOpenVMConfig{
			Open:         sub == "open",
			VMLabel:      vmLabel,
			NotExistsMsg: notExistsMsg,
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
				label := vmLabel
				if cur.Name != "" {
					label = "AWS EC2 VM " + cur.Name
				}
				return vmStatusSnapshot{
					Exists:           cur.Exists,
					Status:           cur.Status,
					ExternalIP:       cur.ExternalIP,
					VMLabel:          label,
					DisableTailscale: !isDefaultAWSTarget(env, cur, flags.InstanceID),
				}, nil
			},
			StartVM: func(startCtx context.Context) error {
				if flags.InstanceID != "" {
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
			Deps: defaultCLIDeps(),
		})
	case "stop":
		flags := parseTargetFlags(args[1:])
		if flags.MissingInstanceID {
			out.Die("--instance-id requires a valid EC2 instance ID (e.g. i-0123456789abcdef0)")
			return 1
		}
		if flags.HasInstanceID {
			if err := aws.ValidateInstanceID(flags.InstanceID); err != nil {
				out.Fail(err)
				return 1
			}
		}
		out.Step("aws-stop", "Stopping AWS EC2 VM...")
		var stopErr error
		if flags.HasInstanceID {
			stopErr = aws.StopInstanceByID(ctx, env.Get("AWS_REGION"), flags.InstanceID)
		} else {
			stopErr = aws.StopInstance(ctx, env)
		}
		if stopErr != nil {
			out.Fail(stopErr)
			return 1
		}
		out.OK("aws-stop", "AWS EC2 VM stopped")
		return 0
	case "destroy", "delete":
		flags := parseTargetFlags(args[1:])
		if flags.IncludeAll {
			out.Step("aws-destroy", "Terminating AWS EC2 VM and waiting for volumes to detach...")
		} else {
			out.Step("aws-destroy", "Terminating AWS EC2 VM...")
		}
		var delErr error
		if flags.InstanceID != "" {
			delErr = aws.DeleteInstanceByID(ctx, env.Get("AWS_REGION"), flags.InstanceID, flags.IncludeAll)
		} else {
			delErr = aws.DeleteInstance(ctx, env, flags.IncludeAll)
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
	case "watchdog":
		flags := parseTargetFlags(args[1:])
		if flags.InstanceID != "" {
			if err := aws.ValidateInstanceID(flags.InstanceID); err != nil {
				out.Fail(err)
				return 1
			}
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
		out.Die("usage: cloudrig aws [discover|init|status|start|open|stop|destroy|watchdog|quota|spend]")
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
	provider := strings.ToLower(strings.TrimSpace(env.Get("CLOUD_PROVIDER")))
	if provider != "aws" {
		provider = "gcp"
	}
	var customRegions []string

	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch {
		case arg == "--provider" || arg == "-p":
			if i+1 >= len(args) {
				out.Die("usage: cloudrig latency --provider <gcp|aws> [--regions r1,r2,...] [--json]")
				return 1
			}
			i++
			provider = strings.ToLower(strings.TrimSpace(args[i]))
		case strings.HasPrefix(arg, "--provider="):
			provider = strings.ToLower(strings.TrimSpace(strings.TrimPrefix(arg, "--provider=")))
		case arg == "--regions":
			if i+1 >= len(args) {
				out.Die("usage: cloudrig latency --provider <gcp|aws> [--regions r1,r2,...] [--json]")
				return 1
			}
			i++
			for _, r := range strings.Split(args[i], ",") {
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

	if provider != "gcp" && provider != "aws" {
		out.Die(fmt.Sprintf("unsupported provider %q (expected gcp or aws)", provider))
		return 1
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
