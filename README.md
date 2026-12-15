# CloudRig (Slint Edition) for Windows

Native Windows x64 cloud gaming controller built in **Go 1.27** (CLI backend) + **Rust `Slint 1.19`** (single-file declarative native GUI)—no WSL, no Docker, and no Electron.

Spin up Spot GPU gaming VMs on **Google Cloud (GCP)** or **Amazon Web Services (AWS)**, or stream from your **Own PC / Home Server (`$0.00/hr`)** over **Tailscale + Sunshine + Moonlight**, with automatic 3-layer billing protection.

---

## Key Features

- **Windows Installer & Portable Single-File Slint App:** Install with **`cloudrig-setup-vX.Y.Z.exe`** (per-user Inno Setup installer, Start Menu & Desktop shortcuts, no admin UAC required) or run the portable **`cloudrig-slint-gui-vX.Y.Z.exe`** (atomically extracts bundled `cloudrig.exe` via `OnceLock` off the UI thread with stale binary pruning, non-blocking startup backend probes & clipboard copies, and concurrent subprocess pipe draining + bounded timeouts + clean process-tree cancellation). Renders a hardware-accelerated **WCAG 2.2 AA** dark slate UI powered by **Slint 1.19** (`fluent-dark`) with plain-English copy, responsive 920×620px layouts, full keyboard & AccessKit / Windows UI Automation accessibility (`FocusScope`/`FocusRing` + modal focus traps, `SectionHeading` levels, `Card` groupboxes, `DataTable`/`DataTableRow` column announcements, `LabeledLineEdit`/`LabeledComboBox`/`LabeledSlider` wrappers across all 48 inputs, `ProgressBar` indicators, live-region status banner, and hover/focus-pausing `AccessibleToast` with configurable `UI_TOAST_TIMEOUT_SEC` and persistent error notifications), 7 sidebar views (**Home**, **Setup**, **Machine**, **Safety**, **Spending**, **Config**, **Logs**), an `ACTIVE CLOUD` live connection status footer, a streamlined two-card **Home** launchpad (Hero Cloud Rig + Quick Launch & Pairing with an inline 3-step Moonlight pairing guide), a top-level **Setup** guide with embedded dependency health checks & accurate GCP/AWS/Tailscale readiness badges, plain dynamic-currency storage tier selectors (`Balanced SSD` / `Fast Performance SSD` / `Budget HDD` on GCP; `General Purpose SSD` / `Standard SSD` / `High-Speed IOPS SSD` on AWS), a sticky unified **Config** `Save Changes` / `Discard` bar with a keyboard-trapped **Unsaved Changes** navigation guard modal, event-driven coalescing wakeups (0 idle wakeups/sec), an on-demand 1 Hz session timer, adaptive background status polling (`5s` transitional / `30s` steady-state), a live 4-step cold-boot readiness stepper (`VM Started` → `IP Assigned` → `Tailscale Online` → `Sunshine Ready`) with `Cancel Wait`, sync-gated Home states (`SYNCING` until status and discovery complete) with unified active-VM targeting (`Managing: <vm>` header, inline Target VM switcher, and keyboard-trapped `TARGET VM TO DELETE` confirmation modal), independent busy lanes (`action_in_flight`, `saving-config`, `dep_installing`) with post-save action sequencing and quick-toggle guards during active actions, paired fetch error events with provider-generation guards, deduplicated single-wave cloud syncs, guided Safety daily-stop controls with live plain-English schedule preview, and inline Spot stockout recovery banners.
- **100% Live Sync-Only Cloud Discovery, Multi-Zone Spot Fallback & Regional Latency Probe:** No hardcoded GPU, machine preset, region/zone, GPU count, or pricing fallbacks. Queries live GCP zones (with parallel aggregated zone resolution, explicit Compute Engine `fields`/`filter` partial responses, streaming JSON decoding, and single-line GCE API JSON error formatting), multi-GPU built-in (`g2-standard-*`, `a2-*`, `a3-*`) and attachable accelerator shapes, field-masked Cloud Billing Catalog API (`6F81-5844-456A`) Spot/On-Demand SKUs with a 6-hour atomic global region cache, VMs, disks, and snapshots — plus 2-stage parallel AWS regional GPU offerings, GPU counts, Spot price history (1-hour local cache), and concurrent AWS Pricing API On-Demand rates (6-hour per-region cache with graceful degradation) — with unified **USD / MYR (RM)** formatting across all totals, disk rates, and egress tips and an on-demand TCP-443 **Test Latency** / **Use Fastest Region** picker (`cloudrig latency`). Automatically retries across eligible zones/AZs on GCP (`ZONE_RESOURCE_POOL_EXHAUSTED`) or AWS (`InsufficientInstanceCapacity`) Spot stockouts (prioritizing existing persistent games disk zones, cleaning up empty failed-zone disks, preventing duplicate EC2 launches, and persisting the winning `GCP_ZONE`), never silently switching to On-Demand—and surfaces an inline **Retry Spot** / **Launch On-Demand (\<rate\>)** banner (`--on-demand` one-shot override) if all zones are exhausted.
- **3-Layer Cost Protection Across Linux, Windows, GCP & AWS (Zero Surprise Bills):**
  - **Layer 1 (Client):** Polls cold-start readiness with structured NDJSON stage progress (`vm-start`, `ip-refresh`, `network-wait`, `sunshine-probe`, `moonlight`; 180s default `BOOT_WAIT_TIMEOUT_SEC`), verifies AWS/GCP `RUNNING` state, fresh public IP, Tailscale peer resolution, and Sunshine TCP `47989`, and auto-stops your cloud VM via a detached cleanup context when Moonlight closes, crashes, or receives `SIGINT`/`SIGTERM` (`GAME_AUTO_STOP_ON_EXIT=1`).
  - **Layer 2 (In-VM 3-Signal Watchdog — Linux & Windows):** Tracks Tailscale outbound stream traffic (`>= 200 KB/min`), WAN game downloads (`>= 10 MB/min`), and Steam unpacking/disk writes (with a 20-minute boot grace period and hard `GAME_MAX_SESSION_HOURS` cap), running natively on Linux (systemd/cron) and Windows (`C:\ProgramData\CloudRig\watchdog.ps1` + 1-minute `SYSTEM` Scheduled Task `CloudRigWatchdog`, refreshing `watchdog.json` on every boot).
  - **Layer 3 (Cloud-Side Schedule — GCP & AWS):** Guided **Daily Stop Time** and **Timezone** dropdown pickers (with a live plain-English schedule preview banner and optional advanced custom 5-field cron mode) backing GCP Compute Instance Schedule (with regional operation polling and automatic policy drift recreation) and Amazon EventBridge Scheduler (`ec2:StopInstances` via a least-privilege instance-scoped IAM role), enforced by strict 5-field cron and IANA timezone validation in both Go and Rust (`GCP_DAILY_STOP_CRON`/`GCP_TIMEZONE`, `AWS_DAILY_STOP_CRON`/`AWS_TIMEZONE`).
- **Live GPU Quota Checker & Multi-VM Inventory:** Verify GCP & AWS Spot GPU quotas and audit non-deleted cloud resources (disks, snapshots, firewalls, schedules) from the **Safety** tab, track and target multiple cloud VMs with per-VM cost estimates from the **Spending** tab (or via the inline **Target VM** switcher on **Home**, passing explicit `--name`/`--zone`/`--instance-id` CLI flags across start, play, stop, logs, image bake, and delete), and optionally purge attached disks on deletion.
- **Own PC / Home Server Mode (`$0.00/hr`):** Launch Moonlight directly against your home gaming PC over LAN or Tailscale (`OWN_HOST`, optional Wake-on-LAN `OWN_MAC`) from the **Home** Quick Launch & Pairing card.
- **Moonlight Streaming & Dynamic Per-Session Display Matching:** Configure **Auto (Match Client)** (`GAME_RES=auto`, auto-detecting your local monitor's resolution and refresh rate via Win32 `EnumDisplaySettingsW` / `xrandr`) or any validated 16:9, 16:10, 21:9, or custom resolution (`640x480`–`7680x4320`, `24`–`240` FPS passed via `--resolution`), Bitrate, Display Mode (`fullscreen`, `borderless`, `windowed`), Video Codec (`auto`, `H.264`, `HEVC`, `AV1`), and Performance Overlay HUD (`GAME_PERF_OVERLAY`) plus automatic `--capture-system-keys always`. Both Linux (`cvt` + `xrandr` Sunshine `global_prep_cmd`) and Windows (seeded Virtual Display Driver modes + Sunshine `dd_resolution_option = auto`) dynamically match each streaming session.
- **Linux & Windows 11 Pro VM Modes + Custom Image Baking:**
  - **Linux (Default):** Automated Ubuntu 22.04 headless Xorg (high-ceiling `5120x2160` virtual framebuffer, `30–240` Hz range, `AllowNonEdidModes`, dynamic per-session `cloudrig-display-switch.sh` via Sunshine `global_prep_cmd`, Tailscale installed first via restricted `0600` auth-key temp files, single-quoted startup exports, persistent `/var/lib/cloudrig/cloudrig-ready` reboot guard, least-privilege non-sudo `gamer` user with `umask 077` / `0640 root:gamer` bootstrap logs, `origin_web_ui_allowed = lan`, NVIDIA KMS disabled for flicker-free Sunshine X11 capture, `packet_size = 1024` for Tailscale MTU; gzipped via `fileb://` on AWS EC2) + Steam + Sunshine.
  - **Windows 11 Pro:** Zero-touch conversion from free Ubuntu 22.04 via `bin456789/reinstall` (DD image or official ISO) with native `SetupComplete.cmd` + `CloudRigBoot` first-boot handoff (supporting both GCP metadata and AWS EC2 IMDSv2/IMDSv1), automatic online/read-write initialization for secondary persistent games disks (including AWS NVMe EBS volumes), native `CloudRigWatchdog` Layer 2 idle/max-session protection, Base64-decoded PowerShell credentials with EC2 `</powershell>` boundary validation, Tailscale-scoped Windows Firewall rules, `origin_web_ui_allowed = lan`, active account lockout protection, transcript pausing around credential steps, and verified gaming drivers (NVIDIA GRID, pinned Virtual Display Driver `25.5.2` seeded with 16:9/16:10/21:9 + custom resolutions up to 240 Hz, Sunshine automatic display matching `dd_configuration_option = ensure_only_display` / `dd_resolution_option = auto` / `dd_refresh_rate_option = auto`, VB-Audio, VC++/DirectX, Tailscale via ACL-restricted auth-key temp files, Sunshine, Steam). Once configured, click **Save Custom Image** (`cloudrig gcp image create`) to bake a reusable GCP Custom Image for ~1–2 minute future boots, or boot an existing AWS Windows AMI.
  - **Live Bootstrap Diagnostics (GCP & AWS, Linux & Windows):** Click **Check Bootstrap** to inspect OS-aware redacted SSH bootstrap logs (`gamer@` on Linux, `Administrator@` PowerShell on Windows) with automatic fallback to live GCP serial console output or AWS EC2 console output (`ec2 get-console-output --latest`), supporting explicit `--name`/`--zone`/`--instance-id` targeting and parsed via a bounded reverse scan with secret redaction and explicit `FAILED` / `C:\cloudrig-failed` detection.
- **Windows Dependencies Manager with Live `%` Progress:** Automatically health-checks `moonlight`, `tailscale`, `gcloud`, `aws`, and `ssh` directly inside **Setup → Step 1** (and **Config → Tools & Updates**), detects broken shims (such as Python-based `aws.cmd`), forces clean `winget` reinstalls, and streams `0%–100%` download/install progress in the UI.
- **Hardened Backend & Desktop Security:** Owner-only `.env` permissions (`0600` on Unix, protected Windows DACL) with exclusive temp files and load-time validation, automatic `crypto/rand` VM credential generation (rejecting legacy default passwords), Base64-decoded PowerShell secrets (`U+2018`–`U+201B` breakout defense) and EC2 `</powershell>` tag validation, Tailscale-scoped Windows Firewall rules and least-privilege Linux `gamer` user, secret-free stdin IPC (`cloudrig config set --stdin` rejecting secret keys on `argv`), restricted Tailscale auth-key temp files, end-to-end secret redaction across CLI, SSH, serial console, and GUI diagnostic logs, centralized GCP path-traversal URL validation, typed JSON AWS CLI argument encoding and `0600` temp-file EC2 `--user-data` with error redaction, strict `PairSunshine` host parsing with redirect blocking, Win32 `ShellExecuteW` HTTPS-only URL launching, and safe `KEY=VALUE` watchdog config parsing.
- **Spending, Local Spend Ledger, Budget Guards & Storage Burn:** Live provider-backed hourly VM pricing (`EstHourlyUSD`, Spot and On-Demand on both GCP and AWS), UTC RFC 3339 launch timestamps (`last_start_time`) powering a restart-persistent session timer and accumulated spend tracker, atomic local JSON spend ledger (`cloudrig gcp spend [--json]`, explicitly labeled **Estimated** alongside an **Open GCP Billing** shortcut) and live **AWS Cost Explorer** month-to-date spend with a monthly budget progress bar for both providers, client-side **Budget Guard** caps (`MONTHLY_BUDGET_USD`, `SESSION_BUDGET_USD`, `BUDGET_ALERT_PCT`) with pre-launch override gating and automated session-cap VM stop, per-disk and per-snapshot monthly cost rows plus an ongoing monthly storage burn summary, explicit FX fallback rate indicators, interactive monthly cost calculator (Compute + Persistent Disk + Streaming Egress against GCP's 200 GiB/mo Standard Tier free allowance and AWS `$0.09/GB`), and relocated Multi-VM Tracker with per-VM estimates.
- **Signed In-App 1-Click Updater:** Checks GitHub Releases on `skyzea1/cloudrig-slint` (passing `GITHUB_TOKEN` to `curl` over stdin via `--config -`), validates GitHub HTTPS asset/redirect URLs, verifies Ed25519-signed `SHA256SUMS.txt` manifests, atomically replaces the executable via `MoveFileExW` with `.old` restart rollback, and ships GitHub SLSA build provenance attestations.

---

## Quick Start

1. Download **`cloudrig-setup-vX.Y.Z.exe`** (recommended Windows installer) or **`cloudrig-slint-gui-vX.Y.Z.exe`** (portable single-file) from [GitHub Releases](https://github.com/skyzea1/cloudrig-slint/releases).
2. Launch CloudRig and open the top-level **Setup** tab:
   - **Step 1:** Click **Install (winget)** / **Reinstall** for **Moonlight**, **Tailscale**, and any missing/broken CLI tools right inside the embedded dependency table.
   - **Step 2:** Select your **GCP Service Account JSON** key (with Compute Admin role) or run **`aws configure`**.
   - **Step 3:** Paste a reusable **Tailscale Auth Key** and click **Save & Sync Cloud**.
3. Open the **Safety** tab and click **Check Live GPU Quotas** to confirm your account has GPU quota in your chosen region.
4. Pick your Region/Zone (optionally run **Test Latency**), GPU model, GPU count, storage tier, and machine shape from the live-synced catalog in the **Machine** tab, then go to **Home** and click **Create VM Only** or **Start & Play**.

---

## 3-Layer Cost Protection

| Layer | Where It Runs | What It Does | Key Setting(s) |
| :--- | :--- | :--- | :--- |
| **Layer 1** | Windows PC (CloudRig) | Polls boot/IP/Tailscale/Sunshine readiness with live NDJSON progress, launches Moonlight, and stops your cloud VM via a detached cleanup context on exit, crash, or `SIGINT`/`SIGTERM`. | `GAME_AUTO_STOP_ON_EXIT=1`, `BOOT_WAIT_TIMEOUT_SEC=180` |
| **Layer 2** | Inside Cloud VM (Linux & Windows) | 3-signal idle watchdog (stream + downloads + Steam unpacking) + hard session cap (`CloudRigWatchdog` on Windows; systemd/cron on Linux). | `GAME_IDLE_MIN=15`, `GAME_MAX_SESSION_HOURS=6` |
| **Layer 3** | Google Cloud & AWS | Cloud-side daily forced stop configured via guided Time & Timezone dropdowns (with live plain-English preview and optional custom cron) even if the VM OS hangs (GCP Instance Schedule with drift recreation; AWS EventBridge Scheduler with least-privilege IAM role). | `GCP_DAILY_STOP_CRON`, `GCP_TIMEZONE`, `AWS_DAILY_STOP_CRON`, `AWS_TIMEZONE` |

---

## CLI Usage (`cloudrig.exe` / `cloudrig-slint-cli-vX.Y.Z.exe`)

All GUI actions wrap the Go CLI backend, which you can also run directly from Windows Terminal:

```powershell
# GCP Spot GPU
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

# AWS Spot GPU
cloudrig aws status [--instance-id <id>] [--json]
cloudrig aws discover [--json]
cloudrig aws quota [--json]
cloudrig aws spend [--json]
cloudrig aws init [--on-demand]       # duplicate guard + multi-AZ Spot fallback
cloudrig aws start [--instance-id <id>]
cloudrig aws open [--instance-id <id>]
cloudrig aws stop [--instance-id <id>]
cloudrig aws destroy [--include-disks] [--instance-id <id>]
cloudrig aws watchdog                 # arms AWS EventBridge Scheduler daily stop

# Regional TCP-443 Latency Probe (no credentials required)
cloudrig latency --provider <gcp|aws> [--regions r1,r2,...] [--json]

# Own PC / Home Server ($0.00/hr)
cloudrig own status [--json]
cloudrig own open

# Active Provider Shortcuts, Pairing & Diagnostics
cloudrig status [--json]
cloudrig open
cloudrig stop
cloudrig destroy
cloudrig pair <4-digit-pin>           # submits Moonlight PIN to Sunshine over Tailscale/LAN
cloudrig logs [--name <vm>] [--zone <zone>] [--instance-id <id>] [--json]
cloudrig ssh

# Config & Local Tools (secret keys must be passed via --stdin, never CLI argv)
cloudrig config list [--json]
cloudrig config get <KEY>
cloudrig config set <KEY> <VALUE>
"SUNSHINE_PASS=..." | cloudrig config set --stdin
cloudrig deps [--json]
cloudrig --version
cloudrig --contract
```

---

## VM Transitions & Disk Upgrades

CloudRig separates the ephemeral OS boot disk (`autoDelete: true` / `DeleteOnTermination: true`) from your persistent games disk (`<GCP_INSTANCE_NAME>-games` on GCP, `<AWS_INSTANCE_NAME>-games` on AWS via `AWS_GAMES_DISK_GB` attached at `/dev/sdf` with `DeleteOnTermination: false`).

- **Same-zone / same-AZ VM transitions (GPU/machine/OS change):** Delete the VM *without* checking *"Include disks and related resources"* (`cloudrig gcp destroy` / `cloudrig aws destroy`), update your configuration in **Machine**, and click **Create Cloud VM** — your existing games disk/EBS volume is re-attached automatically (on AWS, the new instance is placed into the existing volume's Availability Zone).
- **Cross-zone / cross-region transitions (GCP):** Take a global snapshot (`cloudrig gcp snapshot create`), switch to the target zone, restore the disk (`cloudrig gcp disk restore <snapshot-name> [--size <gb>]`), and create the new VM.
- **Disk size upgrades:** Run `cloudrig gcp disk resize <size-gb>` (live or stopped) or increase `GCP_GAMES_DISK_GB` / `AWS_GAMES_DISK_GB` before rebuilding; CloudRig automatically grows the disk/EBS volume and expands the guest filesystem on boot (`resize2fs` on Linux, `Resize-Partition` on Windows).

See [docs/VM_TRANSITIONS_AND_STORAGE.md](docs/VM_TRANSITIONS_AND_STORAGE.md) for the complete step-by-step guide.

## Diagnostic Logs

The **Logs** tab renders a single full-height virtualized `ListView` backed by a 600-line ring buffer capturing both plain-English **frontend UI actions/state changes (`[UI]`)** and **backend CLI events** with UTC timestamps, level filters, per-line redacted **Copy** buttons, a two-click **Clear Logs** → **Confirm Clear?** guard with **Undo Clear**, automatic active-secret/flag/token redaction, and a Newest-First toggle. Use **Copy All** (async worker thread) or **Download** to export an ASCII-safe, redacted diagnostic bundle (app version, active provider, VM specs, and log history) for troubleshooting.

---

## Architecture

- **Go Backend (`cmd/cloudrig/`, `internal/`, `lib/`):**
  - `cmd/cloudrig/boot_wait.go` & `cmd/cloudrig/open.go` — Unified cold-boot readiness loop (`vm-start`, `ip-refresh`, `network-wait`, `sunshine-probe`, `moonlight`), live `sunshine_ready` status probing, explicit multi-VM target flags (`--name`/`--zone`/`--instance-id`/`--image-name` across `status`, `start`, `open`, `stop`, `destroy`, `image create`, and `logs`), and detached Layer 1 auto-stop.
  - `internal/gcp` & `internal/aws` — Compute Engine REST API client (with cached OAuth2 tokens, safe URL builder, explicit `fields`/`filter` partial-response projections, streaming JSON decode, single-line GCE API error formatting, parallel aggregated zone resolution, intra-region multi-zone Spot fallback with empty games disk cleanup & `--on-demand` override, field-masked Cloud Billing Catalog SKU lookup with 6-hour global region cache, regional op polling & Instance Schedule drift recreation, live hourly pricing & RFC 3339 launch timestamps, serial console logs, seeded Windows Virtual Display Driver & Sunshine display-matching config, and custom image baking) and AWS CLI v2 wrapper with 2-stage parallel discovery, 1-hour Spot cache + 6-hour On-Demand Pricing API cache, duplicate EC2 guard + multi-AZ Spot fallback, gzipped Linux EC2 user-data (`fileb://`), EC2 `RUNNING` wait (`WaitUntilRunning`/`WaitUntilRunningByID`), ID-targeted lifecycle (`GetStatusByID`/`StartInstanceByID`/`StopInstanceByID`/`DeleteInstanceByID`), EC2 console log fallback, persistent games EBS volume management (`AWS_GAMES_DISK_GB`), quota checks, EventBridge Scheduler daily stop (`internal/aws/watchdog.go`), and Cost Explorer spend.
  - `internal/toolpath` — Stdlib-only cross-platform CLI binary resolver (`aws`, `gcloud`, `tailscale`, `ssh`, `Moonlight`) shared across `internal/aws`, `internal/gcp`, and `internal/stream`, preferring native AWS CLI v2 over broken PATH shims on Windows.
  - `internal/latency` — Zero-dependency concurrent TCP-443 regional latency probe for GCP and AWS.
  - `internal/fx` — Shared live USD→MYR exchange rate client.
  - `internal/stream` — Native Moonlight launcher (arbitrary `--resolution` support, local primary display detection via `EnumDisplaySettingsW`/`xrandr`, typed post-launch exit classification), Tailscale IP resolution, private/Tailscale-restricted Sunshine PIN pairing, shared log secret redaction (`RedactSecrets`), and OS-aware least-privilege SSH bootstrap log inspection.
  - `internal/config`, `internal/contract`, `internal/output` — Atomic owner-only `.env` batch persistence with strict 5-field cron, embedded-`tzdata` IANA timezone, `GAME_RES`/`GAME_FPS`, and `UI_TOAST_TIMEOUT_SEC` validation, `crypto/rand` credential generation, and `--stdin` secret IPC, CLI/GUI contract registry, and NDJSON stderr event streaming.
- **Rust + Slint Frontend (`gui/`):**
  - `gui/ui/` — Declarative Slint 1.19 WCAG 2.2 AA UI (`theme.slint`, `types.slint`, `components.slint`, `app.slint`, and 7 modular `tabs/*.slint` views: `home_tab`, `setup_tab`, `machine_tab`, `safety_tab`, `spending_tab`, `config_tab`, `logs_tab`, featuring plain-English copy, responsive 920×620px layouts, keyboard-accessible `FocusScope`/`FocusRing` shared controls & modal traps, semantic `SectionHeading`/`Card`/`DataTable`/`DataTableRow` structure, `LabeledLineEdit`/`LabeledComboBox`/`LabeledSlider` wrappers across all 48 form controls, `ProgressBar` indicators, hover/focus-pausing `AccessibleToast` & live-region status banner, the streamlined two-card Home launchpad with inline 3-step Moonlight pairing guide, 4-step boot readiness stepper, active VM target header/switcher & sync-gated states, guided Safety daily-stop time/timezone pickers & live schedule preview, sticky `ConfigSaveBar`, single-viewport `LogsTab` with per-line copy & clear/undo guard, and `Auto (Match Client)` display selector).
  - `gui/src/` & `gui/Cargo.lock` — Rust host (`main.rs`, `controller.rs`, `backend.rs`, `settings.rs`, `state.rs`, `validation.rs`, `regions.rs`, `updater.rs`) with committed lockfile (`--locked` builds) and headless Slint keyboard-navigation `a11y_tests`, bridging background Go CLI workers (with non-blocking startup probes, async clipboard writes, concurrent pipe draining, bounded timeouts, `ActiveProcess` process-tree cancellation, NDJSON `StageEvent` streaming, paired fetch error events with provider-generation guards, multi-line JSON error condensation, structured Spot stockout recovery classification, and atomic `OnceLock` binary extraction) to Slint via an event-driven coalescing wakeup relay, split busy lanes (`action_in_flight`/`saving_config_count`/`dep_installing`), save-then-act sequencing (`PostSaveAction`), dirty-state navigation guards (`PendingNav`), unified currency formatting helpers, accurate GCP/AWS/dependency setup readiness detection, pause-aware `ToastTimer` (`UI_TOAST_TIMEOUT_SEC`), on-demand 1 Hz session timer, and adaptive `5s`/`30s` background status polling timer.
- **Windows Packaging & Release Signing (`packaging/`, `scripts/`):**
  - `packaging/cloudrig.iss` — Inno Setup per-user Windows Installer script.
  - `scripts/release-sign` — Go helper for Ed25519 release public-key derivation and `SHA256SUMS.txt` signing.

---

## Building from Source (Windows)

GitHub Actions automatically verifies (`gofmt -l .`, `go vet`, `go test -race`, `cargo fmt --check`, `cargo clippy --locked -- -D warnings`, `cargo test --locked`), builds (`--locked`), attests provenance, and publishes Windows x64 releases via `.github/workflows/windows-build.yml` (with automatic semantic version rollover capping `patch` and `minor` at `9`: `v0.6.9` → `v0.7.0`, `v0.9.9` → `v1.0.0`). To build locally on Windows (requires **Go 1.27+** and **Rust stable**):

```powershell
# 1. Format-check, vet, test, and build the Go backend
gofmt -l .
go vet ./...
go test -race ./...
New-Item -ItemType Directory -Force -Path dist, gui/assets | Out-Null
go build -ldflags="-s -w" -o dist/cloudrig.exe ./cmd/cloudrig
Copy-Item dist/cloudrig.exe gui/assets/cloudrig.exe -Force

# 2. Format-check, lint, test, and build the single-file Rust Slint GUI (embeds cloudrig.exe)
Set-Location gui
cargo fmt --check
cargo clippy --locked --all-targets -- -D warnings
cargo test --locked
cargo build --release --locked
Copy-Item target/release/cloudrig-gui.exe ../dist/cloudrig-slint-gui.exe -Force
```

### Pre-commit Hooks (Lefthook)

Install [Lefthook](https://github.com/evilmartians/lefthook) (native binary, no Python required) and activate the repository's pre-commit hooks to run Go formatting/vet/tests, Rust formatting/Clippy (`gui/`), and secret-file checks automatically before each commit:

```powershell
# Install via Go or winget
go install github.com/evilmartians/lefthook@latest
# or: winget install evilmartians.lefthook

# Activate git pre-commit hooks (run once after cloning)
lefthook install
```

See [AGENTS.md](AGENTS.md) for the full list of canonical local verification commands and release documentation rules.

---

## Changelog & Releases

See [CHANGELOG.md](CHANGELOG.md) for a full version-by-version summary, or download compiled binaries on [GitHub Releases](https://github.com/skyzea1/cloudrig-slint/releases).
