# Changelog

All notable changes to **CloudRig (Slint Edition) for Windows** are documented in this file.

## [v0.7.0](https://github.com/skyzea1/cloudrig-slint/releases/tag/v0.7.0) — 2026-12-10
- **CI/CD Semantic Version Rollover Restored:**
  - Restored the `patch`/`minor` cap at `9` rollover rule (`v0.6.9` → `v0.7.0`, `v0.9.9` → `v1.0.0`) in `.github/workflows/windows-build.yml`, which was accidentally overwritten in `v0.6.6` (`81fa7bf`) when adding Inno Setup packaging and caused versions to increment to `v0.6.10`–`v0.6.12`.
  - Synced `docs/windows-build.yml` with the full production workflow (Inno Setup installer + rollover rule).
- **Documentation:**
  - Updated `CHANGELOG.md` with complete release history from `v0.5.3` through `v0.7.0`.
  - Updated `README.md` to cover the Windows Installer, 100% live sync-only discovery, multi-GPU shapes, GCP custom image baking, serial console bootstrap logs, dependency reinstall with live progress, and updated CLI commands.

## [v0.6.12](https://github.com/skyzea1/cloudrig-slint/releases/tag/v0.6.12) — 2026-12-10
- **Strictly Sync-Only Live Cloud Discovery (GCP & AWS):**
  - Removed all hardcoded fallback GPU catalogs, machine presets, region/zone lists, GPU count lists, and Spot/On-Demand price tables across both the Go backend (`internal/gcp`, `internal/aws`, `cmd/cloudrig`) and Rust Slint GUI (`gui/src/controller.rs`, `gui/src/regions.rs`, `gui/src/state.rs`, `gui/ui/types.slint`).
  - Added live GCP Cloud Billing Catalog API (`6F81-5844-456A`) SKU rate lookups (`fetchRegionBillingRates`) for Preemptible and On-Demand GPU/CPU/RAM pricing, and live `listAcceleratorTypes` validation in `CreateInstance`.
  - Populated live `gpu_count` from `ec2 describe-instance-types` for AWS and cleared placeholder defaults to `"—"` / `"Sync required"` until live discovery completes.

## [v0.6.11](https://github.com/skyzea1/cloudrig-slint/releases/tag/v0.6.11) — 2026-12-10
- **Accurate Hardware GPU Counts & Multi-GPU Shapes:**
  - Removed fractional GPU count options (`1/8`, `1/4`, `1/2`) that do not apply to discrete GPUs like NVIDIA L4.
  - Added live discovery for multi-GPU built-in GCP machine shapes (e.g., `g2-standard-*`, `a2-*`, `a3-*` with 1/2/4/8 GPUs) and clamped attachable N1 GPU counts to live hardware limits.
  - Dynamically synced GPU count dropdown options and per-model pricing in the Rust GUI.

## [v0.6.10](https://github.com/skyzea1/cloudrig-slint/releases/tag/v0.6.10) — 2026-12-10
- **Windows 11 Pro & Linux Bootstrap Reliability + Custom Image Baking:**
  - Fixed Windows 11 Pro `reinstall.sh` CLI flags and moved Linux Tailscale setup to Step 1 so VMs join Tailscale early during first-boot setup.
  - Added GCP serial console log inspection (`Check Bootstrap`) with `BootstrapError` event handling and loading indicators.
  - Added 1-click **Save Custom Image** (`cloudrig gcp image create`) to bake a reusable GCP custom image from a configured VM boot disk for ~1–2 min future boots.
  - Fixed `Start VM` vs `Create VM` state guards and added `Pair Sunshine` input validation.

## [v0.6.9](https://github.com/skyzea1/cloudrig-slint/releases/tag/v0.6.9) — 2026-12-09
- **Windows Dependencies Reinstall & Live % Progress Bar:**
  - Passed `--force` to `winget install` when reinstalling broken dependencies so clicking **Reinstall** executes cleanly.
  - Prioritized the official AWS CLI v2 install path over broken user-PATH Python shims and resolved newly installed Windows tools immediately without requiring an app restart.
  - Streamed `winget` output to display real-time `0%–100%` download and installation progress in both the top status banner and the Windows Dependencies card.

## [v0.6.8](https://github.com/skyzea1/cloudrig-slint/releases/tag/v0.6.8) — 2026-12-09
- **UI Fix:** Gave the floating save toast an explicit compact height so it no longer stretches to full window height.

## [v0.6.7](https://github.com/skyzea1/cloudrig-slint/releases/tag/v0.6.7) — 2026-12-09
- **UI Fix:** Set the Windows title bar and taskbar icon on `AppWindow` directly from the rendered RGBA logo.

## [v0.6.6](https://github.com/skyzea1/cloudrig-slint/releases/tag/v0.6.6) — 2026-12-09
- **Windows Installer Release Automation:** Updated `.github/workflows/windows-build.yml` to compile and publish the Inno Setup per-user Windows Installer (`cloudrig-setup-vX.Y.Z.exe`) alongside portable executables.

## [v0.6.5](https://github.com/skyzea1/cloudrig-slint/releases/tag/v0.6.5) — 2026-12-09
- **Installer Script, Dependency Health Checks & UX Polish:**
  - Added Inno Setup per-user Windows Installer script (`packaging/cloudrig.iss`) with Start Menu & Desktop shortcuts and no admin UAC prompt.
  - Added CLI `--version` health checks to detect broken tool shims, `Broken` / `Reinstall` dependency pills, provider-scoped Config/Safety cards, per-card `Unsaved` indicators, Newest-First log ordering toggle, unified & deduplicated logs, ASCII-safe log exports, and unified `GITHUB_TOKEN` persistence.

## [v0.6.4](https://github.com/skyzea1/cloudrig-slint/releases/tag/v0.6.4) — 2026-12-09
- **Windows Config Save & LogsTab Improvements:**
  - Fixed Windows `.env` saving (`os.File.Chmod EWINDOWS`) and added atomic batch `config set`.
  - Fixed `LogsTab` vertical scrolling and added log level filters, per-card Save buttons, setting descriptions, and save confirmation toasts.

## [v0.6.3](https://github.com/skyzea1/cloudrig-slint/releases/tag/v0.6.3) — 2026-12-09
- **In-App Updater Progress:** Added real-time percentage (`%`) download progress bars in the update banner and **Tools & Updates** tab, and hardened `.old` executable cleanup.

## [v0.6.2](https://github.com/skyzea1/cloudrig-slint/releases/tag/v0.6.2) — 2026-12-09
- **Logs Export & Stream Selectors:** Added **Copy** / **Download** diagnostic log export buttons, frontend `[UI]` action logging, and Resolution / FPS / Bitrate dropdown selectors.

## [v0.6.1](https://github.com/skyzea1/cloudrig-slint/releases/tag/v0.6.1) — 2026-12-09
- **GCP Disk Management:** Added `cloudrig gcp disk resize` and `cloudrig gcp disk restore`, automatic guest filesystem expansion (`resize2fs` on Linux, `Resize-Partition` on Windows), and [docs/VM_TRANSITIONS_AND_STORAGE.md](docs/VM_TRANSITIONS_AND_STORAGE.md).

## [v0.6.0](https://github.com/skyzea1/cloudrig-slint/releases/tag/v0.6.0) — 2026-12-09
- **Version Rollover:** Automated semantic minor version rollover from `v0.5.9`.

## [v0.5.9](https://github.com/skyzea1/cloudrig-slint/releases/tag/v0.5.9) — 2026-12-09
- **Machine Configuration UI:** Added GCP-style Region/Zone and GPU type/count dropdown selectors.

## [v0.5.8](https://github.com/skyzea1/cloudrig-slint/releases/tag/v0.5.8) — 2026-12-09
- **Windows 11 Pro Provisioning:** Switched Windows VM provisioning to Windows 11 Pro via `bin456789/reinstall` (DD image / official ISO) + automated gaming drivers (NVIDIA GRID, Virtual Display Driver, VB-Audio, VC++/DirectX, Tailscale, Sunshine, Steam).

## [v0.5.7](https://github.com/skyzea1/cloudrig-slint/releases/tag/v0.5.7) — 2026-12-09
- **Setup Wizard & Multi-VM Cost Estimation:** Added GCP-style VM setup wizard, persistent disk type selector, spot pricing display, and Multi-VM cost estimation in the GUI and Rust controller.

## [v0.5.6](https://github.com/skyzea1/cloudrig-slint/releases/tag/v0.5.6) — 2026-12-09
- **Cloud Inventory & Full Resource Cleanup:** Added multi-VM tracker, non-deleted cloud resource inventory view, optional full resource deletion checkbox (`--include-disks`), GPU vendor filter, VM spec summary card, and Sunshine readiness probe.

## [v0.5.5](https://github.com/skyzea1/cloudrig-slint/releases/tag/v0.5.5) — 2026-12-09
- **Layout & GitHub Token Fixes:** Fixed stretched Slint layouts, JSON null discovery parsing, and GitHub token persistence/verification banner state.

## [v0.5.4](https://github.com/skyzea1/cloudrig-slint/releases/tag/v0.5.4) — 2026-12-09
- **Release Asset Naming:** Renamed release executables to `cloudrig-slint-gui-vX.Y.Z.exe` and `cloudrig-slint-cli-vX.Y.Z.exe` and updated the in-app updater to match.

## [v0.5.3](https://github.com/skyzea1/cloudrig-slint/releases/tag/v0.5.3) — 2026-12-09
- **Documentation:** Updated `CHANGELOG.md` for `v0.5.1`–`v0.5.2` and synced `docs/windows-build.yml`.

## [v0.5.2](https://github.com/skyzea1/cloudrig-slint/releases/tag/v0.5.2) — 2026-12-09
- **CI/CD Semantic Version Rollover:**
  - Updated `.github/workflows/windows-build.yml` so automatic semantic version bumps cap both **patch** and **minor** at `9` (`v0.5.9` → `v0.6.0`, `v0.9.9` → `v1.0.0`) with unlimited **major** versions (`v9.9.9` → `v10.0.0`).
  - Synced the in-repo workflow template in `docs/windows-build.yml` with the updated rollover rule.

## [v0.5.1](https://github.com/skyzea1/cloudrig-slint/releases/tag/v0.5.1) — 2026-12-09
- **Documentation:**
  - Updated `README.md` with the Go 1.23 backend architecture, Rust Slint 1.19 GUI overview, Windows build instructions, aligned `cmd/cloudrig` CLI commands, and corrected `GAME_IDLE_MIN=15` default.
  - Updated `CHANGELOG.md` with full release notes for the `v0.5.0` Slint rewrite and Go backend refactor.

## [v0.5.0](https://github.com/skyzea1/cloudrig-slint/releases/tag/v0.5.0) — 2026-12-09
- **Rust (`Slint 1.19`) Native Windows GUI Rewrite:**
  - Replaced the legacy `egui` frontend with a hardware-accelerated declarative **Slint 1.19** (`fluent-dark`) desktop UI split across `theme.slint`, `types.slint`, `components.slint`, `app.slint`, and 6 modular tab views (`Home`, `Machine`, `Safety`, `Spending`, `Config`, `Logs`).
  - Built an idiomatic Rust host (`main.rs`, `controller.rs`, `backend.rs`, `state.rs`, `regions.rs`, `updater.rs`) using `AppState`/`AppLogic` globals, `VecModel` reactive lists, background Go CLI workers, and single-file `cloudrig.exe` embedding.
- **Go Backend Performance & Concurrency:**
  - Added mutex-protected OAuth2 access token caching with expiry on `gcp.Client` to eliminate redundant JWT signing and token exchanges across requests.
  - Parallelized GCP discovery (FX rate, zones, accelerators, machine types, billing SKUs, instances, disks, snapshots), AWS discovery (FX rate, GPU presets, instances, volumes), and AWS quota checks with `sync.WaitGroup`.
  - Extracted the duplicated USD→MYR exchange rate fetcher into a shared `internal/fx` package and removed duplicate `regionFromZone` and Moonlight open/auto-stop logic.
- **Security, Reliability & Go 1.23 Modernization:**
  - Escaped single quotes and stripped control/newline characters in `BuildWindowsBootScript` to prevent PowerShell injection.
  - Made `.env` persistence atomic (temp file with `0600` + `os.Rename`) and rejected newline injection in `config.Validate` / `config.Save`.
  - Restricted Sunshine's self-signed TLS bypass (`InsecureSkipVerify`) in `stream.PairSunshine` to loopback, private LAN, and Tailscale (`100.64.0.0/10`, `fd7a:115c:a1e0::/48`, `.ts.net`, single-label MagicDNS) hosts.
  - Bounded HTTP response reads with `io.LimitReader`, replaced `http.DefaultClient` with timed HTTP clients, replaced `time.After` polling loops with `time.NewTicker`, added context-aware Moonlight launching (`LaunchMoonlightWithContext`), preserved wrapped errors (`%w`), and surfaced `gcp quota` lookup warnings.
  - Updated Go module path and labels to `github.com/skyzea1/cloudrig-slint`, adopted Go 1.23 stdlib idioms (`slices`, `maps.Keys`, `cmp.Or`, `max`, `strconv`), and added unit tests for `internal/fx`, `internal/gcp`, `internal/stream`, and `internal/config`.
- **CI/CD & Releases:**
  - Added `.github/workflows/windows-build.yml` running `go vet`, `go test -v ./...`, Go/Rust release builds on `windows-latest`, and automated GitHub Release publishing (`cloudrig-gui-v0.5.0.exe`, `cloudrig-v0.5.0.exe`, `cloudrig-slint-x64-v0.5.0.zip`).

## [v0.4.8](https://github.com/skyzea1/cloudrig-win/releases/tag/v0.4.8) — 2026-12-09
- **Release Automation:** Updated `.github/workflows/windows-build.yml` to automatically generate categorized release notes (**New Features**, **Fixes**, **Other Changes**, **Downloads**, and **Full Changelog**) for every release instead of only a compare link.

## [v0.4.7](https://github.com/skyzea1/cloudrig-win/releases/tag/v0.4.7) — 2026-12-09
- **Phase 3 — Native Rust GUI Integration:**
  - Added **Layer 1 Auto-Stop on Moonlight Exit** toggle (`GAME_AUTO_STOP_ON_EXIT`) on **Safety** tab and live status badge on **Home**.
  - Added **Live GPU Quota Checker** (`Check Live GPU Quotas`) on **Safety** and **Machine** tabs with pass/fail table and direct Cloud Quotas Console link.
  - Added **Own PC / Home Server (`$0.00/hr`)** streaming card on **Home** (`Play Own PC`) and `OWN_HOST` / `OWN_MAC` settings in **Config**.
  - Added **Moonlight Display Mode** (`fullscreen` / `borderless` / `windowed`), **Video Codec** (`auto` / `H.264` / `HEVC` / `AV1`), and **Performance Overlay** HUD checkbox in **Config**.
  - Added **AWS Live Month-to-Date Spend (Cost Explorer)** card and **Streaming Egress Cost Breakdown** (`GB/hr` from bitrate vs GCP 200 GiB free tier & AWS `$0.09/GB`) on **Spending** tab.

## [v0.4.6](https://github.com/skyzea1/cloudrig-win/releases/tag/v0.4.6) — 2026-12-09
- **Phase 2 — Go Backend Capabilities:**
  - Implemented **Layer 1 Auto-Stop on Moonlight Exit** for both `cloudrig gcp open` and `cloudrig aws open`.
  - Added `cloudrig own [status|open]` for zero-cloud-cost LAN/Tailscale streaming to a home PC.
  - Added live GPU quota checks (`cloudrig gcp quota --json`, `cloudrig aws quota --json`).
  - Added live AWS Cost Explorer month-to-date spend (`cloudrig aws spend --json`) with USD & MYR conversion.
  - Added config keys `GAME_AUTO_STOP_ON_EXIT`, `GAME_DISPLAY_MODE`, `GAME_VIDEO_CODEC`, `GAME_PERF_OVERLAY`, `OWN_HOST`, and `OWN_MAC`.

## [v0.4.5](https://github.com/skyzea1/cloudrig-win/releases/tag/v0.4.5) — 2026-12-09
- **Phase 1 — Streaming Stability, 3-Signal Watchdog & Softcoded Discovery:**
  - Hardened Linux GPU streaming bootstrap: disabled NVIDIA DRM KMS (`options nvidia-drm modeset=0`), locked virtual `DFP-0` to `1920x1080`, set Sunshine `packet_size = 1024`, `capture = x11`, `encoder = nvenc`, and `csrf_allowed_origins = *`.
  - Upgraded in-VM idle watchdog to a 3-signal detector (Tailscale outbound stream, WAN downloads, Steam unpacking/writes + 20-min boot grace and hard session cap).
  - Enhanced Moonlight launcher with `--capture-system-keys always`, `--display-mode`, `--video-codec`, `--performance-overlay`, and `WaitForExit`.
  - Redesigned the GUI with an Ayis-inspired 6-tab layout (`Home`, `Machine`, `Safety`, `Spending`, `Config`, `Logs`), RM/USD currency toggle, and 100% softcoded live GCP/AWS GPU & pricing discovery.

## [v0.4.4](https://github.com/skyzea1/cloudrig-win/releases/tag/v0.4.4) — 2026-12-09
- Persisted `GITHUB_TOKEN` cleanly across restarts and surfaced clear update-check results.
- Added human-readable region/country labels for GCP zones and AWS regions.
- Added live GCP zone GPU accelerator discovery.

## [v0.4.3](https://github.com/skyzea1/cloudrig-win/releases/tag/v0.4.3) — 2026-12-09
- Versioned release asset filenames (`cloudrig-gui-vX.Y.Z.exe`, `cloudrig-vX.Y.Z.exe`, `cloudrig-win-x64-vX.Y.Z.zip`) and matched versioned `.exe` assets in the in-app updater.

## [v0.4.2](https://github.com/skyzea1/cloudrig-win/releases/tag/v0.4.2) — 2026-12-09
- Supported `KEY=VALUE` syntax in `cloudrig config set` and added `bootstrap-log` command alias.

## [v0.4.1](https://github.com/skyzea1/cloudrig-win/releases/tag/v0.4.1) — 2026-12-09
- Added **VM OS Mode** (`linux` vs `windows`) switcher with pre-baked GCP custom image (plus optional NVIDIA vWS/GRID) and AWS Windows AMI support.
- Added `windows-bootstrap.ps1` and fixed Ubuntu NVIDIA desktop driver installation.

## [v0.4.0](https://github.com/skyzea1/cloudrig-win/releases/tag/v0.4.0) — 2026-12-09
- Bundled `cloudrig.exe` directly inside `cloudrig-gui.exe` for a true single-file Windows portable executable.
- Added custom CloudRig logo/icon, 3-step **Setup Wizard**, state-aware dashboard controls, and 1-click **In-App Updater**.

## [v0.3.1](https://github.com/skyzea1/cloudrig-win/releases/tag/v0.3.1) — 2026-12-09
- Added GCP persistent games disk & snapshot management, cloud-side daily stop schedule, Moonlight 4-digit PIN pairing, and live SSH bootstrap log tailing.

## [v0.3.0](https://github.com/skyzea1/cloudrig-win/releases/tag/v0.3.0) — 2026-12-08
- Initial versioned Windows release with Go CLI backend (GCP & AWS Spot GPU provisioning + Moonlight launcher), native Rust `egui` dark-mode GUI, cloud auto-discovery dropdowns, and NDJSON event streaming.
