package contract_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/skyzea1/cloudrig-slint/internal/aws"
	"github.com/skyzea1/cloudrig-slint/internal/contract"
	"github.com/skyzea1/cloudrig-slint/internal/gcp"
	"github.com/skyzea1/cloudrig-slint/internal/latency"
	"github.com/skyzea1/cloudrig-slint/internal/output"
	"github.com/skyzea1/cloudrig-slint/internal/stream"
)

var updateGolden = flag.Bool("update", false, "regenerate golden fixtures in testdata/contract")

const deterministicTS = "2026-01-01T00:00:00Z"

func goldenDir(t *testing.T) string {
	t.Helper()
	return filepath.Join("..", "..", "testdata", "contract")
}

func assertGolden(t *testing.T, name string, got []byte) {
	t.Helper()
	path := filepath.Join(goldenDir(t), name)
	if *updateGolden {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatalf("mkdir golden dir: %v", err)
		}
		if err := os.WriteFile(path, got, 0o644); err != nil {
			t.Fatalf("write golden %s: %v", name, err)
		}
		return
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read golden %s: %v (run `go test ./internal/contract -update` to regenerate)", name, err)
	}
	// Normalize CRLF on Windows checkouts.
	wantNorm := bytes.ReplaceAll(want, []byte("\r\n"), []byte("\n"))
	gotNorm := bytes.ReplaceAll(got, []byte("\r\n"), []byte("\n"))
	if !bytes.Equal(gotNorm, wantNorm) {
		t.Fatalf("golden fixture %s drifted.\nRun `go test ./internal/contract -update` if this change is intentional.\n--- got ---\n%s\n--- want ---\n%s", name, string(gotNorm), string(wantNorm))
	}
}

func marshalPrintJSON(t *testing.T, v any) []byte {
	t.Helper()
	var buf bytes.Buffer
	out := &output.Out{Stdout: &buf, JSON: true}
	if err := out.PrintJSON(v); err != nil {
		t.Fatalf("PrintJSON(%T): %v", v, err)
	}
	return buf.Bytes()
}

func TestContractMetadataIntegrity(t *testing.T) {
	if contract.EventsVersion != 7 {
		t.Fatalf("EventsVersion = %d, want 7", contract.EventsVersion)
	}

	raw, err := contract.JSON()
	if err != nil {
		t.Fatalf("JSON() error: %v", err)
	}

	var payload contract.Payload
	if err := json.Unmarshal(raw, &payload); err != nil {
		t.Fatalf("unmarshal contract payload: %v", err)
	}
	if payload.EventsVersion != contract.EventsVersion {
		t.Fatalf("payload.EventsVersion = %d, want %d", payload.EventsVersion, contract.EventsVersion)
	}
	if payload.EventsVersion != 7 {
		t.Fatalf("events_version = %d, want 7", payload.EventsVersion)
	}
	if len(payload.ErrorSchema.Fields) < 4 {
		t.Fatalf("error_schema.fields missing or incomplete: %+v", payload.ErrorSchema.Fields)
	}
	seenErrFields := map[string]bool{}
	for _, f := range payload.ErrorSchema.Fields {
		seenErrFields[f.Name] = true
	}
	for _, want := range []string{"code", "category", "hint", "recovery"} {
		if !seenErrFields[want] {
			t.Fatalf("error_schema.fields missing %q; got %v", want, seenErrFields)
		}
	}
	if len(payload.Commands) != 16 {
		t.Fatalf("expected 16 top-level commands, got %d", len(payload.Commands))
	}
	if len(payload.GlobalFlags) == 0 {
		t.Fatalf("expected global_flags to be populated")
	}

	// Verify all 5 NDJSON event types are documented.
	wantEvents := []string{"step", "info", "warn", "error", "end"}
	gotEvents := make([]string, 0, len(payload.Events))
	for _, ev := range payload.Events {
		if ev.Type == "" {
			t.Fatalf("event schema missing type")
		}
		if len(ev.Fields) == 0 {
			t.Fatalf("event schema %q missing fields", ev.Type)
		}
		gotEvents = append(gotEvents, ev.Type)
	}
	if !slices.Equal(gotEvents, wantEvents) {
		t.Fatalf("event schemas = %v, want %v", gotEvents, wantEvents)
	}

	validFlagTypes := map[string]bool{
		"bool":   true,
		"string": true,
		"int":    true,
		"csv":    true,
	}

	validateFlags := func(ctx string, flags []contract.Flag) {
		seen := make(map[string]bool)
		for _, f := range flags {
			if !strings.HasPrefix(f.Name, "-") {
				t.Errorf("%s: flag %q must start with '-'", ctx, f.Name)
			}
			if !validFlagTypes[f.ValueType] {
				t.Errorf("%s: flag %q has invalid value_type %q", ctx, f.Name, f.ValueType)
			}
			if seen[f.Name] {
				t.Errorf("%s: duplicate flag %q", ctx, f.Name)
			}
			seen[f.Name] = true
			for _, a := range f.Aliases {
				if !strings.HasPrefix(a, "-") {
					t.Errorf("%s: flag %q alias %q must start with '-'", ctx, f.Name, a)
				}
				if seen[a] {
					t.Errorf("%s: duplicate flag alias %q", ctx, a)
				}
				seen[a] = true
			}
		}
	}

	validateFlags("global_flags", payload.GlobalFlags)

	var validateCommands func(parentPath []string, cmds []contract.Command)
	validateCommands = func(parentPath []string, cmds []contract.Command) {
		seenNames := make(map[string]bool)
		for _, c := range cmds {
			if len(c.Path) != len(parentPath)+1 {
				t.Errorf("command path %v does not extend parent %v by 1", c.Path, parentPath)
			}
			if !slices.Equal(c.Path[:len(parentPath)], parentPath) {
				t.Errorf("command path %v does not have parent prefix %v", c.Path, parentPath)
			}
			leaf := c.Path[len(c.Path)-1]
			if leaf == "" {
				t.Errorf("empty command leaf in %v", c.Path)
			}
			if seenNames[leaf] {
				t.Errorf("duplicate command %q under %v", leaf, parentPath)
			}
			seenNames[leaf] = true
			for _, alias := range c.Aliases {
				if alias == "" {
					t.Errorf("empty alias on command %v", c.Path)
				}
				if seenNames[alias] {
					t.Errorf("duplicate alias %q under %v", alias, parentPath)
				}
				seenNames[alias] = true
			}
			if strings.TrimSpace(c.Summary) == "" {
				t.Errorf("command %v missing summary", c.Path)
			}
			validateFlags(strings.Join(c.Path, " "), c.Flags)
			if len(c.Subcommands) > 0 {
				validateCommands(c.Path, c.Subcommands)
			}
		}
	}
	validateCommands(nil, payload.Commands)
}

func resolveCommand(cmds []contract.Command, path []string) (contract.Command, bool) {
	if len(path) == 0 {
		return contract.Command{}, false
	}
	for _, c := range cmds {
		leaf := c.Path[len(c.Path)-1]
		if leaf == path[0] || slices.Contains(c.Aliases, path[0]) {
			if len(path) == 1 {
				return c, true
			}
			return resolveCommand(c.Subcommands, path[1:])
		}
	}
	return contract.Command{}, false
}

func hasFlag(flags []contract.Flag, name string) bool {
	for _, f := range flags {
		if f.Name == name || slices.Contains(f.Aliases, name) {
			return true
		}
	}
	return false
}

func TestContractCoversAllGUIInvocations(t *testing.T) {
	payload := contract.Current()

	cases := []struct {
		path  []string
		flags []string
		json  bool
	}{
		{path: []string{"gcp", "status"}, flags: []string{"--name", "--zone"}, json: true},
		{path: []string{"aws", "status"}, flags: []string{"--instance-id"}, json: true},
		{path: []string{"gcp", "discover"}, json: true},
		{path: []string{"aws", "discover"}, json: true},
		{path: []string{"gcp", "quota"}, json: true},
		{path: []string{"aws", "quota"}, json: true},
		{path: []string{"aws", "spend"}, json: true},
		{path: []string{"bootstrap-log"}, flags: []string{"--provider", "--name", "--zone", "--instance-id", "--tailscale-host"}, json: true},
		{path: []string{"logs"}, flags: []string{"--provider", "--name", "--zone", "--instance-id", "--tailscale-host"}, json: true},
		{path: []string{"preflight"}, flags: []string{"--provider", "-p"}, json: true},
		{path: []string{"latency"}, flags: []string{"--provider", "-p", "--regions"}, json: true},
		{path: []string{"deps"}, json: true},
		{path: []string{"moonlight"}, json: true},
		{path: []string{"config", "path"}, json: false},
		{path: []string{"config", "list"}, json: true},
		{path: []string{"config", "set"}, flags: []string{"--stdin"}, json: true},
		{path: []string{"gcp", "create"}, flags: []string{"--on-demand"}, json: true},
		{path: []string{"aws", "create"}, flags: []string{"--on-demand"}, json: true},
		{path: []string{"gcp", "start"}, flags: []string{"--name", "--zone"}, json: true},
		{path: []string{"aws", "start"}, flags: []string{"--instance-id"}, json: true},
		{path: []string{"gcp", "open"}, flags: []string{"--name", "--zone"}, json: true},
		{path: []string{"aws", "open"}, flags: []string{"--instance-id"}, json: true},
		{path: []string{"gcp", "stop"}, flags: []string{"--name", "--zone"}, json: true},
		{path: []string{"aws", "stop"}, flags: []string{"--instance-id"}, json: true},
		{path: []string{"gcp", "destroy"}, flags: []string{"--include-disks", "--include-snapshots", "--all", "--purge", "--name", "--zone"}, json: true},
		{path: []string{"aws", "destroy"}, flags: []string{"--include-disks", "--all", "--purge", "--instance-id"}, json: true},
		{path: []string{"gcp", "image", "create"}, flags: []string{"--name", "--zone", "--image-name"}, json: true},
		{path: []string{"gcp", "disk", "resize"}, flags: []string{"--games", "--boot", "--name", "--zone"}, json: true},
		{path: []string{"gcp", "disk", "restore"}, flags: []string{"--size", "--name", "--zone"}, json: true},
		{path: []string{"gcp", "disk", "delete"}, flags: []string{"--zone"}, json: true},
		{path: []string{"gcp", "snapshot", "create"}, flags: []string{"--name", "--zone", "--disk"}, json: true},
		{path: []string{"gcp", "snapshot", "delete"}, json: true},
		{path: []string{"aws", "disk", "resize"}, json: true},
		{path: []string{"aws", "disk", "delete"}, json: true},
		{path: []string{"aws", "snapshot", "create"}, flags: []string{"--description"}, json: true},
		{path: []string{"aws", "snapshot", "delete"}, json: true},
		{path: []string{"gcp", "watchdog"}, flags: []string{"--name", "--zone", "--sync-limits"}, json: true},
		{path: []string{"aws", "watchdog"}, flags: []string{"--instance-id", "--sync-limits"}, json: true},
		{path: []string{"own", "status"}, json: true},
		{path: []string{"own", "wake"}, json: true},
		{path: []string{"own", "open"}, json: true},
		{path: []string{"own", "pair"}, json: true},
		{path: []string{"pair"}, flags: []string{"--provider", "--name", "--zone", "--instance-id", "--tailscale-host"}, json: true},
		{path: []string{"pair", "status"}, flags: []string{"--provider", "--name", "--zone", "--instance-id", "--tailscale-host"}, json: true},
		{path: []string{"status"}, flags: []string{"--name", "--zone", "--instance-id"}, json: true},
		{path: []string{"open"}, flags: []string{"--name", "--zone", "--instance-id"}, json: true},
		{path: []string{"stop"}, flags: []string{"--name", "--zone", "--instance-id"}, json: true},
		{path: []string{"destroy"}, flags: []string{"--include-disks", "--include-snapshots", "--name", "--zone", "--instance-id"}, json: true},
	}

	for _, tc := range cases {
		cmd, ok := resolveCommand(payload.Commands, tc.path)
		if !ok {
			t.Errorf("GUI command %v is missing from contract Registry", tc.path)
			continue
		}
		if cmd.JSON != tc.json {
			t.Errorf("command %v JSON = %v, want %v", tc.path, cmd.JSON, tc.json)
		}
		for _, fl := range tc.flags {
			if !hasFlag(cmd.Flags, fl) {
				t.Errorf("command %v is missing flag %q in contract", tc.path, fl)
			}
		}
	}
}

func TestGoldenContractFixtures(t *testing.T) {
	t.Run("contract.json", func(t *testing.T) {
		b, err := contract.JSON()
		if err != nil {
			t.Fatalf("contract.JSON(): %v", err)
		}
		assertGolden(t, "contract.json", append(b, '\n'))
	})

	t.Run("gcp_status.json", func(t *testing.T) {
		st := gcp.InstanceStatus{
			Provider:      "gcp",
			Exists:        true,
			Name:          "cloudrig-gcp-l4",
			Project:       "demo-proj",
			Zone:          "asia-southeast1-b",
			MachineType:   "g2-standard-4",
			GPUType:       "nvidia-l4",
			Spot:          true,
			Status:        "RUNNING",
			ExternalIP:    "203.0.113.42",
			InternalIP:    "10.148.0.12",
			TailscaleIP:   "100.64.0.10",
			SunshineReady: true,
			NetworkTier:   "STANDARD",
			EstHourlyUSD:  0.34,
			LastStartTime: deterministicTS,
		}
		assertGolden(t, "gcp_status.json", marshalPrintJSON(t, st))
	})

	t.Run("aws_status.json", func(t *testing.T) {
		st := aws.InstanceStatus{
			Provider:              "aws",
			Exists:                true,
			InstanceID:            "i-0abc1234567890def",
			SpotInstanceRequestID: "sir-0123abcd",
			VolumeIDs:             []string{"vol-0123456789abcdef0"},
			Name:                  "cloudrig-aws-t4",
			Region:                "ap-southeast-1",
			MachineType:           "g4dn.xlarge",
			Spot:                  true,
			Status:                "RUNNING",
			ExternalIP:            "198.51.100.24",
			TailscaleIP:           "100.64.0.20",
			SunshineReady:         true,
			EstHourlyUSD:          0.19,
			LastStartTime:         deterministicTS,
		}
		assertGolden(t, "aws_status.json", marshalPrintJSON(t, st))
	})

	t.Run("gcp_discover.json", func(t *testing.T) {
		disc := gcp.DiscoveryResult{
			Provider: "gcp",
			Projects: []string{"demo-proj"},
			Zones:    []string{"asia-southeast1-a", "asia-southeast1-b"},
			Presets: []gcp.MachinePreset{
				{
					MachineType:     "g2-standard-4",
					GPUType:         "nvidia-l4",
					GPULabel:        "NVIDIA L4 (24 GB VRAM)",
					BuiltInGPU:      true,
					GPUCount:        1,
					GPUCountLabel:   "1",
					MaxGPUCount:     1,
					GPUSpotHour:     0.22,
					VCPU:            4,
					RAMGB:           16,
					EstSpotHour:     0.34,
					EstOnDemandHour: 0.84,
					LivePrice:       true,
					InZone:          true,
					Zones:           []string{"asia-southeast1-a", "asia-southeast1-b"},
					Description:     "L4 24GB — 1440p/4K Ultra",
				},
			},
			Instances: []gcp.VMInfo{
				{
					Name:        "cloudrig-gcp-l4",
					Zone:        "asia-southeast1-b",
					Status:      "RUNNING",
					MachineType: "g2-standard-4",
					GPUType:     "nvidia-l4",
					ExternalIP:  "203.0.113.42",
					Spot:        true,
				},
			},
			Disks: []gcp.DiskInfo{
				{
					Name:   "cloudrig-gcp-l4-games",
					Zone:   "asia-southeast1-b",
					SizeGB: "200",
					Type:   "pd-balanced",
					Status: "READY",
					InUse:  true,
				},
			},
			Snapshots: []gcp.SnapshotInfo{
				{
					Name:       "cloudrig-gcp-l4-games-20260101",
					Status:     "READY",
					DiskSizeGB: "200",
					StorageMB:  48210,
					CreatedAt:  deterministicTS,
					SourceDisk: "cloudrig-gcp-l4-games",
				},
			},
			Firewalls: []gcp.FirewallInfo{
				{
					Name:    "cloudrig-sunshine",
					Network: "default",
					Ports:   "tcp:47984-47990,udp:47998-48010",
				},
			},
			Schedules: []gcp.ScheduleInfo{
				{
					Name:     "cloudrig-gcp-l4-daily-stop",
					Region:   "asia-southeast1",
					Schedule: "0 3 * * *",
					TimeZone: "Asia/Kuala_Lumpur",
				},
			},
			USDToMYR:    4.45,
			LivePricing: true,
			Warnings:    []string{"Sample non-fatal discovery notice"},
		}
		assertGolden(t, "gcp_discover.json", marshalPrintJSON(t, disc))
	})

	t.Run("aws_discover.json", func(t *testing.T) {
		disc := aws.DiscoveryResult{
			Provider: "aws",
			Regions:  []string{"ap-southeast-1", "us-east-1"},
			Presets: []aws.MachineOption{
				{
					MachineType:     "g4dn.xlarge",
					GPULabel:        "NVIDIA T4 (16 GB VRAM, 4 vCPU / 16 GB)",
					GPUCount:        1,
					VCPU:            4,
					RAMGB:           16,
					EstSpotHour:     0.19,
					EstOnDemandHour: 0.74,
					LivePrice:       true,
					InRegion:        true,
				},
			},
			Instances: []aws.VMInfo{
				{
					Name:        "cloudrig-aws-t4",
					InstanceID:  "i-0abc1234567890def",
					Status:      "RUNNING",
					MachineType: "g4dn.xlarge",
					ExternalIP:  "198.51.100.24",
					Spot:        true,
				},
			},
			Disks: []aws.DiskInfo{
				{
					Name:   "vol-0123456789abcdef0",
					SizeGB: "150",
					Type:   "gp3",
					Status: "in-use",
				},
			},
			USDToMYR: 4.45,
			Warnings: []string{"Sample AWS discovery warning"},
		}
		assertGolden(t, "aws_discover.json", marshalPrintJSON(t, disc))
	})

	t.Run("gcp_quota.json", func(t *testing.T) {
		rep := gcp.QuotaReport{
			Provider: "gcp",
			Project:  "demo-proj",
			Region:   "asia-southeast1",
			AllOK:    true,
			Quotas: []gcp.QuotaItem{
				{
					Metric:    "GPUS_ALL_REGIONS",
					Scope:     "global",
					Limit:     2,
					Usage:     1,
					Available: 1,
					OK:        true,
					Note:      "Required >= 1 for any GPU VM in any region",
				},
				{
					Metric:    "PREEMPTIBLE_NVIDIA_L4_GPUS",
					Scope:     "asia-southeast1",
					Limit:     1,
					Usage:     0,
					Available: 1,
					OK:        true,
					Note:      "Spot L4 (g2-standard-*)",
				},
			},
			ConsoleURL: "https://console.cloud.google.com/iam-admin/quotas?project=demo-proj",
			Warnings:   []string{"Sample quota note"},
		}
		assertGolden(t, "gcp_quota.json", marshalPrintJSON(t, rep))
	})

	t.Run("aws_quota.json", func(t *testing.T) {
		rep := aws.QuotaReport{
			Provider: "aws",
			Region:   "ap-southeast-1",
			AllOK:    true,
			Quotas: []aws.QuotaItem{
				{
					Code:  "L-3819A6DF",
					Name:  "All G and VT Spot Instance Requests",
					Limit: 8,
					Unit:  "vCPUs",
					OK:    true,
					Note:  "Required >= 4 vCPUs for g4dn.xlarge Spot",
				},
			},
			ConsoleURL: "https://ap-southeast-1.console.aws.amazon.com/servicequotas/home/services/ec2/quotas",
			Warnings:   []string{"Sample AWS quota note"},
		}
		assertGolden(t, "aws_quota.json", marshalPrintJSON(t, rep))
	})

	t.Run("aws_spend.json", func(t *testing.T) {
		rep := aws.SpendReport{
			Provider:    "aws",
			PeriodStart: "2026-01-01",
			PeriodEnd:   "2026-01-15",
			TotalUSD:    12.34,
			TotalMYR:    54.91,
			FXRate:      4.45,
			Available:   true,
			Note:        "Unblended MTD spend",
			ConsoleURL:  "https://console.aws.amazon.com/billing/home#/",
		}
		assertGolden(t, "aws_spend.json", marshalPrintJSON(t, rep))
	})

	t.Run("latency.json", func(t *testing.T) {
		rep := latency.Report{
			Provider:          "gcp",
			RecommendedRegion: "asia-southeast1",
			RecommendedMs:     18,
			MeasuredAt:        deterministicTS,
			DurationMs:        420,
			Regions: []latency.RegionResult{
				{
					Region:    "asia-southeast1",
					Endpoint:  "storage.asia-southeast1.rep.googleapis.com:443",
					Reachable: true,
					MedianMs:  18,
					SamplesMs: []int{17, 18, 21},
				},
				{
					Region:    "asia-east1",
					Endpoint:  "storage.asia-east1.rep.googleapis.com:443",
					Reachable: false,
					MedianMs:  0,
					Error:     "i/o timeout",
				},
			},
		}
		assertGolden(t, "latency.json", marshalPrintJSON(t, rep))
	})

	t.Run("deps.json", func(t *testing.T) {
		deps := []stream.DepStatus{
			{
				Name:      "moonlight",
				Installed: true,
				Path:      `C:\Program Files\Moonlight Game Streaming\Moonlight.exe`,
				Required:  "Game streaming client",
			},
			{
				Name:      "aws",
				Installed: false,
				Broken:    true,
				Error:     "aws CLI exited with status 1",
				Required:  "AWS EC2 Spot provider",
			},
		}
		assertGolden(t, "deps.json", marshalPrintJSON(t, deps))
	})

	t.Run("bootstrap_status.json", func(t *testing.T) {
		bs := stream.BootstrapStatus{
			Host:   "100.64.0.10",
			Ready:  true,
			Failed: false,
			Lines: []string{
				"[cloudrig] Installing NVIDIA driver and Sunshine...",
				"[cloudrig] Bootstrap complete",
			},
		}
		assertGolden(t, "bootstrap_status.json", marshalPrintJSON(t, bs))
	})

	t.Run("config_list.json", func(t *testing.T) {
		cfg := map[string]string{
			"CLOUD_PROVIDER":    "gcp",
			"GAME_RES":          "auto",
			"GCP_INSTANCE_NAME": "cloudrig-gcp-l4",
			"GCP_PROJECT":       "demo-proj",
			"GCP_ZONE":          "asia-southeast1-b",
		}
		assertGolden(t, "config_list.json", marshalPrintJSON(t, cfg))
	})

	t.Run("gcp_snapshots.json", func(t *testing.T) {
		snaps := []gcp.SnapshotInfo{
			{
				Name:       "cloudrig-gcp-l4-games-20260101",
				Status:     "READY",
				DiskSizeGB: "200",
				StorageMB:  48210,
				CreatedAt:  deterministicTS,
				SourceDisk: "cloudrig-gcp-l4-games",
			},
		}
		assertGolden(t, "gcp_snapshots.json", marshalPrintJSON(t, snaps))
	})

	t.Run("ndjson_events.jsonl", func(t *testing.T) {
		var buf bytes.Buffer
		out := &output.Out{Stderr: &buf, JSON: true}
		out.Step("vm-start", "Starting GCP VM...")
		out.OK("vm-start", "GCP VM is running")
		out.Info("Checking Tailscale peer connectivity")
		out.Warn("Quota nearly exhausted")
		out.Fail(errors.New("transient SSH error"))
		out.Die("Instance not found")
		out.End(0)

		rawLines := strings.Split(strings.TrimSpace(buf.String()), "\n")
		if len(rawLines) != 7 {
			t.Fatalf("expected 7 NDJSON event lines, got %d", len(rawLines))
		}

		// Validate every emitted event line has a valid RFC3339 timestamp, then
		// normalize ts deterministically for golden comparison.
		type rawEvent struct {
			T     string `json:"t"`
			ID    string `json:"id,omitempty"`
			State string `json:"state,omitempty"`
			Text  string `json:"text,omitempty"`
			RC    *int   `json:"rc,omitempty"`
			TS    string `json:"ts"`
		}
		var normalized bytes.Buffer
		for i, line := range rawLines {
			var ev rawEvent
			if err := json.Unmarshal([]byte(line), &ev); err != nil {
				t.Fatalf("line %d invalid JSON: %v", i+1, err)
			}
			if _, err := time.Parse(time.RFC3339, ev.TS); err != nil {
				t.Fatalf("line %d invalid RFC3339 ts %q: %v", i+1, ev.TS, err)
			}
			ev.TS = deterministicTS
			b, err := json.Marshal(ev)
			if err != nil {
				t.Fatalf("marshal normalized event %d: %v", i+1, err)
			}
			normalized.Write(b)
			normalized.WriteByte('\n')
		}
		assertGolden(t, "ndjson_events.jsonl", normalized.Bytes())
	})
}
