## Summary

<!-- Concise summary of what this PR changes and why -->

## Verification

- [ ] `go vet ./...` and `go test -race ./...` passed
- [ ] `cargo clippy --manifest-path gui/Cargo.toml --all-targets -- -D warnings` and `cargo test --manifest-path gui/Cargo.toml` passed

## Release Documentation Checklist (Required for `main` releases)

- [ ] Updated `CHANGELOG.md` with the entry for the upcoming release (`vX.Y.Z`)
- [ ] Updated `README.md` if CLI commands, GUI features, security defaults, architecture, or build/toolchain requirements changed (or confirmed no `README.md` changes are needed)
