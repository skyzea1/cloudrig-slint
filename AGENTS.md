# Repository Guidelines (`AGENTS.md`)

## Rust GUI (`gui/`) — Locked Cargo Builds

`gui/` is a binary crate (`cloudrig-gui`) with a committed `gui/Cargo.lock` so CI and local builds resolve identical dependency versions and keep `Swatinem/rust-cache@v2` cache keys stable.

### Local locked verification

Run locked builds from inside `gui/`:

```bash
cd gui
cargo build --release --locked
```

To verify that `gui/Cargo.lock` matches `gui/Cargo.toml` without compiling the full binary (useful on non-Windows hosts or for quick manifest checks):

```bash
cd gui
cargo metadata --locked --format-version 1 > /dev/null
```

### Refreshing `gui/Cargo.lock` after manifest edits

Whenever you add, remove, or change dependencies in `gui/Cargo.toml`:

1. Update the lockfile from inside `gui/`:
   ```bash
   cd gui
   cargo generate-lockfile
   ```
   Or, to update an existing lockfile without regenerating all versions:
   ```bash
   cd gui
   cargo update
   ```
   (Use `cargo update -p <crate>` to update a single dependency.)
2. Verify the lockfile is in sync:
   ```bash
   cd gui
   cargo metadata --locked --format-version 1 > /dev/null
   ```
3. Commit the updated `gui/Cargo.lock` alongside `gui/Cargo.toml`. CI runs `cargo build --release --locked` and will fail fast if `gui/Cargo.lock` is out of date.
