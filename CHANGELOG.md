# Changelog

All notable changes to **CloudRig for Windows** are documented in this file.

## [v0.5.0](https://github.com/skyzea1/cloudrig-slint/releases/tag/v0.5.0) — 2026-12-09
- **Rust Slint Rewrite (`cloudrig-slint`):** Rebuilt the native Windows GUI from `egui` to **Slint 1.19** (`fluent-dark`) with a modular declarative UI (`theme.slint`, `types.slint`, `components.slint`, `app.slint`, and 6 tab views), dark obsidian slate palette, sidebar navigation, live KPI cards, and an idiomatic `mpsc` + Slint timer Rust host controller while keeping the Go CLI backend intact.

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

## [v0.4.0](https://github.com/skyzea1/cloudrig-win/releases/tag/v0.4.0) — 2026-12-09
- Bundled `cloudrig.exe` directly inside `cloudrig-gui.exe` for a true single-file Windows portable executable.
