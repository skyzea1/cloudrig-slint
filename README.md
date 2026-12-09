# CloudRig (Slint Edition) for Windows

Native Windows x64 cloud gaming controller built in **Go** (CLI backend) + **Rust `Slint`** (single-file declarative native GUI)—no WSL, no Docker, and no Electron.

Spin up Spot GPU gaming VMs on **Google Cloud (GCP)** or **Amazon Web Services (AWS)**, or stream from your **Own PC / Home Server (`$0.00/hr`)** over **Tailscale + Sunshine + Moonlight**, with automatic 3-layer billing protection.

---

## Key Features

- **Single-File Native Windows Slint App:** `cloudrig-gui.exe` bundles `cloudrig.exe` internally and renders a hardware-accelerated dark slate UI powered by **Slint 1.19** (`fluent-dark`) with clean sidebar navigation, live KPI tiles, status pills, and smooth hover/press transitions.
- **100% Softcoded Live GPU & Pricing Discovery:** Queries live GCP zones/accelerators/machine types and live AWS regional GPU offerings + Spot prices with real-time **USD / MYR (RM)** exchange rate conversion.
- **3-Layer Cost Protection (Zero Surprise Bills):**
  - **Layer 1 (Client):** Auto-stops your cloud VM immediately when you close Moonlight (`GAME_AUTO_STOP_ON_EXIT=1`).
  - **Layer 2 (In-VM 3-Signal Watchdog):** Tracks Tailscale outbound stream traffic (`>= 200 KB/min`), WAN game downloads (`>= 10 MB/min`), and Steam unpacking/disk writes (with a 20-minute boot grace period and hard `GAME_MAX_SESSION_HOURS` cap).
  - **Layer 3 (Cloud-Side Schedule):** GCP Instance Schedule daily forced stop (`GCP_DAILY_STOP_CRON`, default `0 4 * * *` in `Asia/Kuala_Lumpur`).
- **Live GPU Quota Checker:** Verify GCP & AWS Spot GPU quotas directly from the **Safety** tab before launching a VM, with pass/fail indicators and direct Cloud Quotas Console links.
- **Own PC / Home Server Mode (`$0.00/hr`):** Launch Moonlight directly against your home gaming PC over LAN or Tailscale (`OWN_HOST`, optional Wake-on-LAN `OWN_MAC`).
- **Moonlight Streaming Controls:** Configure resolution, FPS, bitrate, Display Mode (`fullscreen`, `borderless`, `windowed`), Video Codec (`auto`, `H.264`, `HEVC`, `AV1`), and Performance Overlay HUD (`GAME_PERF_OVERLAY`) plus automatic `--capture-system-keys always`.
- **Linux & Windows VM Modes:**
  - **Linux (Default):** Automated Ubuntu 22.04 headless Xorg (`1920x1080`, NVIDIA KMS disabled for flicker-free Sunshine X11 capture, `packet_size = 1024` for Tailscale MTU) + Steam + Sunshine.
  - **Windows:** Boot from your own pre-baked GCP custom image (with optional NVIDIA vWS/GRID) or AWS Windows AMI.
- **Spending & Egress Estimator:** Interactive monthly cost calculator (Compute + Persistent Disk + Streaming Egress against GCP's 200 GiB/mo Standard Tier free allowance and AWS `$0.09/GB`) plus live **AWS Cost Explorer** month-to-date spend.
- **In-App 1-Click Updater:** Checks GitHub Releases on `skyzea1/cloudrig-slint` (supports private repos via `GITHUB_TOKEN`), downloads, replaces the `.exe`, and restarts automatically.

---

## Quick Start

1. Download the latest **`cloudrig-gui-vX.Y.Z.exe`** from [GitHub Releases](https://github.com/skyzea1/cloudrig-slint/releases).
2. Launch `cloudrig-gui.exe` and open **Config → Setup Wizard**:
   - **Step 1:** Click **Install (winget)** for **Moonlight** and **Tailscale** (if not already installed).
   - **Step 2:** Select your **GCP Service Account JSON** key (with Compute Admin role) or run **`aws configure`**.
   - **Step 3:** Paste a reusable **Tailscale Auth Key** and click **Save & Sync Cloud**.
3. Open the **Safety** tab and click **Check Live GPU Quotas** to confirm your account has GPU quota in your chosen region.
4. Pick your GPU & region in the **Machine** tab, then go to **Home** and click **Create / Build Box** → **Start & Play (Moonlight)**.

---

## Architecture

- **Go Backend (`cmd/`, `internal/`, `lib/`):** Handles GCP/AWS API calls, Spot pricing & quota discovery, Tailscale/Moonlight/Sunshine orchestration, `.env` config, and embedded bootstrap scripts.
- **Rust + Slint Frontend (`gui/`):**
  - `gui/ui/` — Declarative Slint UI (`theme.slint`, `types.slint`, `components.slint`, `app.slint`, and modular `tabs/*.slint`).
  - `gui/src/` — Idiomatic Rust host (`main.rs`, `controller.rs`, `backend.rs`, `state.rs`, `regions.rs`, `updater.rs`) using `mpsc` channels + a 100ms Slint UI-thread timer.

---

## Changelog & Releases

See [CHANGELOG.md](CHANGELOG.md) for a full version-by-version summary, or browse compiled binaries on [GitHub Releases](https://github.com/skyzea1/cloudrig-slint/releases).
