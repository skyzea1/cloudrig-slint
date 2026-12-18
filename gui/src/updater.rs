use crate::state::{BackendEvent, UpdateCapability, UpdateError, UpdateErrorKind, UpdateInfo};
use ed25519_dalek::{Signature, VerifyingKey};
use serde::Deserialize;
use sha2::{Digest, Sha256};
use std::ffi::{OsStr, OsString};
use std::fs::{self, File, OpenOptions};
use std::io::{BufReader, ErrorKind, Read, Write};
use std::path::{Path, PathBuf};
use std::process::{Command, Stdio};
use std::sync::atomic::{AtomicU64, Ordering};
use std::sync::mpsc::Sender;
use std::thread;
use std::time::{Duration, SystemTime, UNIX_EPOCH};

pub const GITHUB_REPO: &str = "skyzea1/cloudrig-slint";
pub const RELEASES_PAGE_URL: &str = "https://github.com/skyzea1/cloudrig-slint/releases";
pub const CHECKSUMS_ASSET_NAME: &str = "SHA256SUMS.txt";
pub const CHECKSUMS_SIG_ASSET_NAME: &str = "SHA256SUMS.txt.sig";
#[cfg(any(windows, test))]
pub const APP_MUTEX_NAME: &str = "CloudRigAppMutex";
#[cfg(any(windows, test))]
pub const INNO_UNINSTALL_SUBKEY: &str = r"Software\Microsoft\Windows\CurrentVersion\Uninstall\{7B6F5C4A-8D2E-4C1B-9F3A-2E7D6C8B1A90}_is1";

/// Fallback hex-encoded 32-byte Ed25519 public key used when `CLOUDRIG_RELEASE_PUBKEY`
/// is not injected at compile time by the release workflow.
/// Leave empty to fail closed until configured with the repository's release public key.
const DEFAULT_RELEASE_PUBLIC_KEY_HEX: &str = "";

const MAX_MANIFEST_BYTES: usize = 1024 * 1024;
const MAX_SIGNATURE_BYTES: usize = 4096;
const MIN_PE_FILE_BYTES: u64 = 100_000;

const GUI_ASSET_PREFIX: &str = "cloudrig-slint-gui-";
const GUI_ASSET_SUFFIX: &str = ".exe";

/// Parses a strict semantic version tag matching `v<MAJOR>.<MINOR>.<PATCH>` (case-insensitive `v`/`V`).
/// Rejects pre-release suffixes, build metadata, whitespace, and malformed components.
fn parse_strict_semver(tag: &str) -> Option<(u64, u64, u64)> {
    let rest = tag.strip_prefix('v').or_else(|| tag.strip_prefix('V'))?;
    let mut parts = rest.split('.');
    let major_str = parts.next()?;
    let minor_str = parts.next()?;
    let patch_str = parts.next()?;
    if parts.next().is_some() {
        return None;
    }
    let parse_part = |s: &str| -> Option<u64> {
        if s.is_empty() || !s.bytes().all(|b| b.is_ascii_digit()) {
            return None;
        }
        s.parse::<u64>().ok()
    };
    Some((
        parse_part(major_str)?,
        parse_part(minor_str)?,
        parse_part(patch_str)?,
    ))
}

/// Extracts the strict semantic version (e.g. `v0.7.0`) from a versioned GUI release asset filename
/// matching `cloudrig-slint-gui-v<MAJOR>.<MINOR>.<PATCH>.exe`.
/// Rejects unversioned filenames (such as `cloudrig-slint-gui.exe` or `cloudrig-gui.exe`) and
/// pre-release or malformed version strings.
pub fn extract_gui_asset_version(name: &str) -> Option<&str> {
    if name.len() <= GUI_ASSET_PREFIX.len() + GUI_ASSET_SUFFIX.len() {
        return None;
    }
    let prefix_end = GUI_ASSET_PREFIX.len();
    let suffix_start = name.len() - GUI_ASSET_SUFFIX.len();
    if !name.is_char_boundary(prefix_end) || !name.is_char_boundary(suffix_start) {
        return None;
    }
    if !name[..prefix_end].eq_ignore_ascii_case(GUI_ASSET_PREFIX)
        || !name[suffix_start..].eq_ignore_ascii_case(GUI_ASSET_SUFFIX)
    {
        return None;
    }
    let ver = &name[prefix_end..suffix_start];
    parse_strict_semver(ver)?;
    Some(ver)
}

/// Validates that `asset_name` encodes a strict semantic version matching `expected_version`
/// (case-insensitive `v`/`V`) and strictly greater than `current_version`.
pub fn validate_signed_update_version(
    current_version: &str,
    expected_version: &str,
    asset_name: &str,
) -> Result<String, String> {
    let Some(signed_ver) = extract_gui_asset_version(asset_name) else {
        return Err(format!(
            "release asset '{asset_name}' is not a valid versioned GUI executable (expected cloudrig-slint-gui-vMAJOR.MINOR.PATCH.exe)."
        ));
    };
    let Some(expected_semver) = parse_strict_semver(expected_version) else {
        return Err(format!(
            "release version '{expected_version}' is not a valid strict semantic version (expected vMAJOR.MINOR.PATCH)."
        ));
    };
    let Some(signed_semver) = parse_strict_semver(signed_ver) else {
        return Err(format!(
            "signed asset version '{signed_ver}' is not a valid strict semantic version."
        ));
    };
    if signed_semver != expected_semver || !signed_ver.eq_ignore_ascii_case(expected_version) {
        return Err(format!(
            "signed asset '{asset_name}' version ({signed_ver}) does not match release version ({expected_version})."
        ));
    }
    if !is_newer(current_version, signed_ver) {
        return Err(format!(
            "signed asset '{asset_name}' version ({signed_ver}) is not newer than current version ({current_version})."
        ));
    }
    Ok(signed_ver.to_string())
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
        return Err(format!("Asset URL must start with {expected_prefix}."));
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
    if url.contains("..")
        || url.contains('\\')
        || url.contains('@')
        || url.contains('?')
        || url.contains('#')
    {
        return Err("Release URL contains disallowed characters.".to_string());
    }

    if url == RELEASES_PAGE_URL {
        return Ok(());
    }

    let expected_prefix = format!("{RELEASES_PAGE_URL}/");
    let Some(rest) = url.strip_prefix(&expected_prefix) else {
        return Err(format!("Release URL must start with {expected_prefix}."));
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
    let (pairs, remainder) = hex.as_bytes().as_chunks::<2>();
    if !remainder.is_empty() {
        return Err("Hex string must have an even number of characters.".to_string());
    }
    let mut out = Vec::with_capacity(pairs.len());
    for pair in pairs {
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
        let decoded = decode_hex(text).map_err(|e| format!("Malformed hex signature: {e}"))?;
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
    let cleaned = raw.replace(['\r', '\n'], "");
    let mut s = cleaned.trim_matches(|c: char| c.is_whitespace() || c == '"' || c == '\'');
    loop {
        let mut stripped = false;
        for prefix in ["bearer ", "token "] {
            if s.len() >= prefix.len()
                && s.is_char_boundary(prefix.len())
                && s[..prefix.len()].eq_ignore_ascii_case(prefix)
            {
                s = s[prefix.len()..]
                    .trim_matches(|c: char| c.is_whitespace() || c == '"' || c == '\'');
                stripped = true;
                break;
            }
        }
        if !stripped {
            break;
        }
    }
    if s.eq_ignore_ascii_case("bearer") || s.eq_ignore_ascii_case("token") {
        return String::new();
    }
    s.to_string()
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

fn hidden_cmd(program: &Path) -> Command {
    #[cfg_attr(not(windows), allow(unused_mut))]
    let mut cmd = Command::new(program);
    #[cfg(windows)]
    {
        use std::os::windows::process::CommandExt;
        cmd.creation_flags(0x0800_0000);
    }
    cmd
}

/// Formats a `curl --config -` stdin payload so the Authorization header is never exposed in argv.
pub(crate) fn format_curl_auth_config(raw_token: &str) -> Option<String> {
    let clean = sanitize_token(raw_token).replace(['\r', '\n', '\0'], "");
    if clean.is_empty() {
        return None;
    }
    let escaped = clean.replace('\\', "\\\\").replace('"', "\\\"");
    Some(format!("header = \"Authorization: Bearer {escaped}\"\n"))
}

fn build_check_release_args(url: &str, has_auth: bool) -> Vec<String> {
    let mut args: Vec<String> = [
        "-sS",
        "-i",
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
    ]
    .into_iter()
    .map(String::from)
    .collect();
    if has_auth {
        args.push("--config".to_string());
        args.push("-".to_string());
    }
    args.push("--".to_string());
    args.push(url.to_string());
    args
}

fn build_resolve_asset_args(
    asset_api_url: &str,
    dest_path: &Path,
    has_auth: bool,
) -> Vec<OsString> {
    let mut args: Vec<OsString> = [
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
    ]
    .into_iter()
    .map(OsString::from)
    .collect();
    if has_auth {
        args.push(OsString::from("--config"));
        args.push(OsString::from("-"));
    }
    args.push(OsString::from("-o"));
    args.push(dest_path.as_os_str().to_os_string());
    args.push(OsString::from("-w"));
    args.push(OsString::from("\n%{http_code}\n%{redirect_url}"));
    args.push(OsString::from("--"));
    args.push(OsString::from(asset_api_url));
    args
}

fn run_curl_output(
    args: &[impl AsRef<OsStr>],
    auth_config: Option<&str>,
) -> std::io::Result<std::process::Output> {
    let curl_path = curl_bin().map_err(|e| std::io::Error::new(std::io::ErrorKind::NotFound, e))?;
    let mut cmd = hidden_cmd(&curl_path);
    cmd.args(args);
    cmd.stdout(Stdio::piped());
    cmd.stderr(Stdio::piped());
    if auth_config.is_some() {
        cmd.stdin(Stdio::piped());
    } else {
        cmd.stdin(Stdio::null());
    }

    let mut child = cmd.spawn()?;
    if let Some(cfg) = auth_config {
        if let Some(mut stdin) = child.stdin.take() {
            stdin.write_all(cfg.as_bytes())?;
        }
    }
    child.wait_with_output()
}

/// Atomically replaces `dst` with `src`.
/// On Windows, uses `MoveFileExW(MOVEFILE_REPLACE_EXISTING | MOVEFILE_WRITE_THROUGH)`
/// so replacement succeeds atomically even when `dst` already exists.
pub fn replace_file_atomic(src: &Path, dst: &Path) -> Result<(), String> {
    #[cfg(windows)]
    {
        use std::ffi::OsStr;
        use std::os::windows::ffi::OsStrExt;

        const MOVEFILE_REPLACE_EXISTING: u32 = 0x0000_0001;
        const MOVEFILE_WRITE_THROUGH: u32 = 0x0000_0008;

        #[link(name = "kernel32")]
        extern "system" {
            fn MoveFileExW(
                lpExistingFileName: *const u16,
                lpNewFileName: *const u16,
                dwFlags: u32,
            ) -> i32;
        }

        let src_wide: Vec<u16> = OsStr::new(src).encode_wide().chain(Some(0)).collect();
        let dst_wide: Vec<u16> = OsStr::new(dst).encode_wide().chain(Some(0)).collect();

        let ok = unsafe {
            MoveFileExW(
                src_wide.as_ptr(),
                dst_wide.as_ptr(),
                MOVEFILE_REPLACE_EXISTING | MOVEFILE_WRITE_THROUGH,
            )
        };
        if ok != 0 {
            Ok(())
        } else {
            Err(format!(
                "MoveFileExW replace {} -> {} failed: {}",
                src.display(),
                dst.display(),
                std::io::Error::last_os_error()
            ))
        }
    }

    #[cfg(not(windows))]
    {
        fs::rename(src, dst)
            .map_err(|e| format!("rename {} -> {} failed: {e}", src.display(), dst.display()))
    }
}

fn curl_bin() -> Result<PathBuf, String> {
    let name = if cfg!(windows) { "curl.exe" } else { "curl" };
    crate::sysbin::resolve_system_binary(name)
}

pub(crate) fn append_path_suffix(path: &Path, suffix: &str) -> PathBuf {
    let mut out = OsString::from(path.as_os_str());
    out.push(suffix);
    PathBuf::from(out)
}

fn remove_file_with_retries(
    path: &Path,
    attempts: usize,
    delay: Duration,
    mut remove_fn: impl FnMut(&Path) -> std::io::Result<()>,
) -> bool {
    for _ in 0..attempts {
        if !path.exists() {
            return true;
        }
        if remove_fn(path).is_ok() {
            return true;
        }
        if !delay.is_zero() {
            thread::sleep(delay);
        }
    }
    !path.exists()
}

fn cleanup_update_artifacts_for_exe(exe: &Path) {
    for suffix in [
        ".new",
        &format!(".{CHECKSUMS_ASSET_NAME}"),
        &format!(".{CHECKSUMS_SIG_ASSET_NAME}"),
    ] {
        let artifact = append_path_suffix(exe, suffix);
        if artifact.exists() {
            let _ = fs::remove_file(&artifact);
        }
    }

    let old = append_path_suffix(exe, ".old");
    if old.exists() && fs::remove_file(&old).is_err() {
        thread::spawn(move || {
            let _ = remove_file_with_retries(&old, 10, Duration::from_millis(250), |p| {
                fs::remove_file(p)
            });
        });
    }
}

/// Removes any leftover `*.exe.old`, `*.exe.new`, and updater manifest files left behind after
/// an in-app self-update or interrupted download.
/// Retries briefly in the background if the previous process is still releasing `.old`.
pub fn cleanup_old_binary() {
    if let Ok(exe) = std::env::current_exe() {
        cleanup_update_artifacts_for_exe(&exe);
    }
}

#[cfg(windows)]
mod win_mutex {
    use super::APP_MUTEX_NAME;
    use std::ffi::c_void;
    use std::ptr;
    use std::sync::Mutex;

    static APP_MUTEX_HANDLE: Mutex<Option<usize>> = Mutex::new(None);

    #[link(name = "kernel32")]
    extern "system" {
        fn CreateMutexW(
            lp_mutex_attributes: *mut c_void,
            b_initial_owner: i32,
            lp_name: *const u16,
        ) -> *mut c_void;
        fn CloseHandle(h_object: *mut c_void) -> i32;
    }

    pub fn acquire() {
        let Ok(mut slot) = APP_MUTEX_HANDLE.lock() else {
            return;
        };
        if slot.is_some() {
            return;
        }
        let name: Vec<u16> = APP_MUTEX_NAME.encode_utf16().chain(Some(0)).collect();
        // SAFETY: `name` is a valid NUL-terminated UTF-16 string that outlives `CreateMutexW`.
        let handle = unsafe { CreateMutexW(ptr::null_mut(), 0, name.as_ptr()) };
        if !handle.is_null() {
            *slot = Some(handle as usize);
        }
    }

    pub fn release() {
        let Ok(mut slot) = APP_MUTEX_HANDLE.lock() else {
            return;
        };
        if let Some(raw) = slot.take() {
            // SAFETY: `raw` is a valid Win32 handle returned by `CreateMutexW` and owned exclusively by `slot`.
            unsafe {
                let _ = CloseHandle(raw as *mut c_void);
            }
        }
    }
}

#[cfg(not(windows))]
mod win_mutex {
    use std::sync::Mutex;

    static APP_MUTEX_HELD: Mutex<bool> = Mutex::new(false);

    pub fn acquire() {
        if let Ok(mut held) = APP_MUTEX_HELD.lock() {
            *held = true;
        }
    }

    pub fn release() {
        if let Ok(mut held) = APP_MUTEX_HELD.lock() {
            *held = false;
        }
    }

    #[cfg(test)]
    pub fn is_held() -> bool {
        APP_MUTEX_HELD.lock().map(|g| *g).unwrap_or(false)
    }
}

/// RAII guard holding the per-user named Windows mutex (`CloudRigAppMutex`) so Inno Setup
/// detects running GUI instances during upgrades and uninstalls.
pub struct AppMutexGuard;

impl Drop for AppMutexGuard {
    fn drop(&mut self) {
        release_app_mutex();
    }
}

/// Creates and holds the per-user session-local `CloudRigAppMutex` until the returned guard
/// drops or [`release_app_mutex`] is called.
pub fn acquire_app_mutex() -> AppMutexGuard {
    win_mutex::acquire();
    AppMutexGuard
}

/// Re-acquires `CloudRigAppMutex` without creating a new guard (used if an update restart fails
/// and the current process remains open).
pub fn reacquire_app_mutex() {
    win_mutex::acquire();
}

/// Releases `CloudRigAppMutex` immediately (called right before spawning the updated binary).
pub fn release_app_mutex() {
    win_mutex::release();
}

/// Normalizes a release tag or semantic version string into the `DisplayVersion` format
/// written by Inno Setup (without a leading `v`).
#[cfg(any(windows, test))]
pub(crate) fn normalize_display_version(version: &str) -> Option<String> {
    let trimmed = version.trim();
    let stripped = trimmed
        .strip_prefix('v')
        .or_else(|| trimmed.strip_prefix('V'))
        .unwrap_or(trimmed)
        .trim();
    if stripped.is_empty() || stripped.contains('\0') {
        return None;
    }
    Some(stripped.to_string())
}

#[cfg(any(windows, test))]
fn normalize_windows_dir_for_compare(raw: &str) -> String {
    let normalized = raw.trim().replace('/', "\\");
    let without_extended = normalized.strip_prefix(r"\\?\").unwrap_or(&normalized);
    let trimmed = without_extended.trim_end_matches('\\');
    trimmed.to_lowercase()
}

/// Returns `true` only when `exe_path` resides directly inside the Inno Setup `InstallLocation`.
/// Ensures portable executions never mutate Windows Uninstall registry metadata.
#[cfg(any(windows, test))]
pub(crate) fn install_location_matches_exe(install_location: &str, exe_path: &Path) -> bool {
    let exe_raw = exe_path.to_string_lossy().replace('/', "\\");
    let Some((exe_dir, _)) = exe_raw.rsplit_once('\\') else {
        return false;
    };
    let norm_install = normalize_windows_dir_for_compare(install_location);
    let norm_exe_dir = normalize_windows_dir_for_compare(exe_dir);
    !norm_install.is_empty() && norm_install == norm_exe_dir
}

#[cfg(windows)]
mod win_registry {
    use super::{install_location_matches_exe, normalize_display_version, INNO_UNINSTALL_SUBKEY};
    use std::ffi::c_void;
    use std::path::Path;
    use std::ptr;

    type Hkey = *mut c_void;
    // Matches winreg.h: ((HKEY)(ULONG_PTR)((LONG)0x80000001)) with proper sign extension on x64.
    const HKEY_CURRENT_USER: Hkey = (-2_147_483_647i32) as isize as Hkey;
    const KEY_QUERY_VALUE: u32 = 0x0001;
    const KEY_SET_VALUE: u32 = 0x0002;
    const REG_SZ: u32 = 1;
    const ERROR_SUCCESS: i32 = 0;

    #[link(name = "advapi32")]
    extern "system" {
        fn RegOpenKeyExW(
            h_key: Hkey,
            lp_sub_key: *const u16,
            ul_options: u32,
            sam_desired: u32,
            phk_result: *mut Hkey,
        ) -> i32;
        fn RegQueryValueExW(
            h_key: Hkey,
            lp_value_name: *const u16,
            lp_reserved: *mut u32,
            lp_type: *mut u32,
            lp_data: *mut u8,
            lpcb_data: *mut u32,
        ) -> i32;
        fn RegSetValueExW(
            h_key: Hkey,
            lp_value_name: *const u16,
            reserved: u32,
            dw_type: u32,
            lp_data: *const u8,
            cb_data: u32,
        ) -> i32;
        fn RegCloseKey(h_key: Hkey) -> i32;
    }

    struct RegKeyGuard(Hkey);

    impl Drop for RegKeyGuard {
        fn drop(&mut self) {
            if !self.0.is_null() {
                // SAFETY: `self.0` was opened by `RegOpenKeyExW` and is closed once on drop.
                unsafe {
                    let _ = RegCloseKey(self.0);
                }
            }
        }
    }

    fn to_wide_null(s: &str) -> Vec<u16> {
        s.encode_utf16().chain(Some(0)).collect()
    }

    fn open_hkcu_subkey(subkey: &str, access: u32) -> Option<RegKeyGuard> {
        let subkey_w = to_wide_null(subkey);
        let mut handle: Hkey = ptr::null_mut();
        // SAFETY: `subkey_w` is NUL-terminated UTF-16 and `handle` is a valid out-pointer.
        let status =
            unsafe { RegOpenKeyExW(HKEY_CURRENT_USER, subkey_w.as_ptr(), 0, access, &mut handle) };
        if status == ERROR_SUCCESS && !handle.is_null() {
            Some(RegKeyGuard(handle))
        } else {
            None
        }
    }

    fn read_reg_sz(key: &RegKeyGuard, value_name: &str) -> Option<String> {
        let name_w = to_wide_null(value_name);
        let mut reg_type: u32 = 0;
        let mut byte_len: u32 = 0;
        // SAFETY: Querying required buffer size with null data pointer.
        let status = unsafe {
            RegQueryValueExW(
                key.0,
                name_w.as_ptr(),
                ptr::null_mut(),
                &mut reg_type,
                ptr::null_mut(),
                &mut byte_len,
            )
        };
        if status != ERROR_SUCCESS || reg_type != REG_SZ || byte_len == 0 || byte_len > 65_536 {
            return None;
        }
        let mut buf = vec![0u16; (byte_len as usize).div_ceil(2)];
        // SAFETY: `buf` has capacity for at least `byte_len` bytes.
        let status = unsafe {
            RegQueryValueExW(
                key.0,
                name_w.as_ptr(),
                ptr::null_mut(),
                &mut reg_type,
                buf.as_mut_ptr().cast::<u8>(),
                &mut byte_len,
            )
        };
        if status != ERROR_SUCCESS || reg_type != REG_SZ {
            return None;
        }
        let u16_len = ((byte_len as usize) / 2).min(buf.len());
        buf.truncate(u16_len);
        while buf.last() == Some(&0) {
            buf.pop();
        }
        Some(String::from_utf16_lossy(&buf))
    }

    pub fn sync_uninstall_display_version(exe_path: &Path, version: &str) {
        let Some(target_version) = normalize_display_version(version) else {
            return;
        };
        let Some(read_key) = open_hkcu_subkey(INNO_UNINSTALL_SUBKEY, KEY_QUERY_VALUE) else {
            return;
        };
        let Some(install_location) = read_reg_sz(&read_key, "InstallLocation") else {
            return;
        };
        if !install_location_matches_exe(&install_location, exe_path) {
            return;
        }
        if read_reg_sz(&read_key, "DisplayVersion").as_deref() == Some(target_version.as_str()) {
            return;
        }
        drop(read_key);

        let Some(write_key) = open_hkcu_subkey(INNO_UNINSTALL_SUBKEY, KEY_SET_VALUE) else {
            return;
        };
        let name_w = to_wide_null("DisplayVersion");
        let val_w = to_wide_null(&target_version);
        let cb_data = (val_w.len() * std::mem::size_of::<u16>()) as u32;
        // SAFETY: `name_w` and `val_w` are NUL-terminated UTF-16 buffers valid for the call.
        unsafe {
            let _ = RegSetValueExW(
                write_key.0,
                name_w.as_ptr(),
                0,
                REG_SZ,
                val_w.as_ptr().cast::<u8>(),
                cb_data,
            );
        }
    }
}

/// Updates `DisplayVersion` in the per-user Inno Setup Uninstall registry key when `exe_path`
/// matches the installed `{app}` `InstallLocation`. Portable runs are never modified.
pub fn sync_uninstall_registry_version(exe_path: &Path, version: &str) {
    #[cfg(windows)]
    win_registry::sync_uninstall_display_version(exe_path, version);

    #[cfg(not(windows))]
    {
        let _ = (exe_path, version);
    }
}

/// Convenience wrapper for startup synchronization of `DisplayVersion` using `current_exe()`.
pub fn sync_uninstall_registry_version_for_current_exe(version: &str) {
    if let Ok(exe) = std::env::current_exe() {
        sync_uninstall_registry_version(&exe, version);
    }
}

fn user_config_dir() -> Option<PathBuf> {
    #[cfg(windows)]
    {
        if let Some(appdata) = std::env::var_os("APPDATA").filter(|v| !v.is_empty()) {
            return Some(PathBuf::from(appdata));
        }
        std::env::var_os("USERPROFILE")
            .filter(|v| !v.is_empty())
            .map(|p| PathBuf::from(p).join("AppData").join("Roaming"))
    }
    #[cfg(target_os = "macos")]
    {
        std::env::var_os("HOME")
            .filter(|v| !v.is_empty())
            .map(|h| PathBuf::from(h).join("Library").join("Application Support"))
    }
    #[cfg(all(unix, not(target_os = "macos")))]
    {
        if let Some(xdg) = std::env::var_os("XDG_CONFIG_HOME").filter(|v| !v.is_empty()) {
            return Some(PathBuf::from(xdg));
        }
        std::env::var_os("HOME")
            .filter(|v| !v.is_empty())
            .map(|h| PathBuf::from(h).join(".config"))
    }
    #[cfg(not(any(windows, unix)))]
    {
        None
    }
}

fn is_extracted_backend_dir(dir: &Path) -> bool {
    let lower = dir.to_string_lossy().to_ascii_lowercase();
    let normalized = lower.replace('\\', "/");
    let parts: Vec<&str> = normalized.split('/').collect();
    parts
        .windows(2)
        .any(|w| w[0] == "cloudrig" && w[1] == "bin")
}

fn to_absolute_path(path: PathBuf) -> PathBuf {
    if path.is_absolute() {
        return path;
    }
    if let Ok(cwd) = std::env::current_dir() {
        return cwd.join(path);
    }
    path
}

fn parse_env_override(override_env: Option<&std::ffi::OsStr>) -> Option<PathBuf> {
    let raw = override_env?;
    if let Some(s) = raw.to_str() {
        let trimmed = s.trim();
        if trimmed.is_empty() {
            return None;
        }
        return Some(to_absolute_path(PathBuf::from(trimmed)));
    }
    if raw.is_empty() {
        return None;
    }
    Some(to_absolute_path(PathBuf::from(raw)))
}

fn resolve_env_file_path(
    override_env: Option<&std::ffi::OsStr>,
    exe_path: Option<&Path>,
    cfg_dir: Option<&Path>,
) -> PathBuf {
    if let Some(path) = parse_env_override(override_env) {
        return path;
    }
    if let Some(dir) = exe_path.and_then(|p| p.parent()) {
        if !dir.as_os_str().is_empty() && !is_extracted_backend_dir(dir) {
            let candidate = dir.join(".env");
            let portable_marker = dir.join(".portable");
            if candidate.is_file() || portable_marker.is_file() {
                return to_absolute_path(candidate);
            }
        }
    }
    if let Some(dir) = cfg_dir.filter(|d| !d.as_os_str().is_empty()) {
        return to_absolute_path(dir.join("CloudRig").join(".env"));
    }
    to_absolute_path(PathBuf::from("CloudRig").join(".env"))
}

/// Resolves the absolute `.env` path using the shared CloudRig precedence:
/// 1. `CLOUDRIG_ENV` when set and non-empty after trimming whitespace.
/// 2. `<exe_dir>/.env` when `<exe_dir>/.env` or `<exe_dir>/.portable` exists
///    and `<exe_dir>` is not inside `cloudrig/bin`.
/// 3. Per-user OS config path (`%APPDATA%\CloudRig\.env` on Windows).
pub fn env_file_path() -> PathBuf {
    let override_env = std::env::var_os("CLOUDRIG_ENV");
    let exe_path = std::env::current_exe().ok();
    let cfg_dir = user_config_dir();
    resolve_env_file_path(
        override_env.as_deref(),
        exe_path.as_deref(),
        cfg_dir.as_deref(),
    )
}

/// Reads optional `GITHUB_TOKEN` from the process environment or the resolved `.env` file.
pub fn read_github_token() -> String {
    if let Ok(v) = std::env::var("GITHUB_TOKEN") {
        let clean = sanitize_token(&v);
        if !clean.is_empty() {
            return clean;
        }
    }
    let path = env_file_path();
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
    String::new()
}

fn ensure_parent_dir(parent: &Path) -> Result<(), String> {
    if parent.as_os_str().is_empty() || parent == Path::new(".") {
        return Ok(());
    }
    let mut builder = fs::DirBuilder::new();
    builder.recursive(true);
    #[cfg(unix)]
    {
        use std::os::unix::fs::DirBuilderExt;
        builder.mode(0o700);
    }
    builder
        .create(parent)
        .map_err(|e| format!("create config directory {}: {e}", parent.display()))
}

fn migrate_legacy_env(
    override_env: Option<&std::ffi::OsStr>,
    exe_path: Option<&Path>,
    cfg_dir: Option<&Path>,
) -> Result<Option<PathBuf>, String> {
    if parse_env_override(override_env).is_some() {
        return Ok(None);
    }
    let Some(exe_dir) = exe_path
        .and_then(|p| p.parent())
        .filter(|d| !d.as_os_str().is_empty())
    else {
        return Ok(None);
    };
    if is_extracted_backend_dir(exe_dir) {
        return Ok(None);
    }
    if exe_dir.join(".portable").is_file() {
        return Ok(None);
    }
    let legacy_env = exe_dir.join(".env");
    if !legacy_env.is_file() {
        return Ok(None);
    }
    let Some(cfg_root) = cfg_dir.filter(|d| !d.as_os_str().is_empty()) else {
        return Ok(None);
    };
    let target_env = to_absolute_path(cfg_root.join("CloudRig").join(".env"));
    if target_env == to_absolute_path(legacy_env.clone()) || target_env.exists() {
        return Ok(None);
    }

    let bytes = fs::read(&legacy_env)
        .map_err(|e| format!("read legacy .env {}: {e}", legacy_env.display()))?;
    let parent = match target_env.parent() {
        Some(p) if !p.as_os_str().is_empty() => p,
        _ => Path::new("."),
    };
    ensure_parent_dir(parent)?;
    let (tmp, mut file) = create_unique_temp_file(parent)?;
    let write_res = (|| -> Result<(), String> {
        restrict_env_permissions(&tmp, Some(&file))?;
        file.write_all(&bytes)
            .map_err(|e| format!("write migrated .env temp file: {e}"))?;
        file.flush()
            .map_err(|e| format!("flush migrated .env temp file: {e}"))?;
        Ok(())
    })();
    drop(file);
    if let Err(err) = write_res {
        let _ = fs::remove_file(&tmp);
        return Err(err);
    }
    if let Err(err) = replace_file_atomic(&tmp, &target_env) {
        let _ = fs::remove_file(&tmp);
        if target_env.exists() {
            return Ok(None);
        }
        write_direct_restricted_bytes(&target_env, &bytes)
            .map_err(|direct_err| format!("{err}; direct fallback: {direct_err}"))?;
    }
    Ok(Some(target_env))
}

/// Performs one-time legacy `.env` migration on startup when the per-user config
/// `.env` is absent and `<gui_exe_dir>/.env` exists without a `.portable` marker.
pub fn migrate_legacy_env_if_needed() -> Result<Option<PathBuf>, String> {
    let override_env = std::env::var_os("CLOUDRIG_ENV");
    let exe_path = std::env::current_exe().ok();
    let cfg_dir = user_config_dir();
    migrate_legacy_env(
        override_env.as_deref(),
        exe_path.as_deref(),
        cfg_dir.as_deref(),
    )
}

static ENV_TMP_COUNTER: AtomicU64 = AtomicU64::new(0);

fn create_unique_temp_file(parent: &Path) -> Result<(PathBuf, fs::File), String> {
    let pid = std::process::id();
    for _ in 0..32 {
        let nanos = SystemTime::now()
            .duration_since(UNIX_EPOCH)
            .unwrap_or_default()
            .as_nanos();
        let seq = ENV_TMP_COUNTER.fetch_add(1, Ordering::Relaxed);
        let candidate = parent.join(format!(".env.{pid}.{nanos}.{seq}.tmp"));
        let mut opts = OpenOptions::new();
        opts.write(true).create_new(true);
        #[cfg(unix)]
        {
            use std::os::unix::fs::OpenOptionsExt;
            opts.mode(0o600);
        }
        match opts.open(&candidate) {
            Ok(file) => return Ok((candidate, file)),
            Err(e) if e.kind() == ErrorKind::AlreadyExists => continue,
            Err(e) => return Err(format!("create temp .env: {e}")),
        }
    }
    Err("create temp .env: could not allocate unique temp file".to_string())
}

#[cfg(unix)]
fn restrict_env_permissions(path: &Path, file: Option<&fs::File>) -> Result<(), String> {
    use std::os::unix::fs::PermissionsExt;
    let perms = fs::Permissions::from_mode(0o600);
    if let Some(f) = file {
        f.set_permissions(perms)
            .map_err(|e| format!("set .env permissions: {e}"))
    } else {
        fs::set_permissions(path, perms).map_err(|e| format!("set .env permissions: {e}"))
    }
}

#[cfg(windows)]
fn restrict_env_permissions(path: &Path, _file: Option<&fs::File>) -> Result<(), String> {
    apply_owner_only_dacl(path)
}

#[cfg(not(any(unix, windows)))]
fn restrict_env_permissions(_path: &Path, _file: Option<&fs::File>) -> Result<(), String> {
    Ok(())
}

#[cfg(windows)]
fn apply_owner_only_dacl(path: &Path) -> Result<(), String> {
    use std::ffi::c_void;
    use std::os::windows::ffi::OsStrExt;
    use std::ptr::null_mut;

    const TOKEN_QUERY: u32 = 0x0008;
    const TOKEN_USER_CLASS: u32 = 1;
    const SDDL_REVISION_1: u32 = 1;
    const SE_FILE_OBJECT: u32 = 1;
    const DACL_SECURITY_INFORMATION: u32 = 0x0000_0004;
    const PROTECTED_DACL_SECURITY_INFORMATION: u32 = 0x8000_0000;

    #[repr(C)]
    struct SidAndAttributes {
        sid: *mut c_void,
        attributes: u32,
    }

    #[repr(C)]
    struct TokenUser {
        user: SidAndAttributes,
    }

    #[link(name = "kernel32")]
    extern "system" {
        fn GetCurrentProcess() -> *mut c_void;
        fn CloseHandle(h_object: *mut c_void) -> i32;
        fn LocalFree(h_mem: *mut c_void) -> *mut c_void;
    }

    #[link(name = "advapi32")]
    extern "system" {
        fn OpenProcessToken(
            process_handle: *mut c_void,
            desired_access: u32,
            token_handle: *mut *mut c_void,
        ) -> i32;
        fn GetTokenInformation(
            token_handle: *mut c_void,
            token_information_class: u32,
            token_information: *mut c_void,
            token_information_length: u32,
            return_length: *mut u32,
        ) -> i32;
        fn ConvertSidToStringSidW(sid: *mut c_void, string_sid: *mut *mut u16) -> i32;
        fn ConvertStringSecurityDescriptorToSecurityDescriptorW(
            string_security_descriptor: *const u16,
            string_sd_revision: u32,
            security_descriptor: *mut *mut c_void,
            security_descriptor_size: *mut u32,
        ) -> i32;
        fn GetSecurityDescriptorDacl(
            p_security_descriptor: *mut c_void,
            lpb_dacl_present: *mut i32,
            p_dacl: *mut *mut c_void,
            lpb_dacl_defaulted: *mut i32,
        ) -> i32;
        fn SetNamedSecurityInfoW(
            p_object_name: *mut u16,
            object_type: u32,
            security_info: u32,
            psid_owner: *mut c_void,
            psid_group: *mut c_void,
            p_dacl: *mut c_void,
            p_sacl: *mut c_void,
        ) -> u32;
    }

    unsafe {
        let mut token: *mut c_void = null_mut();
        if OpenProcessToken(GetCurrentProcess(), TOKEN_QUERY, &mut token) == 0 {
            return Err(format!(
                "open process token: {}",
                std::io::Error::last_os_error()
            ));
        }

        let res = (|| -> Result<(), String> {
            let mut buf_len: u32 = 0;
            GetTokenInformation(token, TOKEN_USER_CLASS, null_mut(), 0, &mut buf_len);
            if (buf_len as usize) < std::mem::size_of::<TokenUser>() {
                return Err(format!(
                    "query token user size: {}",
                    std::io::Error::last_os_error()
                ));
            }
            let word_len = (buf_len as usize).div_ceil(std::mem::size_of::<usize>());
            let mut buf = vec![0usize; word_len];
            if GetTokenInformation(
                token,
                TOKEN_USER_CLASS,
                buf.as_mut_ptr() as *mut c_void,
                buf_len,
                &mut buf_len,
            ) == 0
            {
                return Err(format!(
                    "get token user: {}",
                    std::io::Error::last_os_error()
                ));
            }
            if (buf_len as usize) < std::mem::size_of::<TokenUser>() {
                return Err(format!("token user buffer too small ({buf_len} bytes)"));
            }
            let token_user = std::ptr::read_unaligned(buf.as_ptr() as *const TokenUser);
            let mut sid_ptr: *mut u16 = null_mut();
            if ConvertSidToStringSidW(token_user.user.sid, &mut sid_ptr) == 0 || sid_ptr.is_null() {
                return Err(format!(
                    "convert SID to string: {}",
                    std::io::Error::last_os_error()
                ));
            }
            let mut len = 0usize;
            while *sid_ptr.add(len) != 0 {
                len += 1;
            }
            let sid_str = String::from_utf16_lossy(std::slice::from_raw_parts(sid_ptr, len));
            LocalFree(sid_ptr as *mut c_void);

            let sddl: Vec<u16> = format!("D:P(A;;FA;;;{sid_str})")
                .encode_utf16()
                .chain(std::iter::once(0))
                .collect();
            let mut sd: *mut c_void = null_mut();
            if ConvertStringSecurityDescriptorToSecurityDescriptorW(
                sddl.as_ptr(),
                SDDL_REVISION_1,
                &mut sd,
                null_mut(),
            ) == 0
                || sd.is_null()
            {
                return Err(format!(
                    "convert SDDL to security descriptor: {}",
                    std::io::Error::last_os_error()
                ));
            }

            let dacl_res = (|| -> Result<(), String> {
                let mut dacl_present: i32 = 0;
                let mut dacl: *mut c_void = null_mut();
                let mut dacl_defaulted: i32 = 0;
                if GetSecurityDescriptorDacl(sd, &mut dacl_present, &mut dacl, &mut dacl_defaulted)
                    == 0
                    || dacl_present == 0
                {
                    return Err(format!("extract DACL: {}", std::io::Error::last_os_error()));
                }

                let mut path_w: Vec<u16> = path
                    .as_os_str()
                    .encode_wide()
                    .chain(std::iter::once(0))
                    .collect();
                let status = SetNamedSecurityInfoW(
                    path_w.as_mut_ptr(),
                    SE_FILE_OBJECT,
                    DACL_SECURITY_INFORMATION | PROTECTED_DACL_SECURITY_INFORMATION,
                    null_mut(),
                    null_mut(),
                    dacl,
                    null_mut(),
                );
                if status != 0 {
                    return Err(format!(
                        "set owner-only DACL on {}: {}",
                        path.display(),
                        std::io::Error::from_raw_os_error(status as i32)
                    ));
                }
                Ok(())
            })();

            LocalFree(sd);
            dacl_res
        })();

        CloseHandle(token);
        res
    }
}

fn write_direct_restricted_bytes(path: &Path, contents: &[u8]) -> Result<(), String> {
    let mut opts = OpenOptions::new();
    opts.write(true).create(true).truncate(true);
    #[cfg(unix)]
    {
        use std::os::unix::fs::OpenOptionsExt;
        opts.mode(0o600);
    }
    let mut file = opts.open(path).map_err(|e| format!("write .env: {e}"))?;
    restrict_env_permissions(path, Some(&file))?;
    file.write_all(contents)
        .map_err(|e| format!("write .env: {e}"))?;
    file.flush().map_err(|e| format!("flush .env: {e}"))?;
    Ok(())
}

fn write_direct_restricted(path: &Path, contents: &str) -> Result<(), String> {
    write_direct_restricted_bytes(path, contents.as_bytes())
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
    let parent = match path.parent() {
        Some(p) if !p.as_os_str().is_empty() => {
            fs::create_dir_all(p)
                .map_err(|e| format!("create config directory {}: {e}", p.display()))?;
            p
        }
        _ => Path::new("."),
    };
    ensure_parent_dir(parent)?;
    let (tmp, mut file) = create_unique_temp_file(parent)?;
    let write_res = (|| -> Result<(), String> {
        restrict_env_permissions(&tmp, Some(&file))?;
        file.write_all(out.as_bytes())
            .map_err(|e| format!("write temp .env: {e}"))?;
        file.flush().map_err(|e| format!("flush temp .env: {e}"))?;
        Ok(())
    })();
    drop(file);
    if let Err(err) = write_res {
        let _ = fs::remove_file(&tmp);
        return Err(err);
    }
    if replace_file_atomic(&tmp, &path).is_err() {
        let _ = fs::remove_file(&tmp);
        write_direct_restricted(&path, &out)?;
    }
    Ok(())
}

#[derive(Debug, Clone, PartialEq, Eq)]
enum PreReleaseIdent {
    Numeric(u64),
    AlphaNumeric(String),
}

impl Ord for PreReleaseIdent {
    fn cmp(&self, other: &Self) -> std::cmp::Ordering {
        match (self, other) {
            (Self::Numeric(a), Self::Numeric(b)) => a.cmp(b),
            (Self::Numeric(_), Self::AlphaNumeric(_)) => std::cmp::Ordering::Less,
            (Self::AlphaNumeric(_), Self::Numeric(_)) => std::cmp::Ordering::Greater,
            (Self::AlphaNumeric(a), Self::AlphaNumeric(b)) => a.cmp(b),
        }
    }
}

impl PartialOrd for PreReleaseIdent {
    fn partial_cmp(&self, other: &Self) -> Option<std::cmp::Ordering> {
        Some(self.cmp(other))
    }
}

#[derive(Debug, Clone, PartialEq, Eq)]
struct SemVer {
    major: u64,
    minor: u64,
    patch: u64,
    pre: Vec<PreReleaseIdent>,
}

impl Ord for SemVer {
    fn cmp(&self, other: &Self) -> std::cmp::Ordering {
        let core_cmp =
            (self.major, self.minor, self.patch).cmp(&(other.major, other.minor, other.patch));
        if core_cmp != std::cmp::Ordering::Equal {
            return core_cmp;
        }
        match (self.pre.is_empty(), other.pre.is_empty()) {
            (true, true) => std::cmp::Ordering::Equal,
            (true, false) => std::cmp::Ordering::Greater,
            (false, true) => std::cmp::Ordering::Less,
            (false, false) => self.pre.cmp(&other.pre),
        }
    }
}

impl PartialOrd for SemVer {
    fn partial_cmp(&self, other: &Self) -> Option<std::cmp::Ordering> {
        Some(self.cmp(other))
    }
}

fn parse_semver(tag: &str) -> SemVer {
    let clean = tag.trim().trim_start_matches(['v', 'V']);
    let without_build = clean.split('+').next().unwrap_or(clean);
    let (core, pre_str) = match without_build.split_once('-') {
        Some((c, p)) if !p.is_empty() => (c, Some(p)),
        Some((c, _)) => (c, None),
        None => (without_build, None),
    };
    let mut parts = core.split('.');
    let major = parts.next().and_then(|s| s.parse().ok()).unwrap_or(0);
    let minor = parts.next().and_then(|s| s.parse().ok()).unwrap_or(0);
    let patch = parts.next().and_then(|s| s.parse().ok()).unwrap_or(0);
    let pre = pre_str
        .map(|p| {
            p.split('.')
                .map(|ident| {
                    if !ident.is_empty() && ident.bytes().all(|b| b.is_ascii_digit()) {
                        if let Ok(n) = ident.parse::<u64>() {
                            return PreReleaseIdent::Numeric(n);
                        }
                    }
                    PreReleaseIdent::AlphaNumeric(ident.to_string())
                })
                .collect()
        })
        .unwrap_or_default();
    SemVer {
        major,
        minor,
        patch,
        pre,
    }
}

fn is_newer(current: &str, latest: &str) -> bool {
    parse_semver(latest) > parse_semver(current)
}

pub(crate) fn classify_curl_error(exit_code: Option<i32>, _stderr: &str, context: &str) -> String {
    match exit_code {
        Some(5) => format!(
            "{context}: Could not resolve proxy host. Check your system proxy settings and try again."
        ),
        Some(6) => format!(
            "{context}: Could not resolve GitHub host (DNS error). Check your internet connection or DNS settings."
        ),
        Some(7) => format!(
            "{context}: Could not connect to GitHub (connection refused). Check your internet connection, firewall, or proxy settings."
        ),
        Some(22) => format!(
            "{context}: GitHub returned an HTTP error. Check your network connection or GitHub token permissions in Config."
        ),
        Some(28) => format!(
            "{context}: Request to GitHub timed out. Check your internet connection or proxy settings and try again."
        ),
        Some(35 | 51 | 58 | 60 | 77) => format!(
            "{context}: TLS/SSL handshake or certificate verification failed. Check your system clock, proxy, or CA certificates."
        ),
        Some(56) => format!(
            "{context}: Network connection was interrupted while contacting GitHub. Try again."
        ),
        Some(code) => format!(
            "{context}: Network request to GitHub failed (curl exit {code}). Check your internet connection, proxy, or GitHub token."
        ),
        None => format!(
            "{context}: Network request to GitHub was terminated unexpectedly. Check your internet connection and try again."
        ),
    }
}

fn is_valid_pe_file(path: &Path) -> bool {
    File::open(path)
        .and_then(|mut f| {
            let len = f.metadata()?.len();
            if len <= MIN_PE_FILE_BYTES {
                return Ok(false);
            }
            let mut magic = [0u8; 2];
            f.read_exact(&mut magic)?;
            Ok(&magic == b"MZ")
        })
        .unwrap_or(false)
}

fn swap_binary_with_rollback(
    exe_path: &Path,
    new_path: &Path,
    old_path: &Path,
) -> Result<(), String> {
    let _ = fs::remove_file(old_path);
    if let Err(e) = replace_file_atomic(exe_path, old_path) {
        return Err(format!("Could not stage current exe for replacement: {e}"));
    }

    if let Err(e) = replace_file_atomic(new_path, exe_path) {
        let _ = replace_file_atomic(old_path, exe_path);
        return Err(format!("Could not activate new exe (rolled back): {e}"));
    }

    Ok(())
}

fn starts_with_ignore_ascii_case(s: &str, prefix: &str) -> bool {
    s.len() >= prefix.len()
        && s.is_char_boundary(prefix.len())
        && s[..prefix.len()].eq_ignore_ascii_case(prefix)
}

fn is_github_token_char(b: u8) -> bool {
    b.is_ascii_alphanumeric() || b == b'_'
}

fn redact_authorization_headers(input: &str) -> String {
    const HEADER: &str = "authorization:";
    const SCHEMES: &[&str] = &["bearer", "basic", "token"];

    let mut out = String::with_capacity(input.len());
    let bytes = input.as_bytes();
    let mut i = 0;
    while i < bytes.len() {
        let at_word_boundary = i == 0 || !is_github_token_char(bytes[i - 1]);
        if at_word_boundary && starts_with_ignore_ascii_case(&input[i..], HEADER) {
            out.push_str(&input[i..i + HEADER.len()]);
            i += HEADER.len();

            while i < bytes.len() && matches!(bytes[i], b' ' | b'\t') {
                out.push(bytes[i] as char);
                i += 1;
            }

            for scheme in SCHEMES {
                if starts_with_ignore_ascii_case(&input[i..], scheme)
                    && i + scheme.len() < bytes.len()
                    && matches!(bytes[i + scheme.len()], b' ' | b'\t')
                {
                    out.push_str(&input[i..i + scheme.len()]);
                    i += scheme.len();
                    while i < bytes.len() && matches!(bytes[i], b' ' | b'\t') {
                        out.push(bytes[i] as char);
                        i += 1;
                    }
                    break;
                }
            }

            let val_start = i;
            while i < bytes.len() {
                let ch = input[i..].chars().next().unwrap();
                if ch.is_whitespace() || ch == '"' || ch == '\'' {
                    break;
                }
                i += ch.len_utf8();
            }
            if i > val_start {
                out.push_str("[REDACTED]");
            }
            continue;
        }

        let ch = input[i..].chars().next().unwrap();
        out.push(ch);
        i += ch.len_utf8();
    }
    out
}

fn redact_github_tokens(input: &str) -> String {
    const PREFIXES: &[&str] = &["github_pat_", "ghp_", "gho_", "ghu_", "ghs_", "ghr_"];

    let mut out = String::with_capacity(input.len());
    let bytes = input.as_bytes();
    let mut i = 0;
    while i < bytes.len() {
        let at_word_boundary = i == 0 || !is_github_token_char(bytes[i - 1]);
        if at_word_boundary {
            let mut matched = false;
            for prefix in PREFIXES {
                if input[i..].starts_with(prefix) {
                    let val_start = i + prefix.len();
                    let mut end = val_start;
                    while end < bytes.len() && is_github_token_char(bytes[end]) {
                        end += 1;
                    }
                    if end > val_start {
                        out.push_str("[REDACTED]");
                        i = end;
                        matched = true;
                        break;
                    }
                }
            }
            if matched {
                continue;
            }
        }

        let ch = input[i..].chars().next().unwrap();
        out.push(ch);
        i += ch.len_utf8();
    }
    out
}

fn redact_presigned_url_query_tokens(input: &str) -> String {
    const PARAMS: &[&str] = &[
        "token",
        "access_token",
        "jwt",
        "sig",
        "signature",
        "x-amz-signature",
        "x-amz-security-token",
        "x-amz-credential",
        "auth",
        "api_key",
        "apikey",
    ];

    let mut out = String::with_capacity(input.len());
    let bytes = input.as_bytes();
    let mut i = 0;
    while i < bytes.len() {
        if matches!(bytes[i], b'?' | b'&') {
            out.push(bytes[i] as char);
            i += 1;
            for param in PARAMS {
                if starts_with_ignore_ascii_case(&input[i..], param)
                    && i + param.len() < bytes.len()
                    && bytes[i + param.len()] == b'='
                {
                    out.push_str(&input[i..i + param.len() + 1]);
                    i += param.len() + 1;
                    let val_start = i;
                    while i < bytes.len() {
                        let ch = input[i..].chars().next().unwrap();
                        if ch.is_whitespace()
                            || matches!(ch, '&' | '#' | '\'' | '"' | '>' | ')' | ']' | ',')
                        {
                            break;
                        }
                        i += ch.len_utf8();
                    }
                    if i > val_start {
                        out.push_str("[REDACTED]");
                    }
                    break;
                }
            }
            continue;
        }

        let ch = input[i..].chars().next().unwrap();
        out.push(ch);
        i += ch.len_utf8();
    }
    out
}

fn redact_curl_stderr(stderr: &str, active_token: &str) -> String {
    let mut s = stderr.trim().to_string();
    if s.is_empty() {
        return s;
    }

    let trimmed_token = active_token.trim();
    if !trimmed_token.is_empty() {
        s = s.replace(trimmed_token, "[REDACTED]");
    }

    s = redact_authorization_headers(&s);
    s = redact_github_tokens(&s);
    s = redact_presigned_url_query_tokens(&s);
    s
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

    let auth_cfg = format_curl_auth_config(token);
    let args = build_resolve_asset_args(asset_api_url, dest_path, auth_cfg.is_some());

    let out = run_curl_output(&args, auth_cfg.as_deref())
        .map_err(|e| format!("Failed to invoke curl: {e}"))?;
    if !out.status.success() {
        let _ = fs::remove_file(dest_path);
        let stderr = String::from_utf8_lossy(&out.stderr);
        let detail = redact_curl_stderr(&stderr, token);
        return Err(classify_curl_error(
            out.status.code(),
            &detail,
            "Asset request failed",
        ));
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
        let curl_path = curl_bin().map_err(|e| format!("Failed to locate curl: {e}"))?;
        let mut cmd = hidden_cmd(&curl_path);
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
        ])
        .arg(dest_path)
        .args(["--", &redirect_url]);
        let out = cmd
            .output()
            .map_err(|e| format!("Failed to invoke curl: {e}"))?;
        if !out.status.success() {
            let _ = fs::remove_file(dest_path);
            let stderr = String::from_utf8_lossy(&out.stderr);
            let detail = redact_curl_stderr(&stderr, token);
            return Err(classify_curl_error(
                out.status.code(),
                &detail,
                "Asset download failed",
            ));
        }
    }

    let meta =
        fs::metadata(dest_path).map_err(|e| format!("Failed to inspect downloaded asset: {e}"))?;
    if meta.len() as usize > max_bytes {
        let _ = fs::remove_file(dest_path);
        return Err(format!(
            "Downloaded verification file exceeds maximum allowed size ({max_bytes} bytes)."
        ));
    }

    fs::read(dest_path).map_err(|e| format!("Failed to read downloaded asset: {e}"))
}

/// Splits `curl -i` output (after removing the trailing `\n%{http_code}` line)
/// into the final HTTP response header block and the response body.
pub(crate) fn split_curl_headers_and_body(raw: &str) -> (&str, &str) {
    let mut rest = raw;
    let mut last_headers = "";
    while rest.starts_with("HTTP/") {
        let sep = rest
            .find("\r\n\r\n")
            .map(|idx| (idx, 4))
            .or_else(|| rest.find("\n\n").map(|idx| (idx, 2)));
        let Some((idx, sep_len)) = sep else {
            return (rest, "");
        };
        last_headers = &rest[..idx];
        rest = &rest[idx + sep_len..];
    }
    (last_headers, rest)
}

/// Returns `true` when an HTTP 403 from the GitHub API is due to rate limiting
/// rather than a token lacking repository permissions.
pub(crate) fn is_rate_limit_403(token_empty: bool, headers: &str, body: &str) -> bool {
    if token_empty {
        return true;
    }
    for line in headers.lines() {
        let trimmed = line.trim();
        if let Some((name, value)) = trimmed.split_once(':') {
            let key = name.trim().to_ascii_lowercase();
            let val = value.trim();
            if key == "x-ratelimit-remaining" && val == "0" {
                return true;
            }
            if key == "retry-after" && !val.is_empty() {
                return true;
            }
        }
    }
    let body_low = body.to_ascii_lowercase();
    body_low.contains("rate limit") || body_low.contains("abuse detection")
}

/// Computes the typed update capability based on version freshness, embedded
/// Ed25519 public key presence, and validated release/signature assets.
pub(crate) fn classify_update_capability(
    update_available: bool,
    has_valid_pubkey: bool,
    asset_api_url: &str,
    checksums_api_url: &str,
    signature_api_url: &str,
) -> UpdateCapability {
    if !update_available {
        return UpdateCapability::UpToDate;
    }
    if !has_valid_pubkey {
        return UpdateCapability::ManualDownloadOnly {
            reason: "This build has no embedded release signing key — download manually from GitHub Releases."
                .to_string(),
        };
    }
    if asset_api_url.is_empty() {
        return UpdateCapability::ManualDownloadOnly {
            reason: "Release is missing the Windows GUI executable — download manually from GitHub Releases."
                .to_string(),
        };
    }
    if checksums_api_url.is_empty() && signature_api_url.is_empty() {
        return UpdateCapability::ManualDownloadOnly {
            reason: format!(
                "Release is missing {CHECKSUMS_ASSET_NAME} and {CHECKSUMS_SIG_ASSET_NAME} — download manually from GitHub Releases."
            ),
        };
    }
    if checksums_api_url.is_empty() {
        return UpdateCapability::ManualDownloadOnly {
            reason: format!(
                "Release is missing {CHECKSUMS_ASSET_NAME} — download manually from GitHub Releases."
            ),
        };
    }
    if signature_api_url.is_empty() {
        return UpdateCapability::ManualDownloadOnly {
            reason: format!(
                "Release is missing {CHECKSUMS_SIG_ASSET_NAME} — download manually from GitHub Releases."
            ),
        };
    }
    UpdateCapability::VerifiedOneClickReady
}

fn evaluate_release_with_pubkey(
    current_version: &str,
    rel: GhRelease,
    has_valid_pubkey: bool,
) -> UpdateInfo {
    let mut info = UpdateInfo {
        release_url: RELEASES_PAGE_URL.to_string(),
        latest_version: rel.tag_name.clone(),
        release_notes: rel.body,
        ..Default::default()
    };

    if !rel.html_url.is_empty() && validate_release_url(&rel.html_url).is_ok() {
        info.release_url = rel.html_url;
    }

    if let Some(sums) = rel.assets.iter().find(|a| a.name == CHECKSUMS_ASSET_NAME) {
        match validate_asset_api_url(&sums.url) {
            Ok(()) => info.checksums_api_url = sums.url.clone(),
            Err(e) => {
                info.error = Some(UpdateError::new(
                    UpdateErrorKind::ReleaseInvalid,
                    format!("Rejected untrusted {CHECKSUMS_ASSET_NAME} URL: {e}"),
                ));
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
                    info.error = Some(UpdateError::new(
                        UpdateErrorKind::ReleaseInvalid,
                        format!("Rejected untrusted {CHECKSUMS_SIG_ASSET_NAME} URL: {e}"),
                    ));
                }
            }
        }
    }

    if parse_strict_semver(&rel.tag_name).is_none() {
        info.error = Some(UpdateError::new(
            UpdateErrorKind::ReleaseInvalid,
            format!(
                "Rejected release with invalid version tag '{}' (expected vMAJOR.MINOR.PATCH).",
                rel.tag_name
            ),
        ));
        return info;
    }

    if !is_newer(current_version, &rel.tag_name) {
        return info;
    }

    if let Some(asset) = rel
        .assets
        .iter()
        .find(|a| validate_signed_update_version(current_version, &rel.tag_name, &a.name).is_ok())
    {
        match validate_asset_api_url(&asset.url) {
            Ok(()) => {
                info.update_available = true;
                info.asset_name = asset.name.clone();
                info.asset_api_url = asset.url.clone();
                info.asset_size = asset.size;
            }
            Err(e) => {
                info.error = Some(UpdateError::new(
                    UpdateErrorKind::ReleaseInvalid,
                    format!("Rejected untrusted release asset URL: {e}"),
                ));
            }
        }
    } else {
        info.error = Some(UpdateError::new(
            UpdateErrorKind::ReleaseInvalid,
            format!(
                "Rejected release {}: no matching versioned GUI executable asset (expected cloudrig-slint-gui-{}.exe).",
                rel.tag_name,
                rel.tag_name.to_ascii_lowercase()
            ),
        ));
    }

    info.capability = classify_update_capability(
        info.update_available,
        has_valid_pubkey,
        &info.asset_api_url,
        &info.checksums_api_url,
        &info.signature_api_url,
    );

    info
}

#[cfg(test)]
fn evaluate_release(current_version: &str, rel: GhRelease) -> UpdateInfo {
    evaluate_release_with_pubkey(current_version, rel, release_public_key_bytes().is_ok())
}

#[allow(clippy::too_many_arguments)]
pub(crate) fn parse_release_check_response(
    current_version: &str,
    token: &str,
    http_code: &str,
    headers: &str,
    body: &str,
    curl_ok: bool,
    stderr: &str,
    has_valid_pubkey: bool,
) -> UpdateInfo {
    let mut info = UpdateInfo {
        release_url: RELEASES_PAGE_URL.to_string(),
        ..Default::default()
    };

    if http_code == "200" {
        match serde_json::from_str::<GhRelease>(body) {
            Ok(rel) => {
                info = evaluate_release_with_pubkey(current_version, rel, has_valid_pubkey);
            }
            Err(e) => {
                info.error = Some(UpdateError::new(
                    UpdateErrorKind::ReleaseInvalid,
                    format!("Failed to parse release metadata: {e}"),
                ));
            }
        }
    } else if (http_code == "404" || http_code == "401") && token.is_empty() {
        info.private_hint = Some(
            "Private repo — add a GitHub PAT (Contents: Read) in Config to enable 1-click updates."
                .to_string(),
        );
    } else if http_code == "401" {
        info.error = Some(UpdateError::new(
            UpdateErrorKind::AuthInvalid,
            "GitHub token invalid or expired (HTTP 401). Generate a fine-grained PAT with Contents: Read.",
        ));
    } else if http_code == "403" {
        if is_rate_limit_403(token.is_empty(), headers, body) {
            let msg = if token.is_empty() {
                "Unauthenticated GitHub API rate limit reached. Wait a few minutes or add a GitHub PAT in Cloud & Streaming."
                    .to_string()
            } else {
                "GitHub API rate limit reached (HTTP 403). Wait a few minutes before retrying."
                    .to_string()
            };
            info.error = Some(UpdateError::new(UpdateErrorKind::RateLimited, msg));
        } else {
            info.error = Some(UpdateError::new(
                UpdateErrorKind::AuthForbidden,
                format!(
                    "GitHub token lacks permission (HTTP 403) — grant Contents: Read on {GITHUB_REPO}."
                ),
            ));
        }
    } else if http_code == "429" {
        let msg = if token.is_empty() {
            "Unauthenticated GitHub API rate limit reached. Wait a few minutes or add a GitHub PAT in Cloud & Streaming."
                .to_string()
        } else {
            "GitHub API rate limit reached (HTTP 429). Wait a few minutes before retrying."
                .to_string()
        };
        info.error = Some(UpdateError::new(UpdateErrorKind::RateLimited, msg));
    } else if http_code == "404" {
        info.error = Some(UpdateError::new(
            UpdateErrorKind::AuthForbidden,
            format!(
                "GitHub returned HTTP 404 — verify your token has repository access to {GITHUB_REPO}."
            ),
        ));
    } else if http_code.is_empty() || http_code == "000" || !curl_ok {
        let detail = redact_curl_stderr(stderr, token);
        let msg = if detail.is_empty() {
            "Could not reach GitHub API (check internet connection).".to_string()
        } else {
            format!("Update check failed: {detail}")
        };
        info.error = Some(UpdateError::new(UpdateErrorKind::Network, msg));
    } else {
        info.error = Some(UpdateError::new(
            UpdateErrorKind::Network,
            format!("GitHub API returned HTTP {http_code}"),
        ));
    }

    info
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
        let auth_cfg = format_curl_auth_config(&token);
        let args = build_check_release_args(&url, auth_cfg.is_some());
        let has_valid_pubkey = release_public_key_bytes().is_ok();

        let info = match run_curl_output(&args, auth_cfg.as_deref()) {
            Ok(out) => {
                let text = String::from_utf8_lossy(&out.stdout);
                let (raw_response, code) = match text.rsplit_once('\n') {
                    Some((prefix, last)) => (prefix, last.trim()),
                    None => ("", text.trim()),
                };
                let (headers, body) = split_curl_headers_and_body(raw_response);
                let stderr = String::from_utf8_lossy(&out.stderr);
                let mut info = parse_release_check_response(
                    &current_version,
                    &token,
                    code,
                    headers,
                    body,
                    out.status.success(),
                    &stderr,
                    has_valid_pubkey,
                );
                if !matches!(code, "200" | "401" | "403" | "429" | "404")
                    && (code.is_empty() || code == "000" || !out.status.success())
                {
                    let detail = redact_curl_stderr(&stderr, &token);
                    info.error = Some(UpdateError::new(
                        UpdateErrorKind::Network,
                        classify_curl_error(out.status.code(), &detail, "Update check failed"),
                    ));
                }
                info
            }
            Err(e) => UpdateInfo {
                release_url: RELEASES_PAGE_URL.to_string(),
                error: Some(UpdateError::new(
                    UpdateErrorKind::Network,
                    format!("Update check failed (curl): {e}"),
                )),
                ..Default::default()
            },
        };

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
        let send_error = |kind: UpdateErrorKind, msg: String| {
            let _ = tx.send(BackendEvent::UpdateApplied {
                ok: false,
                message: msg,
                error_kind: Some(kind),
                restart_exe: None,
            });
        };

        if let Err(e) = validate_asset_api_url(&asset_api_url) {
            send_error(
                UpdateErrorKind::ReleaseInvalid,
                format!("Update rejected: invalid asset URL: {e}"),
            );
            return;
        }
        if asset_name.trim().is_empty() {
            send_error(
                UpdateErrorKind::ReleaseInvalid,
                "Update rejected: missing release asset filename.".to_string(),
            );
            return;
        }
        if let Err(e) =
            validate_signed_update_version(crate::APP_VERSION, &new_version, &asset_name)
        {
            send_error(
                UpdateErrorKind::ReleaseInvalid,
                format!("Update rejected: {e}"),
            );
            return;
        }
        if checksums_api_url.is_empty() || signature_api_url.is_empty() {
            send_error(
                UpdateErrorKind::VerifyFailed,
                format!(
                    "Update rejected: release {new_version} is missing {CHECKSUMS_ASSET_NAME} or {CHECKSUMS_SIG_ASSET_NAME}."
                ),
            );
            return;
        }
        if let Err(e) = validate_asset_api_url(&checksums_api_url) {
            send_error(
                UpdateErrorKind::ReleaseInvalid,
                format!("Update rejected: invalid {CHECKSUMS_ASSET_NAME} URL: {e}"),
            );
            return;
        }
        if let Err(e) = validate_asset_api_url(&signature_api_url) {
            send_error(
                UpdateErrorKind::ReleaseInvalid,
                format!("Update rejected: invalid {CHECKSUMS_SIG_ASSET_NAME} URL: {e}"),
            );
            return;
        }

        let pubkey_bytes = match release_public_key_bytes() {
            Ok(k) => k,
            Err(e) => {
                send_error(
                    UpdateErrorKind::VerifyFailed,
                    format!("Update rejected: {e}"),
                );
                return;
            }
        };

        let exe_path = match std::env::current_exe() {
            Ok(p) => p,
            Err(e) => {
                send_error(
                    UpdateErrorKind::Network,
                    format!("Cannot locate current executable: {e}"),
                );
                return;
            }
        };

        let new_path = append_path_suffix(&exe_path, ".new");
        let sums_path = append_path_suffix(&exe_path, &format!(".{CHECKSUMS_ASSET_NAME}"));
        let sig_path = append_path_suffix(&exe_path, &format!(".{CHECKSUMS_SIG_ASSET_NAME}"));
        let old_path = append_path_suffix(&exe_path, ".old");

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
                send_error(
                    UpdateErrorKind::Network,
                    format!("Failed to download {CHECKSUMS_ASSET_NAME}: {e}"),
                );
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
                send_error(
                    UpdateErrorKind::Network,
                    format!("Failed to download {CHECKSUMS_SIG_ASSET_NAME}: {e}"),
                );
                return;
            }
        };

        if let Err(e) = verify_manifest_signature(&manifest_bytes, &sig_bytes, &pubkey_bytes) {
            send_error(
                UpdateErrorKind::VerifyFailed,
                format!("Update rejected: {e}"),
            );
            return;
        }
        let manifest_text = match std::str::from_utf8(&manifest_bytes) {
            Ok(s) => s,
            Err(_) => {
                send_error(
                    UpdateErrorKind::VerifyFailed,
                    format!("Update rejected: {CHECKSUMS_ASSET_NAME} is not valid UTF-8."),
                );
                return;
            }
        };
        if let Err(e) = find_expected_sha256(manifest_text, &asset_name) {
            send_error(
                UpdateErrorKind::VerifyFailed,
                format!("Update rejected: {e}"),
            );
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
                send_error(UpdateErrorKind::Network, format!("Download failed: {e}"));
                return;
            }
        };

        if let Some(redirect_url) = redirect_opt {
            let curl_path = match curl_bin() {
                Ok(p) => p,
                Err(e) => {
                    send_error(
                        UpdateErrorKind::Network,
                        format!("Failed to locate curl: {e}"),
                    );
                    return;
                }
            };
            let mut cmd = hidden_cmd(&curl_path);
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
            ])
            .arg(&new_path)
            .args(["--", &redirect_url]);
            cmd.stdin(Stdio::null());
            cmd.stdout(Stdio::null());
            cmd.stderr(Stdio::piped());

            let mut child = match cmd.spawn() {
                Ok(c) => c,
                Err(e) => {
                    send_error(
                        UpdateErrorKind::Network,
                        format!("Failed to invoke curl: {e}"),
                    );
                    return;
                }
            };

            // Drain piped stderr on a dedicated reader thread during download to prevent pipe deadlocks.
            let stderr_handle = child.stderr.take().map(|mut se| {
                thread::spawn(move || {
                    let mut err_buf = String::new();
                    let _ = se.read_to_string(&mut err_buf);
                    err_buf
                })
            });

            let mut last_reported_bytes: u64 = 0;
            let status = loop {
                let downloaded = fs::metadata(&new_path).map(|m| m.len()).unwrap_or(0);
                if downloaded != last_reported_bytes {
                    last_reported_bytes = downloaded;
                    let pct = if expected_size > 0 {
                        (((downloaded as f64) / (expected_size as f64)) * 100.0).clamp(0.0, 99.0)
                            as u8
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
                        let _ = child.wait();
                        if let Some(h) = stderr_handle {
                            let _ = h.join();
                        }
                        send_error(
                            UpdateErrorKind::Network,
                            format!("Download wait error: {e}"),
                        );
                        return;
                    }
                }
            };

            let err_buf = stderr_handle
                .and_then(|h| h.join().ok())
                .unwrap_or_default();

            if !status.success() {
                let detail = redact_curl_stderr(&err_buf, &token);
                send_error(
                    UpdateErrorKind::Network,
                    classify_curl_error(status.code(), &detail, "Download failed"),
                );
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

        if !is_valid_pe_file(&new_path) {
            send_error(
                UpdateErrorKind::VerifyFailed,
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
            send_error(
                UpdateErrorKind::VerifyFailed,
                format!("Update verification failed: {e}"),
            );
            return;
        }

        if let Err(e) = swap_binary_with_rollback(&exe_path, &new_path, &old_path) {
            send_error(UpdateErrorKind::Network, e);
            return;
        }
        temp_guard.keep(&new_path);
        sync_uninstall_registry_version(&exe_path, &new_version);

        let _ = tx.send(BackendEvent::UpdateApplied {
            ok: true,
            message: format!("Updated to CloudRig {new_version} — restarting..."),
            error_kind: None,
            restart_exe: Some(exe_path),
        });
    });
}

#[cfg(test)]
mod tests {
    use super::*;
    use ed25519_dalek::{Signer, SigningKey};
    use std::sync::Mutex;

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

    #[test]
    fn format_curl_auth_config_escapes_and_sanitizes() {
        assert_eq!(format_curl_auth_config("   \r\n "), None);
        assert_eq!(
            format_curl_auth_config("Bearer ghp_abc123\r\n"),
            Some("header = \"Authorization: Bearer ghp_abc123\"\n".to_string())
        );
        let tricky = "ghp_a\"b\\c\r\nd\0e";
        let cfg = format_curl_auth_config(tricky).expect("non-empty token");
        assert_eq!(
            cfg,
            "header = \"Authorization: Bearer ghp_a\\\"b\\\\cde\"\n"
        );
        assert!(!cfg.trim_end_matches('\n').contains('\n'));
        assert!(!cfg.contains('\r'));
        assert!(!cfg.contains('\0'));
    }

    #[test]
    fn curl_args_never_contain_plaintext_token() {
        let secret = "ghp_super_secret_token_value_12345";
        let cfg = format_curl_auth_config(secret).expect("auth config");
        assert!(cfg.contains("Authorization: Bearer ghp_super_secret_token_value_12345"));

        let check_url = "https://api.github.com/repos/skyzea1/cloudrig-slint/releases/latest";
        let check_args = build_check_release_args(check_url, true);
        assert!(check_args.windows(2).any(|w| w == ["--config", "-"]));
        assert!(check_args.windows(2).any(|w| w == ["--", check_url]));
        assert!(!check_args
            .iter()
            .any(|a| a.contains(secret) || a.contains("Authorization")));

        let asset_url = "https://api.github.com/repos/skyzea1/cloudrig-slint/releases/assets/42";
        let resolve_args = build_resolve_asset_args(asset_url, Path::new("/tmp/test.new"), true);
        assert!(resolve_args
            .windows(2)
            .any(|w| w[0] == OsStr::new("--config") && w[1] == OsStr::new("-")));
        assert!(resolve_args
            .windows(2)
            .any(|w| w[0] == OsStr::new("--") && w[1] == OsStr::new(asset_url)));
        assert!(!resolve_args.iter().any(|a| {
            let s = a.to_string_lossy();
            s.contains(secret) || s.contains("Authorization")
        }));

        let no_auth_args = build_check_release_args(check_url, false);
        assert!(!no_auth_args.iter().any(|a| a == "--config"));
    }

    static ENV_LOCK: Mutex<()> = Mutex::new(());

    struct EnvGuard {
        prev: Option<String>,
    }

    impl EnvGuard {
        fn set(val: &Path) -> Self {
            let prev = std::env::var("CLOUDRIG_ENV").ok();
            std::env::set_var("CLOUDRIG_ENV", val);
            Self { prev }
        }
    }

    impl Drop for EnvGuard {
        fn drop(&mut self) {
            match &self.prev {
                Some(v) => std::env::set_var("CLOUDRIG_ENV", v),
                None => std::env::remove_var("CLOUDRIG_ENV"),
            }
        }
    }

    fn make_test_dir(tag: &str) -> PathBuf {
        let nanos = SystemTime::now()
            .duration_since(UNIX_EPOCH)
            .unwrap_or_default()
            .as_nanos();
        let dir = std::env::temp_dir().join(format!(
            "cloudrig-updater-test-{tag}-{}-{nanos}",
            std::process::id()
        ));
        fs::create_dir_all(&dir).expect("create test dir");
        dir
    }

    #[cfg(unix)]
    fn set_owner_only_permissions(path: &Path) {
        use std::os::unix::fs::PermissionsExt;
        fs::set_permissions(path, fs::Permissions::from_mode(0o600)).expect("chmod 0600");
    }

    #[cfg(unix)]
    fn set_loose_permissions(path: &Path) {
        use std::os::unix::fs::PermissionsExt;
        fs::set_permissions(path, fs::Permissions::from_mode(0o644)).expect("chmod 0644");
    }

    #[cfg(unix)]
    fn assert_owner_only_permissions(path: &Path) {
        use std::os::unix::fs::PermissionsExt;
        let mode = fs::metadata(path).expect("stat .env").permissions().mode() & 0o777;
        assert_eq!(mode, 0o600, "expected .env mode 0600, got {:o}", mode);
    }

    #[cfg(unix)]
    fn create_predictable_tmp_target(env_path: &Path, decoy: &Path) -> PathBuf {
        use std::os::unix::fs::symlink;
        let predictable_tmp = PathBuf::from(format!("{}.tmp", env_path.display()));
        symlink(decoy, &predictable_tmp).expect("create .env.tmp symlink");
        decoy.to_path_buf()
    }

    #[cfg(windows)]
    fn set_owner_only_permissions(path: &Path) {
        apply_owner_only_dacl(path).expect("apply owner-only DACL");
    }

    #[cfg(windows)]
    fn set_loose_permissions(path: &Path) {
        use std::ffi::c_void;
        use std::os::windows::ffi::OsStrExt;
        use std::ptr::null_mut;

        const SDDL_REVISION_1: u32 = 1;
        const SE_FILE_OBJECT: u32 = 1;
        const DACL_SECURITY_INFORMATION: u32 = 0x0000_0004;
        const UNPROTECTED_DACL_SECURITY_INFORMATION: u32 = 0x2000_0000;

        #[link(name = "kernel32")]
        extern "system" {
            fn LocalFree(h_mem: *mut c_void) -> *mut c_void;
        }

        #[link(name = "advapi32")]
        extern "system" {
            fn ConvertStringSecurityDescriptorToSecurityDescriptorW(
                string_security_descriptor: *const u16,
                string_sd_revision: u32,
                security_descriptor: *mut *mut c_void,
                security_descriptor_size: *mut u32,
            ) -> i32;
            fn GetSecurityDescriptorDacl(
                p_security_descriptor: *mut c_void,
                lpb_dacl_present: *mut i32,
                p_dacl: *mut *mut c_void,
                lpb_dacl_defaulted: *mut i32,
            ) -> i32;
            fn SetNamedSecurityInfoW(
                p_object_name: *mut u16,
                object_type: u32,
                security_info: u32,
                psid_owner: *mut c_void,
                psid_group: *mut c_void,
                p_dacl: *mut c_void,
                p_sacl: *mut c_void,
            ) -> u32;
        }

        unsafe {
            let sddl: Vec<u16> = "D:(A;;FA;;;WD)"
                .encode_utf16()
                .chain(std::iter::once(0))
                .collect();
            let mut sd: *mut c_void = null_mut();
            assert_ne!(
                ConvertStringSecurityDescriptorToSecurityDescriptorW(
                    sddl.as_ptr(),
                    SDDL_REVISION_1,
                    &mut sd,
                    null_mut(),
                ),
                0,
                "convert loose SDDL: {}",
                std::io::Error::last_os_error()
            );
            assert!(!sd.is_null());

            let mut dacl_present: i32 = 0;
            let mut dacl: *mut c_void = null_mut();
            let mut dacl_defaulted: i32 = 0;
            let ok =
                GetSecurityDescriptorDacl(sd, &mut dacl_present, &mut dacl, &mut dacl_defaulted);
            assert!(
                ok != 0 && dacl_present != 0,
                "extract loose DACL: {}",
                std::io::Error::last_os_error()
            );

            let mut path_w: Vec<u16> = path
                .as_os_str()
                .encode_wide()
                .chain(std::iter::once(0))
                .collect();
            let status = SetNamedSecurityInfoW(
                path_w.as_mut_ptr(),
                SE_FILE_OBJECT,
                DACL_SECURITY_INFORMATION | UNPROTECTED_DACL_SECURITY_INFORMATION,
                null_mut(),
                null_mut(),
                dacl,
                null_mut(),
            );
            LocalFree(sd);
            assert_eq!(
                status,
                0,
                "set loose DACL on {}: {}",
                path.display(),
                std::io::Error::from_raw_os_error(status as i32)
            );
        }
    }

    #[cfg(windows)]
    fn assert_owner_only_permissions(path: &Path) {
        use std::ffi::c_void;
        use std::os::windows::ffi::OsStrExt;
        use std::ptr::null_mut;

        const TOKEN_QUERY: u32 = 0x0008;
        const TOKEN_USER_CLASS: u32 = 1;
        const SE_FILE_OBJECT: u32 = 1;
        const DACL_SECURITY_INFORMATION: u32 = 0x0000_0004;
        const SE_DACL_PRESENT: u16 = 0x0004;
        const SE_DACL_PROTECTED: u16 = 0x1000;
        const ACL_SIZE_INFORMATION_CLASS: u32 = 2;
        const ACCESS_ALLOWED_ACE_TYPE: u8 = 0;
        const INHERITED_ACE: u8 = 0x10;
        const FILE_ALL_ACCESS: u32 = 0x001F_01FF;

        #[repr(C)]
        struct SidAndAttributes {
            sid: *mut c_void,
            attributes: u32,
        }

        #[repr(C)]
        struct TokenUser {
            user: SidAndAttributes,
        }

        #[repr(C)]
        struct AclSizeInformation {
            ace_count: u32,
            acl_bytes_in_use: u32,
            acl_bytes_free: u32,
        }

        #[repr(C)]
        struct AceHeader {
            ace_type: u8,
            ace_flags: u8,
            ace_size: u16,
        }

        #[repr(C)]
        struct AccessAllowedAce {
            header: AceHeader,
            mask: u32,
            sid_start: u32,
        }

        #[link(name = "kernel32")]
        extern "system" {
            fn GetCurrentProcess() -> *mut c_void;
            fn CloseHandle(h_object: *mut c_void) -> i32;
            fn LocalFree(h_mem: *mut c_void) -> *mut c_void;
        }

        #[link(name = "advapi32")]
        extern "system" {
            fn OpenProcessToken(
                process_handle: *mut c_void,
                desired_access: u32,
                token_handle: *mut *mut c_void,
            ) -> i32;
            fn GetTokenInformation(
                token_handle: *mut c_void,
                token_information_class: u32,
                token_information: *mut c_void,
                token_information_length: u32,
                return_length: *mut u32,
            ) -> i32;
            fn GetNamedSecurityInfoW(
                p_object_name: *const u16,
                object_type: u32,
                security_info: u32,
                ppsid_owner: *mut *mut c_void,
                ppsid_group: *mut *mut c_void,
                pp_dacl: *mut *mut c_void,
                pp_sacl: *mut *mut c_void,
                pp_security_descriptor: *mut *mut c_void,
            ) -> u32;
            fn GetSecurityDescriptorControl(
                p_security_descriptor: *mut c_void,
                p_control: *mut u16,
                lpdw_revision: *mut u32,
            ) -> i32;
            fn GetAclInformation(
                p_acl: *mut c_void,
                p_acl_information: *mut c_void,
                n_acl_information_length: u32,
                dw_acl_information_class: u32,
            ) -> i32;
            fn GetAce(p_acl: *mut c_void, dw_ace_index: u32, p_ace: *mut *mut c_void) -> i32;
            fn EqualSid(p_sid1: *mut c_void, p_sid2: *mut c_void) -> i32;
        }

        unsafe {
            let mut token: *mut c_void = null_mut();
            assert_ne!(
                OpenProcessToken(GetCurrentProcess(), TOKEN_QUERY, &mut token),
                0,
                "open process token: {}",
                std::io::Error::last_os_error()
            );

            let mut buf_len: u32 = 0;
            GetTokenInformation(token, TOKEN_USER_CLASS, null_mut(), 0, &mut buf_len);
            assert!(buf_len > 0, "query token user size failed");
            let mut buf = vec![0u8; buf_len as usize];
            let ok = GetTokenInformation(
                token,
                TOKEN_USER_CLASS,
                buf.as_mut_ptr() as *mut c_void,
                buf_len,
                &mut buf_len,
            );
            CloseHandle(token);
            assert_ne!(ok, 0, "get token user: {}", std::io::Error::last_os_error());
            let token_user = &*(buf.as_ptr() as *const TokenUser);

            let path_w: Vec<u16> = path
                .as_os_str()
                .encode_wide()
                .chain(std::iter::once(0))
                .collect();
            let mut dacl: *mut c_void = null_mut();
            let mut sd: *mut c_void = null_mut();
            let status = GetNamedSecurityInfoW(
                path_w.as_ptr(),
                SE_FILE_OBJECT,
                DACL_SECURITY_INFORMATION,
                null_mut(),
                null_mut(),
                &mut dacl,
                null_mut(),
                &mut sd,
            );
            assert_eq!(
                status,
                0,
                "GetNamedSecurityInfoW({}): {}",
                path.display(),
                std::io::Error::from_raw_os_error(status as i32)
            );
            assert!(!sd.is_null(), "security descriptor should not be null");

            let check = || {
                let mut control: u16 = 0;
                let mut revision: u32 = 0;
                assert_ne!(
                    GetSecurityDescriptorControl(sd, &mut control, &mut revision),
                    0,
                    "GetSecurityDescriptorControl failed: {}",
                    std::io::Error::last_os_error()
                );
                assert_ne!(
                    control & SE_DACL_PRESENT,
                    0,
                    "expected SE_DACL_PRESENT on {}, control=0x{:04x}",
                    path.display(),
                    control
                );
                assert_ne!(
                    control & SE_DACL_PROTECTED,
                    0,
                    "expected SE_DACL_PROTECTED on {} to block inherited ACEs, control=0x{:04x}",
                    path.display(),
                    control
                );
                assert!(
                    !dacl.is_null(),
                    "expected non-null DACL on {}",
                    path.display()
                );

                let mut size_info = AclSizeInformation {
                    ace_count: 0,
                    acl_bytes_in_use: 0,
                    acl_bytes_free: 0,
                };
                assert_ne!(
                    GetAclInformation(
                        dacl,
                        &mut size_info as *mut AclSizeInformation as *mut c_void,
                        std::mem::size_of::<AclSizeInformation>() as u32,
                        ACL_SIZE_INFORMATION_CLASS,
                    ),
                    0,
                    "GetAclInformation failed: {}",
                    std::io::Error::last_os_error()
                );
                assert_eq!(
                    size_info.ace_count,
                    1,
                    "expected exactly 1 ACE on {}, got {}",
                    path.display(),
                    size_info.ace_count
                );

                let mut ace_ptr: *mut c_void = null_mut();
                assert_ne!(
                    GetAce(dacl, 0, &mut ace_ptr),
                    0,
                    "GetAce failed: {}",
                    std::io::Error::last_os_error()
                );
                assert!(!ace_ptr.is_null());
                let ace = &*(ace_ptr as *const AccessAllowedAce);
                assert_eq!(
                    ace.header.ace_type,
                    ACCESS_ALLOWED_ACE_TYPE,
                    "expected ACCESS_ALLOWED_ACE_TYPE on {}",
                    path.display()
                );
                assert_eq!(
                    ace.header.ace_flags & INHERITED_ACE,
                    0,
                    "expected non-inherited ACE on {}, flags=0x{:02x}",
                    path.display(),
                    ace.header.ace_flags
                );
                assert_eq!(
                    ace.mask,
                    FILE_ALL_ACCESS,
                    "expected FILE_ALL_ACCESS on {}, got 0x{:08x}",
                    path.display(),
                    ace.mask
                );
                let ace_sid = std::ptr::addr_of!(ace.sid_start) as *mut c_void;
                assert_ne!(
                    EqualSid(ace_sid, token_user.user.sid),
                    0,
                    "expected ACE trustee SID on {} to match current user SID",
                    path.display()
                );
            };
            let result = std::panic::catch_unwind(std::panic::AssertUnwindSafe(check));
            LocalFree(sd);
            if let Err(payload) = result {
                std::panic::resume_unwind(payload);
            }
        }
    }

    #[cfg(windows)]
    fn create_predictable_tmp_target(env_path: &Path, decoy: &Path) -> PathBuf {
        let predictable_tmp = PathBuf::from(format!("{}.tmp", env_path.display()));
        if std::os::windows::fs::symlink_file(decoy, &predictable_tmp).is_ok() {
            return decoy.to_path_buf();
        }
        // On non-elevated Windows hosts without Developer Mode, symlink creation
        // requires SeCreateSymbolicLinkPrivilege; fall back to a pre-created
        // regular file at the predictable .env.tmp path and verify it stays untouched.
        fs::write(&predictable_tmp, "untouched").expect("create predictable .env.tmp");
        predictable_tmp
    }

    #[test]
    fn save_github_token_preserves_0600_and_ignores_predictable_tmp() {
        let _lock = ENV_LOCK.lock().unwrap();
        let dir = make_test_dir("perms");
        let env_path = dir.join(".env");
        fs::write(&env_path, "SUNSHINE_PASS=MARKER_SECRET\n").expect("seed .env");
        set_owner_only_permissions(&env_path);

        // Pre-create a predictable {path}.tmp target pointing to (or containing) a decoy file.
        let decoy = dir.join("decoy.txt");
        fs::write(&decoy, "untouched").expect("write decoy");
        let check_path = create_predictable_tmp_target(&env_path, &decoy);

        let _guard = EnvGuard::set(&env_path);
        save_github_token("MARKER_TOK").expect("save_github_token failed");

        assert_owner_only_permissions(&env_path);

        let content = fs::read_to_string(&env_path).expect("read .env");
        assert!(content.contains("SUNSHINE_PASS=MARKER_SECRET"));
        assert!(content.contains("GITHUB_TOKEN=MARKER_TOK"));

        let decoy_content = fs::read_to_string(&check_path).expect("read decoy");
        assert_eq!(
            decoy_content, "untouched",
            "predictable .tmp target was modified"
        );

        let _ = fs::remove_dir_all(&dir);
    }

    #[test]
    fn write_direct_restricted_tightens_loose_permissions() {
        let dir = make_test_dir("direct");
        let env_path = dir.join(".env");
        fs::write(&env_path, "OLD=1\n").expect("seed loose .env");
        set_loose_permissions(&env_path);

        write_direct_restricted(&env_path, "GITHUB_TOKEN=DIRECT_TOK\n")
            .expect("write_direct_restricted failed");

        assert_owner_only_permissions(&env_path);
        assert_eq!(
            fs::read_to_string(&env_path).expect("read .env"),
            "GITHUB_TOKEN=DIRECT_TOK\n"
        );

        let _ = fs::remove_dir_all(&dir);
    }

    #[test]
    fn save_github_token_handles_relative_env_path_and_updates_keys() {
        let _lock = ENV_LOCK.lock().unwrap();
        let dir = make_test_dir("rel");
        let orig_cwd = std::env::current_dir().expect("get cwd");
        std::env::set_current_dir(&dir).expect("chdir to test dir");

        let _guard = EnvGuard::set(Path::new(".env"));
        let res = (|| -> Result<(), String> {
            save_github_token("Bearer tok_one")?;
            let first = fs::read_to_string(".env").map_err(|e| e.to_string())?;
            assert_eq!(first, "GITHUB_TOKEN=tok_one\n");

            save_github_token("tok_two")?;
            let second = fs::read_to_string(".env").map_err(|e| e.to_string())?;
            assert_eq!(second, "GITHUB_TOKEN=tok_two\n");

            // Ensure no leftover .tmp files remain in the directory.
            let entries: Vec<String> = fs::read_dir(".")
                .map_err(|e| e.to_string())?
                .filter_map(|e| e.ok())
                .map(|e| e.file_name().to_string_lossy().into_owned())
                .collect();
            assert_eq!(entries, vec![".env".to_string()]);
            Ok(())
        })();

        std::env::set_current_dir(&orig_cwd).expect("restore cwd");
        let _ = fs::remove_dir_all(&dir);
        res.expect("relative path test failed");
    }

    #[test]
    fn classify_curl_error_maps_exit_codes_without_raw_stderr() {
        let cases = [
            (6, "DNS", "curl: (6) Could not resolve host: api.github.com"),
            (
                7,
                "connection refused",
                "curl: (7) Failed to connect to api.github.com port 443",
            ),
            (
                22,
                "HTTP error",
                "curl: (22) The requested URL returned error: 502 ghp_1234567890abcdefghij1234567890abcdef",
            ),
            (
                28,
                "timed out",
                "curl: (28) Operation timed out after 15000 milliseconds",
            ),
            (
                60,
                "TLS/SSL",
                "curl: (60) SSL certificate problem: self-signed certificate in certificate chain",
            ),
        ];

        for (code, expected_substr, raw_stderr) in cases {
            let msg = classify_curl_error(Some(code), raw_stderr, "Update check failed");
            assert!(
                msg.contains(expected_substr),
                "exit {code}: expected {expected_substr:?} in {msg:?}"
            );
            assert!(
                !msg.contains("curl: ("),
                "exit {code}: must not leak raw curl stderr: {msg:?}"
            );
            assert!(
                !msg.contains("ghp_"),
                "exit {code}: must not leak GitHub token: {msg:?}"
            );
        }
    }

    #[test]
    fn classify_update_capability_covers_all_states() {
        let asset = "https://api.github.com/repos/skyzea1/cloudrig-slint/releases/assets/1";
        let sums = "https://api.github.com/repos/skyzea1/cloudrig-slint/releases/assets/2";
        let sig = "https://api.github.com/repos/skyzea1/cloudrig-slint/releases/assets/3";

        assert_eq!(
            classify_update_capability(false, true, asset, sums, sig),
            UpdateCapability::UpToDate
        );
        assert_eq!(
            classify_update_capability(true, true, asset, sums, sig),
            UpdateCapability::VerifiedOneClickReady
        );
        assert!(matches!(
            classify_update_capability(true, false, asset, sums, sig),
            UpdateCapability::ManualDownloadOnly { ref reason } if reason.contains("signing key")
        ));
        assert!(matches!(
            classify_update_capability(true, true, "", sums, sig),
            UpdateCapability::ManualDownloadOnly { ref reason } if reason.contains("executable")
        ));
        assert!(matches!(
            classify_update_capability(true, true, asset, "", sig),
            UpdateCapability::ManualDownloadOnly { ref reason } if reason.contains(CHECKSUMS_ASSET_NAME)
        ));
        assert!(matches!(
            classify_update_capability(true, true, asset, sums, ""),
            UpdateCapability::ManualDownloadOnly { ref reason } if reason.contains(CHECKSUMS_SIG_ASSET_NAME)
        ));
        assert!(matches!(
            classify_update_capability(true, true, asset, "", ""),
            UpdateCapability::ManualDownloadOnly { ref reason }
                if reason.contains(CHECKSUMS_ASSET_NAME) && reason.contains(CHECKSUMS_SIG_ASSET_NAME)
        ));
    }

    #[test]
    fn split_curl_headers_and_body_handles_multi_block_headers() {
        let raw = "HTTP/1.1 200 Connection established\r\n\r\nHTTP/2 403\r\nx-ratelimit-remaining: 0\r\ncontent-type: application/json\r\n\r\n{\"message\":\"API rate limit exceeded\"}";
        let (headers, body) = split_curl_headers_and_body(raw);
        assert!(headers.contains("x-ratelimit-remaining: 0"));
        assert_eq!(body, "{\"message\":\"API rate limit exceeded\"}");

        let (no_headers, plain) = split_curl_headers_and_body("not-http");
        assert_eq!(no_headers, "");
        assert_eq!(plain, "not-http");
    }

    #[test]
    fn parse_release_check_response_classifies_http_403_rate_limit_vs_permission() {
        // Unauthenticated HTTP 403 -> RateLimited
        let unauth_403 = parse_release_check_response(
            "v0.9.7",
            "",
            "403",
            "HTTP/2 403\r\ncontent-type: application/json",
            "{\"message\":\"API rate limit exceeded\"}",
            true,
            "",
            true,
        );
        assert_eq!(
            unauth_403.error.as_ref().map(|e| e.kind),
            Some(UpdateErrorKind::RateLimited)
        );
        assert!(unauth_403
            .error
            .as_ref()
            .unwrap()
            .message
            .contains("Unauthenticated GitHub API rate limit"));

        // Authenticated HTTP 403 with X-RateLimit-Remaining: 0 -> RateLimited
        let auth_header_rl = parse_release_check_response(
            "v0.9.7",
            "ghp_valid_token",
            "403",
            "HTTP/2 403\r\nX-RateLimit-Remaining: 0",
            "{}",
            true,
            "",
            true,
        );
        assert_eq!(
            auth_header_rl.error.as_ref().map(|e| e.kind),
            Some(UpdateErrorKind::RateLimited)
        );

        // Authenticated HTTP 403 with Retry-After header -> RateLimited
        let auth_retry_after = parse_release_check_response(
            "v0.9.7",
            "ghp_valid_token",
            "403",
            "HTTP/2 403\r\nRetry-After: 60",
            "{}",
            true,
            "",
            true,
        );
        assert_eq!(
            auth_retry_after.error.as_ref().map(|e| e.kind),
            Some(UpdateErrorKind::RateLimited)
        );

        // Authenticated HTTP 403 with secondary rate limit body -> RateLimited
        let auth_body_rl = parse_release_check_response(
            "v0.9.7",
            "ghp_valid_token",
            "403",
            "HTTP/2 403\r\nX-RateLimit-Remaining: 4999",
            "{\"message\":\"You have exceeded a secondary rate limit.\"}",
            true,
            "",
            true,
        );
        assert_eq!(
            auth_body_rl.error.as_ref().map(|e| e.kind),
            Some(UpdateErrorKind::RateLimited)
        );

        // Authenticated HTTP 403 permission denied -> AuthForbidden
        let auth_forbidden = parse_release_check_response(
            "v0.9.7",
            "ghp_valid_token",
            "403",
            "HTTP/2 403\r\nX-RateLimit-Remaining: 4999",
            "{\"message\":\"Resource not accessible by personal access token\"}",
            true,
            "",
            true,
        );
        assert_eq!(
            auth_forbidden.error.as_ref().map(|e| e.kind),
            Some(UpdateErrorKind::AuthForbidden)
        );
    }

    #[test]
    fn parse_release_check_response_handles_signed_vs_unsigned_releases_and_errors() {
        let signed_body = r#"{
            "tag_name": "v0.9.8",
            "html_url": "https://github.com/skyzea1/cloudrig-slint/releases/tag/v0.9.8",
            "body": "- Improved updater",
            "assets": [
                {"name": "cloudrig-slint-gui-v0.9.8.exe", "url": "https://api.github.com/repos/skyzea1/cloudrig-slint/releases/assets/101", "size": 10485760},
                {"name": "SHA256SUMS.txt", "url": "https://api.github.com/repos/skyzea1/cloudrig-slint/releases/assets/102", "size": 256},
                {"name": "SHA256SUMS.txt.sig", "url": "https://api.github.com/repos/skyzea1/cloudrig-slint/releases/assets/103", "size": 128}
            ]
        }"#;

        // Signed release + valid embedded pubkey -> VerifiedOneClickReady
        let ready = parse_release_check_response(
            "v0.9.7",
            "",
            "200",
            "HTTP/2 200",
            signed_body,
            true,
            "",
            true,
        );
        assert!(ready.error.is_none());
        assert!(ready.update_available);
        assert_eq!(ready.capability, UpdateCapability::VerifiedOneClickReady);

        // Signed release + missing embedded pubkey -> ManualDownloadOnly
        let no_pubkey = parse_release_check_response(
            "v0.9.7",
            "",
            "200",
            "HTTP/2 200",
            signed_body,
            true,
            "",
            false,
        );
        assert!(no_pubkey.error.is_none());
        assert!(no_pubkey.update_available);
        assert!(matches!(
            no_pubkey.capability,
            UpdateCapability::ManualDownloadOnly { .. }
        ));

        // Release missing SHA256SUMS.txt.sig -> ManualDownloadOnly even with valid pubkey
        let unsigned_body = r#"{
            "tag_name": "v0.9.8",
            "html_url": "https://github.com/skyzea1/cloudrig-slint/releases/tag/v0.9.8",
            "body": "",
            "assets": [
                {"name": "cloudrig-slint-gui-v0.9.8.exe", "url": "https://api.github.com/repos/skyzea1/cloudrig-slint/releases/assets/101", "size": 10485760},
                {"name": "SHA256SUMS.txt", "url": "https://api.github.com/repos/skyzea1/cloudrig-slint/releases/assets/102", "size": 256}
            ]
        }"#;
        let unsigned = parse_release_check_response(
            "v0.9.7",
            "",
            "200",
            "HTTP/2 200",
            unsigned_body,
            true,
            "",
            true,
        );
        assert!(unsigned.error.is_none());
        assert!(matches!(
            unsigned.capability,
            UpdateCapability::ManualDownloadOnly { ref reason } if reason.contains(CHECKSUMS_SIG_ASSET_NAME)
        ));

        // Authenticated HTTP 401 -> AuthInvalid
        let auth_401 = parse_release_check_response(
            "v0.9.7",
            "ghp_bad",
            "401",
            "HTTP/2 401",
            "{}",
            true,
            "",
            true,
        );
        assert_eq!(
            auth_401.error.as_ref().map(|e| e.kind),
            Some(UpdateErrorKind::AuthInvalid)
        );

        // Network failure -> Network
        let net_err = parse_release_check_response(
            "v0.9.7",
            "",
            "000",
            "",
            "",
            false,
            "Could not resolve host",
            true,
        );
        assert_eq!(
            net_err.error.as_ref().map(|e| e.kind),
            Some(UpdateErrorKind::Network)
        );

        // Malformed JSON -> ReleaseInvalid
        let bad_json = parse_release_check_response(
            "v0.9.7",
            "",
            "200",
            "HTTP/2 200",
            "not json",
            true,
            "",
            true,
        );
        assert_eq!(
            bad_json.error.as_ref().map(|e| e.kind),
            Some(UpdateErrorKind::ReleaseInvalid)
        );
    }

    #[test]
    fn resolve_env_file_path_precedence_portable_and_unicode() {
        let base = make_test_dir("resolve-precedence");
        let cfg_dir = base.join("AppData Roaming").join("José Müller テスト");
        let exe_dir = base.join("Portable App").join("CloudRig アプリ");
        fs::create_dir_all(&exe_dir).expect("create exe_dir");
        let exe_path = exe_dir.join("cloudrig-slint-gui.exe");

        // 1. Default resolves to per-user config dir (CloudRig/.env), never relative ".env".
        let expected_default = cfg_dir.join("CloudRig").join(".env");
        let got_default = resolve_env_file_path(
            Some(std::ffi::OsStr::new("   ")),
            Some(&exe_path),
            Some(&cfg_dir),
        );
        assert_eq!(got_default, expected_default);
        assert!(got_default.is_absolute());

        // 2. Portable mode via .portable marker.
        let portable_marker = exe_dir.join(".portable");
        fs::write(&portable_marker, "").expect("write .portable");
        let expected_portable = exe_dir.join(".env");
        assert_eq!(
            resolve_env_file_path(None, Some(&exe_path), Some(&cfg_dir)),
            expected_portable
        );

        // 3. CLOUDRIG_ENV override wins over portable mode and trims whitespace.
        let override_path = base.join("Custom Env").join("Ümlaut 空間").join("my.env");
        let padded = format!("  {}  ", override_path.display());
        assert_eq!(
            resolve_env_file_path(
                Some(std::ffi::OsStr::new(&padded)),
                Some(&exe_path),
                Some(&cfg_dir),
            ),
            override_path
        );

        // 4. Portable mode via .env beside exe (without .portable marker).
        fs::remove_file(&portable_marker).expect("remove .portable");
        fs::write(&expected_portable, "GCP_PROJECT=portable\n").expect("write .env");
        assert_eq!(
            resolve_env_file_path(None, Some(&exe_path), Some(&cfg_dir)),
            expected_portable
        );

        // 5. Extracted backend cache inside CloudRig/bin is excluded from portable mode.
        let extracted_dir = base.join("LocalAppData").join("CloudRig").join("bin");
        fs::create_dir_all(&extracted_dir).expect("create extracted_dir");
        fs::write(extracted_dir.join(".portable"), "").expect("write extracted .portable");
        fs::write(extracted_dir.join(".env"), "GCP_PROJECT=bad\n").expect("write extracted .env");
        let extracted_exe = extracted_dir.join("cloudrig-v1.0.0.exe");
        assert_eq!(
            resolve_env_file_path(None, Some(&extracted_exe), Some(&cfg_dir)),
            expected_default
        );

        let _ = fs::remove_dir_all(&base);
    }

    #[test]
    fn save_github_token_creates_missing_parent_dirs_and_reads_single_env() {
        let _lock = ENV_LOCK.lock().unwrap();
        let base = make_test_dir("first-run");
        let target = base
            .join("User Config")
            .join("José テスト")
            .join("CloudRig")
            .join(".env");
        assert!(!target.parent().unwrap().exists());

        let prev_gh = std::env::var("GITHUB_TOKEN").ok();
        std::env::remove_var("GITHUB_TOKEN");

        let _guard = EnvGuard::set(&target);
        save_github_token("ghp_first_run_token_123").expect("save_github_token first run");
        assert!(target.is_file());
        assert_eq!(read_github_token(), "ghp_first_run_token_123");

        #[cfg(unix)]
        {
            use std::os::unix::fs::PermissionsExt;
            let mode = fs::metadata(&target)
                .expect("stat .env")
                .permissions()
                .mode()
                & 0o777;
            assert_eq!(mode, 0o600);
        }

        if let Some(v) = prev_gh {
            std::env::set_var("GITHUB_TOKEN", v);
        }
        let _ = fs::remove_dir_all(&base);
    }

    #[test]
    fn migrate_legacy_env_copies_atomically_and_respects_portable_marker() {
        let base = make_test_dir("migrate");
        let cfg_dir = base.join("AppData Roaming").join("José テスト");
        let exe_dir = base.join("Programs").join("CloudRig");
        fs::create_dir_all(&exe_dir).expect("create exe_dir");
        let exe_path = exe_dir.join("cloudrig-slint-gui.exe");
        let legacy_env = exe_dir.join(".env");
        fs::write(
            &legacy_env,
            "GCP_PROJECT=legacy-proj\nGITHUB_TOKEN=tok123\n",
        )
        .expect("write legacy .env");

        // Skipped when .portable marker is present.
        let portable_marker = exe_dir.join(".portable");
        fs::write(&portable_marker, "").expect("write .portable");
        assert_eq!(
            migrate_legacy_env(None, Some(&exe_path), Some(&cfg_dir)).expect("migrate portable"),
            None
        );
        let expected_target = cfg_dir.join("CloudRig").join(".env");
        assert!(!expected_target.exists());

        // Skipped when CLOUDRIG_ENV override is set.
        fs::remove_file(&portable_marker).expect("remove .portable");
        assert_eq!(
            migrate_legacy_env(
                Some(std::ffi::OsStr::new("/tmp/custom.env")),
                Some(&exe_path),
                Some(&cfg_dir),
            )
            .expect("migrate override"),
            None
        );
        assert!(!expected_target.exists());

        // Migrates when target is absent and no .portable marker exists.
        let migrated =
            migrate_legacy_env(None, Some(&exe_path), Some(&cfg_dir)).expect("migrate legacy .env");
        assert_eq!(migrated, Some(expected_target.clone()));
        assert_eq!(
            fs::read_to_string(&expected_target).expect("read migrated .env"),
            "GCP_PROJECT=legacy-proj\nGITHUB_TOKEN=tok123\n"
        );

        #[cfg(unix)]
        {
            use std::os::unix::fs::PermissionsExt;
            let mode = fs::metadata(&expected_target)
                .expect("stat migrated .env")
                .permissions()
                .mode()
                & 0o777;
            assert_eq!(mode, 0o600);
        }

        // Idempotent: does not overwrite existing target on subsequent startups.
        fs::write(&expected_target, "GCP_PROJECT=updated-proj\n").expect("update target");
        assert_eq!(
            migrate_legacy_env(None, Some(&exe_path), Some(&cfg_dir)).expect("migrate idempotent"),
            None
        );
        assert_eq!(
            fs::read_to_string(&expected_target).expect("read target"),
            "GCP_PROJECT=updated-proj\n"
        );

        let _ = fs::remove_dir_all(&base);
    }

    #[cfg(windows)]
    fn current_user_sid_string() -> String {
        use std::ffi::c_void;
        use std::ptr::null_mut;

        const TOKEN_QUERY: u32 = 0x0008;
        const TOKEN_USER_CLASS: u32 = 1;

        #[repr(C)]
        struct SidAndAttributes {
            sid: *mut c_void,
            attributes: u32,
        }

        #[repr(C)]
        struct TokenUser {
            user: SidAndAttributes,
        }

        #[link(name = "kernel32")]
        extern "system" {
            fn GetCurrentProcess() -> *mut c_void;
            fn CloseHandle(h_object: *mut c_void) -> i32;
            fn LocalFree(h_mem: *mut c_void) -> *mut c_void;
        }

        #[link(name = "advapi32")]
        extern "system" {
            fn OpenProcessToken(
                process_handle: *mut c_void,
                desired_access: u32,
                token_handle: *mut *mut c_void,
            ) -> i32;
            fn GetTokenInformation(
                token_handle: *mut c_void,
                token_information_class: u32,
                token_information: *mut c_void,
                token_information_length: u32,
                return_length: *mut u32,
            ) -> i32;
            fn ConvertSidToStringSidW(sid: *mut c_void, string_sid: *mut *mut u16) -> i32;
        }

        unsafe {
            let mut token: *mut c_void = null_mut();
            assert_ne!(
                OpenProcessToken(GetCurrentProcess(), TOKEN_QUERY, &mut token),
                0,
                "OpenProcessToken failed: {}",
                std::io::Error::last_os_error()
            );

            let mut buf_len: u32 = 0;
            GetTokenInformation(token, TOKEN_USER_CLASS, null_mut(), 0, &mut buf_len);
            assert!(buf_len > 0, "GetTokenInformation returned 0 length");

            let mut buf = vec![0u8; buf_len as usize];
            let ok = GetTokenInformation(
                token,
                TOKEN_USER_CLASS,
                buf.as_mut_ptr() as *mut c_void,
                buf_len,
                &mut buf_len,
            );
            CloseHandle(token);
            assert_ne!(
                ok,
                0,
                "GetTokenInformation failed: {}",
                std::io::Error::last_os_error()
            );

            let token_user = &*(buf.as_ptr() as *const TokenUser);
            let mut sid_ptr: *mut u16 = null_mut();
            assert_ne!(
                ConvertSidToStringSidW(token_user.user.sid, &mut sid_ptr),
                0,
                "ConvertSidToStringSidW failed: {}",
                std::io::Error::last_os_error()
            );
            assert!(!sid_ptr.is_null());

            let mut len = 0usize;
            while *sid_ptr.add(len) != 0 {
                len += 1;
            }
            let sid = String::from_utf16_lossy(std::slice::from_raw_parts(sid_ptr, len));
            LocalFree(sid_ptr as *mut c_void);
            sid
        }
    }

    #[cfg(windows)]
    fn read_file_dacl_sddl(path: &Path) -> String {
        use std::ffi::c_void;
        use std::os::windows::ffi::OsStrExt;
        use std::ptr::null_mut;

        const SE_FILE_OBJECT: u32 = 1;
        const DACL_SECURITY_INFORMATION: u32 = 0x0000_0004;
        const SDDL_REVISION_1: u32 = 1;

        #[link(name = "kernel32")]
        extern "system" {
            fn LocalFree(h_mem: *mut c_void) -> *mut c_void;
        }

        #[link(name = "advapi32")]
        extern "system" {
            fn GetNamedSecurityInfoW(
                p_object_name: *const u16,
                object_type: u32,
                security_info: u32,
                ppsid_owner: *mut *mut c_void,
                ppsid_group: *mut *mut c_void,
                pp_dacl: *mut *mut c_void,
                pp_sacl: *mut *mut c_void,
                pp_security_descriptor: *mut *mut c_void,
            ) -> u32;
            fn ConvertSecurityDescriptorToStringSecurityDescriptorW(
                security_descriptor: *mut c_void,
                requested_string_sd_revision: u32,
                security_information: u32,
                string_security_descriptor: *mut *mut u16,
                string_security_descriptor_len: *mut u32,
            ) -> i32;
        }

        let path_w: Vec<u16> = path
            .as_os_str()
            .encode_wide()
            .chain(std::iter::once(0))
            .collect();

        unsafe {
            let mut sd: *mut c_void = null_mut();
            let status = GetNamedSecurityInfoW(
                path_w.as_ptr(),
                SE_FILE_OBJECT,
                DACL_SECURITY_INFORMATION,
                null_mut(),
                null_mut(),
                null_mut(),
                null_mut(),
                &mut sd,
            );
            assert_eq!(
                status,
                0,
                "GetNamedSecurityInfoW failed for {}: {}",
                path.display(),
                std::io::Error::from_raw_os_error(status as i32)
            );
            assert!(!sd.is_null());

            let mut sddl_ptr: *mut u16 = null_mut();
            let ok = ConvertSecurityDescriptorToStringSecurityDescriptorW(
                sd,
                SDDL_REVISION_1,
                DACL_SECURITY_INFORMATION,
                &mut sddl_ptr,
                null_mut(),
            );
            LocalFree(sd);
            assert_ne!(
                ok,
                0,
                "ConvertSecurityDescriptorToStringSecurityDescriptorW failed: {}",
                std::io::Error::last_os_error()
            );
            assert!(!sddl_ptr.is_null());

            let mut len = 0usize;
            while *sddl_ptr.add(len) != 0 {
                len += 1;
            }
            let sddl = String::from_utf16_lossy(std::slice::from_raw_parts(sddl_ptr, len));
            LocalFree(sddl_ptr as *mut c_void);
            sddl
        }
    }

    #[cfg(windows)]
    fn assert_protected_owner_only_dacl(path: &Path) {
        let sid = current_user_sid_string();
        let sddl = read_file_dacl_sddl(path);
        let idx = sddl
            .find('(')
            .unwrap_or_else(|| panic!("expected ACE in DACL SDDL for {}: {sddl}", path.display()));
        let (header, aces) = sddl.split_at(idx);
        assert!(
            header.starts_with("D:") && header.contains('P'),
            "expected protected DACL (D:P...) for {}, got {sddl}",
            path.display()
        );
        let mut principals = vec![sid.as_str()];
        if sid.ends_with("-500") {
            principals.push("LA");
        }
        let matched = principals.iter().any(|principal| {
            let want_fa = format!("(A;;FA;;;{principal})");
            let want_hex = format!("(A;;0x1f01ff;;;{principal})");
            aces == want_fa || aces.eq_ignore_ascii_case(&want_hex)
        });
        assert!(
            matched,
            "expected single owner-only full-access ACE for {} (SID {sid}), got {aces} (full SDDL: {sddl})",
            path.display()
        );
    }

    #[cfg(windows)]
    #[test]
    fn apply_owner_only_dacl_sets_protected_owner_dacl() {
        let dir = make_test_dir("dacl")
            .join("CloudRig Config")
            .join("日本語 café");
        fs::create_dir_all(&dir).expect("create nested unicode dir");
        let file_path = dir.join(".env");
        fs::write(&file_path, "SUNSHINE_PASS=MARKER_SECRET\n").expect("seed .env");

        apply_owner_only_dacl(&file_path).expect("apply_owner_only_dacl failed");
        assert_protected_owner_only_dacl(&file_path);

        let _ = fs::remove_dir_all(dir.parent().unwrap().parent().unwrap());
    }

    #[cfg(windows)]
    #[test]
    fn write_direct_restricted_applies_owner_only_dacl() {
        let dir = make_test_dir("direct-win");
        let env_path = dir.join(".env");
        fs::write(&env_path, "OLD=1\n").expect("seed .env");

        write_direct_restricted(&env_path, "GITHUB_TOKEN=DIRECT_TOK\n")
            .expect("write_direct_restricted failed");

        assert_eq!(
            fs::read_to_string(&env_path).expect("read .env"),
            "GITHUB_TOKEN=DIRECT_TOK\n"
        );
        assert_protected_owner_only_dacl(&env_path);

        let _ = fs::remove_dir_all(&dir);
    }

    #[cfg(windows)]
    #[test]
    fn save_github_token_applies_owner_only_dacl() {
        let _lock = ENV_LOCK.lock().unwrap();
        let dir = make_test_dir("perms-win");
        let env_path = dir.join(".env");
        fs::write(&env_path, "SUNSHINE_PASS=MARKER_SECRET\n").expect("seed .env");

        let _guard = EnvGuard::set(&env_path);
        save_github_token("MARKER_TOK").expect("save_github_token failed");

        let content = fs::read_to_string(&env_path).expect("read .env");
        assert!(content.contains("SUNSHINE_PASS=MARKER_SECRET"));
        assert!(content.contains("GITHUB_TOKEN=MARKER_TOK"));
        assert_protected_owner_only_dacl(&env_path);

        let _ = fs::remove_dir_all(&dir);
    }

    #[test]
    fn cleanup_update_artifacts_removes_old_new_and_manifests_but_keeps_exe_and_env() {
        let dir = make_test_dir("cleanup-artifacts");
        let exe = dir.join("cloudrig-slint-gui.exe");
        let old = append_path_suffix(&exe, ".old");
        let new = append_path_suffix(&exe, ".new");
        let sums = append_path_suffix(&exe, &format!(".{CHECKSUMS_ASSET_NAME}"));
        let sig = append_path_suffix(&exe, &format!(".{CHECKSUMS_SIG_ASSET_NAME}"));
        let env_file = dir.join(".env");

        fs::write(&exe, b"active-exe").unwrap();
        fs::write(&old, b"old-exe").unwrap();
        fs::write(&new, b"partial-new-exe").unwrap();
        fs::write(&sums, b"checksums").unwrap();
        fs::write(&sig, b"signature").unwrap();
        fs::write(&env_file, b"GCP_PROJECT=demo\n").unwrap();

        cleanup_update_artifacts_for_exe(&exe);

        assert!(exe.exists(), "active executable must be preserved");
        assert!(env_file.exists(), "user .env must be preserved");
        assert!(!old.exists(), ".old artifact should be removed");
        assert!(!new.exists(), ".new artifact should be removed");
        assert!(!sums.exists(), "SHA256SUMS.txt artifact should be removed");
        assert!(
            !sig.exists(),
            "SHA256SUMS.txt.sig artifact should be removed"
        );

        let _ = fs::remove_dir_all(&dir);
    }

    #[test]
    fn remove_file_with_retries_bounds_attempts_and_succeeds_after_unlock() {
        let dir = make_test_dir("retry-remove");
        let locked = dir.join("cloudrig-slint-gui.exe.old");
        fs::write(&locked, b"old-exe").unwrap();

        let mut calls = 0usize;
        let removed = remove_file_with_retries(&locked, 5, Duration::ZERO, |p| {
            calls += 1;
            if calls < 3 {
                Err(std::io::Error::new(
                    ErrorKind::PermissionDenied,
                    "simulated file lock",
                ))
            } else {
                fs::remove_file(p)
            }
        });
        assert!(removed, "should succeed once file lock releases");
        assert_eq!(calls, 3, "should stop immediately once removal succeeds");
        assert!(!locked.exists());

        // Persistently locked file must stop after bounded attempts.
        fs::write(&locked, b"still-locked").unwrap();
        let mut bounded_calls = 0usize;
        let still_locked = remove_file_with_retries(&locked, 4, Duration::ZERO, |_| {
            bounded_calls += 1;
            Err(std::io::Error::new(
                ErrorKind::PermissionDenied,
                "persistent lock",
            ))
        });
        assert!(!still_locked);
        assert_eq!(bounded_calls, 4);

        let _ = fs::remove_dir_all(&dir);
    }

    #[test]
    fn normalize_display_version_strips_v_prefix_and_rejects_empty() {
        assert_eq!(APP_MUTEX_NAME, "CloudRigAppMutex");
        assert!(INNO_UNINSTALL_SUBKEY.ends_with("{7B6F5C4A-8D2E-4C1B-9F3A-2E7D6C8B1A90}_is1"));
        assert_eq!(
            normalize_display_version("v0.8.1").as_deref(),
            Some("0.8.1")
        );
        assert_eq!(
            normalize_display_version("V1.2.3").as_deref(),
            Some("1.2.3")
        );
        assert_eq!(
            normalize_display_version(" 0.9.0 ").as_deref(),
            Some("0.9.0")
        );
        assert_eq!(normalize_display_version(""), None);
        assert_eq!(normalize_display_version("v"), None);
        assert_eq!(normalize_display_version("0.8.1\0"), None);
    }

    #[test]
    fn install_location_matching_accepts_installed_dir_and_rejects_portable_dir() {
        let installed_exe =
            Path::new(r"C:\Users\Alice\AppData\Local\Programs\CloudRig\cloudrig-slint-gui.exe");
        assert!(install_location_matches_exe(
            r"C:\Users\Alice\AppData\Local\Programs\CloudRig\",
            installed_exe
        ));
        assert!(install_location_matches_exe(
            r"c:\users\alice\appdata\local\programs\cloudrig",
            installed_exe
        ));
        assert!(install_location_matches_exe(
            r"\\?\C:\Users\Alice\AppData\Local\Programs\CloudRig\",
            installed_exe
        ));

        let portable_exe = Path::new(r"D:\Portable\CloudRig\cloudrig-slint-gui.exe");
        assert!(!install_location_matches_exe(
            r"C:\Users\Alice\AppData\Local\Programs\CloudRig\",
            portable_exe
        ));
        assert!(!install_location_matches_exe("", installed_exe));
    }

    #[cfg(not(windows))]
    #[test]
    fn app_mutex_acquire_release_and_reacquire_lifecycle() {
        let guard = acquire_app_mutex();
        assert!(win_mutex::is_held());
        release_app_mutex();
        assert!(!win_mutex::is_held());
        reacquire_app_mutex();
        assert!(win_mutex::is_held());
        drop(guard);
        assert!(!win_mutex::is_held());
    }

    #[test]
    fn semver_parsing_handles_prerelease_and_build_metadata() {
        // Basic major/minor/patch and v/V prefixes
        assert!(is_newer("v0.5.0", "v0.5.1"));
        assert!(is_newer("0.5.9", "V0.6.0"));
        assert!(!is_newer("v1.2.3", "v1.2.3"));
        assert!(!is_newer("v1.2.4", "v1.2.3"));

        // Pre-release vs stable (SemVer 2.0.0 §11.3)
        assert!(is_newer("v0.5.1-rc.1", "v0.5.1"));
        assert!(!is_newer("v0.5.1", "v0.5.1-rc.1"));

        // Build metadata is ignored and does not corrupt patch parsing (SemVer 2.0.0 §10)
        assert!(is_newer("1.2.2", "1.2.3+build"));
        assert!(!is_newer("1.2.3+build.1", "1.2.3+build.2"));
        assert!(!is_newer("1.2.3+build", "1.2.3"));
        assert!(is_newer("v0.5.1-rc.1+sha.abc", "v0.5.1+sha.def"));

        // Full SemVer 2.0.0 §11.4 precedence chain
        let ordered = [
            "1.0.0-alpha",
            "1.0.0-alpha.1",
            "1.0.0-alpha.beta",
            "1.0.0-beta",
            "1.0.0-beta.2",
            "1.0.0-beta.11",
            "1.0.0-rc.1",
            "1.0.0",
        ];
        for pair in ordered.windows(2) {
            assert!(
                is_newer(pair[0], pair[1]),
                "expected {} < {}",
                pair[0],
                pair[1]
            );
            assert!(
                !is_newer(pair[1], pair[0]),
                "expected {} not < {}",
                pair[1],
                pair[0]
            );
        }
    }

    #[test]
    fn sanitize_token_handles_case_insensitive_prefixes_and_quotes() {
        assert_eq!(sanitize_token("  ghp_plain  \r\n"), "ghp_plain");
        assert_eq!(sanitize_token("Bearer \"tok\""), "tok");
        assert_eq!(sanitize_token("BEARER tok"), "tok");
        assert_eq!(sanitize_token("bEaReR 'tok'"), "tok");
        assert_eq!(sanitize_token("TOKEN \"tok\""), "tok");
        assert_eq!(sanitize_token("token 'ghp_123'"), "ghp_123");
        assert_eq!(sanitize_token("\"Bearer 'ghp_456'\""), "ghp_456");
        assert_eq!(sanitize_token("Bearer   \"  ghp_789  \""), "ghp_789");
        assert_eq!(sanitize_token("Bearer "), "");
        assert_eq!(sanitize_token("bearer_not_a_prefix"), "bearer_not_a_prefix");
        assert_eq!(sanitize_token("token_not_a_prefix"), "token_not_a_prefix");
    }

    fn parse_stdout_check_response(
        stdout: &str,
        stderr: &str,
        cmd_success: bool,
        current_version: &str,
        active_token: &str,
    ) -> UpdateInfo {
        let (body, code) = match stdout.rsplit_once('\n') {
            Some((prefix, last)) => (prefix, last.trim()),
            None => ("", stdout.trim()),
        };
        parse_release_check_response(
            current_version,
            active_token,
            code,
            "",
            body,
            cmd_success,
            stderr,
            true,
        )
    }

    #[test]
    fn parse_release_check_response_handles_200_and_assets() {
        let body = r#"{
            "tag_name": "v0.9.8",
            "html_url": "https://github.com/skyzea1/cloudrig-slint/releases/tag/v0.9.8",
            "body": "Release notes here",
            "assets": [
                {
                    "name": "cloudrig-slint-gui-v0.9.8.exe",
                    "url": "https://api.github.com/repos/skyzea1/cloudrig-slint/releases/assets/101",
                    "size": 5242880
                },
                {
                    "name": "SHA256SUMS.txt",
                    "url": "https://api.github.com/repos/skyzea1/cloudrig-slint/releases/assets/102",
                    "size": 256
                },
                {
                    "name": "SHA256SUMS.txt.sig",
                    "url": "https://api.github.com/repos/skyzea1/cloudrig-slint/releases/assets/103",
                    "size": 128
                }
            ]
        }"#;
        let stdout = format!("{body}\n200");
        let info = parse_stdout_check_response(&stdout, "", true, "v0.9.7", "");

        assert!(info.error.is_none());
        assert!(info.private_hint.is_none());
        assert_eq!(info.latest_version, "v0.9.8");
        assert!(info.update_available);
        assert_eq!(
            info.release_url,
            "https://github.com/skyzea1/cloudrig-slint/releases/tag/v0.9.8"
        );
        assert_eq!(info.release_notes, "Release notes here");
        assert_eq!(info.asset_name, "cloudrig-slint-gui-v0.9.8.exe");
        assert_eq!(
            info.asset_api_url,
            "https://api.github.com/repos/skyzea1/cloudrig-slint/releases/assets/101"
        );
        assert_eq!(info.asset_size, 5_242_880);
        assert_eq!(
            info.checksums_api_url,
            "https://api.github.com/repos/skyzea1/cloudrig-slint/releases/assets/102"
        );
        assert_eq!(
            info.signature_api_url,
            "https://api.github.com/repos/skyzea1/cloudrig-slint/releases/assets/103"
        );

        // Already up to date
        let up_to_date = parse_stdout_check_response(&stdout, "", true, "v0.9.8", "");
        assert!(!up_to_date.update_available);
    }

    #[test]
    fn parse_release_check_response_rejects_untrusted_urls_and_bad_json() {
        let untrusted = r#"{
            "tag_name": "v0.9.8",
            "html_url": "https://evil.example.com/releases/tag/v0.9.8",
            "assets": [
                {
                    "name": "cloudrig-slint-gui-v0.9.8.exe",
                    "url": "https://evil.example.com/assets/1",
                    "size": 100
                }
            ]
        }"#;
        let info =
            parse_stdout_check_response(&format!("{untrusted}\n200"), "", true, "v0.9.7", "");
        assert_eq!(info.release_url, RELEASES_PAGE_URL);
        assert!(info.asset_api_url.is_empty());
        assert!(info
            .error
            .as_ref()
            .map(|e| e.message.as_str())
            .unwrap_or("")
            .contains("Rejected untrusted release asset URL"));

        let bad_json = parse_stdout_check_response("{not-json\n200", "", true, "v0.9.7", "");
        assert!(bad_json
            .error
            .as_ref()
            .map(|e| e.message.as_str())
            .unwrap_or("")
            .contains("Failed to parse release metadata"));
    }

    #[test]
    fn parse_release_check_response_dispatches_http_status_codes() {
        // 401 and 404 without token produce private_hint
        let no_tok_401 = parse_stdout_check_response("\n401", "", true, "v0.9.7", "");
        assert!(no_tok_401.private_hint.is_some());
        assert!(no_tok_401.error.is_none());

        let no_tok_404 = parse_stdout_check_response("\n404", "", true, "v0.9.7", "");
        assert!(no_tok_404.private_hint.is_some());
        assert!(no_tok_404.error.is_none());

        // 401, 403, 404 with token produce actionable errors
        let tok_401 = parse_stdout_check_response("\n401", "", true, "v0.9.7", "ghp_testtoken");
        assert!(tok_401.private_hint.is_none());
        assert!(tok_401
            .error
            .as_ref()
            .map(|e| e.message.as_str())
            .unwrap_or("")
            .contains("HTTP 401"));

        let tok_403 = parse_stdout_check_response("\n403", "", true, "v0.9.7", "ghp_testtoken");
        assert!(tok_403
            .error
            .as_ref()
            .map(|e| e.message.as_str())
            .unwrap_or("")
            .contains("HTTP 403"));

        let tok_404 = parse_stdout_check_response("\n404", "", true, "v0.9.7", "ghp_testtoken");
        assert!(tok_404
            .error
            .as_ref()
            .map(|e| e.message.as_str())
            .unwrap_or("")
            .contains("HTTP 404"));

        // Network failure (000 / empty / failed command) redacts active token in stderr
        let net_err = parse_stdout_check_response(
            "000",
            "curl: (6) Could not resolve host with secret_active_tok_123",
            false,
            "v0.9.7",
            "secret_active_tok_123",
        );
        let net_err_msg = net_err
            .error
            .as_ref()
            .map(|e| e.message.as_str())
            .unwrap_or("");
        assert!(net_err_msg.contains("Could not resolve host"));
        assert!(!net_err_msg.contains("secret_active_tok_123"));
        assert!(net_err_msg.contains("[REDACTED]"));

        let net_empty = parse_stdout_check_response("", "", false, "v0.9.7", "");
        assert!(net_empty
            .error
            .as_ref()
            .map(|e| e.message.as_str())
            .unwrap_or("")
            .contains("Could not reach GitHub API"));

        // Unexpected HTTP status
        let err_500 = parse_stdout_check_response("\n500", "", true, "v0.9.7", "");
        assert_eq!(
            err_500.error.as_ref().map(|e| e.message.as_str()),
            Some("GitHub API returned HTTP 500")
        );
    }

    #[test]
    fn is_valid_pe_file_checks_size_and_mz_header() {
        let dir = make_test_dir("pe_check");

        // Valid PE: > 100_000 bytes starting with MZ
        let valid_path = dir.join("valid.exe");
        let mut valid_bytes = vec![0u8; (MIN_PE_FILE_BYTES as usize) + 1];
        valid_bytes[0] = b'M';
        valid_bytes[1] = b'Z';
        fs::write(&valid_path, &valid_bytes).unwrap();
        assert!(is_valid_pe_file(&valid_path));

        // Exact boundary (100_000 bytes) is rejected
        let boundary_path = dir.join("boundary.exe");
        fs::write(&boundary_path, &valid_bytes[..MIN_PE_FILE_BYTES as usize]).unwrap();
        assert!(!is_valid_pe_file(&boundary_path));

        // Truncated file
        let truncated_path = dir.join("truncated.exe");
        fs::write(&truncated_path, b"MZ").unwrap();
        assert!(!is_valid_pe_file(&truncated_path));

        // Empty file
        let empty_path = dir.join("empty.exe");
        fs::write(&empty_path, b"").unwrap();
        assert!(!is_valid_pe_file(&empty_path));

        // Large non-PE file (wrong magic)
        let non_pe_path = dir.join("not_pe.bin");
        let mut non_pe = vec![0u8; (MIN_PE_FILE_BYTES as usize) + 16];
        non_pe[..4].copy_from_slice(b"\x7fELF");
        fs::write(&non_pe_path, &non_pe).unwrap();
        assert!(!is_valid_pe_file(&non_pe_path));

        // Missing file
        assert!(!is_valid_pe_file(&dir.join("does_not_exist.exe")));

        let _ = fs::remove_dir_all(&dir);
    }

    #[test]
    fn swap_binary_with_rollback_handles_success_and_failures() {
        let dir = make_test_dir("swap");
        let exe_path = dir.join("cloudrig.exe");
        let new_path = dir.join("cloudrig.exe.new");
        let old_path = dir.join("cloudrig.exe.old");

        // 1. Happy path replaces stale .old and activates new binary
        fs::write(&exe_path, b"v1-binary").unwrap();
        fs::write(&new_path, b"v2-binary").unwrap();
        fs::write(&old_path, b"stale-old").unwrap();

        swap_binary_with_rollback(&exe_path, &new_path, &old_path).expect("swap should succeed");
        assert_eq!(fs::read(&exe_path).unwrap(), b"v2-binary");
        assert_eq!(fs::read(&old_path).unwrap(), b"v1-binary");
        assert!(!new_path.exists());

        // 2. Rollback path when new_path is missing restores original binary
        let err = swap_binary_with_rollback(&exe_path, &new_path, &old_path).unwrap_err();
        assert!(
            err.contains("Could not activate new exe (rolled back)"),
            "unexpected error: {err}"
        );
        assert_eq!(fs::read(&exe_path).unwrap(), b"v2-binary");
        assert!(!old_path.exists());

        // 3. Staging failure when current exe_path is missing
        let missing_exe = dir.join("missing.exe");
        fs::write(&new_path, b"v3-binary").unwrap();
        let stage_err = swap_binary_with_rollback(&missing_exe, &new_path, &old_path).unwrap_err();
        assert!(
            stage_err.contains("Could not stage current exe for replacement"),
            "unexpected error: {stage_err}"
        );
        assert_eq!(fs::read(&new_path).unwrap(), b"v3-binary");

        let _ = fs::remove_dir_all(&dir);
    }

    #[test]
    fn extract_gui_asset_version_accepts_only_strict_versioned_gui_exe() {
        assert_eq!(
            extract_gui_asset_version("cloudrig-slint-gui-v0.7.0.exe"),
            Some("v0.7.0")
        );
        assert_eq!(
            extract_gui_asset_version("cloudrig-slint-gui-V1.23.45.exe"),
            Some("V1.23.45")
        );
        assert_eq!(
            extract_gui_asset_version("CLOUDRIG-SLINT-GUI-v0.7.0.EXE"),
            Some("v0.7.0")
        );

        let rejected = [
            "",
            "cloudrig-slint-gui.exe",
            "cloudrig-gui.exe",
            "cloudrig-gui-v0.7.0.exe",
            "cloudrig-slint-gui-0.7.0.exe",
            "cloudrig-slint-gui-vv0.7.0.exe",
            "cloudrig-slint-gui-v0.7.0-rc1.exe",
            "cloudrig-slint-gui-v0.7.0-beta.1.exe",
            "cloudrig-slint-gui-v0.7.0+meta.exe",
            "cloudrig-slint-gui-v0.7.exe",
            "cloudrig-slint-gui-v0.7.0.1.exe",
            "cloudrig-slint-gui-v 0.7.0.exe",
            "cloudrig-slint-gui-v0.7.0.exe ",
            "cloudrig-slint-gui-v0.7.0.exe.sig",
            "cloudrig-setup-v0.7.0.exe",
            "cloudrig-slint-cli-v0.7.0.exe",
            "../cloudrig-slint-gui-v0.7.0.exe",
            "🔥cloudrig-slint-gui-v0.7.0.exe",
        ];
        for name in rejected {
            assert_eq!(
                extract_gui_asset_version(name),
                None,
                "expected asset name to be rejected: {name:?}"
            );
        }
    }

    fn make_test_release(tag_name: &str, asset_names: &[&str]) -> GhRelease {
        let mut assets: Vec<GhAsset> = asset_names
            .iter()
            .enumerate()
            .map(|(idx, name)| GhAsset {
                name: (*name).to_string(),
                url: format!(
                    "https://api.github.com/repos/{GITHUB_REPO}/releases/assets/{}",
                    1000 + idx
                ),
                size: 1_048_576,
            })
            .collect();
        assets.push(GhAsset {
            name: CHECKSUMS_ASSET_NAME.to_string(),
            url: format!("https://api.github.com/repos/{GITHUB_REPO}/releases/assets/9001"),
            size: 256,
        });
        assets.push(GhAsset {
            name: CHECKSUMS_SIG_ASSET_NAME.to_string(),
            url: format!("https://api.github.com/repos/{GITHUB_REPO}/releases/assets/9002"),
            size: 128,
        });
        GhRelease {
            tag_name: tag_name.to_string(),
            html_url: format!("{RELEASES_PAGE_URL}/tag/{tag_name}"),
            body: "Release notes".to_string(),
            assets,
        }
    }

    #[test]
    fn evaluate_release_rejects_mismatched_downgrade_asset_under_spoofed_tag() {
        let rel = make_test_release("v9.9.9", &["cloudrig-slint-gui-v0.5.0.exe"]);
        let info = evaluate_release("v0.6.0", rel);
        assert!(!info.update_available);
        assert!(info.asset_api_url.is_empty());
        assert!(info.asset_name.is_empty());
        assert!(
            info.error
                .as_ref()
                .map(|e| e.message.as_str())
                .unwrap_or("")
                .contains("no matching versioned GUI executable asset"),
            "unexpected error: {:?}",
            info.error
        );
    }

    #[test]
    fn evaluate_release_rejects_unversioned_and_prerelease_assets() {
        let unversioned =
            make_test_release("v0.7.0", &["cloudrig-slint-gui.exe", "cloudrig-gui.exe"]);
        let info = evaluate_release("v0.6.0", unversioned);
        assert!(!info.update_available);
        assert!(info.asset_api_url.is_empty());
        assert!(info.error.is_some());

        let prerelease = make_test_release("v0.7.0-rc1", &["cloudrig-slint-gui-v0.7.0-rc1.exe"]);
        let info = evaluate_release("v0.6.0", prerelease);
        assert!(!info.update_available);
        assert!(info.asset_api_url.is_empty());
        assert!(
            info.error
                .as_ref()
                .map(|e| e.message.as_str())
                .unwrap_or("")
                .contains("invalid version tag"),
            "unexpected error: {:?}",
            info.error
        );
    }

    #[test]
    fn evaluate_release_accepts_matching_newer_versioned_asset_case_insensitively() {
        let rel = make_test_release("v0.7.0", &["cloudrig-slint-gui-v0.7.0.exe"]);
        let info = evaluate_release("v0.6.0", rel);
        assert!(info.update_available);
        assert_eq!(info.asset_name, "cloudrig-slint-gui-v0.7.0.exe");
        assert!(!info.asset_api_url.is_empty());
        assert!(info.error.is_none());

        let upper = make_test_release("V0.7.0", &["cloudrig-slint-gui-v0.7.0.exe"]);
        let info = evaluate_release("v0.6.0", upper);
        assert!(info.update_available);
        assert_eq!(info.asset_name, "cloudrig-slint-gui-v0.7.0.exe");
        assert!(info.error.is_none());

        let up_to_date = make_test_release("v0.6.0", &["cloudrig-slint-gui-v0.6.0.exe"]);
        let info = evaluate_release("v0.6.0", up_to_date);
        assert!(!info.update_available);
        assert!(info.asset_api_url.is_empty());
        assert!(info.error.is_none());
    }

    #[test]
    fn validate_signed_update_version_enforces_binding_and_monotonicity() {
        assert!(validate_signed_update_version(
            "v0.6.0",
            "v0.7.0",
            "cloudrig-slint-gui-v0.7.0.exe"
        )
        .is_ok());
        assert!(validate_signed_update_version(
            "v0.6.0",
            "V0.7.0",
            "cloudrig-slint-gui-v0.7.0.exe"
        )
        .is_ok());
        assert!(validate_signed_update_version(
            "v0.6.0",
            "v9.9.9",
            "cloudrig-slint-gui-v0.5.0.exe"
        )
        .is_err());
        assert!(validate_signed_update_version(
            "v0.6.0",
            "v0.5.0",
            "cloudrig-slint-gui-v0.5.0.exe"
        )
        .is_err());
        assert!(validate_signed_update_version(
            "v0.6.0",
            "v0.6.0",
            "cloudrig-slint-gui-v0.6.0.exe"
        )
        .is_err());
        assert!(
            validate_signed_update_version("v0.6.0", "v0.7.0", "cloudrig-slint-gui.exe").is_err()
        );
    }

    #[test]
    fn apply_update_rejects_mismatched_downgrade_and_unversioned_assets_directly() {
        let asset_url = format!("https://api.github.com/repos/{GITHUB_REPO}/releases/assets/1001");
        let sums_url = format!("https://api.github.com/repos/{GITHUB_REPO}/releases/assets/9001");
        let sig_url = format!("https://api.github.com/repos/{GITHUB_REPO}/releases/assets/9002");

        let cases = [
            // Spoofed tag paired with an older signed asset
            (
                "cloudrig-slint-gui-v0.0.1.exe".to_string(),
                "v9.9.9".to_string(),
            ),
            // Direct downgrade where tag and asset match but are older than APP_VERSION
            (
                "cloudrig-slint-gui-v0.0.1.exe".to_string(),
                "v0.0.1".to_string(),
            ),
            // Same version as APP_VERSION (non-monotonic)
            (
                format!("cloudrig-slint-gui-{}.exe", crate::APP_VERSION),
                crate::APP_VERSION.to_string(),
            ),
            // Unversioned asset filename
            ("cloudrig-slint-gui.exe".to_string(), "v9.9.9".to_string()),
        ];

        for (asset_name, new_version) in cases {
            let (tx, rx) = std::sync::mpsc::channel();
            apply_update(
                tx,
                asset_url.clone(),
                asset_name.clone(),
                sums_url.clone(),
                sig_url.clone(),
                new_version.clone(),
                1_048_576,
                String::new(),
            );
            let ev = rx
                .recv_timeout(Duration::from_secs(5))
                .expect("expected UpdateApplied event");
            match ev {
                BackendEvent::UpdateApplied {
                    ok,
                    message,
                    error_kind: _,
                    restart_exe,
                } => {
                    assert!(
                        !ok,
                        "expected apply_update to reject asset={asset_name} version={new_version}"
                    );
                    assert!(restart_exe.is_none());
                    assert!(
                        message.starts_with("Update rejected:"),
                        "expected 'Update rejected:' prefix, got: {message}"
                    );
                }
                other => panic!("unexpected event: {other:?}"),
            }
        }
    }

    #[test]
    fn redact_curl_stderr_scrubs_tokens_headers_and_presigned_urls() {
        let active = "custom_active_secret_98765";
        let raw = concat!(
            "  curl: (22) The requested URL returned error: 403\n",
            "Authorization: Bearer custom_active_secret_98765\n",
            "authorization: token ghp_AbCdEf1234567890\n",
            "Authorization: Basic dXNlcjpwYXNz\n",
            "leak github_pat_11AAAAAA_secretvalue and gho_OAuthToken999\n",
            "URL https://objects.githubusercontent.com/a/b?jwt=eyJhbGciOiJIUzI1NiJ9.payload.sig&sig=AzureSasSig%3D&X-Amz-Signature=deadbeef&X-Amz-Security-Token=sts_tok&ok=1  "
        );

        let got = redact_curl_stderr(raw, active);

        for forbidden in [
            active,
            "ghp_AbCdEf1234567890",
            "dXNlcjpwYXNz",
            "github_pat_11AAAAAA_secretvalue",
            "gho_OAuthToken999",
            "eyJhbGciOiJIUzI1NiJ9.payload.sig",
            "AzureSasSig%3D",
            "deadbeef",
            "sts_tok",
        ] {
            assert!(
                !got.contains(forbidden),
                "redact_curl_stderr leaked {forbidden:?} in: {got}"
            );
        }

        assert!(got.contains("curl: (22) The requested URL returned error: 403"));
        assert!(got.contains("Authorization: Bearer [REDACTED]"));
        assert!(got.contains("authorization: token [REDACTED]"));
        assert!(got.contains("Authorization: Basic [REDACTED]"));
        assert!(got.contains("jwt=[REDACTED]"));
        assert!(got.contains("sig=[REDACTED]"));
        assert!(got.contains("X-Amz-Signature=[REDACTED]"));
        assert!(got.contains("X-Amz-Security-Token=[REDACTED]"));
        assert!(got.contains("&ok=1"));
    }

    #[test]
    fn redact_curl_stderr_preserves_plain_errors_and_handles_unicode() {
        let raw = "  curl: (6) Could not resolve host: api.github.com — réseau indisponible  ";
        let got = redact_curl_stderr(raw, "");
        assert_eq!(
            got,
            "curl: (6) Could not resolve host: api.github.com — réseau indisponible"
        );
        assert_eq!(redact_curl_stderr("   \n\t ", "secret"), "");
    }

    #[test]
    fn append_path_suffix_preserves_spaces_extensions_and_native_path() {
        let base = Path::new("/Program Files/CloudRig/cloudrig-gui.exe");
        assert_eq!(
            append_path_suffix(base, ".old"),
            PathBuf::from("/Program Files/CloudRig/cloudrig-gui.exe.old")
        );
        assert_eq!(
            append_path_suffix(base, ".new"),
            PathBuf::from("/Program Files/CloudRig/cloudrig-gui.exe.new")
        );

        #[cfg(unix)]
        {
            use std::os::unix::ffi::{OsStrExt, OsStringExt};
            let raw = OsString::from_vec(b"/tmp/cloudrig-\xff/app.exe".to_vec());
            let suffixed = append_path_suffix(Path::new(&raw), ".old");
            assert_eq!(
                suffixed.as_os_str().as_bytes(),
                b"/tmp/cloudrig-\xff/app.exe.old"
            );
        }
    }

    #[test]
    fn build_resolve_asset_args_preserves_osstring_output_path() {
        let asset_url = "https://api.github.com/repos/skyzea1/cloudrig-slint/releases/assets/99";
        let spaced = Path::new("/Program Files/CloudRig/cloudrig-gui.exe.new");
        let args = build_resolve_asset_args(asset_url, spaced, false);
        assert!(args
            .windows(2)
            .any(|w| w[0] == OsStr::new("-o") && w[1] == spaced.as_os_str()));

        #[cfg(unix)]
        {
            use std::os::unix::ffi::OsStringExt;
            let raw_path = PathBuf::from(OsString::from_vec(b"/tmp/dir-\xfe/app.new".to_vec()));
            let raw_args = build_resolve_asset_args(asset_url, &raw_path, false);
            assert!(raw_args
                .windows(2)
                .any(|w| w[0] == OsStr::new("-o") && w[1] == raw_path.as_os_str()));
        }
    }

    #[test]
    fn save_github_token_creates_missing_nested_parent_directories() {
        let _lock = ENV_LOCK.lock().unwrap();
        let dir = make_test_dir("nested");
        let env_path = dir.join("missing").join("nested").join(".env");
        assert!(!env_path.parent().unwrap().exists());

        let _guard = EnvGuard::set(&env_path);
        save_github_token("ghp_nested_token_123").expect("save_github_token into missing dirs");

        let content = fs::read_to_string(&env_path).expect("read nested .env");
        assert_eq!(content, "GITHUB_TOKEN=ghp_nested_token_123\n");

        let _ = fs::remove_dir_all(&dir);
    }
}
