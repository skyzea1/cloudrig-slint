# AGENTS.md

Guidelines and local verification commands for contributors and coding agents working on **CloudRig (Slint Edition)**.

## Repository Overview

- **Go Backend (`cmd/cloudrig/`, `internal/`, `lib/`):** Go 1.23 CLI backend for GCP, AWS, Own PC streaming, configuration, and diagnostics.
- **Rust + Slint GUI (`gui/`):** Native Windows desktop frontend using Rust (stable) and Slint 1.19 (`gui/ui/app.slint` compiled via `gui/build.rs`).
- **CI & Releases (`.github/workflows/`):**
  - `.github/workflows/ci.yml` — Read-only pull request and `main` verification running `go-check` and `rust-gui-check` in parallel on `windows-latest`.
  - `.github/workflows/windows-build.yml` — Release packaging and GitHub Release publishing on pushes to `main` and `v*` tags. Keep release packaging separate from PR CI.

## Local Verification Commands

Run the same checks that `.github/workflows/ci.yml` executes before opening or updating a pull request.

### Go (`go-check`)

From the repository root (Go 1.23+):

```powershell
go vet ./...
go test ./...
New-Item -ItemType Directory -Force -Path dist | Out-Null
go build -o dist/cloudrig.exe ./cmd/cloudrig
```

### Rust Slint GUI (`rust-gui-check`)

From the `gui/` directory (Rust stable):

```powershell
cd gui
cargo build
cargo test
```

> **Note:** `gui/build.rs` enables `cfg(has_bundled_backend)` only when `gui/assets/cloudrig.exe` exists. Running `rust-gui-check` (or `cargo build` / `cargo test` in `gui/`) verifies the standalone GUI compilation path and `ui/app.slint` without requiring `cloudrig.exe` to be pre-built or paying the release LTO cost configured in `gui/Cargo.toml`.
