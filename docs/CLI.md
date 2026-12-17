# CLI Command Reference

All CloudRig GUI actions wrap the standalone Go CLI backend (`cloudrig.exe` or `cloudrig-slint-cli-vX.Y.Z.exe`), which can also be run directly from Windows Terminal or any shell.

For high-level setup and everyday shortcuts, see [README.md](../README.md). For step-by-step disk upgrade and cross-zone snapshot procedures, see [VM Transitions & Persistent Storage](VM_TRANSITIONS_AND_STORAGE.md).

---

## GCP Spot GPU Commands

```powershell
cloudrig gcp status [--name <vm>] [--zone <zone>] [--json]
cloudrig gcp discover [--json]
cloudrig gcp machines [--json]
cloudrig gcp regions [--json]
cloudrig gcp quota [--json]
cloudrig gcp spend [--json]
cloudrig gcp test
cloudrig gcp init [--on-demand]       # auto-retries eligible zones on Spot stockout
cloudrig gcp start [--name <vm>] [--zone <zone>] [--override-budget]
cloudrig gcp open [--name <vm>] [--zone <zone>] [--override-budget] # starts VM, polls readiness, launches Moonlight, enforces budget & auto-stops on exit
cloudrig gcp stop [--name <vm>] [--zone <zone>]
cloudrig gcp destroy [--include-disks] [--name <vm>] [--zone <zone>]
cloudrig gcp image create [--name <vm>] [--zone <zone>] [--image-name <image-name>]
cloudrig gcp disk resize <size-gb> [--games|--boot|--name <disk>]
cloudrig gcp disk restore <snapshot-name> [--size <gb>]
cloudrig gcp snapshot [list|create|delete <name>]
cloudrig gcp watchdog                 # arms GCP cloud-side daily stop schedule
```

- **Multi-zone Spot fallback:** `cloudrig gcp init` automatically retries across eligible zones in the region on `ZONE_RESOURCE_POOL_EXHAUSTED`, prioritizing existing persistent games disk zones, cleaning up empty failed-zone disks, and persisting the winning `GCP_ZONE`. It never silently switches to On-Demand; pass `--on-demand` for a one-shot On-Demand override.
- **Custom image baking:** `cloudrig gcp image create` bakes a configured Windows 11 Pro or Linux VM into a reusable GCP Custom Image for ~1–2 minute future boots.

---

## AWS Spot GPU Commands

```powershell
cloudrig aws status [--instance-id <id>] [--json]
cloudrig aws discover [--json]
cloudrig aws quota [--json]
cloudrig aws spend [--json]
cloudrig aws init [--on-demand]       # duplicate guard + multi-AZ Spot fallback
cloudrig aws start [--instance-id <id>] [--override-budget]
cloudrig aws open [--instance-id <id>] [--override-budget]
cloudrig aws stop [--instance-id <id>]
cloudrig aws destroy [--include-disks] [--instance-id <id>]
cloudrig aws watchdog                 # arms AWS EventBridge Scheduler daily stop
```

- **Multi-AZ Spot fallback & duplicate guard:** `cloudrig aws init` prevents duplicate EC2 launches and automatically retries eligible Availability Zones on `InsufficientInstanceCapacity` without silently switching to On-Demand (use `--on-demand` to explicitly opt into On-Demand).
- **Persistent games disk:** When `AWS_GAMES_DISK_GB` is configured, CloudRig attaches `<AWS_INSTANCE_NAME>-games` at `/dev/sdf` with `DeleteOnTermination: false` and places rebuilds in the existing volume's Availability Zone.

---

## Regional Latency Probe

Measures TCP-443 round-trip latency across GCP or AWS regions concurrently with no cloud credentials required:

```powershell
cloudrig latency --provider <gcp|aws> [--regions r1,r2,...] [--json]
```

---

## Own PC / Home Server (`$0.00/hr`)

Launch Moonlight directly against your home gaming PC over LAN or Tailscale (`OWN_HOST`, optional Wake-on-LAN `OWN_MAC`):

```powershell
cloudrig own status [--json]
cloudrig own open
```

---

## Active Provider Shortcuts, Pairing & Diagnostics

These shortcuts target the active `CLOUD_PROVIDER` in `.env` (or explicit multi-VM target flags where supported):

```powershell
cloudrig status [--json]
cloudrig open
cloudrig stop
cloudrig destroy
cloudrig pair <4-digit-pin>           # submits Moonlight PIN to Sunshine over Tailscale/LAN
cloudrig logs [--name <vm>] [--zone <zone>] [--instance-id <id>] [--json]
cloudrig ssh
```

- **Multi-VM targeting:** Explicit `--name`/`--zone` (GCP) and `--instance-id` (AWS) flags are supported across `status`, `start`, `open`, `stop`, `destroy`, `image create`, and `logs`.
- **Bootstrap logs (`cloudrig logs`):** Inspects OS-aware redacted SSH bootstrap logs (`gamer@` on Linux, `Administrator@` PowerShell on Windows) with automatic fallback to GCP serial console output or AWS EC2 console output (`ec2 get-console-output --latest`), including explicit `FAILED` / `C:\cloudrig-failed` detection.

---

## Configuration, Secret `--stdin` Rules & Local Tools

```powershell
cloudrig config list [--json] [--reveal-secrets]
cloudrig config get <KEY> [--reveal-secrets]
cloudrig config set <KEY> <VALUE>
"SUNSHINE_PASS=..." | cloudrig config set --stdin
cloudrig deps [--json]
cloudrig --version
cloudrig --contract
```

### Secret `--stdin` Policy

To prevent credentials from leaking into Windows/Unix process lists (`argv`), **secret configuration keys must never be passed as positional arguments to `cloudrig config set <KEY> <VALUE>`**. The CLI rejects secret keys on `argv`; always pass them via standard input using `--stdin` (one `KEY=VALUE` entry per line):

```powershell
# PowerShell example for passing a secret key safely via stdin
"TAILSCALE_AUTH_KEY=tskey-auth-..." | cloudrig config set --stdin
```

By default, `cloudrig config list` and `cloudrig config get` mask non-empty secret values (`***`) unless `--reveal-secrets` is passed explicitly. All `.env` writes are persisted atomically with owner-only permissions (`0600` on Unix, protected Windows DACL) and validated on load and save. See [Security](SECURITY.md) for full details on secret handling, redaction, and `.env` permissions.

---

## Related Documentation

- [README](../README.md)
- [VM Transitions & Persistent Storage](VM_TRANSITIONS_AND_STORAGE.md)
- [Architecture](ARCHITECTURE.md)
- [Security](SECURITY.md)
- [Development & Building from Source](DEVELOPMENT.md)
