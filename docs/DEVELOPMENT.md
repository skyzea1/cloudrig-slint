# Development & Building from Source

This guide covers building CloudRig locally on Windows, CI verification checks, semantic version rollover, and pre-commit hooks. For the full contributor and coding-agent guardrail specification, see [AGENTS.md](../AGENTS.md).

---

## Prerequisites

- **Windows x64** (native PowerShell and Git Bash—no Python, WSL, or Docker required)
- **Go 1.27+**
- **Rust stable** (with `rustfmt` and `clippy` components)
- **Inno Setup 6** (optional, only needed to build the `cloudrig-setup-vX.Y.Z.exe` Windows installer from `packaging/cloudrig.iss`)

---

## Building from Source (Windows)

Run the following commands from the repository root in PowerShell:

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

Because `gui/Cargo.lock` is committed, all Cargo lint, test, and release build commands use `--locked` to ensure identical dependency resolution locally and in CI.

---

## CI Verification & Automated Releases

GitHub Actions (`.github/workflows/windows-build.yml`) runs strict checks on pull requests and builds signed releases on `main` / `v*` tags:

- **Go & shell checks:** `gofmt -l .`, `go vet ./...`, `go test -race ./...`, `bash -n lib/bootstrap.sh`, and `shellcheck --severity=warning lib/bootstrap.sh`
- **Rust checks (`gui/`):** Builds bundled `gui/assets/cloudrig.exe` first so `has_bundled_backend` is verified in PR CI, then runs `cargo fmt --check`, `cargo clippy --locked --all-targets -- -D warnings`, and `cargo test --locked`
- **Release artifacts:** Builds `cloudrig.exe`, embeds it into `cloudrig-slint-gui.exe` (`cargo build --release --locked`), packages the portable zip and Inno Setup installer (`packaging/cloudrig.iss`), runs a silent Windows installer smoke test (install, upgrade preserving `.env`, uninstall), fail-closed signs `SHA256SUMS.txt` with Ed25519 (`scripts/release-sign`), attaches GitHub SLSA build provenance attestations, and publishes to [GitHub Releases](https://github.com/skyzea1/cloudrig-slint/releases). Manual `workflow_dispatch` runs execute as dry-run artifact builds by default (`publish_release: false`).

### Semantic Version Rollover

Automatic release tagging increments the latest `vMAJOR.MINOR.PATCH` tag with `patch` and `minor` capped at `9` (while `major` has no cap):

- `v0.6.9` → `v0.7.0`
- `v0.9.9` → `v1.0.0`
- `v1.0.0` → `v1.0.1`

---

## Pre-Commit Hooks (Lefthook)

Install [Lefthook](https://github.com/evilmartians/lefthook) (native binary, no Python required) and activate the repository's pre-commit hooks (`lefthook.yml`) to run Go formatting/vet/tests, Rust formatting/Clippy (`gui/`), and secret-file checks automatically before each commit:

```powershell
# Install via Go or winget
go install github.com/evilmartians/lefthook@latest
# or: winget install evilmartians.lefthook

# Activate git pre-commit hooks (run once after cloning)
lefthook install
```

Run hooks manually at any time with `lefthook run pre-commit` (or `lefthook run pre-commit --all-files`).

---

## Related Documentation

- [README](../README.md)
- [Contributor & Agent Guardrails](../AGENTS.md)
- [Architecture](ARCHITECTURE.md)
- [CLI Command Reference](CLI.md)
- [Security](SECURITY.md)
- [VM Transitions & Persistent Storage](VM_TRANSITIONS_AND_STORAGE.md)
- [Changelog](../CHANGELOG.md)
