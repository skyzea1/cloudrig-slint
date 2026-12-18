# AGENTS.md — CloudRig (Slint Edition)

This guide defines the canonical local verification commands and guardrails for contributors and coding agents working on `cloudrig-slint`.

## Repository Layout

- **Go CLI Backend (Go 1.27+, repository root `go.mod`):** `cmd/cloudrig/`, `internal/`, `lib/`, `embed.go`
- **Rust + Slint GUI (`gui/Cargo.toml`, `gui/Cargo.lock`):** `gui/src/`, `gui/ui/`, `gui/build.rs`
- **Windows Packaging:** `packaging/cloudrig.iss`
- **CI Release Workflow:** `.github/workflows/windows-build.yml`

## Canonical Verification Commands

Run all commands below from the **repository root** unless noted otherwise. Every check must pass in strict mode with exit code `0`.

### Go Backend (Go 1.27+)

- **Check formatting** (must produce empty output; fix with `gofmt -w .`):
  ```sh
  gofmt -l .
  ```
- **Vet all packages:**
  ```sh
  go vet ./...
  ```
- **Run unit tests (with race detector, matching CI):**
  ```sh
  go test -race ./...
  ```
  (Use `go test -v -race ./...` for verbose test output.)
- **Build Windows CLI binary (matches CI; requires PowerShell 7.4+ for strict native error handling):**
  ```powershell
  $ErrorActionPreference = 'Stop'
  $PSNativeCommandUseErrorActionPreference = $true
  New-Item -ItemType Directory -Force -Path dist, gui/assets | Out-Null
  go build -ldflags="-s -w" -o dist/cloudrig.exe ./cmd/cloudrig
  Copy-Item dist/cloudrig.exe gui/assets/cloudrig.exe -Force
  ```

### Rust + Slint GUI (`gui/` Crate)

`gui/` is a binary crate (`cloudrig-gui`) with a committed `gui/Cargo.lock` so CI and local builds resolve identical dependency versions and keep `Swatinem/rust-cache@v2` cache keys stable.

On Windows, build `gui/assets/cloudrig.exe` first (using the **Build Windows CLI binary** commands in [Go Backend (Go 1.27+)](#go-backend-go-127) above, or `New-Item -ItemType Directory -Force -Path gui/assets | Out-Null; go build -ldflags="-s -w" -o gui/assets/cloudrig.exe ./cmd/cloudrig`) before running `cargo clippy` and `cargo test`. This ensures `gui/build.rs` enables `has_bundled_backend` and matches the `verify` CI job.

- **Check formatting** (fix with `cargo fmt --manifest-path gui/Cargo.toml`):
  ```sh
  cargo fmt --manifest-path gui/Cargo.toml --check
  ```
- **Lint with Clippy in strict mode (warnings denied, locked):**
  ```sh
  cargo clippy --manifest-path gui/Cargo.toml --locked --all-targets -- -D warnings
  ```
- **Run unit tests (matches CI, locked):**
  ```sh
  cargo test --manifest-path gui/Cargo.toml --locked
  ```
- **Run Slint UI guardrail lint suite (runs automatically inside `cargo test` and pre-commit):**
  ```sh
  cargo test --manifest-path gui/Cargo.toml --test ui_guardrails
  ```
  (Pass `--locked` when verifying against `gui/Cargo.lock`, matching CI.)
- **Verify lockfile sync without compiling** (useful on non-Windows hosts or for quick manifest checks):
  ```sh
  cargo metadata --manifest-path gui/Cargo.toml --locked --format-version 1 > /dev/null
  ```
- **Build release GUI binary (matches CI, locked; requires `gui/assets/cloudrig.exe` to bundle CLI and PowerShell 7.4+ for strict native error handling):**
  ```powershell
  $ErrorActionPreference = 'Stop'
  $PSNativeCommandUseErrorActionPreference = $true
  Set-Location gui
  cargo build --release --locked
  ```
  Or from the repository root:
  ```sh
  cargo build --manifest-path gui/Cargo.toml --release --locked
  ```
- **Refreshing `gui/Cargo.lock` after manifest edits:**
  Whenever you add, remove, or change dependencies in `gui/Cargo.toml`:
  1. Update the lockfile from inside `gui/` (or with `--manifest-path gui/Cargo.toml`):
     ```sh
     cd gui
     cargo generate-lockfile
     ```
     Or, to update an existing lockfile without regenerating all versions:
     ```sh
     cd gui
     cargo update
     ```
     (Use `cargo update -p <crate>` to update a single dependency.)
  2. Verify the lockfile is in sync:
     ```sh
     cd gui
     cargo metadata --locked --format-version 1 > /dev/null
     ```
  3. Commit the updated `gui/Cargo.lock` alongside `gui/Cargo.toml`. CI runs Cargo with `--locked` and will fail fast if `gui/Cargo.lock` is out of date.

### Embedded Bootstrap Script (`lib/bootstrap.sh`)

`lib/bootstrap.sh` is embedded into every `cloudrig` binary via `embed.go` and executed on GCP and AWS Linux GPU VMs. Validate it with Git Bash and ShellCheck (no WSL or Docker required):

- **Install ShellCheck on native Windows:**
  ```powershell
  winget install --id koalaman.shellcheck
  ```
- **Check shell syntax (Git Bash):**
  ```sh
  bash -n lib/bootstrap.sh
  ```
- **Lint in strict warning mode:**
  ```sh
  shellcheck --severity=warning lib/bootstrap.sh
  ```

### Pre-Commit Hooks (Lefthook)

Pre-commit checks are defined in `lefthook.yml` and run in parallel, scoped by staged file globs:
- `go-fmt`: fails on unformatted Go files and propagates non-zero `gofmt` exit codes (e.g., syntax errors).
- `go-vet` and `go-test`: vet and test Go packages, including changes to embedded/tested assets (`lib/bootstrap.sh`, `testdata/**`).
- `rust-fmt`: checks Rust formatting (including `gui/rustfmt.toml` updates).
- `rust-clippy` and `rust-test`: run `cargo clippy --locked --all-targets -- -D warnings` and `cargo test --locked` against `gui/Cargo.toml`.
- `shell-check`: runs `bash -n` and `shellcheck --severity=warning` on staged shell scripts.
- `slint-ui-guardrails`: runs `cargo test --manifest-path gui/Cargo.toml --test ui_guardrails` on staged `.slint` files under `gui/ui/`.
- `secret-files`: blocks staged credential files matching `.gitignore` patterns.

- **Install Lefthook (native binary, no Python/WSL/Docker required):**
  ```powershell
  go install github.com/evilmartians/lefthook@latest
  # or on Windows:
  winget install evilmartians.lefthook
  ```
- **Activate Git hooks (run once after cloning):**
  ```sh
  lefthook install
  ```
- **Validate hook configuration:**
  ```sh
  lefthook dump
  ```
- **Run pre-commit hooks manually:**
  ```sh
  lefthook run pre-commit
  ```
  To force checks across all tracked files regardless of staging status:
  ```sh
  lefthook run pre-commit --all-files
  ```

## Release Documentation Workflow (Permanent)

Every push to `main` cuts an automated versioned Windows release (with patch/minor rollover at `9`, e.g., `v0.7.9` → `v0.8.0`). Manual `workflow_dispatch` runs perform dry-run artifact builds by default (`publish_release: false`) — skipping signing, provenance attestation, and release publication — and only publish a release when dispatched on `main` with `publish_release: true` (setting `publish_release: true` on any other branch fails fast). Before merging any release or wave PR into `main`, always complete these documentation updates:

1. **Update `CHANGELOG.md` (Required for every release):**
   - Add a dated top entry matching the upcoming release tag (`## [vX.Y.Z](https://github.com/skyzea1/cloudrig-slint/releases/tag/vX.Y.Z) — YYYY-MM-DD`) summarizing all new features, security fixes, refactors, and CI/build changes included in the release.
   - Never delete or rewrite historical entries.
2. **Keep `README.md` Concise & User-Facing (Put Deep Dives in `docs/`):**
   - Keep `README.md` concise and user-facing (high-level features, Quick Start, 3-Layer Cost Protection summary table, everyday CLI quick reference, and doc links only).
   - Put wave/PR implementation details in `CHANGELOG.md` and the relevant `docs/*.md` files ([docs/CLI.md](docs/CLI.md), [docs/ARCHITECTURE.md](docs/ARCHITECTURE.md), [docs/SECURITY.md](docs/SECURITY.md), [docs/DEVELOPMENT.md](docs/DEVELOPMENT.md), [docs/VM_TRANSITIONS_AND_STORAGE.md](docs/VM_TRANSITIONS_AND_STORAGE.md))—never append internal implementation details, struct/function names, or raw env-var lists to `README.md`.
3. **Keep `AGENTS.md` aligned:**
   - Update verification commands or guardrails here whenever `.github/workflows/windows-build.yml` or `lefthook.yml` checks change.

## Guardrails

- **Strict mode only:** Do not weaken, disable, or bypass `gofmt` (including non-zero exit codes on syntax errors), `go vet`, `go test`, `cargo fmt --check`, `cargo clippy --locked --all-targets -- -D warnings`, `cargo test --locked`, `cargo test --manifest-path gui/Cargo.toml --test ui_guardrails`, `bash -n`, or `shellcheck --severity=warning`.
- **Strict PowerShell native errors (PowerShell 7.4+):** Both `verify` and `build-windows` in `.github/workflows/windows-build.yml` enforce `$ErrorActionPreference = 'Stop'` and `$PSNativeCommandUseErrorActionPreference = $true` via job-level `defaults.run.shell`. Do not override the job default with a plain `shell: pwsh`, enable the same preference variables in local PowerShell build scripts, and materialize native command output into an array (`@(...)`) before piping to early-terminating cmdlets such as `Select-Object -First 1`.
- **Preserve existing lint directives:** Keep intentional lint attributes such as `#[allow(clippy::too_many_arguments)]` in `gui/build.rs`.
- **Never commit secrets:** The `secret-files` pre-commit hook blocks staged paths matching `.gitignore` credential patterns (`.env`, `*.pem`, `*.key`, `*service-account*.json`, `gcp-key.json`). Keep `.env.example` sanitized.
- **Native Windows stack:** Keep tooling and scripts compatible with native Windows PowerShell and Git Bash without introducing Python, WSL, or Docker dependencies.

### Slint UI Anti-Slop Guardrails (`gui/ui/`)

Follow `docs/UI_STYLE_GUIDE.md` for all edits under `gui/ui/` and `gui/ui/tabs/`. The Rust integration test `gui/tests/ui_guardrails.rs` enforces these rules automatically in `lefthook` and CI (using a checked-in ratchet baseline at `gui/tests/ui_guardrails_baseline.txt` that must only shrink, never grow):

- **No nested `Card` wrappers:** Keep each screen section to a single `Card` depth; use `Divider`, `DataTable`, or subtle recessed `Rectangle` strips inside a `Card` instead of nesting `Card` inside `Card`.
- **No decorative all-caps eyebrow labels:** Do not add `letter-spacing` micro-eyebrow headers; use `SectionHeading` (levels 1–3) and concise subtitles for hierarchy.
- **No emoji or Unicode icon chrome in `text:` strings:** Do not embed emojis (e.g., `🚀`, `✅`) or non-ASCII symbol markers (e.g., `●`, `✓`, `✕`, `↻`, `○`) inside `text:` strings; rely on semantic `Theme` colors, `StatusPill`, and plain copy.
- **No redundant `StatusPill` clusters:** Show one concise primary status indicator per section header instead of stacking multiple competing `StatusPill` badges.
- **No gratuitous gradients or drop shadows:** Do not add `linear-gradient`, `radial-gradient`, or `drop-shadow-*` declarations outside approved floating overlay rules (such as `AccessibleToast`).
- **No hardcoded style literals outside `gui/ui/theme.slint`:** Use `Theme.*` tokens for colors, `padding*`, `spacing`, `border-radius`, and `font-size` instead of raw hex literals or pixel literals (beyond `0px` zero resets and documented primitive exceptions in `docs/UI_STYLE_GUIDE.md`).

## Autonomous Execution & CI Loop Protocol

AI coding agents working in `cloudrig-slint` operate in **full-autonomy mode** across multi-step waves and PR queues without pausing for routine confirmations ("continue", "check the build", "fix this error", "rebase").

### Session Startup & Dynamic Scope Discovery

1. Inspect `PROGRESS.md` (if present), `git status`, open PRs, and active CI runs at session start, and resume immediately from the latest incomplete wave or PR.
2. Discover the active queue in priority order: explicit user prompt scope → `PROGRESS.md` → open PR queue / repository roadmap.
3. Verify changes locally using the canonical Go, Rust, Slint, and ShellCheck commands above before pushing.

### Autonomous Polling & Self-Healing Loop

Whenever changes are pushed, a PR is opened/updated, or `Build Windows Release` is triggered:

1. **Wait / Poll Interval:** Poll every **2 to 4 minutes** (preferring `gh pr checks <pr> --watch --interval 120` or `gh run watch <run-id>` when supported).
2. **Queued / In Progress:** Keep polling until completion; do not stop solely because CI is running.
3. **Failed (Build, Test, Lint, Format, ShellCheck):** Pull exact logs (`gh run view <run-id> --log-failed`), diagnose root cause, apply a minimal targeted fix, verify locally, commit, push, and restart polling.
4. **Behind / Merge Conflict:** Fetch base (`git fetch origin <base>`), rebase cleanly, resolve conflicts without dropping sibling changes, re-run local checks, push with `--force-with-lease`, and restart polling.
5. **All Checks Passed:** Confirm `CHANGELOG.md` and `docs/*.md` are updated, merge using the repository strategy (squash into wave staging branches; regular merge into `main`), clean up merged branches and temporary Codespaces, update `PROGRESS.md`, and advance immediately to the next wave.

### Retry Loop Breaker & Hard-Stop Criteria

- **Retry Loop Breaker:** If the exact same CI error fails **3 consecutive attempts**, stop repeating the same approach and switch strategy. If still blocked after **5 total attempts** on the exact same error, record full diagnostics and attempted fixes in `PROGRESS.md` and pause for human input.
- **Resource & Cleanup Hygiene:** Always delete temporary Codespaces and merged branches when finished; if interrupted before cleanup, log the active resource ID and teardown command in `PROGRESS.md`.
- **True Hard Stops Only:** Pause for user input only for missing secrets/permissions you cannot provision, ambiguous destructive/irreversible changes outside the wave plan, or runtime turn/timeout/tool-call limits (executing the Fallback Protocol below).

### Fallback Protocol (Turn, Timeout, or Runtime Limits)

When running in an environment that cannot sleep across multi-minute CI runs or is approaching turn/tool-call caps:

1. Rely on `.github/workflows/wave-automation.yml` (Option 1: auto-merge `wave-*` PRs labeled `wave-automerge` via `WAVE_AUTOMERGE_TOKEN` and capture `--log-failed` comments on failure) and/or `scripts/wave-watcher.sh` for unattended 2–4 minute polling and clean rebasing.
2. Update `PROGRESS.md` at the repository root with current `main` SHA, active wave/PR, CI run ID, active temporary resources + teardown command, and exact next resume commands before ending the turn.
