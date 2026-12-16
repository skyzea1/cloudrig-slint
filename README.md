# CloudRig (Slint Edition) for Windows

[![Latest Release](https://img.shields.io/github/v/release/skyzea1/cloudrig-slint?style=flat-square)](https://github.com/skyzea1/cloudrig-slint/releases)
![Windows x64](https://img.shields.io/badge/platform-Windows%20x64-0078D6?style=flat-square)
![Go + Rust Slint](https://img.shields.io/badge/stack-Go%201.27%20%2B%20Rust%20Slint%201.19-00ADD8?style=flat-square)
[![License: MIT](https://img.shields.io/badge/license-MIT-green?style=flat-square)](LICENSE)

Native Windows x64 cloud gaming controller built in Go and Rust (Slint)—no WSL, Docker, or Electron.
Spin up Spot GPU gaming VMs on Google Cloud (GCP) or Amazon Web Services (AWS), or stream from your own home PC ($0.00/hr) over Tailscale, Sunshine, and Moonlight with automatic 3-layer billing protection.

<!-- TODO: Add a GUI screenshot at docs/assets/home.png -->
![CloudRig Home](docs/assets/home.png)

---

## Key Features

- **Native Windows Installer & Portable App:** Install without admin UAC prompts or run the single-file portable executable for a fast, keyboard-accessible dark UI with seven focused views.

- **Live Cloud GPU Discovery & Spot Fallback:** Queries real-time GCP and AWS GPU availability, pricing in USD or MYR (with explicit offline FX fallback indicators), and regional latency. Automatically retries other zones on Spot stockouts without silently switching to On-Demand.

- **Linux, Windows 11 Pro & Own PC Modes:** Provision automated Ubuntu or Windows 11 Pro cloud rigs with persistent games disks and reusable custom images, or stream at $0.00/hr from your home PC over LAN or Tailscale.

- **Dynamic Display Matching & Guided Setup:** Automatically matches your local monitor resolution and refresh rate in Moonlight, and installs or repairs required Windows tools directly from the Setup tab with live progress.

- **Multi-VM Control, Quotas, Budget Guards & Spending Visibility:** Check live GPU quotas, switch between multiple VMs from Home or Spending, track month-to-date AWS and local estimated GCP spend with monthly/per-session budget caps, view ongoing disk/snapshot storage burn, and inspect live bootstrap logs.

- **Hardened Security & Signed 1-Click Updates:** Protects credentials with owner-only storage, Tailscale-scoped firewall rules, and automatic log redaction, alongside Ed25519-verified in-app updates.

---

## Quick Start

1. Download **`cloudrig-setup-vX.Y.Z.exe`** (recommended Windows installer) or **`cloudrig-slint-gui-vX.Y.Z.exe`** (portable single-file) from [GitHub Releases](https://github.com/skyzea1/cloudrig-slint/releases).

2. Launch CloudRig and open the **Setup** tab:
   - **Step 1:** Click **Install (winget)** or **Reinstall** for **Moonlight**, **Tailscale**, and any missing CLI tools in the embedded dependency table.
   - **Step 2:** Select your **GCP Service Account JSON** key (with the Compute Admin role) or run **`aws configure`**.
   - **Step 3:** Paste a reusable **Tailscale Auth Key** and click **Save & Sync Cloud**.

3. Open the **Safety** tab and click **Check Live GPU Quotas** to verify your account has GPU quota in your chosen region.

4. Pick your region, GPU, storage tier, and machine shape in the **Machine** tab (optionally running **Test Latency**), then switch to **Home** and click **Create VM Only** or **Start & Play**.

---

## 3-Layer Cost Protection

| Layer | Where It Runs | What It Does | Key Setting(s) |
| :--- | :--- | :--- | :--- |
| **Layer 1** | Windows PC (CloudRig) | Waits for the VM, Tailscale, and Sunshine to come online, launches Moonlight, and automatically stops your VM when Moonlight closes or crashes. | `GAME_AUTO_STOP_ON_EXIT=1`, `BOOT_WAIT_TIMEOUT_SEC=180` |
| **Layer 2** | Inside Cloud VM (Linux & Windows) | Monitors streaming traffic, game downloads, and Steam disk activity, shutting the VM down when idle or when the hard session cap is reached. | `GAME_IDLE_MIN=15`, `GAME_MAX_SESSION_HOURS=6` |
| **Layer 3** | Google Cloud & AWS | Enforces a cloud-side daily forced stop at your chosen time and timezone even if the VM OS hangs. | `GCP_DAILY_STOP_CRON`, `GCP_TIMEZONE`, `AWS_DAILY_STOP_CRON`, `AWS_TIMEZONE` |

---

## CLI Quick Reference

All GUI actions wrap the standalone Go CLI (`cloudrig.exe` / `cloudrig-slint-cli-vX.Y.Z.exe`). Everyday commands for the active provider:

```powershell
# Check VM state, IP, and Sunshine readiness
cloudrig status [--json]

# Start VM, wait for readiness, launch Moonlight, and auto-stop on exit
cloudrig open

# Stop the running VM to halt GPU billing
cloudrig stop

# Delete the VM (keeps persistent games disk unless --include-disks is passed)
cloudrig destroy

# Stream from your own home PC over LAN or Tailscale ($0.00/hr)
cloudrig own open

# Probe regional TCP-443 latency for GCP or AWS (no credentials required)
cloudrig latency --provider <gcp|aws>

# Submit a 4-digit Moonlight pairing PIN to Sunshine over Tailscale/LAN
cloudrig pair <4-digit-pin>

# Inspect redacted bootstrap logs over SSH (with cloud console fallback)
cloudrig logs [--json]
```

See [docs/CLI.md](docs/CLI.md) for the complete command reference (GCP, AWS, Own PC, disks, snapshots, custom images, and `--stdin` secret config rules).

---

## Documentation & Contributing

- [VM Transitions & Persistent Storage](docs/VM_TRANSITIONS_AND_STORAGE.md) — Swapping GPUs, moving across zones/regions, and resizing persistent games disks without re-downloading games.
- [CLI Command Reference](docs/CLI.md) — Full `gcp`, `aws`, `own`, `latency`, `pair`, `logs`, `config`, and `deps` command reference and `--stdin` secret rules.
- [Architecture](docs/ARCHITECTURE.md) — Go backend modules, Rust/Slint frontend structure, diagnostic logs internals, and packaging/release signing layout.
- [Security](docs/SECURITY.md) — `.env` ACLs, secret redaction, Base64 PowerShell handling, firewall scoping, Ed25519 signed updates, and SLSA build provenance.
- [Development & Building from Source](docs/DEVELOPMENT.md) — Building on Windows, CI verification checks, semantic version rollover, and Lefthook pre-commit setup.
- [Contributor & Agent Guardrails](AGENTS.md) — Canonical verification commands, strict lint rules, and release documentation workflow.
- [Changelog](CHANGELOG.md) — Version-by-version release history (compiled binaries on [GitHub Releases](https://github.com/skyzea1/cloudrig-slint/releases)).
