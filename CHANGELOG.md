# Changelog

All notable changes to **CloudRig (Slint Edition) for Windows** are documented in this file.

## [v1.0.6](https://github.com/skyzea1/cloudrig-slint/releases/tag/v1.0.6) — 2026-12-18

### Wave 5: GitHub Actions Dependency Updates & Final Release Audit (#241, #242, #243, #244, #245)

- **GitHub Actions Updates (Commit-SHA Pinned, Node.js 24 Compatible):**
  - Bumped `actions/upload-artifact` from `v4.6.2` to `v7.0.2` (#241).
  - Bumped `actions/attest-build-provenance` from `v2.4.0` to `v4.2.2` (#242).
  - Bumped `softprops/action-gh-release` from `v2.6.2` to `v3.0.5` (#243).
  - Bumped `actions/setup-go` from `v5.6.0` to `v7.1.0` (#244).
  - Bumped `actions/checkout` from `v4.4.0` to `v7.0.1` (#245).
- **Final Release Readiness Audit:**
  - Verified documentation links (`README.md`, `docs/UI_STYLE_GUIDE.md`, `CHANGELOG.md`, `PROGRESS.md`), completed 143 / 143 backlog PR triage & consolidation, and validated signed Windows release automation.

## [v1.0.5](https://github.com/skyzea1/cloudrig-slint/releases/tag/v1.0.5) — 2026-12-18

### Wave 4B: Design System, Accessibility, Responsive Shell, Contract Golden Tests & UI Guardrails (#153, #158, #166, #196, #200, #209, #211, #216, #227, #228, #232, #233, #235, #236, #238)

- **Design System Tokens, Primitives & UI Guardrails (#209, #211, #216, #227):**
  - Enforced 4px spacing/radius tokens, centralized theme colors/typography (`Theme.font-mono`, `Theme.overlay-scrim`, `Theme.text-on-danger`), `SegmentedBar`, `SaveStateBadge`, `DisclosureSection`, `Section`, `InsetPanel`, and `InlineStatus` primitives (#211, #216, #227).
  - Added `docs/UI_STYLE_GUIDE.md`, `AGENTS.md` UI rules, `lefthook.yml`, `gui/src/design_system_tests.rs`, and `gui/tests/ui_guardrails.rs` baseline-ratchet lint suite (#209, #211).
- **Responsive Shell, Scalable Typography & DPI-Safe Layouts (#232, #236):**
  - Added a responsive shell (`compact-layout` below `840px`) with a collapsible keyboard-accessible sidebar drawer, top-bar text-scale cycler (`UI_TEXT_SCALE` 100%–200% in 25% steps), and full text wrapping across tabs (#236).
  - Replaced fixed control heights and hardcoded `y` offsets with DPI-safe `min-height` layouts, aligned `DataTable` header/row column widths, and added 920×620 layout and DPI regression tests (#232).
- **Accessibility, Validation, Modals & Inline Diagnostics (#153, #158, #166, #200, #228, #233, #235, #238):**
  - Docked `AccessibleToast` in-flow with global Escape dismissal that preserves active control focus and respects modal precedence (#158).
  - Added live-region `CalloutBanner` & `LiveStatusText`, persistent form labels & `RequiredFieldsLegend`, accessible `ActionButton` names, `NavItem` human-readable `accessible-badge` labels, `SegmentedBar` groupbox labels, and `LogsTab` keyboard scrolling + `list-item` semantics (#153, #166, #200, #228, #233).
  - Added unified `ConfirmActionModal` with keyboard focus trapping and narrow-safe sizing, inline `LabeledLineEdit` validation errors across all tabs, `DepsError` inline `CalloutBanner` diagnostics on Setup, `AwsConfigureResult` feedback, and GCP service-account JSON validation (#235, #238).
- **Structured CLI/GUI Contract Metadata & Golden Round-Trip Tests (#196):**
  - Expanded `internal/contract` with full command/subcommand/flag/arg/event metadata and `error_schema`, added startup `--contract` `events_version=7` compatibility handshake in the GUI, and locked Go/Rust serialization with `testdata/contract/*` golden round-trip tests (#196).

## [v1.0.4](https://github.com/skyzea1/cloudrig-slint/releases/tag/v1.0.4) — 2026-12-18

### Wave 4A: GUI Lifecycle, Action-Scoped Probes, Unified Error Recovery, Session Runner & Spend Ledger (#138, #143, #147, #152, #155, #157, #159, #165, #173, #175, #177, #178, #179, #183, #184, #188, #190, #191, #202, #205, #221, #224, #229, #231)

- **Action-Scoped Probes, Adaptive Polling & Deferred Saves (#138, #143, #147, #152, #155, #159, #165, #190, #191, #205, #221):**
  - Scoped post-action background probes by `ActiveActionKind` (`DepInstall`, `CloudVmState`, `CloudInventory`, `LocalStream`) and replaced global `AppState.busy` with domain-scoped busy lanes (`vm-action-busy`, `cloud-sync-busy`, `saving-config`, `dep-installing`) plus inline button loading spinners (#152, #205).
  - Replaced fixed-cadence polling with adaptive status polling (paused when idle/unconfigured, fast during transitions, steady when running) and added an in-flight overlap guard for bootstrap stage polling (#143, #183).
  - Eliminated silent GUI config overwrites by deferring Layer 1/streaming preset saves into explicit dirty sections, enforcing FIFO serialized config save jobs with dirty-section reconciliation, and surfacing explicit unsaved-changes confirmation prompts across navigation and provider switches (#155, #159, #165, #190, #191).
  - Added single-line log copy, incremental log model updates, lazy hidden Logs tab sync, bounded ring buffers, and coalesced event delivery with configurable toast auto-dismiss timeouts and hover-pause (#138, #147, #221).
- **Setup Readiness & Profile-Aware Cloud Auth Detection (#173, #175, #178, #184):**
  - Deferred initial cloud probes until `ConfigLoaded` restores `CLOUD_PROVIDER`, added profile-aware Windows-safe AWS shared INI credential detection (`AWS_PROFILE` / `AWS_SHARED_CREDENTIALS_FILE` / `AWS_CONFIG_FILE`), and unified GCP/AWS setup readiness computation (`setup-incomplete` and readiness source badges) (#173, #175, #178, #184).
- **Unified NDJSON v7 Diagnostics & Global Error Recovery Banner (#157, #177, #188, #202, #229):**
  - Upgraded the CLI/GUI NDJSON contract to `EventsVersion = 7` with typed diagnostic envelopes (`code`, `category`, `hint`, `recovery`, `detail`) in Go (`internal/diag`, `internal/output/classify.go`) and Rust (`StructuredError`, `ErrorRecovery`) (#202, #229).
  - Hoisted a single global recovery `CalloutBanner` visible across all tabs with severity styling, diagnostic code badges, action-context-gated Spot stockout recovery (preserving existing-VM start hints vs. create stockout recovery), and seven one-click recovery dispatch paths (Spot retry/on-demand, Quota check, Cloud/Tools config navigation, Moonlight/winget retry, Boot timeout diagnostics, Sync Cloud) (#157, #177, #188, #229).
  - Improved partial cloud discovery resilience so partial errors preserve discovered VMs/disks with an amber warning state instead of wiping inventory (#188).
- **Phase-Aware Streaming Sessions, Cost Split & Local Spend Ledger (#179, #224, #231):**
  - Introduced a phase-aware session runner (`SessionPhase::Booting` / `Streaming` / `Stopping`) that disarms the boot timeout once streaming starts, unlocks non-destructive controls during active streaming, tracks live session timers, and guards window close while streaming (#224).
  - Split draft configuration cost estimation from live running VM hourly burn (including attached disk pricing and explicit `Create Box` / `Start Box` actions) (#179).
  - Added local spend ledger tracking (`internal/ledger`), monthly spend budget caps with confirmation override modal and auto-stop enforcement, per-resource monthly storage burn breakdowns, and resilient FX currency fallback (`internal/fx`) (#231).

## [v1.0.3](https://github.com/skyzea1/cloudrig-slint/releases/tag/v1.0.3) — 2026-12-18

### Wave 3B: Multi-VM Targeting, Own PC, Pairing, Storage Controls & Bootstrap Observability (#136, #150, #162, #172, #181, #186, #187, #189, #206, #207, #208, #214, #218, #219, #220, #225, #234, #237)

- **Multi-VM Targeting, Per-VM Tailscale Hostnames & Provider Persistence (#150, #187, #206, #234):**
  - Enforced strict target flag parsing (`--name`, `--zone`, `--instance-id`, `--disk`, `--size`, `--tailscale-host`), normalized `--zone any`, scoped AWS volume/schedule cleanup to the targeted instance, and prevented secondary VMs from accidentally querying the default `.env` `TAILSCALE_HOSTNAME` (#150, #234).
  - Persisted `CLOUD_PROVIDER` across GUI restarts and added explicit `--provider` CLI flag routing across `pair`, `logs`, `preflight`, and `latency` (#187).
  - Derived deterministic per-VM Tailscale hostnames (`DeriveTailscaleHostname`) stored in GCP `tailscale-hostname` labels and AWS `TailscaleHostname` tags, propagating active VM target flags and generation guards across CLI `pair`/`ssh`/`logs`/`watchdog`/`snapshot create` and GUI status polling, Safety, and Spending tabs (#206, #234).
- **Own PC Mode, Guided Sunshine Pairing & Remote Access (#172, #186, #189, #218):**
  - Added Own PC Wake-on-LAN (`own wake`), live reachability probes (`own status`), MAC validation, and inline Own PC Sunshine pairing (#186).
  - Hardened Sunshine pairing with 4-digit PIN validation, Tailscale/Own-PC pre-checks, port `47990` TCP readiness probes, retries, and actionable GUI error hints (#189).
  - Added guided Moonlight pairing (`cloudrig pair status`, `cloudrig moonlight`), automatic pairing detection before launch, pairing recovery banners, Sunshine credential hydration, copyable IP buttons, and one-click RDP/SSH/Sunshine UI remote-access launchers (#172, #218).
- **Display Alignment, Preflight Checks, Storage Controls & Watchdog Sync (#136, #162, #207, #208, #214, #225):**
  - Decoupled `auto` resolution from `auto` FPS with Wayland/macOS/Windows host display probes, structured fallback diagnostics, detected-display preview in Config, high-DPI/ultrawide VDD modes, and `/tmp/cloudrig-display.log` logging (#136, #162, #214).
  - Added backend `cloudrig preflight` command and Setup tab credential tests, plus unified in-app disk resize/delete and snapshot create/restore/delete actions across GCP and AWS (#207, #208; supersedes #225).
- **Watchdog Grace Warnings, Live Metadata Sync & Bootstrap Stage Checklist (#181, #219, #220, #237):**
  - Synced Layer 2 watchdog idle/max-session limits via GCP instance metadata (`cloudrig-watchdog-config`) and AWS EC2 instance metadata tags on save and start (#220).
  - Added in-VM 2-minute shutdown grace warnings (with cancel on resume) and local GUI 10-minute / 2-minute session countdown banners (#181).
  - Automated bounded bootstrap polling with failure surfacing (#219) and structured `[cloudrig:stage]` markers, Linux `ERR` fail-fast trapping, shared console/SSH stage parsing, and a 2-column Slint stage checklist with collapsible console output (#237), keeping all Windows EC2 user-data payloads safely under AWS's 16 KiB limit.

## [v1.0.2](https://github.com/skyzea1/cloudrig-slint/releases/tag/v1.0.2)

### Wave 3A: Backend Performance, Storage Safety & Provisioning Guardrails (#107, #116, #117, #118, #119, #120, #121, #126, #127, #128, #130, #134, #135, #137, #142, #144, #148, #149, #170, #182)

- **Cloud Backend Performance & CLI Consolidation (#107, #116, #117, #118, #119, #120, #121, #126):**
  - Parallelized GCP discovery dependency pipelines (#116), single-pass billing SKU classification with deferred price parsing (#120), filtered paginated aggregated GCP lookups with matched-resource reuse (#118), and concurrent independent AWS EC2 launch/post-launch stages (#117).
  - Decoupled AWS status lookups from pricing subprocesses (`GetStatusWithoutPricing` / `GetStatusByIDWithoutPricing`) with retry backoff and caching (#119), skipped firewalled public IP probes while bounding Tailscale lookups (#107), scoped config validation per command with per-region schedule auto-zone caching (#126), and consolidated shared VM start/open, bootstrap log, and target-flag helpers (#121).
- **Persistent Games Disk & Snapshot Safety (#127, #130, #148, #149, #170, #182):**
  - Added `READY` and active-attachment preflight guards before reusing, resizing, or deleting GCP disks, plus detached failed-create disk rollback with joined error reporting (#127, #149, #182).
  - Hardened Windows and Linux persistent games disk setup: OS-mode label checks (`os-mode`), raw-disk header & ext4/partition-table (`PTTYPE`) refusal guards, UUID `/etc/fstab` mounting with reboot `resize2fs`, and snapshot restore preflight validation (#130, #148, #149).
  - Pinned GCP Spot zone fallback to the existing persistent games disk's zone by default (requiring explicit `--allow-new-games-disk` to create a new empty disk in another zone) and surfaced `WarnEvent` toasts and disk-zone recovery guidance in the Slint GUI (#170).
  - Made GCP snapshot deletion strictly opt-in (`--include-snapshots`) during `destroy --all` and updated the GUI destroy confirmation modal to clarify that global snapshots are preserved (#182).
- **Bootstrap, Reinstall & Streaming Tool Hardening (#128, #134, #135, #137, #142, #144):**
  - Hardened AWS EC2 launch block-device mappings, NVMe EBS sysfs filtering (`Amazon Elastic Block Store` vs ephemeral instance storage), `CLOUDRIG_EXPECT_GAMES_DISK` readiness polling, and volume rollback (#142).
  - Hardened Windows `reinstall.sh` conversion guardrails, deferred games-disk attach (`cloudrig gcp disk attach`), custom-image pre-stop checks (#137), one-time driver-install reboot ordering, `C:\cloudrig-ready` guards, and Sunshine config preservation (#144), while compacting embedded PowerShell handoff payloads to stay safely under EC2's 16 KiB user-data limit.
  - Hardened Linux `i386` Sunshine installs and SSH failure handling (#128), Windows tool path precedence & Moonlight health checks (#134), and extracted `BuildMoonlightArgs` with strict `GAME_BITRATE_KBPS` bounds (#135).

## [v1.0.1](https://github.com/skyzea1/cloudrig-slint/releases/tag/v1.0.1) — 2026-12-16

### Wave 2B: Packaging, Path Canonicalization, Updater State Machine & Wave Automation (#174, #192, #193, #210, #217, #222, #226, #203)

- **Windows PE Metadata, Manifest & Inno Setup Hardening (#174, #226):**
  - Embedded dynamic Windows PE `VS_FIXEDFILEINFO` / string version metadata from `CLOUDRIG_VERSION` and an `asInvoker` Windows 10/11 DPI-aware manifest in `gui/build.rs` (`gui/build_version.rs`), failing release builds fast on invalid metadata and verifying PE fields in CI (#174).
  - Enforced native 64-bit Inno Setup directives (`ArchitecturesAllowed=x64compatible`, `ArchitecturesInstallIn64BitMode=x64compatible`), `WorkingDir: "{app}"`, per-user `CloudRigAppMutex` coordination, `[UninstallDelete]` cleanup for transient updater/backend cache artifacts, and HKCU Uninstall `DisplayVersion` synchronization after in-app self-updates (#174, #226).
- **Canonical User-Data `.env` & Embedded Backend Reliability (#210, #222, #217, #193):**
  - Unified `.env` resolution across Go CLI and Rust GUI (`CLOUDRIG_ENV` → portable `<exe_dir>/.env` / `.portable` marker → per-user `%APPDATA%\CloudRig\.env`), eliminating fragile working-directory drift while preserving `%APPDATA%\CloudRig\.env` across uninstalls and upgrades (#210, #217).
  - Hardened `.env` parent directory creation (`0700` on Unix) and lossless `formatEnvValue`/`parseEnvValue` round-tripping for quotes, backslashes, `#`, and boundary spaces; hardened Windows `aws configure` launching via native `OsString`/`PathBuf` and `CREATE_NEW_CONSOLE` (#193).
  - Preferred the embedded CLI backend on bundled Windows builds with streaming SHA-256 cache verification, atomic `MoveFileExW` extraction (`updater::replace_file_atomic`), a resettable `Mutex` backend cache, structured extraction diagnostics, portable zip parity (removing duplicate sibling `cloudrig.exe`), and an inline **Retry Backend** recovery action in the status banner (#222, #217).
- **Pure Updater Helpers & Typed Capability/Error State Machine (#192, #203):**
  - Extracted pure unit-testable updater helpers (`is_valid_pe_file`, `swap_binary_with_rollback`, `parse_release_check_response`), fixed SemVer 2.0.0 `+build` metadata/pre-release precedence, case-insensitive `Bearer`/`Token` sanitization, and aligned Windows `TokenUser` FFI reads (#192).
  - Added typed `UpdateCapability` (`UpToDate`, `VerifiedOneClickReady`, `ManualDownloadOnly`) and `UpdateErrorKind` (`AuthInvalid`, `AuthForbidden`, `RateLimited`, `Network`, `ReleaseInvalid`, `VerifyFailed`) state machines across backend and Slint UI—decoupling the `GitHub Token` status pill from update apply failures, distinguishing HTTP 403/429 rate limits from auth errors, and adding a crimson failure-recovery banner with `Retry Update` and `Open Releases` actions (#203).
- **Autonomous Wave Execution & CI Automation:**
  - Appended the Autonomous Execution & CI Loop Protocol to `AGENTS.md`, added `.github/workflows/wave-automation.yml` (`wave-automerge` via `WAVE_AUTOMERGE_TOKEN` + automatic `--log-failed` PR comments), `scripts/wave-watcher.sh`, and `PROGRESS.md`.

## [v1.0.0](https://github.com/skyzea1/cloudrig-slint/releases/tag/v1.0.0) — 2026-12-16

### Wave 2A: Defense-in-Depth Security & Supply-Chain Hardening (#103, #104, #105, #106, #132, #139, #185, #176, #115)

- **Network, OAuth2 & DNS Rebinding Protections:**
  - Validated GCP service-account `token_uri` against trusted Google HTTPS endpoints and disabled HTTP redirects during OAuth2 JWT token exchange (#103).
  - Enforced `isAllowedIP` (with IPv4-mapped IPv6 unmapping) on every resolved IP inside a custom `http.Transport.DialContext` in `pairSunshine` before opening TCP/TLS connections, preventing DNS rebinding and spoofing (#104).
- **Local Storage, Execution & Updater Security:**
  - Moved AWS Spot price cache to a private `0700` per-user cache directory (`os.UserCacheDir`) with atomic temp-file writes (#105).
  - Added trusted OS-directory system binary resolution (`gui/src/sysbin.rs`) so GUI invocations of `curl`, `winget`, `powershell`, and `cmd` cannot be hijacked via current-directory or untrusted `PATH` binaries (#139).
  - Bound signed release asset versions strictly to the release tag in `gui/src/updater.rs` and enforced monotonic SemVer checks to block downgrade and spoofed-tag attacks (#132).
- **Unified Secret Redaction & CLI Masking:**
  - Unified Go (`internal/redact`) and Rust (`gui/src/redact.rs`) secret redaction with 15 shared cross-language parity fixtures (`testdata/fixtures/secret_redaction_cases.json`), covering GCP private keys, AWS keys/session tokens, `Authorization` headers (`Bearer`/`Basic`/`token`), Google `ya29.` tokens, GitHub tokens, Tailscale keys, CLI credential flags, and NDJSON/log streams (#185).
  - Masked secret values (`***`) by default in `cloudrig config list` and `cloudrig config get` unless `--reveal-secrets` is passed (updated GUI `fetch_config` accordingly), scrubbed updater `curl` stderr and presigned URL query tokens, and cleared sensitive env vars in VM scripts (#176).
- **VM Bootstrap ACLs & Cryptographic Pinning:**
  - Hardened Windows bootstrap staging ACLs (`C:\ProgramData\CloudRig` and `bootstrap.ps1` restricted to `SYSTEM` and `Administrators`) and deleted `bootstrap.ps1` from both staged paths after setup completion (#106).
  - Pinned third-party Linux and Windows VM bootstrap download URLs (`reinstall.sh`, Tailscale keyring/MSI, Sunshine `.deb`/MSI, NVIDIA GRID driver, Virtual Display Driver, VC++ Redist, DirectX, VB-Audio) with fail-closed SHA-256 verification (#115).

## [v0.9.9](https://github.com/skyzea1/cloudrig-slint/releases/tag/v0.9.9) — 2026-12-16

### Wave 1B: Core Foundations, Toolchain Modernization & Dead-Code Cleanup (#129, #108, #110, #114, #154, #213, #133, #145, #160, #215)

- **Toolchain & Cleanup:**
  - Replaced unmaintained `winres` build dependency with `winresource` (`gui/Cargo.toml`, `gui/Cargo.lock`, `gui/build.rs`) (#129).
  - Removed unused `lib/windows-bootstrap.ps1` and its test audit, plus legacy `ProbeTCP`/`pollInterval` shims, unused Go wrappers (`listAcceleratorTypes`, `extractSerialBootstrapLines`), dead Slint save callbacks / `recent-logs` pipeline, and stale Rust `#[allow(dead_code)]` suppressions (#108, #110, #133, #213).
- **Shared Go & Rust Helpers + Testability:**
  - Extracted shared cloud helpers (`NormalizeRFC3339`, `FormatList`, `GamesStorageName`) into `internal/cloudutil` and `(*Env).ValidateSafetySettings` into `internal/config` (#114).
  - Introduced injectable `streamRuntime` (`internal/stream/runtime.go`) and `cliDeps` (`cmd/cloudrig/deps.go`) structs with parallel Go unit tests (#154).
  - Consolidated duplicated Rust GUI helpers (`JsonFetchFailure`/`JsonFetchErrorPolicy::into_event`, `build_active_vm_rows`, `state::is_built_in_gpu_machine_type`) and extracted internal Slint `FieldLabelBlock`/`FormFieldLayout` form layout primitives with zero visual diff (#145, #215).
  - Hardened `gcp_region_from_zone` edge-case guards, expanded `gui/src/regions.rs` and `gui/src/state.rs` unit tests, and made `TestDiscoverCriticalPathTwoStages` deterministic under Windows `-race` CI scheduling jitter (#160).

## [v0.9.8](https://github.com/skyzea1/cloudrig-slint/releases/tag/v0.9.8) — 2026-12-16

### Wave 1A: CI Verification Gates, Release Hardening & Documentation Refactor (#102, #109, #112, #113, #123, #140, #141, #212, #201, #239)

- **CI Supply-Chain & Execution Hardening (`.github/workflows/windows-build.yml`, `.github/dependabot.yml`):**
  - Pinned all GitHub Actions references to immutable commit SHAs and added weekly Dependabot updates for `github-actions` (#102).
  - Added job-level `timeout-minutes` limits (`verify: 30`, `build-windows: 45`, `publish-release: 15`) (#109).
  - Enforced PowerShell 7.4+ strict native error handling (`$ErrorActionPreference = 'Stop'; $PSNativeCommandUseErrorActionPreference = $true`) via job-level `defaults.run.shell` and materialized `git tag` arrays before pipeline truncation (#112).
  - Gated manual `workflow_dispatch` runs to dry-run artifact builds by default (`publish_release: false`), split PR/dry-run vs. release concurrency groups, and enforced fail-closed `RELEASE_SIGNING_KEY` signing with explicit `SHA256SUMS.txt` / `SHA256SUMS.txt.sig` uploads and `fail_on_unmatched_files: true` (#113, #123).
- **Expanded PR Verification, Bootstrap Linting & Installer Smoke Testing:**
  - Added `bash -n lib/bootstrap.sh` and `shellcheck --severity=warning lib/bootstrap.sh` checks to `verify`, `lefthook.yml`, and `AGENTS.md` (#140).
  - Hardened `lefthook.yml` (`gofmt` exit-code propagation, `--locked` on Clippy/Rust tests, expanded `go-test`/`rust-fmt` globs) and aligned `.github/pull_request_template.md` (#141).
  - Built bundled `gui/assets/cloudrig.exe` (`> 1024` bytes) in PR `verify` so `has_bundled_backend` is compiled and tested on pull requests, and ported subprocess pipe-drain/timeout/cancel and Windows NTFS owner-only DACL tests to run natively on Windows (#212, #122).
  - Added a silent Windows Inno Setup smoke test (install, upgrade preserving `.env`, uninstall) in `build-windows`, plus targeted unit tests for `DefaultEnvPath`, non-ASCII `.env` paths, `CheckDeps`/`probeCLI`, `winget` progress parsing, and Windows NTFS DACL verification (#201).
- **User-Facing README & Modular `docs/` Refactor (#239):**
  - Refactored `README.md` into a concise 99-line user landing page and moved deep-dive technical guides into `docs/CLI.md`, `docs/ARCHITECTURE.md`, `docs/SECURITY.md`, and `docs/DEVELOPMENT.md`.
  - Updated `AGENTS.md` to codify keeping `README.md` concise and user-facing while routing implementation details to `CHANGELOG.md` and `docs/*.md`.

## [v0.9.7](https://github.com/skyzea1/cloudrig-slint/releases/tag/v0.9.7) — 2026-12-14
- **WCAG 2.2 Accessibility Pass (`#59`, `#60`, `#55`, `#56` — Completes Wave 5 & Full Backlog 100%):**
  - **Accessible Progress Indicators, Live Regions & Adjustable Toast Timing (`#59`):** Added reusable `ProgressBar` (`accessible-role: progress-indicator`, `0..100` integer `accessible-value`, `accessible-label`, integer-debounced updates) replacing inline progress rectangles in the top status banner (`gui/ui/app.slint`), **Config → Tools & Updates** (`gui/ui/tabs/config_tab.slint`), and **Setup → Step 1** (`gui/ui/tabs/setup_tab.slint`). Added `AccessibleToast` (`polite`/`assertive` live region, hover/focus pause-and-resume via `ToastTimer`, persistent error toasts, `"Dismiss notification"` accessible label, sticky `ConfigSaveBar` Y-offset), live-region announcements on the top status banner, and the `UI_TOAST_TIMEOUT_SEC` (`4s` / `10s` / `20s` / `Off (Manual dismiss)`) setting in **Config → Notifications & Accessibility** (`internal/config/config.go`, `gui/src/controller.rs`, `gui/src/settings.rs`).
  - **Shared Custom Control Keyboard Navigation & Regression Suite (`#60`):** Added `accessible-checkable: true` on `SegmentedOption` (`gui/ui/components.slint`) and a shared-thread 7-tab headless Slint accessibility test (`a11y_tests::keyboard_navigation_and_activation_across_custom_controls` in `gui/src/main.rs` and `gui/src/controller.rs`) verifying `Tab`/`Shift+Tab` traversal, `Return`/`Space` activation across sidebar `NavItem`s and top-bar `SegmentedOption`s, disabled `ActionButton` exclusion, toast dismissal, and `Confirm Delete Cloud VM` focus-trap / `Escape` handling.
  - **Semantic Headings, Accessible Card Groupboxes & Data Tables (`#55`):** Added `SectionHeading` (levels 1–3), `Card` (`heading`, `subtitle`, `heading-level`, `accessible-title`, `accessible-role: groupbox`), `DataTable` (`list` role + `accessible-item-count`), and `DataTableRow` (`list-item` role + column-labeled `row-label`/`row-description`) in `gui/ui/components.slint`, migrating all 26 `Card` containers, all visual headings across `app.slint` and all 7 tabs, and all 4 multi-column tables (Windows Dependencies in Setup & Config, GPU Catalog, GPU Quotas), while marking the decorative brand logo `accessible-role: none`.
  - **Labeled Form Wrappers Across All 48 Inputs (`#56`):** Exported `LabeledLineEdit`, `LabeledComboBox`, and `LabeledSlider` in `gui/ui/components.slint` (binding `accessible-label`, `accessible-description`, and `(required)` suffixes directly on the inner focusable widgets) and migrated all 48 form controls across all 6 input-bearing tabs (`config_tab`, `setup_tab`, `machine_tab`, `safety_tab`, `home_tab`, `spending_tab`), eliminating `SettingLabel` and all raw `LineEdit`/`ComboBox`/`Slider` usages outside `components.slint`.

## [v0.9.6](https://github.com/skyzea1/cloudrig-slint/releases/tag/v0.9.6) — 2026-12-14
- **Plain-English Copy & Guided Desktop Controls (`#69` — Wave 4B):**
  - Cleaned up app shell labels in `gui/ui/app.slint` (window title `CloudRig {version} — Cloud Gaming`, version-only sidebar subtitle, and an `ACTIVE CLOUD` footer status card showing the active provider and live connection status instead of stack labels).
  - Replaced internal script names, env keys, and raw cloud disk SKUs across `MachineTab`, `ConfigTab`, `types.slint`, and `gui/src/settings.rs` (`disk_display_label`) with plain-English copy (`Windows 11 Pro (Automated Setup)`, `Custom Windows Image URL (optional)`, `your Sunshine password`, and plain storage tiers: `Balanced SSD` / `Fast Performance SSD` / `Budget HDD` for GCP and `General Purpose SSD` / `Standard SSD` / `High-Speed IOPS SSD` for AWS) while keeping `.env` keys and CLI compatibility unchanged.
  - Upgraded Safety Tab Layer 3 (`gui/ui/tabs/safety_tab.slint`, `gui/src/controller.rs`) with structured **Daily Stop Time** (`12:00 AM`–`11:00 PM`) and **Timezone** preset dropdown pickers (plus custom IANA timezone input), a live plain-English schedule preview banner, and a `Use custom cron schedule (advanced)` toggle that auto-enables for non-standard `.env` cron expressions and refreshes cleanly on provider switch or discard.
  - Added an inline 3-step **How to pair Moonlight:** guide inside the `HomeTab` **Quick Launch & Pairing** card (`gui/ui/tabs/home_tab.slint`), renamed `Pair Sunshine` to `Pair Moonlight`, and rewrote OS mode, storage tier, and machine selection UI logs in `gui/src/controller.rs` to readable summaries without raw env keys or Rust debug formatting.
- **Responsive 920px Layouts, Unified Currency Helpers, Logs UX & Keyboard Accessibility (`#73` — Completes Wave 4B & All of Wave 4 100%):**
  - Reflowed core desktop views for the 920×620px minimum window size: constrained outer `ScrollView` content width (`content-scroll.visible-width`) in `gui/ui/app.slint`, split `HomeTab`'s Hero action bar into two rows (`gui/ui/tabs/home_tab.slint`), reflowed `MachineTab`'s live monthly estimate strip into two rows, and rebalanced GPU catalog columns (`Machine` 108px, `Spot / hr` 70px, `On-Demand` 78px, `Status` 42px, `Action` 74px) with word-wrapped flexible `GPU / Specs` (`gui/ui/tabs/machine_tab.slint`).
  - Upgraded `LogsTab` (`gui/ui/tabs/logs_tab.slint`, `gui/ui/app.slint`, `gui/src/controller.rs`) to bypass the outer `ScrollView` (`active-tab == 6`) for a single flexible full-height log viewport with per-line **Copy** buttons (`copy-log-line`, redacted) and a two-click **Clear Logs** → **Confirm Clear?** guard with **Undo Clear** recovery (`cleared_logs_backup`).
  - Unified currency formatting (`format_money_value`, `format_total_money_value`, `format_gb_rate_value`, `gcp_disk_type_options_for`, `aws_disk_type_options_for`) across monthly totals, AWS spend, egress tips, and dynamic plain-English storage tier `ComboBox` labels so USD mode shows clean `$` amounts with zero `RM` leakage or duplicate `$X.XX ($X.XX)` strings.
  - Added `FocusScope`, `FocusRing`, `Enter`/`Space` activation, and Slint accessibility metadata to `SegmentedOption` (`gui/ui/components.slint`), and wrapped `Confirm Delete Cloud VM` (`gui/ui/app.slint`) in a keyboard-trapped `FocusScope` (initial focus on `Cancel`, `Tab`/`Shift+Tab` loop, `Escape` dismissal restoring focus to `nav-home`).

## [v0.9.5](https://github.com/skyzea1/cloudrig-slint/releases/tag/v0.9.5) — 2026-12-14
- **Streamlined Launchpad, Top-Level Setup Tab & Unified Config Save Bar (`#76` — Wave 4B):**
  - Streamlined `HomeTab` (`gui/ui/tabs/home_tab.slint`) into a focused two-card launchpad (**Hero Cloud Rig** with disambiguated `Start & Play` + `Create VM Only` / `Start VM Only`, `Stop VM`, and right-aligned `Delete VM`, plus a compact **Quick Launch & Pairing** card combining `Own PC / Home Server` and `Moonlight Pairing`), removing duplicate per-card refresh triggers in favor of top-bar **Sync Cloud** while preserving `#75`'s `Managing:` target badge, inline `Target VM:` switcher, and sync-gated `SYNCING` states.
  - Relocated **Cloud VMs (Multi-VM Tracker & Per-VM Cost Estimator)** into `SpendingTab` (`gui/ui/tabs/spending_tab.slint`) and **Cloud Resource Inventory (Non-Deleted)** into `SafetyTab` (`gui/ui/tabs/safety_tab.slint`), carrying `#75`'s `Syncing...` loading states, `Active Target` pill, and `Manage` actions into both tabs.
  - Promoted the Setup Wizard into a top-level **Setup** sidebar tab (`gui/ui/tabs/setup_tab.slint`, `gui/ui/app.slint`) with an amber `!` badge when setup is incomplete, embedded the live Windows dependency checklist and required-tool readiness pill (`compute_deps_readiness`) in Step 1, wired real AWS credential detection (`has_aws_credentials` checking env vars, `.env`, `~/.aws/credentials`, `~/.aws/config`, and verified AWS discovery) into `update_setup_incomplete`, and bound Step 3's Tailscale badge to persisted `saved-tailscale-auth-key` (`Unsaved` vs `✓ Saved`).
  - Unified `ConfigTab` (`gui/ui/tabs/config_tab.slint`, `gui/ui/app.slint`, `gui/ui/types.slint`, `gui/src/controller.rs`) by removing per-card Save buttons and auto-save on GCP key browsing, adding a sticky bottom `ConfigSaveBar` (`Save Changes` / `Discard`) driven by computed `has-unsaved-changes` (including `github-dirty`), and routing tab, Config section, and cloud provider switches through an accessible, keyboard-trapped `UnsavedChangesModal` (`FocusScope`, `FocusRing`, `Tab`/`Shift+Tab` trap, `Escape` cancel, and focus restoration back to the active sidebar `NavItem`).

## [v0.9.4](https://github.com/skyzea1/cloudrig-slint/releases/tag/v0.9.4) — 2026-12-14
- **Unified Active VM Targeting & Sync-Gated Home States (`#75` — Wave 4B):**
  - Added an active VM target header badge (`Managing: <name> (<location>) · <Selected VM | .env default>`) and compact inline **Target VM** switcher pills in `HomeTab` (`gui/ui/tabs/home_tab.slint`, `gui/ui/types.slint`, `gui/src/controller.rs`), keeping Hero metrics, status pills, session timer, and cost estimation synchronized with the selected VM (`active_vm_target`, `active_vm_is_running`, `active_target_hourly_usd`) and falling back cleanly to the `.env` default if a selected VM disappears.
  - Updated `Start & Play`, `Stop VM`, `Start VM` (`create_or_start_box`), `Delete VM`, `Check Bootstrap` (`backend::fetch_bootstrap`), and `Save Custom Image` to pass explicit `--name`/`--zone` (GCP) or `--instance-id` (AWS) target flags, renamed the Cloud VMs row badge/button to `Active Target` / `Manage`, and triggered post-action discovery refreshes alongside status polls.
  - Extended `cloudrig logs` / `bootstrap-log`, `cloudrig gcp image create [--name <vm-name>] [--zone <zone>] [--image-name <image-name>]`, and `cloudrig aws destroy [--instance-id <id>]` (`cmd/cloudrig/main.go`, `internal/aws/client.go`), adding `aws.DeleteInstanceByID` (canceling persistent Spot requests before termination and tracking region-scoped terminated volumes for cleanup).
  - Added a `TARGET VM TO DELETE` confirmation summary block inside the `Confirm Delete Cloud VM` modal (`gui/ui/app.slint`) displaying the exact target VM name, source (`.env default` or `Selected VM`), zone/region, and AWS instance ID.
  - Added `cloud-synced` and `cloud-syncing` state gating (`maybe_finish_cloud_sync`, defaulting `vm-state` to `SYNCING` and `vm-missing` to `true`), disabling Hero lifecycle actions and showing explicit syncing copy in Hero, Cloud VMs, and Resource Inventory cards on cold start and provider switches until both status and discovery sync complete.

## [v0.9.3](https://github.com/skyzea1/cloudrig-slint/releases/tag/v0.9.3) — 2026-12-14
- **Dynamic Per-Session Display Matching via Sunshine & Moonlight (`#63` — Wave 4B):**
  - Added strict display validation and sanitization (`ParseResolution`, `SanitizeResolution`, `SanitizeFPS` in `internal/config/config.go` and `.env.example`), allowing `GAME_RES=auto` or any `<width>x<height>` within `640x480`–`7680x4320` and `GAME_FPS` within `24`–`240` while keeping existing defaults (`1920x1080`, `60`) backward compatible.
  - Updated `stream.LaunchMoonlightWithContext` (`internal/stream/moonlight.go`) to pass `--resolution <width>x<height>` for arbitrary 16:9, 16:10, 21:9, and custom resolutions, added primary local monitor detection (`internal/stream/display*.go` via Win32 `EnumDisplaySettingsW` on Windows and `xrandr --current` on Unix), and resolved `GAME_RES=auto` via `resolveLaunchDisplay` (`cmd/cloudrig/main.go`).
  - Added **Auto (Match Client)** at index `0` in the Resolution selector (`gui/ui/tabs/config_tab.slint`, `gui/ui/types.slint`, `gui/src/controller.rs`) and formatted `auto` cleanly in the Home VM specification summary.
  - Upgraded Linux VM provisioning (`lib/bootstrap.sh`, `internal/gcp/client.go`) with a `5120x2160` minimum virtual framebuffer, `30.0–240.0` Hz refresh range, `AllowNonEdidModes`, and `/usr/local/bin/cloudrig-display-switch.sh` registered in Sunshine `global_prep_cmd` to dynamically switch `DFP-0` via `cvt` + `xrandr` on stream start and restore the fallback mode on stream end; gzipped Linux EC2 user-data (`fileb://` via `gzipUserData` in `internal/aws/client.go`) for ample headroom under EC2's 16,384-byte limit.
  - Updated Windows VM bootstrap (`buildVDDSettingsPayload` in `internal/gcp/client.go`) to seed `C:\VirtualDisplayDriver\vdd_settings.xml` (and legacy `C:\IddSampleDriver\option.txt` if present) with 16:9, 16:10, and 21:9 resolutions up to 240 Hz plus any custom `GAME_RES`/`GAME_FPS`, and enabled `dd_configuration_option = ensure_only_display`, `dd_resolution_option = auto`, and `dd_refresh_rate_option = auto` in Windows `sunshine.conf`.

## [v0.9.2](https://github.com/skyzea1/cloudrig-slint/releases/tag/v0.9.2) — 2026-12-14
- **Split GUI Busy Lanes, Post-Save Sequencing & Quick-Toggle Action Guards (`#62` — Completes Wave 4A 100%):**
  - Replaced shared `AppController.busy` / `saving_settings` flags with independent operation lanes (`action_in_flight`, `saving_config_count`, `dep_installing`, `post_save_action`) and exposed `AppState.saving-config` alongside `AppState.busy` in `gui/src/controller.rs`, `gui/ui/types.slint`, and `gui/ui/app.slint`, updating the top status indicator and `Working...` badge while preventing `SettingsSaved` or latency results from clearing an active action lock or overwriting its status banner.
  - Added `PostSaveAction` (`None`, `RefreshCloud`, `CreateOrStartBox`) and `AppLogic.save-and-create-box()`, wiring the Machine wizard's **Create Cloud VM** button (`!AppState.busy && !AppState.saving-config && AppState.backend-ok`) to persist `.env` first and invoke `create`/`start` only after `SettingsSaved { ok: true }`.
  - Added `SegmentedOption.enabled` in `gui/ui/components.slint` and bound OS mode, disk type, Spot pricing, GCP network tier, and Layer 1 auto-stop quick toggles in `MachineTab` and `SafetyTab` to `!AppState.busy && AppState.backend-ok`, while logging `[WARN]` diagnostics when `start_action`, `save_and_create_box`, or `on_install_dep` reject overlapping operations.

## [v0.9.1](https://github.com/skyzea1/cloudrig-slint/releases/tag/v0.9.1) — 2026-12-14
- **Paired Fetch Error Events, Quota JSON Contract Alignment & Multi-Line GCE Error Parsing (`#68` — Wave 4A):**
  - Added paired error events (`StatusError`, `GcpDiscoverError`, `AwsDiscoverError`, `QuotaError`, `AwsSpendError`) to `BackendEvent` and `JsonFetchErrorPolicy` (`gui/src/state.rs`, `gui/src/backend.rs`) and handled them in `AppController` (`gui/src/controller.rs`) to clear `checking_quota`, `checking_spend`, and stale syncing indicators while surfacing an actionable red error banner, error hint, and toast (preserving `#74`'s `status_in_flight_gen` cleanup and adaptive polling timer).
  - Extended monotonic `provider_generation` guards across `GcpDiscovered`/`GcpDiscoverError`, `AwsDiscovered`/`AwsDiscoverError`, and `QuotaLoaded`/`QuotaError` alongside `StatusLoaded`/`StatusError` so stale responses after rapid provider switches are discarded.
  - Updated `handleGCP`'s fallback `quota` path via `buildFallbackGCPQuotaReport` (`cmd/cloudrig/main.go`) to emit a typed `gcp.QuotaReport` with structured `[]gcp.QuotaItem` entries (`GPUS_ALL_REGIONS`, `PREEMPTIBLE_NVIDIA_T4_GPUS`, `PREEMPTIBLE_NVIDIA_L4_GPUS`), matching Rust's `QuotaReport` schema even without GCP credentials.
  - Added `formatGCEAPIError` (`internal/gcp/client.go`) and `extract_json_error_summary` (`gui/src/backend.rs` across `clean_log_message`, `extract_clean_stderr`, and `run_action_command_blocking`) so multi-line Google Compute Engine JSON errors condense into a single human-readable diagnostic line instead of collapsing to `{`.
  - Separated `saving_settings` (`saving_settings_in_flight`) from active action `busy` state (`effective_busy()`) so `SettingsSaved` never clears an in-flight action lock and `start_action` / `start_boot_wait_action` reject launches while saves are in flight.

## [v0.9.0](https://github.com/skyzea1/cloudrig-slint/releases/tag/v0.9.0) — 2026-12-14
- **CLI Boot-Wait Loop, Structured NDJSON Stage Progress & Adaptive GUI Polling (`#74` — Completes Wave 3C & All of Wave 3 100%):**
  - Added `cmd/cloudrig/boot_wait.go` (`refreshPostStartIP`, `waitForStreamingReady`, `populateStreamingReadiness`, `BOOT_WAIT_TIMEOUT_SEC` defaulting to `180s`) and wired `cmd/cloudrig/open.go` (`runOpenSession`) to emit structured NDJSON stage events (`vm-start`, `ip-refresh`, `network-wait`, `sunshine-probe`, `moonlight`) while polling post-start public IP, Tailscale peer resolution, and Sunshine TCP `47989` every `3s`, naming the last completed stage on timeout and preserving detached Layer 1 auto-stop.
  - Added `aws.WaitUntilRunning`, `aws.WaitUntilRunningByID`, `aws.GetStatusByID`, and `aws.StartInstanceByID` (`internal/aws/client.go`) with explicit multi-VM `--name`/`--zone`/`--instance-id` targeting (`parseTargetFlags`) across GCP and AWS `status`, `start`, and `open`, and populated live `tailscale_ip` and `sunshine_ready` on `RUNNING` VMs in both `gcp.InstanceStatus` and `aws.InstanceStatus`.
  - Added NDJSON `BackendEvent::StageEvent` parsing, monotonic `action_id` + `ActiveProcess` process-tree cancellation (`taskkill /T /F` on Windows, `kill -TERM` on Unix), `CLOUDRIG_ACTION_TIMEOUT_SECS` override, and provider-generation-guarded `StatusLoaded`/`StatusFailed` in `gui/src/backend.rs` and `gui/src/state.rs`.
  - Added a live 4-step Home tab boot readiness stepper (`VM Started`, `IP Assigned`, `Tailscale Online`, `Waiting for Sunshine (47989)...`), `● BOOTING · MM:SS` / `● ONLINE READY` + `Sunshine: Checking...` / `Sunshine: Online` hero pills, `Launching...` / `Cancel Wait` controls, timeout recovery buttons (`Check Bootstrap` / `Stop VM`), and dedicated adaptive `slint::Timer` background status polling (`5s` during transitional/unready states, `30s` steady-state, at most one in-flight request per provider) in `gui/src/controller.rs` and `gui/ui/tabs/home_tab.slint`.
  - Replaced POSIX shell shims in `internal/stream/moonlight_test.go` with a cross-platform `TestMain` self-reexec helper so Moonlight exit classification tests execute on Windows CI runners.
- **Version Rollover:**
  - Automated semantic minor rollover from `v0.8.9` → `v0.9.0`.

## [v0.8.9](https://github.com/skyzea1/cloudrig-slint/releases/tag/v0.8.9) — 2026-12-14
- **Automatic Multi-Zone Spot Fallback & Inline GUI Stockout Recovery (`#67` — Completes Wave 3B 100%):**
  - Added intra-region GCP multi-zone Spot fallback (`ResolveCandidateZones`, `CreateInstanceWithOptions`, `IsStockoutError` in `internal/gcp/client.go` and `internal/gcp/disk.go`), prioritizing any zone with an existing persistent games disk, then the configured preferred zone, then remaining live eligible zones; cleans up newly created empty games disks in failed zones while warning before falling back away from an existing disk, persists the winning concrete zone to `GCP_ZONE` in `.env`, and never silently switches from Spot to Standard.
  - Added `ResolveInstanceZone` and `ResolveDiskZone` across GCP `stop`, `destroy`, `disk`, `snapshot create`, and `watchdog` so `GCP_ZONE=Any` works cleanly across lifecycle commands.
  - Added AWS pre-launch duplicate EC2 protection (`GetStatus` guard) and automatic multi-AZ Spot fallback (`listEligibleAvailabilityZones`, `IsCapacityError`, `CreateInstanceWithOptions` in `internal/aws/client.go`) while preserving existing persistent games EBS volume AZ placement from `#71`.
  - Added one-shot `--on-demand` override flags to `cloudrig gcp init|create` and `cloudrig aws init|create` (`cmd/cloudrig/main.go`) without mutating `GCP_SPOT` / `AWS_SPOT` in `.env`.
  - Extended `gui/src/backend.rs` (`classify_error_hint`, `ErrorRecovery::SpotStockout`), `gui/src/controller.rs`, `gui/ui/components.slint` (`CalloutBanner`), and `gui/ui/tabs/home_tab.slint` with an inline stockout recovery banner listing exhausted zones alongside one-click **Retry Spot**, **Launch On-Demand (\<rate\>)** (backed by live GCP & AWS On-Demand pricing), and **Dismiss** actions.

## [v0.8.8](https://github.com/skyzea1/cloudrig-slint/releases/tag/v0.8.8) — 2026-12-14
- **AWS Windows, Persistent Storage, Console/SSH Logs & Live On-Demand Pricing Parity (`#71` — Wave 3B):**
  - Updated `BuildWindowsBootstrapScript` (`internal/gcp/client.go`) to bring offline/read-only secondary disks online for AWS NVMe EBS volumes, alongside verified AWS Windows 11 Pro first-boot handoff (`SetupComplete.cmd` + `CLOUDRIG_BOOTSTRAP_B64`) and IMDSv2/IMDSv1 user-data retrieval.
  - Added `aws.GetConsoleOutput` (`ec2 get-console-output --latest`) fallback in `handleLogs` (extending `parseSerialBootstrapStatus` with `cloud-init`/`ec2launch` markers) and made `stream.FetchBootstrapLog` OS-aware (`Administrator@<host>` PowerShell checking `C:\cloudrig-failed`, `C:\cloudrig-ready`, and `C:\cloudrig-bootstrap.log` when `VM_OS_MODE=windows`).
  - Added persistent AWS Games EBS volume support (`AWS_GAMES_DISK_GB`, default `100` GB, `0` = single disk) across `internal/config/config.go`, `.env.example`, `internal/aws/client.go`, `gui/src/settings.rs`, and `MachineTab`: reuses existing available `<AWS_INSTANCE_NAME>-games` volumes in their AZ (auto-growing via `modify-volume`) or creates and attaches a new volume at `/dev/sdf` with `DeleteOnTermination=false`, and waits for `ec2 wait instance-terminated` during `destroy --include-disks`.
  - Added concurrent AWS Pricing API (`pricing get-products --region us-east-1`) On-Demand pricing discovery with a 6-hour per-region disk cache and graceful degradation when `pricing:GetProducts` is unavailable (`internal/aws/discover.go`, `EstOnDemandHour`), surfacing live AWS On-Demand rates in `aws.GetStatus`, `MachineTab` GPU presets, and GUI cost estimates.
- **Non-Blocking Startup Backend Check & Async Clipboard Writes (`#34` — Wave 4A):**
  - Offloaded startup `find_backend()` / `cloudrig --version` checks (`backend::check_backend_async` → `BackendEvent::BackendChecked`) and clipboard writes (`backend::copy_text_to_clipboard_async` → `BackendEvent::ClipboardCopied`) off the Slint UI thread onto background worker threads.
  - Moved `find_backend()` inside worker spawns for `run_action` and `save_config_batch`, guarded concurrent clipboard copies via `copying_logs`, and cached `backend_bin_path` on `AppController` for diagnostics exports.

## [v0.8.7](https://github.com/skyzea1/cloudrig-slint/releases/tag/v0.8.7) — 2026-12-13
- **Native Windows Watchdog, AWS EventBridge Scheduler & Strict Safety Validation (`#66` — Wave 3B):**
  - Added a native Windows Layer 2 3-signal idle & max-session watchdog (`C:\ProgramData\CloudRig\watchdog.ps1`, `watchdog.json`, and 1-minute `SYSTEM` Scheduled Task `CloudRigWatchdog`) across `BuildWindowsBootstrapScript`, `BuildWindowsBootScript` (refreshing thresholds on every boot), and `lib/windows-bootstrap.ps1`, mirroring the Linux watchdog thresholds (`200 KB/min` Tailscale TX, `10 MB/min` WAN RX, Steam `StateFlags & 1024` + recent writes, 20-minute boot grace, hard session cap).
  - Added `gcp.Client.waitRegionalOp`, GCP Instance Schedule policy drift detection/recreation (detach, delete, recreate), expanded `fieldsResourcePolicy` projection, pre-launch safety validation, and surfaced `EnsureDailyStopSchedule` errors during `CreateInstance`.
  - Added AWS EventBridge Scheduler Layer 3 daily stop (`internal/aws/watchdog.go`, `AWS_DAILY_STOP_CRON`, `AWS_TIMEZONE`) with 5-to-6-field `cron(...)` conversion and a least-privilege IAM role (`CloudRigEventBridgeStopRole`) scoped to `ec2:StopInstances` on the instance ARN with `ec2:ResourceTag/ManagedBy=cloudrig-slint`, wired into `aws.CreateInstance`, `aws.DeleteInstance`, and `cloudrig aws watchdog`.
  - Enforced strict 5-field cron and IANA timezone validation in Go (`internal/config/config.go` with embedded `time/tzdata`) and Rust (`gui/src/validation.rs`), and exposed GCP + AWS Layer 3 daily stop controls with inline validation errors and save-then-act `arm_daily_stop` in `SafetyTab`.
- **GUI Redundant Cloud Sync & Snapshot Spawn Removal (`#43` — Wave 4A):**
  - Removed redundant `backend::fetch_snapshots` spawns from `AppController::init_and_bind` and `refresh_all` (since `gcp discover --json` already returns `GcpDiscovery.snapshots`), updated `GcpDiscovered` to replace `self.snapshots` unconditionally so deleting the last snapshot clears stale rows, and removed dead `fetch_snapshots` / `BackendEvent::SnapshotsLoaded` plumbing.
  - Removed the duplicate pre-save `refresh_all` call from `on_save_and_sync_cloud` so `SettingsSaved` (`ok && refresh_cloud`) triggers a single post-save cloud sync wave.

## [v0.8.6](https://github.com/skyzea1/cloudrig-slint/releases/tag/v0.8.6) — 2026-12-13
- **PowerShell Base64 Secret Encoding & EC2 User-Data Tag Guard (`#10` — Completes Wave 2B Security):**
  - Updated `BuildWindowsBootScript`, `BuildWindowsBootstrapScript`, and `writePowerShellTailscaleUp` (`internal/gcp/client.go`) to Base64-decode `TAILSCALE_AUTH_KEY`, `TAILSCALE_HOSTNAME`, `SUNSHINE_USER`, and `SUNSHINE_PASS` into PowerShell variables (`$tsKey`, `$tsHost`, `$sunUser`, `$sunPass`) inside `#33`'s `Stop-Transcript` blocks and pass them as separate arguments, preventing Unicode single-quote (`U+2018`–`U+201B`) breakout.
  - Hardened `escapePowerShellSingleQuoted` to strip `\r`, `\n`, `\0`, and Unicode line terminators (`U+0085`, `U+2028`, `U+2029`) and double all five PowerShell single-quote delimiters.
  - Added `wrapEC2PowerShellUserData` (`internal/aws/client.go`) to reject case-insensitive `</powershell>` tags before wrapping custom Windows AMI boot scripts in `<powershell>...</powershell>`.
- **CI Format Enforcement (`gofmt` & `cargo fmt --check`) & LF Line-Ending Policy (`#35` — Completes Wave 2A CI):**
  - Added strict `gofmt -l .` and `cargo fmt --check` gates (with `components: rustfmt, clippy` and explicit `$LASTEXITCODE` checks, preserving `--locked` Cargo verification) to the `Verify Go & Rust` job in `.github/workflows/windows-build.yml`.
  - Added `gui/rustfmt.toml` (`newline_style = "Unix"`), extended `.gitattributes` (`*.go text eol=lf`, `*.rs text eol=lf`), and formatted the Rust GUI sources (`gui/build.rs`, `gui/src/*.rs`) for cross-platform formatting consistency.
  - Updated `README.md` for Base64 PowerShell hardening, EC2 user-data tag validation, and `gofmt`/`cargo fmt` CI checks.

## [v0.8.5](https://github.com/skyzea1/cloudrig-slint/releases/tag/v0.8.5) — 2026-12-13
- **Shared Stdlib-Only CLI Binary Resolver (`internal/toolpath`, `#36`):**
  - Added the zero-dependency `internal/toolpath` package (`Resolve`, `Command`) resolving `aws`, `gcloud`, `tailscale`, `ssh`, and `Moonlight` consistently across `PATH` and standard Windows install locations while preferring native AWS CLI v2 over broken Python pip shims.
  - Routed `internal/aws` (`FindAWSCLI`), `internal/gcp` (`tokenFromGcloud`, `fetchProjectsGcloud`), and `internal/stream` (`FindMoonlight`, `ResolveTailscaleIP`, `CheckDeps`, `FetchBootstrapLog`, `OpenSSH`) through `internal/toolpath`, eliminating duplicated binary lookup logic and bare `exec.Command` calls.
  - Updated `README.md` architecture documentation for `internal/toolpath`.

## [v0.8.4](https://github.com/skyzea1/cloudrig-slint/releases/tag/v0.8.4) — 2026-12-13
- **VM Script Hardening & End-to-End Log Secret Redaction (`#33`):**
  - Added `umask 077` before creating `/var/log/cloudrig-reinstall.log` in `BuildWindowsReinstallScript`, paused/resumed PowerShell `Start-Transcript` around Tailscale auth-key and Sunshine credential invocations in `BuildWindowsBootstrapScript`, and restricted `/var/log/cloudrig-bootstrap.log` permissions (`umask 077`, `0600` pre-user / `0640 root:gamer` post-user) in `lib/bootstrap.sh`.
  - Added zero-dependency `stream.RedactSecrets` (`internal/stream/redact.go`) and applied it across `parseSerialBootstrapStatus` (preserving `[cloudrig] Bootstrap complete` / `cloudrig-ready` detection) and `stream.FetchBootstrapLog` (including error output, without requiring `sudo`).
  - Added `AppController::redact_secrets` in `gui/src/controller.rs` scrubbing active `.env` secrets (longest-first), CLI credential flags (`--password`, `--authkey`, `--creds`, `--user-data`), secret env assignments, and raw token prefixes (`tskey-`, `ghp_`, `github_pat_`) across live logs (`append_log`) and exported diagnostics bundles (`format_diagnostics_bundle`).
- **GCP Compute Engine Field/Filter Projections & Streaming JSON Decode (`#24`):**
  - Added explicit partial-response `fields` projections (and server-side `filter=status=UP` on zone listings) across Compute Engine `GET` endpoints (`GetStatus`, `waitOp`, `waitGlobalOp`, `TestConnection`, `GetSerialPortOutput`, `listZones`, `listAllInstances`, `listInstances`, `listAllDisks`, `listDisks`, `listFirewalls`, `listZonalPages`, `EnsureGamesDisk`, `ResizeDisk`, `ListSnapshots`, `CheckGPUQuotas`, `EnsureDailyStopSchedule`, `ListResourcePolicies`), retaining `lastStartTimestamp` and `guestAccelerators.acceleratorCount` for `#72` and `resourceFamily` for `#9`/`#15`.
  - Updated `gcp.Client.doJSON` to stream 2xx JSON payloads directly via `json.NewDecoder(io.LimitReader(...))`, eliminating intermediate response buffering.
- **Event-Driven GUI Wakeups & On-Demand 1 Hz Session Timer (`#39`):**
  - Removed the 100ms (10 Hz) UI-thread polling timer in `gui/src/main.rs` and introduced `CoalescingEventQueue` with a blocking `backend-event-relay` thread waking the Slint UI via `slint::invoke_from_event_loop` (0 wakeups/sec while idle).
  - Replaced polling-based toast and session timers with a `TimerMode::SingleShot` toast timer and an on-demand 1 Hz `session_timer` guarded by elapsed-second deduplication (`last_rendered_session_sec`) across both `running_started_unix` and `running_since`.

## [v0.8.3](https://github.com/skyzea1/cloudrig-slint/releases/tag/v0.8.3) — 2026-12-13
- **Deterministic Rust Lockfile & `--locked` CI Enforcement (`#11`):**
  - Committed `gui/Cargo.lock` for the `cloudrig-gui` binary crate (including `sha2` and `ed25519-dalek` from `#50`) for deterministic dependency resolution and stable `Swatinem/rust-cache@v2` cache keys.
  - Updated `.github/workflows/windows-build.yml` (`verify` and `build-windows`) to enforce `cargo clippy --locked`, `cargo test --locked`, and `cargo build --release --locked`, and documented `--locked` verification and lockfile refresh steps in `AGENTS.md` and `README.md`.
- **Unified `open` Lifecycle Readiness Polling & Detached Layer 1 Auto-Stop (`#31`):**
  - Updated `aws.StartInstance` to poll `GetStatus` until EC2 reaches `RUNNING` (matching `gcp.StartInstance`) and refreshed post-start public IP in both `handleGCP` and `handleAWS`.
  - Split `cmd.Start()` / `cmd.Wait()` in `stream.LaunchMoonlightWithContext` with typed `*stream.MoonlightExitError` (`Err`, `Cancelled`) so pre-launch errors skip auto-stop while post-launch crashes and `SIGINT`/`SIGTERM` cancellations reliably stop the VM.
  - Added `cmd/cloudrig/open.go` with bounded context-aware readiness polling (re-resolving Tailscale IP and probing TCP `47989` with periodic NDJSON progress events) and detached `context.WithoutCancel` Layer 1 auto-stop (`stopVMDetached`).
- **GUI JSON Fetch Worker Consolidation (`#48`):**
  - Consolidated the nine `fetch_*` worker functions in `gui/src/backend.rs` onto shared private `spawn_json_fetch` and `dispatch_json_result` helpers with explicit `JsonFetchErrorPolicy` handling and unit tests.

## [v0.8.2](https://github.com/skyzea1/cloudrig-slint/releases/tag/v0.8.2) — 2026-12-13
- **Generated VM Credentials & Tailscale-Scoped Firewall Rules (`#12`):**
  - Removed hardcoded default passwords (`cloudrig-pass`, `CloudRig2026!`) from `.env.example`, `internal/config/config.go`, `internal/gcp/client.go`, `lib/bootstrap.sh`, and `lib/windows-bootstrap.ps1`.
  - Added zero-dependency `crypto/rand` password generation (`config.GeneratePassword`, `IsLegacyDefaultPassword`, `(*Env).EnsureProvisioningCredentials`) that auto-generates and persists 24-character `SUNSHINE_PASS` / `WIN_PASSWORD` values to `0600` `.env` when empty and rejects legacy default passwords during provisioning.
  - Hardened Sunshine Web UI defaults (`origin_web_ui_allowed = lan`, removed `csrf_allowed_origins = *`), scoped Windows Firewall rules (`CloudRig Sunshine TCP`, `CloudRig Sunshine UDP`, `CloudRig RDP (Tailscale)`) to Tailscale CGNAT (`100.64.0.0/10,fd7a:115c:a1e0::/48`, plus RFC 1918 LAN ranges in `lib/windows-bootstrap.ps1`), removed passwordless root `sudo` from the Linux `gamer` user (keeping `/var/log/cloudrig-bootstrap.log` readable via `root:gamer` `0640`), and removed `--no-lockout-threshold` from Windows DD reinstalls.
- **Bounded Reverse-Scan Serial Log Parser (`#6`):**
  - Replaced full-buffer copying, splitting, and per-line lowercasing in `parseSerialBootstrapStatus` (`cmd/cloudrig/main.go`) with a bounded reverse scan and zero-allocation `containsASCIIFold` matching (~13.1x faster, -99.96% allocations on 1 MiB serial logs) while preserving `C:\cloudrig-failed` / `cloudrig-ready` failure and readiness semantics.
- **GUI Save-Then-Act Pipeline & Dirty-State Guards (`#64`):**
  - Added `pending_action` sequencing in `gui/src/controller.rs` so actions triggered with unsaved edits save `.env` first and abort cleanly if saving fails, eliminating the Machine Wizard Stage 4 `save-all-settings()` + `create-box()` race.
  - Added missing dirty-flag callbacks across disk, Windows image, and Tailscale inputs, included disk keys in `save_gcp_settings` / `save_aws_settings`, persisted non-Custom streaming presets immediately, protected unsaved dirty sections from being overwritten on background `ConfigLoaded`, and scoped `GCP_GPU_COUNT` writes strictly to GCP.

## [v0.8.1](https://github.com/skyzea1/cloudrig-slint/releases/tag/v0.8.1) — 2026-12-13
- **GCP Parallel Aggregated Zone Resolution & `MaxCards` Reuse (`#20`):**
  - Replaced sequential per-zone discovery in `gcp.Client.ResolveZoneForMachine` with concurrent filtered Compute Engine aggregated queries (`/aggregated/machineTypes`, `/aggregated/acceleratorTypes`, and `/zones`), reducing `Any`-zone resolution to at most 3 HTTP calls (2 for built-in GPU families).
  - Reused resolved `MaxCards` during `CreateInstance` GPU count clamping and switched pre-set zone lookups to targeted `GET /zones/{zone}/acceleratorTypes/{gpuType}` requests.
- **Live Hourly Pricing, Launch Timestamps & Persistent Session Timer (`#72`):**
  - Populated live `EstHourlyUSD` and UTC RFC 3339 `last_start_time` in both `gcp.Client.GetStatus` and `aws.GetStatus` (backed by the local GCP billing cache and a new 1-hour local AWS Spot pricing cache with bounded 2-second live fallbacks), and printed `| ~$X.XX/h` in `cloudrig aws status`.
  - Anchored the Rust GUI session timer and accumulated spend calculation to `last_start_time` (`parse_rfc3339_to_unix_secs`) so elapsed session duration and cost persist across desktop restarts.
- **Backend Subprocess Pipe Hardening, Timeouts & Atomic Extraction (`#51`):**
  - Updated `gui/src/backend.rs` (`run_action`, `run_json_cmd`) to drain child `stdout` and `stderr` concurrently on worker threads with bounded timeouts (`20m` for VM actions, `60s` for JSON queries) and automatic termination of stalled subprocesses.
  - Synchronized `find_backend` via `OnceLock` and made embedded `cloudrig.exe` extraction atomic (unique temp file + rename + best-effort pruning of older versioned binaries) while preserving `#28`'s HTTPS-only `ShellExecuteW` URL launcher.

## [v0.8.0](https://github.com/skyzea1/cloudrig-slint/releases/tag/v0.8.0) — 2026-12-13
- **Stdin & Restricted-File Secret Handling (`#47`):**
  - Added `cloudrig config set --stdin` (supporting both `KEY=VALUE` lines and JSON objects) and `config.IsSecretKey`, rejecting secret keys (`GITHUB_TOKEN`, `TAILSCALE_AUTH_KEY`, `SUNSHINE_PASS`, `WIN_PASSWORD`) passed via CLI positional arguments so credentials never appear in process `argv`.
  - Updated the Rust GUI `save_config_batch` worker to pipe config updates over `stdin` (`cloudrig config set --json --stdin`).
  - Updated Linux (`lib/bootstrap.sh`) and Windows (`BuildWindowsBootScript`, `BuildWindowsBootstrapScript`, `lib/windows-bootstrap.ps1`) scripts to pass `TAILSCALE_AUTH_KEY` via restricted temporary files (`umask 077` / `0600` on Linux with cleanup trap; `icacls` SYSTEM/Admins-only ACL on Windows with `finally` cleanup) using `--authkey=file:...`.
- **GCP Cloud Billing Field Mask & Atomic Global Region Cache (`#15`):**
  - Added a `fields` projection mask on Cloud Billing Catalog API requests (preserving `resourceFamily` for `#9`'s early `Compute` filter), cutting catalog payload bytes by ~90%.
  - Aggregated SKU pricing across all regions in a single pass and persisted an atomic 6-hour `cloudrig-gcp-billing-global.json` cache so region switches serve live pricing from disk with zero extra billing API calls.
- **Virtualized GUI Log Ring Buffer & `ListView` (`#42`):**
  - Replaced `O(M * N)` log syncing in `gui/src/controller.rs` with a pre-classified `VecDeque` `LogBuffer` ring buffer (600-line cap), batched single-pass `sync_log_models`, persistent `VecModel` reuse, and virtualized Slint `ListView` in `gui/ui/tabs/logs_tab.slint` (~82x faster 600-line bursts).
- **Version Rollover & Documentation:**
  - Automated semantic minor rollover from `v0.7.9` → `v0.8.0`; updated `README.md` for `cloudrig config set --stdin`, secret-free CLI/VM bootstrap handling, global billing cache, and virtualized logs.

## [v0.7.9](https://github.com/skyzea1/cloudrig-slint/releases/tag/v0.7.9) — 2026-12-13
- **Windows 11 Pro First-Boot Handoff & Bootstrap Hardening (`#38`):**
  - Staged `C:\ProgramData\CloudRig\bootstrap.ps1`, `C:\ProgramData\CloudRig\boot.ps1`, and `SetupComplete.cmd` prior to reboot across both GCP and AWS default Windows 11 Pro launches, registering the `CloudRigBoot` scheduled task with GCP metadata and AWS EC2 IMDSv2/IMDSv1 support and removing bash `set -x` secret tracing.
  - Hardened `BuildWindowsBootstrapScript` with `$ErrorActionPreference = 'Stop'`, HTTP 2xx + non-empty download validation (`Invoke-CloudRigDownload`), installer exit-code verification (`0`/`3010`), verified Virtual Display Driver release URL (`25.5.2/Virtual.Display.Driver-v25.05.03-setup-x64.exe`), inbound TCP `48010` firewall rule, `sunshine.conf` directory creation, and strict `C:\cloudrig-ready` / `C:\cloudrig-failed` gating.
  - Added defense-in-depth CRLF-to-LF normalization in `gcp.BuildStartupScript` and updated `parseSerialBootstrapStatus` / `cloudrig logs` to detect `[cloudrig] Bootstrap failed` and `C:\cloudrig-failed` without false positives.
- **GCP Cloud Billing SKU Filtering & Zero-Alloc Matchers (`#9`):**
  - Filtered non-`Compute` Cloud Billing SKUs early in `fetchRegionBillingRates` and precomputed machine-family matchers (`g4`, `g2`, `a4`, `a3`, `a2`, `n1`) for ~66% faster, 0-allocation SKU classification.

## [v0.7.8](https://github.com/skyzea1/cloudrig-slint/releases/tag/v0.7.8) — 2026-12-13
- **AWS Persistent Spot Teardown & EBS Volume Cleanup (`#29`):**
  - Updated `aws.CreateInstance` to tag EC2 `instance`, `volume`, and `spot-instances-request` resources (`Name` + `ManagedBy=cloudrig-slint`) via typed `encoding/json` specs.
  - Updated `aws.DeleteInstance` to cancel persistent `SpotInstanceRequestId` before calling `ec2 terminate-instances` (aborting termination if Spot cancellation fails so EC2 never respawns a replacement VM).
  - Updated `aws.DeleteRelatedVolumes` to poll detached volumes recorded from the terminated instance with a bounded 60s timeout and surface volume cleanup errors as warnings in `cloudrig aws destroy`.
- **GCP On-Demand Zone Resolution & Typed HTTP 404 Errors (`#37`):**
  - Replaced `(404, nil)` in `gcp.Client.doJSON` with typed `*APIError` and `IsNotFound(err)`, making mutators and `waitOp`/`waitGlobalOp` fail fast on HTTP 404 or empty operation names instead of polling for 15 minutes.
  - Added `resolveInstanceZone` and `resolveDiskZone` across GCP lifecycle, disk, snapshot, serial console, and watchdog methods so **Any zone** (`GCP_ZONE=""`) works reliably with regional preference and explicit multi-zone ambiguity errors.

## [v0.7.7](https://github.com/skyzea1/cloudrig-slint/releases/tag/v0.7.7) — 2026-12-13
- **Updater Supply-Chain Security & SLSA Provenance (`#50`):**
  - Added Ed25519-signed `SHA256SUMS.txt` verification (`sha2` + `ed25519-dalek`) and `scripts/release-sign` helper with unit tests, plus GitHub build provenance attestation (`actions/attest-build-provenance@v2`) in `.github/workflows/windows-build.yml`.
  - Restricted updater asset, release page, and redirect URLs to validated GitHub HTTPS endpoints, passed `GITHUB_TOKEN` to `curl` via `--config -` over stdin, drained `stderr` concurrently during downloads, replaced binaries atomically via `MoveFileExW`, and added automatic `.old` rollback on restart failure.
- **Browser URL Launcher Hardening (`#28`):**
  - Replaced Windows `cmd.exe /C start` URL launching with direct Win32 `ShellExecuteW` FFI and strict `https://`-only URL validation in `gui/src/backend.rs`.
  - Validated `AWS_REGION` before constructing AWS Service Quotas console URLs (`internal/aws/quota.go`).
- **Linux Bootstrap Quoting, Reboot Idempotency & Watchdog Parser (`#26`, `#7`):**
  - Switched `BuildStartupScript` exports to strict shell single-quoting (`shellSingleQuote`) to prevent Bash expansion or newline injection.
  - Added persistent `/var/lib/cloudrig/cloudrig-ready` reboot guard and SSH readiness detection, switched Sunshine credential setup to `runuser`, and replaced Bash sourcing of `/etc/cloudrig-watchdog.conf` with a safe `KEY=VALUE` parser.
- **Documentation & Permanent Release Workflow:**
  - Updated `CHANGELOG.md` (`v0.7.1`–`v0.7.7`) and `README.md` (Go 1.27, `cloudrig latency`, hardened security & updater capabilities).
  - Added the permanent Release Documentation Workflow to `AGENTS.md` and `.github/pull_request_template.md`.

## [v0.7.6](https://github.com/skyzea1/cloudrig-slint/releases/tag/v0.7.6) — 2026-12-13
- **CLI & Config Input Validation (`#27`):**
  - Replaced raw `fmt.Sprintf` AWS CLI JSON/shorthand formatting (`--block-device-mappings`, `--tag-specifications`, `--filters`) with typed `encoding/json` structs.
  - Added strict validators for AWS identifiers/options, hosts/IPs (`stream.ValidateHost` + `--` delimiter for `tailscale`), control-character rejection, and load-time `env.Validate()` enforcement without echoing secrets.
- **GCP Discovery Refactor (`#22`):**
  - Extracted shared VM/disk mappers, generic `listZonalPages[T]` pagination, and preset pricing helpers in `internal/gcp/discover.go`, fixing field parity in zonal fallback listings.
- **Cross-Platform Line Endings:**
  - Added `.gitattributes` (`*.sh text eol=lf`) so Windows CI runners never check out `lib/bootstrap.sh` with CRLF bytes.

## [v0.7.5](https://github.com/skyzea1/cloudrig-slint/releases/tag/v0.7.5) — 2026-12-13
- **Regional Latency Probe (`#70`):**
  - Added zero-dependency `cloudrig latency --provider <gcp|aws> [--regions r1,r2,...] [--json]` TCP-443 regional probe command and Machine Tab Stage 3 **Test Latency** / **Use Fastest Region** UI.
- **GCP & AWS Security/Reliability Foundations (`#23`, `#25`):**
  - Centralized GCP project/resource/operation identifier validation and safe `computeURL` builder with defense-in-depth URL checks in `Client.doJSON` (`#23`).
  - Fixed EC2 double-Base64 `--user-data` by writing raw scripts to `0600` temporary files (`file://`), enforcing EC2's 16,384-byte limit, and redacting `--user-data` arguments in AWS CLI error output (`#25`).
- **CI/CD Hardening & Tooling (`#46`, `#78`, `#13`, `#16`, `#17`, `#18`):**
  - Added Lefthook pre-commit hooks (`lefthook.yml`) and canonical `AGENTS.md` verification guide (`#46`).
  - Serialized `windows-release` runs while auto-cancelling superseded PR checks, eliminated inline `${{ ... }}` PowerShell expressions with strict `vX.Y.Z` tag validation, upgraded Go to `1.27`, isolated `publish-release` with least-privilege `contents: read` build permissions, and fixed PowerShell `$LASTEXITCODE` handling in version checks.

## [v0.7.4](https://github.com/skyzea1/cloudrig-slint/releases/tag/v0.7.4) — 2026-12-13
- **CI Verification Gate & Regression Tests (`#65`):**
  - Added `Verify Go & Rust` PR/release CI gate running `go vet`, `go test -race`, `cargo clippy --all-targets -- -D warnings`, and `cargo test` before building or publishing releases.
  - Fixed UTF-8 log slicing panic in `parse_log_line`, populated `VMInfo.Spot` for AWS discovery, forwarded CLI flags on top-level `stop`/`destroy`, fixed GCP quota checks to verify available (`limit - usage >= 1`) quota, and added shared Go/Rust JSON contract fixtures.

## [v0.7.3](https://github.com/skyzea1/cloudrig-slint/releases/tag/v0.7.3) — 2026-12-13
- **Wave 1A Foundations (`#77`: `#3`, `#4`, `#5`, `#8`, `#14`, `#21`, `#32`, `#45`, `#49`, `#57`):**
  - Enforced owner-only `.env` file permissions (`0600` on Unix, protected owner-only DACL on Windows) and exclusive temp files in both Go and Rust (`#32`).
  - Enforced strict host parsing, `url.URL`/`net.JoinHostPort` construction, and HTTP redirect blocking in `stream.PairSunshine` (`#8`).
  - Updated shared dark-slate theme tokens for WCAG 2.2 AA contrast (`#49`).
  - Parallelized AWS CLI discovery from 4 serial stages down to 2 concurrent stages (`#21`).
  - Extracted `gui/src/settings.rs` as the single source of truth for `.env` codecs/serializers (`#57`), consolidated GCP operation polling helpers (`#14`), migrated callers to `BuiltInGPUMachine` (`#3`), removed unused Go/Rust symbols (`#5`, `#45`), and removed duplicate `docs/windows-build.yml` (`#4`).

## [v0.7.2](https://github.com/skyzea1/cloudrig-slint/releases/tag/v0.7.2) — 2026-12-10
- **GCP Cloud Billing Auth Fix:** Switched to the `cloud-platform` OAuth2 scope for Cloud Billing API requests, added OAuth retry handling, and surfaced the underlying HTTP 403 error message.

## [v0.7.1](https://github.com/skyzea1/cloudrig-slint/releases/tag/v0.7.1) — 2026-12-10
- **GCP Discovery & Zone Defaults:** Added generic built-in GPU discovery, fractional/multi-GPU counts across families, `Any`-zone default without revert, and paginated live Cloud Billing pricing.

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
