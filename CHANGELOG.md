# Changelog

All notable changes to **CloudRig (Slint Edition) for Windows** are documented in this file.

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
