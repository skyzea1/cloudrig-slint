// Package contract defines the command registry and NDJSON event version
// shared between the Go CLI backend and the Rust Slint Windows frontend.
package contract

import "encoding/json"

// EventsVersion is the NDJSON event stream version on stderr.
const EventsVersion = 7

// ErrorField describes one structured NDJSON v7 error metadata field.
type ErrorField struct {
	Name        string `json:"name"`
	Type        string `json:"type"`
	Optional    bool   `json:"optional"`
	Description string `json:"description"`
}

// ErrorEnvelopeSchema documents the structured error metadata fields emitted
// on NDJSON v7 `error` and `warn` events.
type ErrorEnvelopeSchema struct {
	Events     []string     `json:"events"`
	Categories []string     `json:"categories"`
	Fields     []ErrorField `json:"fields"`
}

// ErrorSchema describes the NDJSON v7 structured error envelope fields.
var ErrorSchema = ErrorEnvelopeSchema{
	Events:     []string{"error", "warn"},
	Categories: []string{"capacity", "quota", "auth", "tool", "network", "pairing", "bootstrap", "timeout"},
	Fields: []ErrorField{
		{
			Name:        "code",
			Type:        "string",
			Optional:    true,
			Description: "Stable machine-readable error code (e.g. GCP_AUTH_EXPIRED, SPOT_STOCKOUT, SSH_CONNECT_FAILED).",
		},
		{
			Name:        "category",
			Type:        "string",
			Optional:    true,
			Description: "High-level failure domain such as auth, capacity, quota, tool, network, pairing, bootstrap, or timeout.",
		},
		{
			Name:        "hint",
			Type:        "string",
			Optional:    true,
			Description: "Actionable, secret-redacted recovery guidance suitable for display in CLI or GUI hint banners.",
		},
		{
			Name:        "recovery",
			Type:        "string",
			Optional:    true,
			Description: "Structured recovery strategy identifier (e.g. spot_stockout, refresh_gcp_auth, check_bootstrap, retry_pair).",
		},
	},
}

// Flag describes a CLI flag accepted globally or by a specific command.
type Flag struct {
	Name        string   `json:"name"`
	Aliases     []string `json:"aliases,omitempty"`
	ValueType   string   `json:"value_type"`
	Description string   `json:"description,omitempty"`
}

// Arg describes a positional argument accepted by a CLI command.
type Arg struct {
	Name        string `json:"name"`
	Required    bool   `json:"required,omitempty"`
	Variadic    bool   `json:"variadic,omitempty"`
	Description string `json:"description,omitempty"`
}

// EventField describes a single field in an NDJSON stderr event payload.
type EventField struct {
	Name        string `json:"name"`
	Type        string `json:"type"`
	Required    bool   `json:"required,omitempty"`
	Description string `json:"description,omitempty"`
}

// EventSchema describes one NDJSON stderr event emitted by internal/output.
type EventSchema struct {
	Type        string       `json:"type"`
	Description string       `json:"description,omitempty"`
	Fields      []EventField `json:"fields"`
}

// Command describes one CLI command or subcommand supported by cloudrig.
type Command struct {
	Path        []string  `json:"path"`
	Aliases     []string  `json:"aliases,omitempty"`
	Summary     string    `json:"summary"`
	JSON        bool      `json:"json"`
	OutputType  string    `json:"output_type,omitempty"`
	Flags       []Flag    `json:"flags,omitempty"`
	Args        []Arg     `json:"args,omitempty"`
	Subcommands []Command `json:"subcommands,omitempty"`
}

// Payload is the serialized contract emitted by `cloudrig --contract`.
type Payload struct {
	EventsVersion int                 `json:"events_version"`
	GlobalFlags   []Flag              `json:"global_flags"`
	Events        []EventSchema       `json:"events"`
	Commands      []Command           `json:"commands"`
	ErrorSchema   ErrorEnvelopeSchema `json:"error_schema"`
}

var (
	flagName = Flag{
		Name:        "--name",
		ValueType:   "string",
		Description: "Target GCP VM or disk name override",
	}
	flagZone = Flag{
		Name:        "--zone",
		ValueType:   "string",
		Description: "Target GCP zone override",
	}
	flagInstanceID = Flag{
		Name:        "--instance-id",
		ValueType:   "string",
		Description: "Target AWS EC2 instance ID override",
	}
	flagImageName = Flag{
		Name:        "--image-name",
		ValueType:   "string",
		Description: "Custom GCP image name override",
	}
	flagIncludeDisks = Flag{
		Name:        "--include-disks",
		Aliases:     []string{"--all", "--purge"},
		ValueType:   "bool",
		Description: "Also delete persistent disks/volumes, snapshots, and daily stop schedules",
	}
	flagOnDemand = Flag{
		Name:        "--on-demand",
		ValueType:   "bool",
		Description: "Provision a standard On-Demand VM instead of Spot",
	}
	flagProvider = Flag{
		Name:        "--provider",
		Aliases:     []string{"-p"},
		ValueType:   "string",
		Description: "Cloud provider override (gcp or aws)",
	}
	flagDisk = Flag{
		Name:        "--disk",
		ValueType:   "string",
		Description: "Target persistent disk name override",
	}
	flagTailscaleHost = Flag{
		Name:        "--tailscale-host",
		ValueType:   "string",
		Description: "Target Tailscale hostname override",
	}
	flagIncludeSnapshots = Flag{
		Name:        "--include-snapshots",
		ValueType:   "bool",
		Description: "Also delete global disk snapshots during destroy",
	}
	flagSyncLimits = Flag{
		Name:        "--sync-limits",
		ValueType:   "bool",
		Description: "Sync Layer 2 watchdog idle and max-session limits to cloud instance metadata",
	}
	flagOverrideBudget = Flag{
		Name:        "--override-budget",
		ValueType:   "bool",
		Description: "Bypass monthly spend budget cap enforcement for this start/open invocation",
	}
)

// GlobalFlags lists flags parsed before command dispatch in cmd/cloudrig/main.go.
var GlobalFlags = []Flag{
	{
		Name:        "--json",
		ValueType:   "bool",
		Description: "Emit structured JSON on stdout and NDJSON progress events on stderr",
	},
	{
		Name:        "--version",
		ValueType:   "bool",
		Description: "Print CLI version and NDJSON events version",
	},
	{
		Name:        "--contract",
		ValueType:   "bool",
		Description: "Print structured JSON command, flag, and NDJSON event contract",
	},
	{
		Name:        "--help",
		Aliases:     []string{"-h"},
		ValueType:   "bool",
		Description: "Show available commands",
	},
}

// EventSchemas documents every NDJSON event type emitted on stderr by internal/output.
var EventSchemas = []EventSchema{
	{
		Type:        "step",
		Description: "Named stage progress update (running or ok)",
		Fields: []EventField{
			{Name: "t", Type: "string", Required: true, Description: "Event type ('step')"},
			{Name: "id", Type: "string", Required: true, Description: "Stage identifier"},
			{Name: "state", Type: "string", Required: true, Description: "Stage state ('running' or 'ok')"},
			{Name: "text", Type: "string", Required: true, Description: "Human-readable progress text"},
			{Name: "ts", Type: "string", Required: true, Description: "UTC RFC3339 timestamp"},
		},
	},
	{
		Type:        "info",
		Description: "Informational message",
		Fields: []EventField{
			{Name: "t", Type: "string", Required: true, Description: "Event type ('info')"},
			{Name: "text", Type: "string", Required: true, Description: "Informational message text"},
			{Name: "ts", Type: "string", Required: true, Description: "UTC RFC3339 timestamp"},
		},
	},
	{
		Type:        "warn",
		Description: "Non-fatal warning message",
		Fields: []EventField{
			{Name: "t", Type: "string", Required: true, Description: "Event type ('warn')"},
			{Name: "text", Type: "string", Required: true, Description: "Warning message text"},
			{Name: "code", Type: "string", Required: false, Description: "Stable machine-readable diagnostic code"},
			{Name: "category", Type: "string", Required: false, Description: "High-level failure domain"},
			{Name: "hint", Type: "string", Required: false, Description: "Actionable, secret-redacted recovery guidance"},
			{Name: "recovery", Type: "string", Required: false, Description: "Structured recovery strategy identifier"},
			{Name: "detail", Type: "string", Required: false, Description: "Optional bounded diagnostic detail"},
			{Name: "ts", Type: "string", Required: true, Description: "UTC RFC3339 timestamp"},
		},
	},
	{
		Type:        "error",
		Description: "Error or fatal diagnostic message",
		Fields: []EventField{
			{Name: "t", Type: "string", Required: true, Description: "Event type ('error')"},
			{Name: "text", Type: "string", Required: true, Description: "Error message text"},
			{Name: "code", Type: "string", Required: false, Description: "Stable machine-readable diagnostic code"},
			{Name: "category", Type: "string", Required: false, Description: "High-level failure domain"},
			{Name: "hint", Type: "string", Required: false, Description: "Actionable, secret-redacted recovery guidance"},
			{Name: "recovery", Type: "string", Required: false, Description: "Structured recovery strategy identifier"},
			{Name: "detail", Type: "string", Required: false, Description: "Optional bounded diagnostic detail"},
			{Name: "ts", Type: "string", Required: true, Description: "UTC RFC3339 timestamp"},
		},
	},
	{
		Type:        "end",
		Description: "Final command exit status event",
		Fields: []EventField{
			{Name: "t", Type: "string", Required: true, Description: "Event type ('end')"},
			{Name: "rc", Type: "int", Required: true, Description: "Process exit code"},
			{Name: "ts", Type: "string", Required: true, Description: "UTC RFC3339 timestamp"},
		},
	},
}

// Registry lists every top-level command exposed by cloudrig along with its
// subcommands, aliases, flags, positional arguments, and JSON output types.
var Registry = []Command{
	{
		Path:    []string{"gcp"},
		Summary: "GCP Compute Engine Spot GPU box: discover, init, start, stop, status, destroy, test, disk, snapshot, watchdog, machines, regions, quota, spend",
		JSON:    true,
		Subcommands: []Command{
			{
				Path:       []string{"gcp", "discover"},
				Summary:    "Discover GCP projects, zones, GPU presets, live Spot prices, VMs, disks, snapshots, firewalls, and schedules",
				JSON:       true,
				OutputType: "gcp.DiscoveryResult",
			},
			{
				Path:       []string{"gcp", "machines"},
				Summary:    "List discovered GCP GPU machine presets",
				JSON:       true,
				OutputType: "[]gcp.MachinePreset",
			},
			{
				Path:       []string{"gcp", "regions"},
				Summary:    "List discovered GCP zones",
				JSON:       true,
				OutputType: "[]string",
			},
			{
				Path:       []string{"gcp", "quota"},
				Summary:    "Check live GCP global and regional GPU quotas",
				JSON:       true,
				OutputType: "gcp.QuotaReport",
			},
			{
				Path:       []string{"gcp", "spend"},
				Summary:    "Estimate GCP month-to-date compute and persistent storage spend from the local ledger",
				JSON:       true,
				OutputType: "ledger.SpendReport",
			},
			{
				Path:    []string{"gcp", "test"},
				Summary: "Test GCP authentication and configured zone/region",
				JSON:    true,
			},
			{
				Path:       []string{"gcp", "status"},
				Summary:    "Show GCP VM status and streaming readiness",
				JSON:       true,
				OutputType: "gcp.InstanceStatus",
				Flags:      []Flag{flagName, flagZone},
			},
			{
				Path:    []string{"gcp", "init"},
				Aliases: []string{"create"},
				Summary: "Create a GCP Spot or On-Demand GPU VM",
				JSON:    true,
				Flags:   []Flag{flagOnDemand},
			},
			{
				Path:    []string{"gcp", "start"},
				Summary: "Start a stopped GCP GPU VM",
				JSON:    true,
				Flags:   []Flag{flagName, flagZone, flagOverrideBudget},
			},
			{
				Path:    []string{"gcp", "open"},
				Summary: "Start the GCP GPU VM if stopped and launch Moonlight",
				JSON:    true,
				Flags:   []Flag{flagName, flagZone, flagOverrideBudget},
			},
			{
				Path:    []string{"gcp", "stop"},
				Summary: "Stop a running GCP GPU VM to halt GPU billing",
				JSON:    true,
				Flags:   []Flag{flagName, flagZone},
			},
			{
				Path:    []string{"gcp", "destroy"},
				Aliases: []string{"delete"},
				Summary: "Delete a GCP GPU VM (optionally including persistent games disk, snapshots, and schedule)",
				JSON:    true,
				Flags:   []Flag{flagIncludeDisks, flagIncludeSnapshots, flagName, flagZone},
			},
			{
				Path:    []string{"gcp", "image"},
				Summary: "Manage reusable GCP custom VM images",
				JSON:    true,
				Subcommands: []Command{
					{
						Path:    []string{"gcp", "image", "create"},
						Summary: "Stop VM if running and bake a reusable GCP custom image from its boot disk",
						JSON:    true,
						Flags:   []Flag{flagName, flagZone, flagImageName},
					},
				},
			},
			{
				Path:    []string{"gcp", "disk"},
				Summary: "Attach, resize, restore, or delete GCP persistent disks",
				JSON:    true,
				Subcommands: []Command{
					{
						Path:    []string{"gcp", "disk", "attach"},
						Summary: "Attach the persistent games disk to a GCP VM",
						JSON:    true,
						Flags: []Flag{
							flagName,
							flagZone,
							{Name: "--size", ValueType: "int", Description: "Optional disk size in GB when creating a new disk"},
						},
					},
					{
						Path:    []string{"gcp", "disk", "resize"},
						Summary: "Grow a GCP persistent disk to a new size in GB",
						JSON:    true,
						Args: []Arg{
							{Name: "size-gb", Required: true, Description: "New disk size in GB"},
						},
						Flags: []Flag{
							{Name: "--games", ValueType: "bool", Description: "Target the persistent games disk (default)"},
							{Name: "--boot", ValueType: "bool", Description: "Target the VM boot disk"},
							flagName,
							flagZone,
						},
					},
					{
						Path:    []string{"gcp", "disk", "restore"},
						Summary: "Restore the persistent games disk from a snapshot",
						JSON:    true,
						Args: []Arg{
							{Name: "snapshot-name", Required: true, Description: "Snapshot name to restore from"},
						},
						Flags: []Flag{
							{Name: "--size", ValueType: "int", Description: "Optional restored disk size in GB"},
							flagName,
							flagZone,
						},
					},
					{
						Path:    []string{"gcp", "disk", "delete"},
						Summary: "Delete an unattached GCP persistent disk",
						JSON:    true,
						Args: []Arg{
							{Name: "disk-name", Required: true, Description: "Persistent disk name to delete"},
						},
						Flags: []Flag{flagZone},
					},
				},
			},
			{
				Path:    []string{"gcp", "snapshot"},
				Summary: "List, create, or delete GCP persistent disk snapshots",
				JSON:    true,
				Subcommands: []Command{
					{
						Path:       []string{"gcp", "snapshot", "list"},
						Summary:    "List GCP disk snapshots",
						JSON:       true,
						OutputType: "[]gcp.SnapshotInfo",
					},
					{
						Path:    []string{"gcp", "snapshot", "create"},
						Summary: "Create a snapshot of the persistent games disk",
						JSON:    true,
						Flags:   []Flag{flagName, flagZone, flagDisk},
					},
					{
						Path:    []string{"gcp", "snapshot", "delete"},
						Summary: "Delete a GCP disk snapshot",
						JSON:    true,
						Args: []Arg{
							{Name: "snapshot-name", Required: true, Description: "Snapshot name to delete"},
						},
					},
				},
			},
			{
				Path:    []string{"gcp", "watchdog"},
				Summary: "Attach GCP cloud-side daily stop schedule or sync Layer 2 watchdog limits",
				JSON:    true,
				Flags:   []Flag{flagName, flagZone, flagSyncLimits},
			},
		},
	},
	{
		Path:    []string{"aws"},
		Summary: "AWS EC2 Spot GPU box: discover, init, start, stop, status, destroy, test, disk, snapshot, watchdog, quota, spend",
		JSON:    true,
		Subcommands: []Command{
			{
				Path:       []string{"aws", "discover"},
				Summary:    "Discover AWS regions, GPU instance presets, live Spot prices, EC2 instances, and EBS volumes",
				JSON:       true,
				OutputType: "aws.DiscoveryResult",
			},
			{
				Path:       []string{"aws", "quota"},
				Summary:    "Check live AWS EC2 GPU service quotas",
				JSON:       true,
				OutputType: "aws.QuotaReport",
			},
			{
				Path:       []string{"aws", "spend"},
				Summary:    "Fetch AWS month-to-date unblended spend from Cost Explorer",
				JSON:       true,
				OutputType: "aws.SpendReport",
			},
			{
				Path:    []string{"aws", "test"},
				Summary: "Test AWS authentication and configured region",
				JSON:    true,
			},
			{
				Path:       []string{"aws", "status"},
				Summary:    "Show AWS EC2 instance status and streaming readiness",
				JSON:       true,
				OutputType: "aws.InstanceStatus",
				Flags:      []Flag{flagInstanceID},
			},
			{
				Path:    []string{"aws", "init"},
				Aliases: []string{"create"},
				Summary: "Launch an AWS EC2 Spot or On-Demand GPU instance",
				JSON:    true,
				Flags:   []Flag{flagOnDemand},
			},
			{
				Path:    []string{"aws", "start"},
				Summary: "Start a stopped AWS EC2 GPU instance",
				JSON:    true,
				Flags:   []Flag{flagInstanceID, flagOverrideBudget},
			},
			{
				Path:    []string{"aws", "open"},
				Summary: "Start the AWS EC2 GPU instance if stopped and launch Moonlight",
				JSON:    true,
				Flags:   []Flag{flagInstanceID, flagOverrideBudget},
			},
			{
				Path:    []string{"aws", "stop"},
				Summary: "Stop a running AWS EC2 GPU instance to halt GPU billing",
				JSON:    true,
				Flags:   []Flag{flagInstanceID},
			},
			{
				Path:    []string{"aws", "destroy"},
				Aliases: []string{"delete"},
				Summary: "Terminate an AWS EC2 GPU instance (optionally deleting related EBS volumes)",
				JSON:    true,
				Flags:   []Flag{flagIncludeDisks, flagInstanceID},
			},
			{
				Path:    []string{"aws", "disk"},
				Aliases: []string{"volume"},
				Summary: "Resize or delete AWS EBS volumes",
				JSON:    true,
				Subcommands: []Command{
					{
						Path:    []string{"aws", "disk", "resize"},
						Summary: "Grow an AWS EBS volume to a new size in GB",
						JSON:    true,
						Args: []Arg{
							{Name: "volume-id", Required: true, Description: "EBS volume ID to resize"},
							{Name: "size-gb", Required: true, Description: "New volume size in GB"},
						},
					},
					{
						Path:    []string{"aws", "disk", "delete"},
						Summary: "Delete an unattached AWS EBS volume",
						JSON:    true,
						Args: []Arg{
							{Name: "volume-id", Required: true, Description: "EBS volume ID to delete"},
						},
					},
				},
			},
			{
				Path:    []string{"aws", "snapshot"},
				Summary: "List, create, or delete AWS EBS snapshots",
				JSON:    true,
				Subcommands: []Command{
					{
						Path:       []string{"aws", "snapshot", "list"},
						Summary:    "List AWS EBS snapshots",
						JSON:       true,
						OutputType: "[]aws.SnapshotInfo",
					},
					{
						Path:    []string{"aws", "snapshot", "create"},
						Summary: "Create an EBS snapshot of a volume",
						JSON:    true,
						Args: []Arg{
							{Name: "volume-id", Required: true, Description: "EBS volume ID to snapshot"},
						},
						Flags: []Flag{
							{Name: "--description", ValueType: "string", Description: "Optional snapshot description"},
						},
					},
					{
						Path:    []string{"aws", "snapshot", "delete"},
						Summary: "Delete an AWS EBS snapshot",
						JSON:    true,
						Args: []Arg{
							{Name: "snapshot-id", Required: true, Description: "EBS snapshot ID to delete"},
						},
					},
				},
			},
			{
				Path:    []string{"aws", "watchdog"},
				Summary: "Arm AWS EventBridge Scheduler daily stop schedule or sync Layer 2 watchdog limits",
				JSON:    true,
				Flags:   []Flag{flagInstanceID, flagSyncLimits},
			},
		},
	},
	{
		Path:       []string{"preflight"},
		Summary:    "verify cloud credentials, TAILSCALE_AUTH_KEY, local Tailscale login, and Moonlight readiness (--provider gcp|aws [--json])",
		JSON:       true,
		OutputType: "preflight.Report",
		Flags:      []Flag{flagProvider},
	},
	{
		Path:       []string{"latency"},
		Summary:    "measure TCP round-trip latency across GCP or AWS regions (--provider gcp|aws [--regions r1,r2] [--json])",
		JSON:       true,
		OutputType: "latency.Report",
		Flags: []Flag{
			{
				Name:        "--provider",
				Aliases:     []string{"-p"},
				ValueType:   "string",
				Description: "Cloud provider to probe (gcp or aws)",
			},
			{
				Name:        "--regions",
				ValueType:   "csv",
				Description: "Comma-separated list of regions to probe",
			},
		},
		Args: []Arg{
			{Name: "provider", Required: false, Description: "Optional positional provider override (gcp or aws)"},
		},
	},
	{
		Path:    []string{"own"},
		Summary: "stream to your own home PC / server via Tailscale or LAN (zero cloud cost): status, wake, open, pair",
		JSON:    true,
		Subcommands: []Command{
			{
				Path:       []string{"own", "status"},
				Summary:    "Show Own PC host resolution, reachability, and zero-cost billing note",
				JSON:       true,
				OutputType: "own.Status",
			},
			{
				Path:    []string{"own", "wake"},
				Summary: "Send a Wake-on-LAN magic packet to your Own PC and wait for readiness",
				JSON:    true,
			},
			{
				Path:    []string{"own", "open"},
				Aliases: []string{"start"},
				Summary: "Launch Moonlight against your Own PC over Tailscale or LAN",
				JSON:    true,
			},
			{
				Path:    []string{"own", "pair"},
				Summary: "Submit a 4-digit Moonlight pairing PIN to Sunshine on your Own PC",
				JSON:    true,
				Args: []Arg{
					{Name: "pin", Required: true, Description: "4-digit Moonlight pairing PIN"},
				},
			},
		},
	},
	{
		Path:       []string{"status"},
		Summary:    "show status of the active cloud provider (GCP or AWS)",
		JSON:       true,
		OutputType: "gcp.InstanceStatus|aws.InstanceStatus",
		Flags:      []Flag{flagName, flagZone, flagInstanceID},
	},
	{
		Path:    []string{"open"},
		Summary: "start the active cloud box if stopped and launch Moonlight (auto-stops on exit when enabled)",
		JSON:    true,
		Flags:   []Flag{flagName, flagZone, flagInstanceID},
	},
	{
		Path:    []string{"stop"},
		Summary: "stop the active cloud box to halt GPU billing",
		JSON:    true,
		Flags:   []Flag{flagName, flagZone, flagInstanceID},
	},
	{
		Path:    []string{"destroy"},
		Summary: "delete the active cloud box (keeps persistent GCP games disk)",
		JSON:    true,
		Flags:   []Flag{flagIncludeDisks, flagIncludeSnapshots, flagName, flagZone, flagInstanceID},
	},
	{
		Path:    []string{"pair"},
		Summary: "submit a 4-digit Moonlight pairing PIN or check Sunshine pairing status ([--provider gcp|aws] <PIN> | status)",
		JSON:    true,
		Flags:   []Flag{flagProvider, flagName, flagZone, flagInstanceID, flagTailscaleHost},
		Args: []Arg{
			{Name: "pin", Required: false, Description: "4-digit Moonlight pairing PIN"},
		},
		Subcommands: []Command{
			{
				Path:       []string{"pair", "status"},
				Summary:    "Check whether Moonlight is already paired with Sunshine on the target host",
				JSON:       true,
				OutputType: "stream.PairingStatus",
				Flags:      []Flag{flagProvider, flagName, flagZone, flagInstanceID, flagTailscaleHost},
			},
		},
	},
	{
		Path:    []string{"moonlight"},
		Summary: "open the Moonlight desktop app without starting a stream",
		JSON:    true,
	},
	{
		Path:       []string{"logs"},
		Aliases:    []string{"bootstrap-log"},
		Summary:    "fetch live bootstrap status and recent /var/log/cloudrig-bootstrap.log over SSH ([--provider gcp|aws] [--json])",
		JSON:       true,
		OutputType: "stream.BootstrapStatus",
		Flags:      []Flag{flagProvider, flagName, flagZone, flagInstanceID, flagTailscaleHost},
	},
	{
		Path:    []string{"ssh"},
		Summary: "open an interactive SSH session to the cloud box over Tailscale",
		JSON:    false,
		Flags:   []Flag{flagProvider, flagName, flagZone, flagInstanceID, flagTailscaleHost},
	},
	{
		Path:    []string{"config"},
		Summary: "read or update .env settings: list, get <KEY>, set <KEY> <VALUE>",
		JSON:    true,
		Subcommands: []Command{
			{
				Path:       []string{"config", "list"},
				Summary:    "List all .env configuration keys and values",
				JSON:       true,
				OutputType: "map[string]string",
				Flags: []Flag{
					{
						Name:        "--reveal-secrets",
						ValueType:   "bool",
						Description: "Include unmasked secret values instead of masked placeholders",
					},
				},
			},
			{
				Path:       []string{"config", "path"},
				Summary:    "Print the absolute path to the active .env configuration file",
				JSON:       false,
				OutputType: "string",
			},
			{
				Path:       []string{"config", "get"},
				Summary:    "Print the value of a single .env configuration key",
				JSON:       false,
				OutputType: "string",
				Flags: []Flag{
					{
						Name:        "--reveal-secrets",
						ValueType:   "bool",
						Description: "Print the unmasked secret value instead of a masked placeholder",
					},
				},
				Args: []Arg{
					{Name: "key", Required: true, Description: "Configuration key name"},
				},
			},
			{
				Path:    []string{"config", "set"},
				Summary: "Update one or more .env settings via --stdin, KEY=VALUE batch args, or KEY VALUE",
				JSON:    true,
				Flags: []Flag{
					{
						Name:        "--stdin",
						ValueType:   "bool",
						Description: "Read KEY=VALUE lines or a JSON object from stdin (required for secret keys)",
					},
				},
				Args: []Arg{
					{Name: "entry", Required: false, Variadic: true, Description: "KEY VALUE pair or one or more KEY=VALUE batch entries"},
				},
			},
		},
	},
	{
		Path:       []string{"deps"},
		Summary:    "check local Windows tools (Moonlight, Tailscale, gcloud, aws, ssh)",
		JSON:       true,
		OutputType: "[]stream.DepStatus",
	},
	{
		Path:    []string{"help"},
		Aliases: []string{"-h", "--help"},
		Summary: "show available commands",
		JSON:    false,
	},
}

// Current returns the complete structured contract payload.
func Current() Payload {
	return Payload{
		EventsVersion: EventsVersion,
		GlobalFlags:   GlobalFlags,
		Events:        EventSchemas,
		Commands:      Registry,
		ErrorSchema:   ErrorSchema,
	}
}

// JSON returns the serialized contract payload for `--contract`.
func JSON() ([]byte, error) {
	return json.MarshalIndent(Current(), "", "  ")
}
