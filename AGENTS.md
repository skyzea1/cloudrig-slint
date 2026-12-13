# AGENTS.md

## Repository Overview

CloudRig (Slint Edition) consists of two codebases in this repository:
- **Go backend** (`go.mod`, `cmd/`, `internal/`, `lib/`): Go 1.23 CLI backend (`cloudrig.exe`).
- **Rust + Slint GUI** (`gui/`): Rust edition 2021 frontend (`cloudrig-gui`).

## Local Verification Commands

Run the following checks locally before pushing. These commands match the strict checks enforced in `.github/workflows/windows-build.yml`.

### Go (run from repository root)

```bash
# Check formatting (must produce no output)
gofmt -l .

# Run static analysis and unit tests
go vet ./...
go test ./...
```

To auto-format Go files:

```bash
gofmt -w .
```

### Rust (run from `gui/`)

Ensure the `rustfmt` and `clippy` components are installed (`rustup component add rustfmt clippy`):

```bash
cd gui

# Check formatting
cargo fmt --check

# Run Clippy in strict mode across all targets
cargo clippy --all-targets -- -D warnings
```

To auto-format Rust files:

```bash
cd gui
cargo fmt
```

## Guardrails

- Keep all formatting and lint checks passing in strict mode.
- Do not suppress Clippy rules (`#[allow(...)]`), bypass `go vet ./...`, or weaken existing tests to make CI pass.
