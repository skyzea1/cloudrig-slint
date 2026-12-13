use crate::state::{BackendEvent, UpdateInfo};
use ed25519_dalek::{Signature, VerifyingKey};
use serde::Deserialize;
use sha2::{Digest, Sha256};
use std::fs::{self, File};
use std::io::{BufReader, Read};
use std::path::{Path, PathBuf};
use std::process::{Command, Stdio};
use std::sync::mpsc::Sender;
use std::thread;
use std::time::Duration;

pub const GITHUB_REPO: &str = "skyzea1/cloudrig-slint";
pub const RELEASES_PAGE_URL: &str = "https://github.com/skyzea1/cloudrig-slint/releases";
pub const CHECKSUMS_ASSET_NAME: &str = "SHA256SUMS.txt";
pub const CHECKSUMS_SIG_ASSET_NAME: &str = "SHA256SUMS.txt.sig";

/// Fallback hex-encoded 32-byte Ed25519 public key used when `CLOUDRIG_RELEASE_PUBKEY`
/// is not injected at compile time by the release workflow.
/// Leave empty to fail closed until configured with the repository's release public key.
const DEFAULT_RELEASE_PUBLIC_KEY_HEX: &str = "";

const MAX_MANIFEST_BYTES: usize = 1024 * 1024;
const MAX_SIGNATURE_BYTES: usize = 4096;

fn is_gui_exe_asset(name: &str) -> bool {
    let low = name.to_ascii_lowercase();
    low == "cloudrig-slint-gui.exe"
        || (low.starts_with("cloudrig-slint-gui-") && low.ends_with(".exe"))
        || low == "cloudrig-gui.exe"
        || (low.starts_with("cloudrig-gui-") && low.ends_with(".exe"))
}

/// Validates that a GitHub release asset API URL uses HTTPS and targets only this
/// repository's `api.github.com` release assets endpoint.
pub fn validate_asset_api_url(url: &str) -> Result<(), String> {
    if url.is_empty() {
        return Err("Asset URL is empty.".to_string());
    }
    if url.starts_with('-') {
        return Err("Asset URL must not start with '-'.".to_string());
    }
    if url
        .bytes()
        .any(|b| b.is_ascii_control() || b.is_ascii_whitespace())
    {
        return Err("Asset URL contains whitespace or control characters.".to_string());
    }

    let expected_prefix = format!("https://api.github.com/repos/{GITHUB_REPO}/releases/assets/");
    let Some(asset_id) = url.strip_prefix(&expected_prefix) else {
        return Err(format!(
            "Asset URL must start with {expected_prefix}."
        ));
    };

    if asset_id.is_empty() || !asset_id.bytes().all(|b| b.is_ascii_digit()) {
        return Err("Asset URL must end with a numeric GitHub asset ID.".to_string());
    }

    Ok(())
}

/// Validates that a GitHub release page URL uses HTTPS and targets only this
/// repository's releases page.
pub fn validate_release_url(url: &str) -> Result<(), String> {
    if url.is_empty() {
        return Err("Release URL is empty.".to_string());
    }
    if url.starts_with('-') {
        return Err("Release URL must not start with '-'.".to_string());
    }
    if url
        .bytes()
        .any(|b| b.is_ascii_control() || b.is_ascii_whitespace())
    {
        return Err("Release URL contains whitespace or control characters.".to_string());
    }
    if url.contains("..") || url.contains('\\') || url.contains('@') || url.contains('?') || url.contains('#') {
        return Err("Release URL contains disallowed characters.".to_string());
    }

    if url == RELEASES_PAGE_URL {
        return Ok(());
    }

    let expected_prefix = format!("{RELEASES_PAGE_URL}/");
    let Some(rest) = url.strip_prefix(&expected_prefix) else {
        return Err(format!(
            "Release URL must start with {expected_prefix}."
        ));
    };

    if rest.is_empty() || rest.starts_with('/') || rest.ends_with('/') || rest.contains("//") {
        return Err("Release URL has a malformed path.".to_string());
    }

    Ok(())
}

fn is_valid_githubusercontent_subdomain(host: &str) -> bool {
    let Some(prefix) = host.strip_suffix(".githubusercontent.com") else {
        return false;
    };
    if prefix.is_empty()
        || prefix.starts_with('.')
        || prefix.ends_with('.')
        || prefix.starts_with('-')
        || prefix.ends_with('-')
        || prefix.contains("..")
    {
        return false;
    }
    prefix
        .bytes()
        .all(|b| b.is_ascii_lowercase() || b.is_ascii_digit() || b == b'-' || b == b'.')
}

/// Validates a redirect URL returned by `api.github.com` when downloading a release asset.
/// Ensures HTTPS and restricts hosts to trusted GitHub download domains.
fn validate_download_redirect_url(url: &str) -> Result<(), String> {
    if url.is_empty() {
        return Err("Redirect URL is empty.".to_string());
    }
    if url.starts_with('-') {
        return Err("Redirect URL must not start with '-'.".to_string());
    }
    if url
        .bytes()
        .any(|b| b.is_ascii_control() || b.is_ascii_whitespace())
    {
        return Err("Redirect URL contains whitespace or control characters.".to_string());
    }

    let Some(rest) = url.strip_prefix("https://") else {
        return Err("Redirect URL must use https://.".to_string());
    };

    let authority_end = rest.find(['/', '?', '#']).unwrap_or(rest.len());
    let authority = &rest[..authority_end];
    if authority.is_empty()
        || authority.contains('@')
        || authority.contains(':')
        || authority.contains('\\')
    {
        return Err("Redirect URL has an invalid host authority.".to_string());
    }

    let host = authority.to_ascii_lowercase();
    let allowed = host == "objects.githubusercontent.com"
        || host == "release-assets.githubusercontent.com"
        || host == "github-releases.githubusercontent.com"
        || host == "github.com"
        || host == "api.github.com"
        || host == "codeload.github.com"
        || is_valid_githubusercontent_subdomain(&host);

    if !allowed {
        return Err(format!(
            "Redirect target host '{host}' is not an allowed GitHub download host."
        ));
    }

    Ok(())
}

fn decode_hex(hex: &str) -> Result<Vec<u8>, String> {
    if hex.len() % 2 != 0 {
        return Err("Hex string must have an even number of characters.".to_string());
    }
    let bytes = hex.as_bytes();
    let mut out = Vec::with_capacity(bytes.len() / 2);
    for pair in bytes.chunks_exact(2) {
        let hi = hex_nibble(pair[0])?;
        let lo = hex_nibble(pair[1])?;
        out.push((hi << 4) | lo);
    }
    Ok(out)
}

fn hex_nibble(b: u8) -> Result<u8, String> {
    match b {
        b'0'..=b'9' => Ok(b - b'0'),
        b'a'..=b'f' => Ok(b - b'a' + 10),
        b'A'..=b'F' => Ok(b - b'A' + 10),
        _ => Err("Invalid hexadecimal character.".to_string()),
    }
}

fn encode_hex_lower(bytes: &[u8]) -> String {
    const HEX: &[u8; 16] = b"0123456789abcdef";
    let mut out = String::with_capacity(bytes.len() * 2);
    for &b in bytes {
        out.push(HEX[(b >> 4) as usize] as char);
        out.push(HEX[(b & 0x0f) as usize] as char);
    }
    out
}

fn constant_time_eq(a: &[u8], b: &[u8]) -> bool {
    if a.len() != b.len() {
        return false;
    }
    let mut diff = 0u8;
    for (&x, &y) in a.iter().zip(b.iter()) {
        diff |= x ^ y;
    }
    diff == 0
}

/// Returns the embedded 32-byte Ed25519 release verification public key.
pub fn release_public_key_bytes() -> Result<[u8; 32], String> {
    let raw_hex = option_env!("CLOUDRIG_RELEASE_PUBKEY")
        .filter(|s| !s.trim().is_empty())
        .unwrap_or(DEFAULT_RELEASE_PUBLIC_KEY_HEX)
        .trim();

    if raw_hex.is_empty() {
        return Err(
            "Release signing public key is not configured in this build. Please download the update manually from GitHub Releases."
                .to_string(),
        );
    }

    let decoded = decode_hex(raw_hex)
        .map_err(|e| format!("Embedded release public key is invalid hex: {e}"))?;
    let arr: [u8; 32] = decoded
        .try_into()
        .map_err(|_| "Embedded release public key must be 32 bytes (64 hex chars).".to_string())?;
    if arr.iter().all(|&b| b == 0) {
        return Err("Embedded release public key is uninitialized (all zeros).".to_string());
    }
    VerifyingKey::from_bytes(&arr)
        .map_err(|e| format!("Embedded release public key is not a valid Ed25519 key: {e}"))?;
    Ok(arr)
}

/// Verifies an Ed25519 signature over `manifest_bytes` using `pubkey_bytes`.
/// Accepts either a raw 64-byte signature or a 128-character hex-encoded signature.
pub fn verify_manifest_signature(
    manifest_bytes: &[u8],
    sig_bytes: &[u8],
    pubkey_bytes: &[u8; 32],
) -> Result<(), String> {
    if pubkey_bytes.iter().all(|&b| b == 0) {
        return Err("Invalid release public key (all zeros).".to_string());
    }
    let verifying_key = VerifyingKey::from_bytes(pubkey_bytes)
        .map_err(|e| format!("Invalid Ed25519 public key: {e}"))?;

    let sig_arr: [u8; 64] = if sig_bytes.len() == 64 {
        sig_bytes
            .try_into()
            .map_err(|_| "Invalid signature length.".to_string())?
    } else {
        let text = std::str::from_utf8(sig_bytes)
            .map_err(|_| "Signature must be 64 raw bytes or 128 hex characters.".to_string())?
            .trim();
        let decoded = decode_hex(text)
            .map_err(|e| format!("Malformed hex signature: {e}"))?;
        decoded
            .try_into()
            .map_err(|_| "Decoded Ed25519 signature must be exactly 64 bytes.".to_string())?
    };

    let signature = Signature::from_bytes(&sig_arr);
    verifying_key
        .verify_strict(manifest_bytes, &signature)
        .map_err(|_| "Manifest cryptographic signature verification failed.".to_string())
}

/// Extracts the expected lowercase SHA-256 hex digest for `asset_name` from a `SHA256SUMS.txt` manifest.
pub fn find_expected_sha256(manifest_text: &str, asset_name: &str) -> Result<String, String> {
    if asset_name.trim().is_empty() {
        return Err("Asset name is empty.".to_string());
    }

    for raw_line in manifest_text.lines() {
        let line = raw_line.trim_end_matches('\r').trim();
        if line.is_empty() || line.starts_with('#') {
            continue;
        }
        let mut parts = line.splitn(2, |c: char| c.is_ascii_whitespace());
        let Some(hash_str) = parts.next() else {
            continue;
        };
        let Some(rest) = parts.next() else {
            continue;
        };
        let file_entry = rest.trim_start();
        let file_entry = file_entry.strip_prefix('*').unwrap_or(file_entry);
        let file_entry = file_entry.strip_prefix("./").unwrap_or(file_entry);

        if file_entry == asset_name {
            if hash_str.len() != 64 || !hash_str.bytes().all(|b| b.is_ascii_hexdigit()) {
                return Err(format!(
                    "Malformed SHA-256 digest in {CHECKSUMS_ASSET_NAME} for '{asset_name}'."
                ));
            }
            return Ok(hash_str.to_ascii_lowercase());
        }
    }

    Err(format!(
        "Asset '{asset_name}' not found in {CHECKSUMS_ASSET_NAME}."
    ))
}

/// Computes the lowercase hex SHA-256 digest of a file on disk.
pub fn compute_file_sha256(path: &Path) -> Result<String, String> {
    let file = File::open(path).map_err(|e| format!("Failed to open file for hashing: {e}"))?;
    let mut reader = BufReader::new(file);
    let mut hasher = Sha256::new();
    let mut buf = [0u8; 64 * 1024];
    loop {
        let n = reader
            .read(&mut buf)
            .map_err(|e| format!("Failed to read file for hashing: {e}"))?;
        if n == 0 {
            break;
        }
        hasher.update(&buf[..n]);
    }
    Ok(encode_hex_lower(&hasher.finalize()))
}

/// Verifies the Ed25519 signature over `manifest_bytes`, looks up `asset_name`, and
/// confirms that the SHA-256 hash of `file_path` matches the signed digest.
pub fn verify_signed_file(
    manifest_bytes: &[u8],
    sig_bytes: &[u8],
    pubkey_bytes: &[u8; 32],
    asset_name: &str,
    file_path: &Path,
) -> Result<(), String> {
    verify_manifest_signature(manifest_bytes, sig_bytes, pubkey_bytes)?;
    let manifest_text = std::str::from_utf8(manifest_bytes)
        .map_err(|_| format!("{CHECKSUMS_ASSET_NAME} is not valid UTF-8."))?;
    let expected = find_expected_sha256(manifest_text, asset_name)?;
    let actual = compute_file_sha256(file_path)?;
    if !constant_time_eq(actual.as_bytes(), expected.as_bytes()) {
        return Err(format!(
            "SHA-256 checksum mismatch for '{asset_name}': expected {expected}, got {actual}."
        ));
    }
    Ok(())
}

struct TempFilesGuard {
    paths: Vec<PathBuf>,
}

impl TempFilesGuard {
    fn new(paths: Vec<PathBuf>) -> Self {
        Self { paths }
    }

    fn keep(&mut self, path: &Path) {
        self.paths.retain(|p| p != path);
    }
}

impl Drop for TempFilesGuard {
    fn drop(&mut self) {
        for p in &self.paths {
            let _ = fs::remove_file(p);
        }
    }
}

/// Cleans a user-pasted GitHub token (strips whitespace, quotes, newlines, and Bearer/token prefix).
pub fn sanitize_token(raw: &str) -> String {
    let mut s = raw
        .replace(['\r', '\n'], "")
        .trim()
        .trim_matches('"')
        .trim_matches('\'')
        .trim()
        .to_string();
    for prefix in ["Bearer ", "bearer ", "token ", "Token "] {
        if let Some(rest) = s.strip_prefix(prefix) {
            s = rest.trim().to_string();
        }
    }
    s
}

#[derive(Debug, Deserialize)]
struct GhAsset {
    name: String,
    url: String,
    #[serde(default)]
    size: u64,
}

#[derive(Debug, Deserialize)]
struct GhRelease {
    tag_name: String,
    #[serde(default)]
    html_url: String,
    #[serde(default)]
    body: String,
    #[serde(default)]
    assets: Vec<GhAsset>,
}

fn hidden_cmd(program: &str) -> Command {
    let mut cmd = Command::new(program);
    #[cfg(windows)]
    {
        use std::os::windows::process::CommandExt;
        cmd.creation_flags(0x0800_0000);
    }
    cmd
}

fn curl_bin() -> &'static str {
    if cfg!(windows) {
        "curl.exe"
    } else {
        "curl"
    }
}

/// Removes any leftover `*.exe.old` left behind after an in-app self-update.
/// Retries briefly in the background if the previous process is still releasing its file handle.
pub fn cleanup_old_binary() {
    if let Ok(exe) = std::env::current_exe() {
        let old = PathBuf::from(format!("{}.old", exe.display()));
        if old.exists() && fs::remove_file(&old).is_err() {
            thread::spawn(move || {
                for _ in 0..10 {
                    thread::sleep(Duration::from_millis(250));
                    if !old.exists() || fs::remove_file(&old).is_ok() {
                        break;
                    }
                }
            });
        }
    }
}

fn env_file_path() -> PathBuf {
    if let Ok(p) = std::env::var("CLOUDRIG_ENV") {
        if !p.trim().is_empty() {
            return PathBuf::from(p.trim());
        }
    }
    let cwd = PathBuf::from(".env");
    if cwd.exists() {
        return cwd;
    }
    if let Ok(exe) = std::env::current_exe() {
        if let Some(dir) = exe.parent() {
            let candidate = dir.join(".env");
            if candidate.exists() {
                return candidate;
            }
        }
    }
    cwd
}

/// Reads optional `GITHUB_TOKEN` from environment or local `.env` (for private repo updates).
pub fn read_github_token() -> String {
    if let Ok(v) = std::env::var("GITHUB_TOKEN") {
        let clean = sanitize_token(&v);
        if !clean.is_empty() {
            return clean;
        }
    }
    for path in [
        env_file_path(),
        PathBuf::from(".env"),
        std::env::current_exe()
            .ok()
            .and_then(|p| p.parent().map(|d| d.join(".env")))
            .unwrap_or_else(|| PathBuf::from(".env")),
    ] {
        if let Ok(content) = fs::read_to_string(&path) {
            for line in content.lines() {
                let trimmed = line.trim();
                if let Some(rest) = trimmed.strip_prefix("GITHUB_TOKEN=") {
                    let val = sanitize_token(rest);
                    if !val.is_empty() {
                        return val;
                    }
                }
            }
        }
    }
    String::new()
}

/// Saves or updates `GITHUB_TOKEN` in `.env` atomically without disturbing other settings.
pub fn save_github_token(token: &str) -> Result<(), String> {
    let clean = sanitize_token(token);
    let path = env_file_path();
    let existing = fs::read_to_string(&path).unwrap_or_default();
    let mut lines: Vec<String> = Vec::new();
    let mut replaced = false;
    for line in existing.lines() {
        if line.trim_start().starts_with("GITHUB_TOKEN=") {
            if !clean.is_empty() {
                lines.push(format!("GITHUB_TOKEN={clean}"));
            }
            replaced = true;
        } else {
            lines.push(line.to_string());
        }
    }
    if !replaced && !clean.is_empty() {
        lines.push(format!("GITHUB_TOKEN={clean}"));
    }
    let mut out = lines.join("\n");
    if !out.is_empty() && !out.ends_with('\n') {
        out.push('\n');
    }
    let tmp = PathBuf::from(format!("{}.tmp", path.display()));
    fs::write(&tmp, &out).map_err(|e| format!("write temp .env: {e}"))?;
    if fs::rename(&tmp, &path).is_err() {
        fs::write(&path, &out).map_err(|e| format!("write .env: {e}"))?;
        let _ = fs::remove_file(&tmp);
    }
    Ok(())
}

fn parse_semver(tag: &str) -> (u64, u64, u64) {
    let clean = tag.trim().trim_start_matches('v').trim_start_matches('V');
    let core = clean.split('-').next().unwrap_or(clean);
    let mut parts = core.split('.');
    let major = parts.next().and_then(|s| s.parse().ok()).unwrap_or(0);
    let minor = parts.next().and_then(|s| s.parse().ok()).unwrap_or(0);
    let patch = parts.next().and_then(|s| s.parse().ok()).unwrap_or(0);
    (major, minor, patch)
}

fn is_newer(current: &str, latest: &str) -> bool {
    parse_semver(latest) > parse_semver(current)
}

/// Calls a validated `api.github.com` asset URL without following redirects so `GITHUB_TOKEN`
/// is strictly scoped to `api.github.com`. Returns `Ok(None)` if the response was HTTP 200
/// (body written to `dest_path`), or `Ok(Some(redirect_url))` if a validated HTTPS redirect
/// target was returned.
fn resolve_asset_download(
    asset_api_url: &str,
    token: &str,
    dest_path: &Path,
) -> Result<Option<String>, String> {
    validate_asset_api_url(asset_api_url)?;

    let mut cmd = hidden_cmd(curl_bin());
    cmd.args([
        "-sS",
        "--proto",
        "=https",
        "--connect-timeout",
        "15",
        "--max-time",
        "30",
        "-H",
        "Accept: application/octet-stream",
        "-H",
        "X-GitHub-Api-Version: 2022-11-28",
        "-H",
        "User-Agent: CloudRig-Updater",
    ]);
    if !token.is_empty() {
        cmd.args(["-H", &format!("Authorization: Bearer {token}")]);
    }
    cmd.args([
        "-o",
        &dest_path.display().to_string(),
        "-w",
        "\n%{http_code}\n%{redirect_url}",
        "--",
        asset_api_url,
    ]);

    let out = cmd
        .output()
        .map_err(|e| format!("Failed to invoke curl: {e}"))?;
    if !out.status.success() {
        let _ = fs::remove_file(dest_path);
        let stderr = String::from_utf8_lossy(&out.stderr);
        return Err(format!("Asset request failed: {}", stderr.trim()));
    }

    let stdout = String::from_utf8_lossy(&out.stdout);
    let mut lines: Vec<&str> = stdout.lines().collect();
    let redirect_url = lines.pop().unwrap_or("").trim().to_string();
    let http_code = lines.pop().unwrap_or("").trim().to_string();

    if http_code == "200" {
        return Ok(None);
    }

    let _ = fs::remove_file(dest_path);
    if matches!(http_code.as_str(), "301" | "302" | "303" | "307" | "308") {
        validate_download_redirect_url(&redirect_url)?;
        return Ok(Some(redirect_url));
    }

    Err(format!(
        "GitHub asset request returned unexpected HTTP {http_code}."
    ))
}

fn download_small_asset(
    asset_api_url: &str,
    token: &str,
    dest_path: &Path,
    max_bytes: usize,
) -> Result<Vec<u8>, String> {
    if let Some(redirect_url) = resolve_asset_download(asset_api_url, token, dest_path)? {
        let mut cmd = hidden_cmd(curl_bin());
        cmd.args([
            "-fsSL",
            "--proto",
            "=https",
            "--proto-redir",
            "=https",
            "--connect-timeout",
            "15",
            "--max-time",
            "60",
            "-H",
            "User-Agent: CloudRig-Updater",
            "-o",
            &dest_path.display().to_string(),
            "--",
            &redirect_url,
        ]);
        let out = cmd
            .output()
            .map_err(|e| format!("Failed to invoke curl: {e}"))?;
        if !out.status.success() {
            let _ = fs::remove_file(dest_path);
            let stderr = String::from_utf8_lossy(&out.stderr);
            return Err(format!("Asset download failed: {}", stderr.trim()));
        }
    }

    let meta = fs::metadata(dest_path)
        .map_err(|e| format!("Failed to inspect downloaded asset: {e}"))?;
    if meta.len() as usize > max_bytes {
        let _ = fs::remove_file(dest_path);
        return Err(format!(
            "Downloaded verification file exceeds maximum allowed size ({max_bytes} bytes)."
        ));
    }

    fs::read(dest_path).map_err(|e| format!("Failed to read downloaded asset: {e}"))
}

pub fn check_for_updates(
    tx: Sender<BackendEvent>,
    current_version: String,
    token_override: String,
) {
    thread::spawn(move || {
        let cleaned_override = sanitize_token(&token_override);
        let token = if !cleaned_override.is_empty() {
            cleaned_override
        } else {
            read_github_token()
        };
        let url = format!("https://api.github.com/repos/{GITHUB_REPO}/releases/latest");
        let mut cmd = hidden_cmd(curl_bin());
        cmd.args([
            "-sS",
            "--proto",
            "=https",
            "--connect-timeout",
            "10",
            "--max-time",
            "20",
            "-w",
            "\n%{http_code}",
            "-H",
            "Accept: application/vnd.github+json",
            "-H",
            "X-GitHub-Api-Version: 2022-11-28",
            "-H",
            "User-Agent: CloudRig-Updater",
        ]);
        if !token.is_empty() {
            cmd.args(["-H", &format!("Authorization: Bearer {token}")]);
        }
        cmd.args(["--", &url]);

        let mut info = UpdateInfo {
            release_url: RELEASES_PAGE_URL.to_string(),
            ..Default::default()
        };

        match cmd.output() {
            Ok(out) => {
                let text = String::from_utf8_lossy(&out.stdout);
                let mut lines: Vec<&str> = text.lines().collect();
                let code = lines.pop().unwrap_or("").trim().to_string();
                let body = lines.join("\n");

                if code == "200" {
                    match serde_json::from_str::<GhRelease>(&body) {
                        Ok(rel) => {
                            info.latest_version = rel.tag_name.clone();
                            if !rel.html_url.is_empty()
                                && validate_release_url(&rel.html_url).is_ok()
                            {
                                info.release_url = rel.html_url;
                            }
                            info.release_notes = rel.body;
                            info.update_available = is_newer(&current_version, &rel.tag_name);

                            if let Some(asset) = rel
                                .assets
                                .iter()
                                .find(|a| is_gui_exe_asset(&a.name))
                            {
                                match validate_asset_api_url(&asset.url) {
                                    Ok(()) => {
                                        info.asset_name = asset.name.clone();
                                        info.asset_api_url = asset.url.clone();
                                        info.asset_size = asset.size;
                                    }
                                    Err(e) => {
                                        info.error = Some(format!(
                                            "Rejected untrusted release asset URL: {e}"
                                        ));
                                    }
                                }
                            }

                            if let Some(sums) = rel
                                .assets
                                .iter()
                                .find(|a| a.name == CHECKSUMS_ASSET_NAME)
                            {
                                match validate_asset_api_url(&sums.url) {
                                    Ok(()) => info.checksums_api_url = sums.url.clone(),
                                    Err(e) => {
                                        if info.error.is_none() {
                                            info.error = Some(format!(
                                                "Rejected untrusted {CHECKSUMS_ASSET_NAME} URL: {e}"
                                            ));
                                        }
                                    }
                                }
                            }

                            if let Some(sig) = rel
                                .assets
                                .iter()
                                .find(|a| a.name == CHECKSUMS_SIG_ASSET_NAME)
                            {
                                match validate_asset_api_url(&sig.url) {
                                    Ok(()) => info.signature_api_url = sig.url.clone(),
                                    Err(e) => {
                                        if info.error.is_none() {
                                            info.error = Some(format!(
                                                "Rejected untrusted {CHECKSUMS_SIG_ASSET_NAME} URL: {e}"
                                            ));
                                        }
                                    }
                                }
                            }
                        }
                        Err(e) => {
                            info.error = Some(format!("Failed to parse release metadata: {e}"));
                        }
                    }
                } else if (code == "404" || code == "401") && token.is_empty() {
                    info.private_hint = Some(
                        "Private repo — add a GitHub PAT (Contents: Read) in Config to enable 1-click updates."
                            .to_string(),
                    );
                } else if code == "401" {
                    info.error = Some(
                        "GitHub token invalid or expired (HTTP 401). Generate a fine-grained PAT with Contents: Read."
                            .to_string(),
                    );
                } else if code == "403" {
                    info.error = Some(format!(
                        "GitHub token lacks permission (HTTP 403) — grant Contents: Read on {GITHUB_REPO}."
                    ));
                } else if code == "404" {
                    info.error = Some(format!(
                        "GitHub returned HTTP 404 — verify your token has repository access to {GITHUB_REPO}."
                    ));
                } else if code.is_empty() || code == "000" || !out.status.success() {
                    let err = String::from_utf8_lossy(&out.stderr);
                    let detail = err.trim();
                    info.error = Some(if detail.is_empty() {
                        "Could not reach GitHub API (check internet connection).".to_string()
                    } else {
                        format!("Update check failed: {detail}")
                    });
                } else {
                    info.error = Some(format!("GitHub API returned HTTP {code}"));
                }
            }
            Err(e) => {
                info.error = Some(format!("Update check failed (curl): {e}"));
            }
        }

        let _ = tx.send(BackendEvent::UpdateChecked(info));
    });
}

#[allow(clippy::too_many_arguments)]
pub fn apply_update(
    tx: Sender<BackendEvent>,
    asset_api_url: String,
    asset_name: String,
    checksums_api_url: String,
    signature_api_url: String,
    new_version: String,
    expected_size: u64,
    token_override: String,
) {
    thread::spawn(move || {
        let send_error = |msg: String| {
            let _ = tx.send(BackendEvent::UpdateApplied {
                ok: false,
                message: msg,
                restart_exe: None,
            });
        };

        if let Err(e) = validate_asset_api_url(&asset_api_url) {
            send_error(format!("Update rejected: invalid asset URL: {e}"));
            return;
        }
        if asset_name.trim().is_empty() {
            send_error("Update rejected: missing release asset filename.".to_string());
            return;
        }
        if checksums_api_url.is_empty() || signature_api_url.is_empty() {
            send_error(format!(
                "Update rejected: release {new_version} is missing {CHECKSUMS_ASSET_NAME} or {CHECKSUMS_SIG_ASSET_NAME}."
            ));
            return;
        }
        if let Err(e) = validate_asset_api_url(&checksums_api_url) {
            send_error(format!(
                "Update rejected: invalid {CHECKSUMS_ASSET_NAME} URL: {e}"
            ));
            return;
        }
        if let Err(e) = validate_asset_api_url(&signature_api_url) {
            send_error(format!(
                "Update rejected: invalid {CHECKSUMS_SIG_ASSET_NAME} URL: {e}"
            ));
            return;
        }

        let pubkey_bytes = match release_public_key_bytes() {
            Ok(k) => k,
            Err(e) => {
                send_error(format!("Update rejected: {e}"));
                return;
            }
        };

        let exe_path = match std::env::current_exe() {
            Ok(p) => p,
            Err(e) => {
                send_error(format!("Cannot locate current executable: {e}"));
                return;
            }
        };

        let new_path = PathBuf::from(format!("{}.new", exe_path.display()));
        let sums_path = PathBuf::from(format!("{}.{CHECKSUMS_ASSET_NAME}", exe_path.display()));
        let sig_path = PathBuf::from(format!("{}.{CHECKSUMS_SIG_ASSET_NAME}", exe_path.display()));
        let old_path = PathBuf::from(format!("{}.old", exe_path.display()));

        let _ = fs::remove_file(&new_path);
        let _ = fs::remove_file(&sums_path);
        let _ = fs::remove_file(&sig_path);
        let mut temp_guard =
            TempFilesGuard::new(vec![new_path.clone(), sums_path.clone(), sig_path.clone()]);

        let cleaned_override = sanitize_token(&token_override);
        let token = if !cleaned_override.is_empty() {
            cleaned_override
        } else {
            read_github_token()
        };

        let _ = tx.send(BackendEvent::LogLine(format!(
            "[INFO] Downloading signed checksum manifest for CloudRig {new_version}..."
        )));
        let _ = tx.send(BackendEvent::UpdateProgress {
            percent: 0,
            downloaded_bytes: 0,
            total_bytes: expected_size,
            stage: format!("Verifying release signature for CloudRig {new_version}..."),
        });

        let manifest_bytes = match download_small_asset(
            &checksums_api_url,
            &token,
            &sums_path,
            MAX_MANIFEST_BYTES,
        ) {
            Ok(b) => b,
            Err(e) => {
                send_error(format!("Failed to download {CHECKSUMS_ASSET_NAME}: {e}"));
                return;
            }
        };

        let sig_bytes = match download_small_asset(
            &signature_api_url,
            &token,
            &sig_path,
            MAX_SIGNATURE_BYTES,
        ) {
            Ok(b) => b,
            Err(e) => {
                send_error(format!("Failed to download {CHECKSUMS_SIG_ASSET_NAME}: {e}"));
                return;
            }
        };

        if let Err(e) = verify_manifest_signature(&manifest_bytes, &sig_bytes, &pubkey_bytes) {
            send_error(format!("Update rejected: {e}"));
            return;
        }
        let manifest_text = match std::str::from_utf8(&manifest_bytes) {
            Ok(s) => s,
            Err(_) => {
                send_error(format!(
                    "Update rejected: {CHECKSUMS_ASSET_NAME} is not valid UTF-8."
                ));
                return;
            }
        };
        if let Err(e) = find_expected_sha256(manifest_text, &asset_name) {
            send_error(format!("Update rejected: {e}"));
            return;
        }

        let _ = tx.send(BackendEvent::LogLine(format!(
            "[INFO] Downloading CloudRig {new_version}..."
        )));
        let _ = tx.send(BackendEvent::UpdateProgress {
            percent: 0,
            downloaded_bytes: 0,
            total_bytes: expected_size,
            stage: format!("Downloading CloudRig {new_version}..."),
        });

        let redirect_opt = match resolve_asset_download(&asset_api_url, &token, &new_path) {
            Ok(r) => r,
            Err(e) => {
                send_error(format!("Download failed: {e}"));
                return;
            }
        };

        if let Some(redirect_url) = redirect_opt {
            let mut cmd = hidden_cmd(curl_bin());
            cmd.args([
                "-fsSL",
                "--proto",
                "=https",
                "--proto-redir",
                "=https",
                "--connect-timeout",
                "15",
                "--max-time",
                "300",
                "-H",
                "User-Agent: CloudRig-Updater",
                "-o",
                &new_path.display().to_string(),
                "--",
                &redirect_url,
            ]);
            cmd.stdout(Stdio::null());
            cmd.stderr(Stdio::piped());

            let mut child = match cmd.spawn() {
                Ok(c) => c,
                Err(e) => {
                    send_error(format!("Failed to invoke curl: {e}"));
                    return;
                }
            };

            let mut last_reported_bytes: u64 = 0;
            let status = loop {
                let downloaded = fs::metadata(&new_path).map(|m| m.len()).unwrap_or(0);
                if downloaded != last_reported_bytes {
                    last_reported_bytes = downloaded;
                    let pct = if expected_size > 0 {
                        (((downloaded as f64) / (expected_size as f64)) * 100.0)
                            .clamp(0.0, 99.0) as u8
                    } else {
                        0
                    };
                    let _ = tx.send(BackendEvent::UpdateProgress {
                        percent: pct,
                        downloaded_bytes: downloaded,
                        total_bytes: expected_size,
                        stage: format!("Downloading CloudRig {new_version}..."),
                    });
                }
                match child.try_wait() {
                    Ok(Some(st)) => break st,
                    Ok(None) => thread::sleep(Duration::from_millis(120)),
                    Err(e) => {
                        let _ = child.kill();
                        send_error(format!("Download wait error: {e}"));
                        return;
                    }
                }
            };

            if !status.success() {
                let mut err_buf = String::new();
                if let Some(mut se) = child.stderr.take() {
                    let _ = se.read_to_string(&mut err_buf);
                }
                send_error(format!("Download failed: {}", err_buf.trim()));
                return;
            }
        }

        let final_size = fs::metadata(&new_path)
            .map(|m| m.len())
            .unwrap_or(expected_size);
        let _ = tx.send(BackendEvent::UpdateProgress {
            percent: 100,
            downloaded_bytes: final_size,
            total_bytes: expected_size.max(final_size),
            stage: format!("Verifying signature & SHA-256 for CloudRig {new_version}..."),
        });

        let valid_pe = File::open(&new_path)
            .and_then(|mut f| {
                let len = f.metadata()?.len();
                let mut magic = [0u8; 2];
                f.read_exact(&mut magic)?;
                Ok(len > 100_000 && &magic == b"MZ")
            })
            .unwrap_or(false);
        if !valid_pe {
            send_error(
                "Downloaded file was not a valid Windows executable (check token/network)."
                    .to_string(),
            );
            return;
        }

        if let Err(e) = verify_signed_file(
            &manifest_bytes,
            &sig_bytes,
            &pubkey_bytes,
            &asset_name,
            &new_path,
        ) {
            send_error(format!("Update verification failed: {e}"));
            return;
        }

        let _ = fs::remove_file(&old_path);
        if let Err(e) = fs::rename(&exe_path, &old_path) {
            send_error(format!("Could not stage current exe for replacement: {e}"));
            return;
        }

        if let Err(e) = fs::rename(&new_path, &exe_path) {
            let _ = fs::rename(&old_path, &exe_path);
            send_error(format!("Could not activate new exe (rolled back): {e}"));
            return;
        }
        temp_guard.keep(&new_path);

        let _ = tx.send(BackendEvent::UpdateApplied {
            ok: true,
            message: format!("Updated to CloudRig {new_version} — restarting..."),
            restart_exe: Some(exe_path.display().to_string()),
        });
    });
}

#[cfg(test)]
mod tests {
    use super::*;
    use ed25519_dalek::{Signer, SigningKey};
    use std::time::{SystemTime, UNIX_EPOCH};

    fn unique_temp_file(prefix: &str) -> PathBuf {
        let nanos = SystemTime::now()
            .duration_since(UNIX_EPOCH)
            .unwrap()
            .as_nanos();
        std::env::temp_dir().join(format!("{prefix}_{}_{nanos}.bin", std::process::id()))
    }

    #[test]
    fn valid_asset_api_urls_are_accepted() {
        assert!(validate_asset_api_url(
            "https://api.github.com/repos/skyzea1/cloudrig-slint/releases/assets/123456789"
        )
        .is_ok());
        assert!(validate_asset_api_url(
            "https://api.github.com/repos/skyzea1/cloudrig-slint/releases/assets/1"
        )
        .is_ok());
    }

    #[test]
    fn invalid_asset_api_urls_are_rejected() {
        let invalid = [
            "",
            "http://api.github.com/repos/skyzea1/cloudrig-slint/releases/assets/12345",
            "https://evil.example.com/repos/skyzea1/cloudrig-slint/releases/assets/12345",
            "https://api.github.com/repos/other/repo/releases/assets/12345",
            "https://api.github.com/repos/skyzea1/cloudrig-slint/releases/assets/",
            "https://api.github.com/repos/skyzea1/cloudrig-slint/releases/assets/12345?foo=bar",
            "https://api.github.com/repos/skyzea1/cloudrig-slint/releases/assets/12345#frag",
            "https://api.github.com/repos/skyzea1/cloudrig-slint/releases/assets/../12345",
            "https://api.github.com/repos/skyzea1/cloudrig-slint/releases/assets/12345/extra",
            "https://api.github.com/repos/skyzea1/cloudrig-slint/releases/assets/abc",
            "https://api.github.com/repos/skyzea1/cloudrig-slint/releases/assets/12345\n",
            " https://api.github.com/repos/skyzea1/cloudrig-slint/releases/assets/12345",
            "file:///etc/passwd",
        ];
        for url in invalid {
            assert!(
                validate_asset_api_url(url).is_err(),
                "expected invalid asset_api_url to be rejected: {url:?}"
            );
        }
    }

    #[test]
    fn leading_dash_urls_are_rejected() {
        let dash_inputs = [
            "-o /tmp/pwned",
            "--config=/tmp/curlrc",
            "-K",
            "-https://api.github.com/repos/skyzea1/cloudrig-slint/releases/assets/123",
            "-https://github.com/skyzea1/cloudrig-slint/releases/tag/v1.0.0",
        ];
        for input in dash_inputs {
            assert!(validate_asset_api_url(input).is_err());
            assert!(validate_release_url(input).is_err());
            assert!(validate_download_redirect_url(input).is_err());
        }
    }

    #[test]
    fn release_url_validation_works() {
        assert!(validate_release_url("https://github.com/skyzea1/cloudrig-slint/releases").is_ok());
        assert!(validate_release_url(
            "https://github.com/skyzea1/cloudrig-slint/releases/tag/v0.5.1"
        )
        .is_ok());

        let invalid = [
            "",
            "http://github.com/skyzea1/cloudrig-slint/releases/tag/v0.5.1",
            "https://evil.com/skyzea1/cloudrig-slint/releases/tag/v0.5.1",
            "https://github.com/other/repo/releases/tag/v0.5.1",
            "https://github.com/skyzea1/cloudrig-slint/releases/",
            "https://github.com/skyzea1/cloudrig-slint/releases/tag/../evil",
            "https://github.com/skyzea1/cloudrig-slint/releases/tag/v0.5.1?x=1",
            "https://github.com/skyzea1/cloudrig-slint/releases/tag/v0.5.1@evil.com",
        ];
        for url in invalid {
            assert!(
                validate_release_url(url).is_err(),
                "expected invalid release_url to be rejected: {url:?}"
            );
        }
    }

    #[test]
    fn download_redirect_url_validation_works() {
        assert!(validate_download_redirect_url(
            "https://objects.githubusercontent.com/github-production-release-asset-123/456?sig=abc"
        )
        .is_ok());
        assert!(validate_download_redirect_url(
            "https://release-assets.githubusercontent.com/some/path?token=xyz"
        )
        .is_ok());

        let invalid = [
            "",
            "http://objects.githubusercontent.com/asset",
            "https://evil.example.com/asset",
            "https://objects.githubusercontent.com@evil.example.com/asset",
            "https://objects.githubusercontent.com:8443/asset",
            "https://objects.githubusercontent.com/asset with spaces",
            "-o /tmp/x",
        ];
        for url in invalid {
            assert!(
                validate_download_redirect_url(url).is_err(),
                "expected invalid redirect URL to be rejected: {url:?}"
            );
        }
    }

    #[test]
    fn valid_signed_manifest_and_matching_binary_passes() {
        let signing_key = SigningKey::from_bytes(&[7u8; 32]);
        let pubkey_bytes = signing_key.verifying_key().to_bytes();

        let bin_path = unique_temp_file("cloudrig_valid");
        let payload = b"MZ\x90\x00test-cloudrig-binary-payload";
        fs::write(&bin_path, payload).unwrap();

        let digest = compute_file_sha256(&bin_path).unwrap();
        let asset_name = "cloudrig-slint-gui-v0.5.1.exe";
        let manifest = format!("{digest}  {asset_name}\n");
        let sig = signing_key.sign(manifest.as_bytes());
        let sig_hex = format!("{}\n", encode_hex_lower(&sig.to_bytes()));

        // Hex-encoded signature passes
        assert!(verify_signed_file(
            manifest.as_bytes(),
            sig_hex.as_bytes(),
            &pubkey_bytes,
            asset_name,
            &bin_path,
        )
        .is_ok());

        // Raw 64-byte signature also passes
        assert!(verify_signed_file(
            manifest.as_bytes(),
            &sig.to_bytes(),
            &pubkey_bytes,
            asset_name,
            &bin_path,
        )
        .is_ok());

        let _ = fs::remove_file(&bin_path);
    }

    #[test]
    fn tampered_binary_sha256_mismatch_is_rejected() {
        let signing_key = SigningKey::from_bytes(&[11u8; 32]);
        let pubkey_bytes = signing_key.verifying_key().to_bytes();

        let bin_path = unique_temp_file("cloudrig_tampered");
        fs::write(&bin_path, b"MZ\x90\x00original-payload").unwrap();

        let original_digest = compute_file_sha256(&bin_path).unwrap();
        let asset_name = "cloudrig-slint-gui-v0.5.1.exe";
        let manifest = format!("{original_digest}  {asset_name}\n");
        let sig = signing_key.sign(manifest.as_bytes());

        // Tamper with the binary after signing
        fs::write(&bin_path, b"MZ\x90\x00tampered-payload").unwrap();

        let err = verify_signed_file(
            manifest.as_bytes(),
            &sig.to_bytes(),
            &pubkey_bytes,
            asset_name,
            &bin_path,
        )
        .unwrap_err();
        assert!(
            err.contains("SHA-256 checksum mismatch"),
            "unexpected error message: {err}"
        );

        let _ = fs::remove_file(&bin_path);
    }

    #[test]
    fn invalid_manifest_signatures_are_rejected() {
        let signing_key = SigningKey::from_bytes(&[23u8; 32]);
        let pubkey_bytes = signing_key.verifying_key().to_bytes();
        let wrong_pubkey = SigningKey::from_bytes(&[99u8; 32])
            .verifying_key()
            .to_bytes();

        let bin_path = unique_temp_file("cloudrig_badsig");
        fs::write(&bin_path, b"MZ\x90\x00payload").unwrap();
        let digest = compute_file_sha256(&bin_path).unwrap();
        let asset_name = "cloudrig-slint-gui-v0.5.1.exe";
        let manifest = format!("{digest}  {asset_name}\n");
        let sig = signing_key.sign(manifest.as_bytes());

        // 1. Corrupted signature bytes
        let mut bad_sig = sig.to_bytes();
        bad_sig[0] ^= 0xff;
        assert!(verify_signed_file(
            manifest.as_bytes(),
            &bad_sig,
            &pubkey_bytes,
            asset_name,
            &bin_path,
        )
        .is_err());

        // 2. Wrong public key
        assert!(verify_signed_file(
            manifest.as_bytes(),
            &sig.to_bytes(),
            &wrong_pubkey,
            asset_name,
            &bin_path,
        )
        .is_err());

        // 3. Tampered manifest after signing
        let tampered_manifest = format!("{digest}  cloudrig-slint-gui-v9.9.9.exe\n");
        assert!(verify_signed_file(
            tampered_manifest.as_bytes(),
            &sig.to_bytes(),
            &pubkey_bytes,
            "cloudrig-slint-gui-v9.9.9.exe",
            &bin_path,
        )
        .is_err());

        // 4. Malformed / truncated signature
        assert!(verify_signed_file(
            manifest.as_bytes(),
            b"not-a-valid-signature",
            &pubkey_bytes,
            asset_name,
            &bin_path,
        )
        .is_err());

        let _ = fs::remove_file(&bin_path);
    }

    #[test]
    fn missing_asset_in_manifest_is_rejected() {
        let signing_key = SigningKey::from_bytes(&[31u8; 32]);
        let pubkey_bytes = signing_key.verifying_key().to_bytes();
        let bin_path = unique_temp_file("cloudrig_missing_entry");
        fs::write(&bin_path, b"MZ\x90\x00payload").unwrap();
        let digest = compute_file_sha256(&bin_path).unwrap();
        let manifest = format!("{digest}  some-other-file.exe\n");
        let sig = signing_key.sign(manifest.as_bytes());

        let err = verify_signed_file(
            manifest.as_bytes(),
            &sig.to_bytes(),
            &pubkey_bytes,
            "cloudrig-slint-gui-v0.5.1.exe",
            &bin_path,
        )
        .unwrap_err();
        assert!(
            err.contains("not found in SHA256SUMS.txt"),
            "unexpected error message: {err}"
        );

        let _ = fs::remove_file(&bin_path);
    }
}
