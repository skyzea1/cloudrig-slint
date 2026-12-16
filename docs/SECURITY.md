# Security

CloudRig is designed with defense-in-depth across local configuration storage, CLI-to-GUI IPC, cloud VM provisioning scripts, network exposure, and in-app self-updates.

---

## Configuration Storage & Credential Hygiene

- **Owner-only `.env` permissions:** Configuration files are written with strict owner-only permissions (`0600` on Unix; protected owner-only NTFS DACL on Windows) using exclusive temporary files and atomic replacement, with load-time validation.
- **No default passwords:** Automatic `crypto/rand` VM credential generation creates strong passwords on first run and explicitly rejects legacy default passwords.
- **Secret-free stdin IPC & masked CLI output:** Secret keys (such as `TAILSCALE_AUTH_KEY`, `SUNSHINE_PASS`, `WIN_PASSWORD`, and `GITHUB_TOKEN`) are rejected on CLI `argv` and must be passed via `cloudrig config set --stdin`. `cloudrig config list` and `cloudrig config get` mask non-empty secret values (`***`) by default unless `--reveal-secrets` is passed explicitly.
- **Restricted auth-key temp files:** Both Linux and Windows provisioning scripts pass `TAILSCALE_AUTH_KEY` via restricted temporary files (`umask 077` / `0600` with cleanup trap on Linux; `icacls` SYSTEM/Administrators-only ACL with cleanup on Windows) using `--authkey=file:...`.
- **End-to-end Go/Rust secret redaction parity:** Unified `internal/redact` (Go) and `gui/src/redact.rs` (Rust), verified against shared parity fixtures (`testdata/fixtures/secret_redaction_cases.json`), mask GCP PEM/JSON private keys, AWS keys/session tokens, `Authorization` headers (`Bearer`/`Basic`/`token`), Google `ya29.` tokens, GitHub tokens (`gh*`, `github_pat_`), Tailscale `tskey-` tokens, CLI credential flags, active config secrets, and updater `curl` stderr / presigned query tokens across NDJSON output, SSH/serial logs, and GUI diagnostics.
- **Private atomic local caches:** AWS Spot price caches are stored under a private `0700` per-user cache directory (`os.UserCacheDir`) and written atomically via temp-file rename rather than shared temp directories.

---

## Cloud Provisioning & Script Hardening

- **PowerShell breakout, ACLs & post-setup cleanup:** Windows bootstrap scripts decode credentials from Base64 inside PowerShell (defending against Unicode smart-quote `U+2018`–`U+201B` breakout attacks), validate EC2 `</powershell>` wrapper boundaries, pause PowerShell transcripts around credential-handling steps, restrict staged `C:\ProgramData\CloudRig` and `bootstrap.ps1` ACLs to `SYSTEM` (`*S-1-5-18`) and `Administrators` (`*S-1-5-32-544`), delete `bootstrap.ps1` after setup completes, and preserve active Windows account lockout protection.
- **Pinned & SHA-256 verified VM bootstrap downloads:** Linux (`lib/bootstrap.sh`) and Windows (`internal/gcp/client.go`) provisioning scripts pin third-party bootstrap artifacts (`reinstall.sh`, Tailscale keyring/MSI, Sunshine `.deb`/MSI, NVIDIA GRID driver, Virtual Display Driver, VC++ Redist, DirectX, VB-Audio) and fail closed on SHA-256 verification mismatch.
- **Linux script & user isolation:** Linux startup exports are single-quoted, unset sensitive environment variables immediately after use, stage credentials in `0600` temp files, keep the `gamer` user without passwordless root `sudo` (`umask 077`, `/var/log/cloudrig-bootstrap.log` readable via `0640 root:gamer`), and parse watchdog config safely without executing untrusted shell code.
- **AWS CLI & EC2 user-data safety:** AWS CLI invocations use typed JSON argument encoding, write EC2 `--user-data` via `0600` temporary files (`fileb://`), and redact errors before surfacing diagnostics.
- **GCP URL & OAuth2 validation:** Centralized GCP path-traversal URL validation guards Compute Engine API paths, while service-account OAuth2 token exchange validates `token_uri` (trusted Google HTTPS endpoints) and disables HTTP redirects so signed JWT assertions are never forwarded elsewhere.

---

## Network & Host Access Scoping

- **Tailscale-scoped Windows Firewall:** Windows Firewall rules for Sunshine TCP/UDP and RDP are scoped to Tailscale CGNAT ranges rather than exposing ports to the public internet.
- **Hardened Sunshine Web UI:** Both Linux and Windows VMs configure `origin_web_ui_allowed = lan` without wildcard CORS origins.
- **Strict Sunshine pairing (`PairSunshine`):** Enforces private LAN / Tailscale-only host parsing, validates every resolved IP (unmapping IPv4-mapped IPv6) inside a custom `http.Transport.DialContext` before opening TCP/TLS connections (preventing DNS rebinding), and blocks HTTP redirects during PIN submission.
- **Trusted OS system-binary resolution (`gui/src/sysbin.rs`):** GUI calls to system binaries (`curl`, `winget`, `powershell`, `cmd`) resolve strictly against trusted OS system directories (`System32`, WindowsApps, `/usr/bin`) instead of untrusted working-directory or `PATH` entries.
- **Safe desktop URL launching:** Windows URL opens route through Win32 `ShellExecuteW` restricted to HTTPS URLs only.
- **Least-privilege cloud scheduling:** AWS Layer 3 EventBridge Scheduler stops instances via an instance-scoped least-privilege IAM role (`ec2:StopInstances`).

---

## Signed In-App 1-Click Updater & Supply Chain

CloudRig's built-in updater (`gui/src/updater.rs`) verifies every release end-to-end before replacing the running binary:

1. **Token-safe release checks:** Checks GitHub Releases on `skyzea1/cloudrig-slint`, passing optional `GITHUB_TOKEN` to `curl` over stdin (`--config -`) rather than command-line arguments.
2. **Validated download URLs:** Restricts release asset and redirect URLs to trusted GitHub HTTPS endpoints.
3. **Ed25519 signature & version monotonicity verification:** Verifies the Ed25519 signature (`SHA256SUMS.txt.sig`) against the embedded release public key (generated by `scripts/release-sign`), binds the signed asset filename version strictly to the release tag, rejects downgrades/unversioned assets (monotonic SemVer enforcement), and verifies the downloaded binary's SHA-256 digest against `SHA256SUMS.txt`.
4. **Atomic replacement with rollback:** Replaces the executable atomically on Windows via `MoveFileExW` and preserves `.old` rollback recovery if restart fails.
5. **SLSA build provenance:** Release binaries include GitHub Actions build provenance attestations that can be verified independently:

```powershell
gh attestation verify .\cloudrig-setup-vX.Y.Z.exe --repo skyzea1/cloudrig-slint
```

---

## Related Documentation

- [README](../README.md)
- [Architecture](ARCHITECTURE.md)
- [CLI Command Reference](CLI.md)
- [Development & Building from Source](DEVELOPMENT.md)
- [Contributor & Agent Guardrails](../AGENTS.md)
