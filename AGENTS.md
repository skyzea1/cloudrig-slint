# AGENTS.md — CloudRig (Slint Edition)

This guide defines the canonical local verification commands and guardrails for contributors and coding agents working on `cloudrig-slint`.

## Repository Layout

- **Go CLI Backend (Go 1.27+, repository root `go.mod`):** `cmd/cloudrig/`, `internal/`, `lib/`, `embed.go`
- **Rust + Slint GUI (`gui/Cargo.toml`):** `gui/src/`, `gui/ui/`, `gui/build.rs`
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
- **Build Windows CLI binary (matches CI):**
  ```powershell
  New-Item -ItemType Directory -Force -Path dist, gui/assets | Out-Null
  go build -ldflags="-s -w" -o dist/cloudrig.exe ./cmd/cloudrig
  Copy-Item dist/cloudrig.exe gui/assets/cloudrig.exe -Force
  ```

### Rust + Slint GUI (`gui/` Crate)

- **Check formatting** (fix with `cargo fmt --manifest-path gui/Cargo.toml`):
  ```sh
  cargo fmt --manifest-path gui/Cargo.toml --check
  ```
- **Lint with Clippy in strict mode (warnings denied):**
  ```sh
  cargo clippy --manifest-path gui/Cargo.toml --all-targets -- -D warnings
  ```
- **Run unit tests (matches CI):**
  ```sh
  cargo test --manifest-path gui/Cargo.toml
  ```
- **Build release GUI binary (matches CI; requires `gui/assets/cloudrig.exe` to bundle CLI):**
  ```powershell
  Set-Location gui
  cargo build --release
  ```
  Or from the repository root:
  ```sh
  cargo build --manifest-path gui/Cargo.toml --release
  ```

### Pre-Commit Hooks (Lefthook)

Pre-commit checks are defined in `lefthook.yml` and run in parallel, scoped by staged file globs.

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

Every push to `main` cuts an automated versioned Windows release (with patch/minor rollover at `9`, e.g., `v0.7.9` → `v0.8.0`). Before merging any release or wave PR into `main`, always complete these documentation updates:

1. **Update `CHANGELOG.md` (Required for every release):**
   - Add a dated top entry matching the upcoming release tag (`## [vX.Y.Z](https://github.com/skyzea1/cloudrig-slint/releases/tag/vX.Y.Z) — YYYY-MM-DD`) summarizing all new features, security fixes, refactors, and CI/build changes included in the release.
   - Never delete or rewrite historical entries.
2. **Update `README.md` (Whenever needed):**
   - Update `README.md` whenever a release adds or changes CLI commands, GUI tabs/features, security/updater behavior, architecture packages, or toolchain requirements (e.g., Go/Rust versions or build steps).
3. **Keep `AGENTS.md` aligned:**
   - Update verification commands or guardrails here whenever `.github/workflows/windows-build.yml` or `lefthook.yml` checks change.

## Guardrails

- **Strict mode only:** Do not weaken, disable, or bypass `gofmt`, `go vet`, `go test`, `cargo fmt --check`, or `cargo clippy --all-targets -- -D warnings`.
- **Preserve existing lint directives:** Keep intentional lint attributes such as `#[allow(clippy::too_many_arguments)]` in `gui/build.rs`.
- **Never commit secrets:** The `secret-files` pre-commit hook blocks staged paths matching `.gitignore` credential patterns (`.env`, `*.pem`, `*.key`, `*service-account*.json`, `gcp-key.json`). Keep `.env.example` sanitized.
- **Native Windows stack:** Keep tooling and scripts compatible with native Windows PowerShell and Git Bash without introducing Python, WSL, or Docker dependencies.
