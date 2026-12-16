# Architecture

CloudRig (Slint Edition) pairs a zero-dependency **Go 1.27** CLI backend (`cloudrig.exe`) with a native **Rust + Slint 1.19** (`fluent-dark`) single-file desktop frontend (`cloudrig-slint-gui.exe`) for Windows x64—requiring no WSL, Docker, or Electron.

---

## Go Backend (`cmd/cloudrig/`, `internal/`, `lib/`, `embed.go`)

- **`cmd/cloudrig/boot_wait.go` & `cmd/cloudrig/open.go`** — Unified cold-boot readiness loop emitting structured NDJSON stage progress (`vm-start`, `ip-refresh`, `network-wait`, `sunshine-probe`, `moonlight`; 180s default `BOOT_WAIT_TIMEOUT_SEC`), live `sunshine_ready` status probing (verifying `RUNNING` state, fresh public IP, Tailscale peer resolution, and Sunshine TCP `47989`), explicit multi-VM target flags (`--name`, `--zone`, `--instance-id`, `--image-name` across `status`, `start`, `open`, `stop`, `destroy`, `image create`, and `logs`), and Layer 1 detached auto-stop on Moonlight exit, crash, or `SIGINT`/`SIGTERM` (`GAME_AUTO_STOP_ON_EXIT=1`).
- **`internal/gcp`** — Direct Compute Engine REST API client with:
  - Cached OAuth2 tokens, safe URL path builder, explicit `fields`/`filter` partial-response projections, streaming JSON decoding, and single-line GCE API JSON error formatting.
  - 100% live sync-only discovery (no hardcoded GPU, machine preset, region/zone, GPU count, or pricing fallbacks) covering live zones via parallel aggregated resolution, multi-GPU built-in (`g2-standard-*`, `a2-*`, `a3-*`) and attachable accelerator shapes, VMs, disks, and snapshots.
  - Field-masked Cloud Billing Catalog API (`6F81-5844-456A`) Spot/On-Demand SKU pricing with a 6-hour atomic global region cache, live hourly pricing (`EstHourlyUSD`), and UTC RFC 3339 launch timestamps (`last_start_time`).
  - Intra-region multi-zone Spot fallback on `ZONE_RESOURCE_POOL_EXHAUSTED` (prioritizing existing persistent games disk zones, cleaning up empty failed-zone disks, persisting the winning `GCP_ZONE`, and supporting `--on-demand` one-shot override).
  - Regional operation polling, GCP Compute Instance Schedule management with automatic policy drift recreation, serial console log retrieval, custom image baking (`cloudrig gcp image create`), and Windows 11 Pro bootstrap/reinstall script generation.
- **`internal/aws`** — AWS CLI v2 wrapper providing:
  - 2-stage parallel regional GPU offering discovery, GPU counts, Spot price history (1-hour local cache), and concurrent AWS Pricing API On-Demand rates (6-hour per-region cache with graceful degradation).
  - Duplicate EC2 launch guard and multi-AZ Spot fallback on `InsufficientInstanceCapacity`.
  - Gzipped Linux EC2 user-data (`fileb://`), EC2 `RUNNING` wait (`WaitUntilRunning` / `WaitUntilRunningByID`), ID-targeted lifecycle (`GetStatusByID`, `StartInstanceByID`, `StopInstanceByID`, `DeleteInstanceByID`), EC2 console log fallback (`ec2 get-console-output --latest`), persistent games EBS volume management (`AWS_GAMES_DISK_GB` attached at `/dev/sdf` with `DeleteOnTermination: false`), quota checks, AWS Cost Explorer month-to-date spend, and EventBridge Scheduler daily stop (`internal/aws/watchdog.go`).
- **`internal/redact`** — Zero-dependency secret redaction engine shared by `internal/output` and `internal/stream`, verified against `testdata/fixtures/secret_redaction_cases.json`.
- **`internal/cloudutil`** — Shared stdlib-only cloud helpers (`NormalizeRFC3339`, `FormatList`, `GamesStorageName`) shared across `internal/gcp`, `internal/aws`, and `cmd/cloudrig`.
- **`internal/toolpath`** — Stdlib-only cross-platform CLI binary resolver (`aws`, `gcloud`, `tailscale`, `ssh`, `Moonlight`) shared across `internal/aws`, `internal/gcp`, and `internal/stream`, preferring native AWS CLI v2 over broken `PATH` shims (such as Python-based `aws.cmd`) on Windows.
- **`internal/latency`** — Zero-dependency concurrent TCP-443 regional latency probe for GCP and AWS (`cloudrig latency`).
- **`internal/fx`** — Shared live USD→MYR exchange rate client feeding unified USD / MYR (RM) formatting.
- **`internal/stream`** — Native Moonlight launcher (arbitrary `--resolution` support from `640x480`–`7680x4320` at `24`–`240` FPS, local primary display detection via Win32 `EnumDisplaySettingsW` / `xrandr`, `--capture-system-keys always`, Display Mode `fullscreen`/`borderless`/`windowed`, Video Codec `auto`/`H.264`/`HEVC`/`AV1`, Performance Overlay HUD `GAME_PERF_OVERLAY`, and typed post-launch exit classification), Tailscale IP resolution, private/Tailscale-restricted Sunshine PIN pairing, shared secret redaction (`RedactSecrets`), and OS-aware least-privilege SSH bootstrap log inspection (`gamer@` on Linux, `Administrator@` PowerShell on Windows) with bounded reverse scanning and `FAILED` / `C:\cloudrig-failed` detection.
- **`internal/config`, `internal/contract`, `internal/output`** — Atomic owner-only `.env` batch persistence with strict 5-field cron, embedded-`tzdata` IANA timezone, `GAME_RES`/`GAME_FPS`, and `UI_TOAST_TIMEOUT_SEC` validation, `crypto/rand` credential generation, `--stdin` secret IPC, CLI/GUI contract registry (`--contract`), and NDJSON stderr event streaming.
- **`lib/` & `embed.go`** — Embedded VM provisioning scripts:
  - **Linux (Default, `lib/bootstrap.sh`):** Automated Ubuntu 22.04 headless Xorg (`5120x2160` virtual framebuffer, `30–240` Hz range, `AllowNonEdidModes`), dynamic per-session `cloudrig-display-switch.sh` (`cvt` + `xrandr` via Sunshine `global_prep_cmd`), Tailscale installed first, persistent `/var/lib/cloudrig/cloudrig-ready` reboot guard, NVIDIA KMS disabled for flicker-free Sunshine X11 capture, `packet_size = 1024` for Tailscale MTU, Steam + Sunshine, and Layer 2 3-signal watchdog (systemd/cron).
  - **Windows 11 Pro (`internal/gcp/client.go`):** Zero-touch conversion from Ubuntu 22.04 via `bin456789/reinstall` (DD image or official ISO) with `SetupComplete.cmd` + `CloudRigBoot` first-boot handoff (supporting GCP metadata and AWS EC2 IMDSv2/IMDSv1), automatic online/read-write initialization for secondary persistent games disks (including AWS NVMe EBS volumes), native Layer 2 `CloudRigWatchdog` (`C:\ProgramData\CloudRig\watchdog.ps1`, `watchdog.json`, 1-minute `SYSTEM` Scheduled Task refreshing on every boot), NVIDIA GRID drivers, pinned Virtual Display Driver `25.5.2` seeded with 16:9/16:10/21:9 + custom resolutions up to 240 Hz, Sunshine automatic display matching (`dd_configuration_option = ensure_only_display`, `dd_resolution_option = auto`, `dd_refresh_rate_option = auto`), VB-Audio, VC++/DirectX, Tailscale, Sunshine, and Steam.
  - **Layer 2 3-Signal Watchdog Thresholds (Linux & Windows):** Monitors Tailscale outbound stream traffic (`>= 200 KB/min`), WAN game downloads (`>= 10 MB/min`), and Steam unpacking/disk writes, with a 20-minute boot grace period and hard `GAME_MAX_SESSION_HOURS` cap.

---

## Rust + Slint Frontend (`gui/`)

### Declarative UI (`gui/ui/`)

Hardware-accelerated **Slint 1.19** (`fluent-dark`) **WCAG 2.2 AA** dark slate interface organized into:

- **Core files:** `theme.slint`, `types.slint`, `components.slint`, `app.slint`.
- **7 modular views (`gui/ui/tabs/*.slint`):** `home_tab`, `setup_tab`, `machine_tab`, `safety_tab`, `spending_tab`, `config_tab`, `logs_tab`.
- **Accessibility & layout primitives:** Responsive `920×620px` layouts, full keyboard & AccessKit / Windows UI Automation metadata (`FocusScope`/`FocusRing` and modal focus traps, `SectionHeading` levels, `Card` groupboxes, `DataTable`/`DataTableRow` column announcements, `LabeledLineEdit`/`LabeledComboBox`/`LabeledSlider` wrappers (built on internal `FieldLabelBlock`/`FormFieldLayout` helpers) across all 48 inputs, `ProgressBar` indicators, live-region status banner, and hover/focus-pausing `AccessibleToast` with configurable `UI_TOAST_TIMEOUT_SEC` and persistent error notifications).
- **Key UX workflows:**
  - `ACTIVE CLOUD` live connection status footer and streamlined two-card **Home** launchpad (Hero Cloud Rig + Quick Launch & Pairing with inline 3-step Moonlight pairing guide, 4-step boot readiness stepper with `Cancel Wait`, sync-gated `SYNCING` states, `Managing: <vm>` active target header/switcher, and keyboard-trapped `TARGET VM TO DELETE` confirmation modal).
  - Top-level **Setup** guide with embedded dependency health checks (`moonlight`, `tailscale`, `gcloud`, `aws`, `ssh`), broken shim detection, live `0%–100%` `winget` install/reinstall progress, and GCP/AWS/Tailscale readiness badges.
  - Plain dynamic-currency storage tier selectors (`Balanced SSD` / `Fast Performance SSD` / `Budget HDD` on GCP; `General Purpose SSD` / `Standard SSD` / `High-Speed IOPS SSD` on AWS) and `Auto (Match Client)` display selector.
  - Guided **Safety** daily-stop Time & Timezone pickers with live plain-English schedule preview and optional custom 5-field cron mode, plus inline Spot stockout recovery banners (**Retry Spot** / **Launch On-Demand**).
  - Sticky unified **Config** `Save Changes` / `Discard` bar (`ConfigSaveBar`) with a keyboard-trapped **Unsaved Changes** navigation guard modal.
  - **Spending** tab with live provider-backed hourly rates, restart-persistent session timer (`last_start_time`), interactive monthly cost & egress calculator (GCP 200 GiB/mo Standard Tier free allowance; AWS `$0.09/GB`), Multi-VM Tracker, and live AWS Cost Explorer month-to-date spend.

### Rust Host (`gui/src/` & `gui/Cargo.lock`)

- **Modules:** `main.rs`, `controller.rs`, `backend.rs`, `settings.rs`, `state.rs`, `validation.rs`, `regions.rs`, `updater.rs`, with a committed `gui/Cargo.lock` (`--locked` builds) and headless Slint keyboard-navigation `a11y_tests`.
- **Execution & concurrency model:**
  - Atomically extracts bundled `cloudrig.exe` via `OnceLock` off the UI thread with stale binary pruning.
  - Non-blocking startup backend probes and async clipboard writes.
  - Concurrent subprocess pipe draining, bounded timeouts, and clean process-tree cancellation (`ActiveProcess`).
  - Bridges background Go CLI workers (NDJSON `StageEvent` streaming, paired fetch error events with provider-generation guards, multi-line JSON error condensation, and structured Spot stockout classification) to Slint via an event-driven coalescing wakeup relay (**0 idle wakeups/sec**).
  - Independent busy lanes (`action_in_flight`, `saving_config_count`, `dep_installing`), post-save action sequencing (`PostSaveAction`), dirty-state navigation guards (`PendingNav`), deduplicated single-wave cloud syncs, unified USD/MYR currency formatting, pause-aware `ToastTimer`, on-demand 1 Hz session timer, and adaptive `5s` (transitional) / `30s` (steady-state) background status polling.

---

## Diagnostic Logs Internals

The **Logs** tab renders a single full-height virtualized `ListView` backed by a **600-line ring buffer**:

- Captures both plain-English **frontend UI actions/state changes (`[UI]`)** and **backend CLI events** with UTC timestamps.
- Supports level filters, Newest-First ordering, per-line redacted **Copy** buttons, and a two-click **Clear Logs** → **Confirm Clear?** guard with **Undo Clear**.
- Automatically scrubs active secrets, flags, and tokens before display and copy.
- **Copy All** (async worker thread) and **Download** export an ASCII-safe, redacted diagnostic bundle containing app version, active provider, VM specs, and log history.

---

## Windows Packaging & Release Signing (`packaging/`, `scripts/`)

- **`packaging/cloudrig.iss`** — Inno Setup per-user Windows Installer script producing `cloudrig-setup-vX.Y.Z.exe` (Start Menu & Desktop shortcuts, no admin UAC required).
- **Single-file portable binary** — `cloudrig-slint-gui-vX.Y.Z.exe` embeds `gui/assets/cloudrig.exe` at compile time so users can run the portable app without extra files.
- **`scripts/release-sign`** — Go helper for Ed25519 release public-key derivation and `SHA256SUMS.txt` signing (`SHA256SUMS.txt.sig`).

---

## Related Documentation

- [README](../README.md)
- [CLI Command Reference](CLI.md)
- [Security](SECURITY.md)
- [VM Transitions & Persistent Storage](VM_TRANSITIONS_AND_STORAGE.md)
- [Development & Building from Source](DEVELOPMENT.md)
- [Contributor & Agent Guardrails](../AGENTS.md)
- [Changelog](../CHANGELOG.md)
