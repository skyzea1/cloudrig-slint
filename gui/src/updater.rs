use crate::state::{BackendEvent, UpdateInfo};
use serde::Deserialize;
use sha2::{Digest, Sha256};
use std::fs;
use std::io::Read;
use std::path::{Path, PathBuf};
use std::process::{Command, Stdio};
use std::sync::mpsc::Sender;
use std::thread;
use std::time::Duration;

pub const GITHUB_REPO: &str = "skyzea1/cloudrig-slint";
pub const RELEASES_PAGE_URL: &str = "https://github.com/skyzea1/cloudrig-slint/releases";
const CHECKSUM_MANIFEST_NAME: &str = "SHA256SUMS.txt";

fn is_gui_exe_asset(name: &str) -> bool {
    let low = name.to_ascii_lowercase();
    low == "cloudrig-slint-gui.exe"
        || (low.starts_with("cloudrig-slint-gui-") && low.ends_with(".exe"))
        || low == "cloudrig-gui.exe"
        || (low.starts_with("cloudrig-gui-") && low.ends_with(".exe"))
}

fn is_checksum_manifest_asset(name: &str) -> bool {
    name.eq_ignore_ascii_case(CHECKSUM_MANIFEST_NAME)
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
            "-L",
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
        cmd.arg(&url);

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
                            if !rel.html_url.is_empty() {
                                info.release_url = rel.html_url;
                            }
                            info.release_notes = rel.body;
                            info.update_available = is_newer(&current_version, &rel.tag_name);
                            if let Some(asset) = rel
                                .assets
                                .iter()
                                .find(|a| is_gui_exe_asset(&a.name))
                            {
                                info.asset_name = asset.name.clone();
                                info.asset_api_url = asset.url.clone();
                                info.asset_size = asset.size;
                            }
                            if let Some(checksum_asset) = rel
                                .assets
                                .iter()
                                .find(|a| is_checksum_manifest_asset(&a.name))
                            {
                                info.checksum_api_url = checksum_asset.url.clone();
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

fn parse_expected_sha256(manifest: &str, asset_name: &str) -> Result<String, String> {
    let target = asset_name.trim();
    if target.is_empty() {
        return Err("Missing release asset filename for SHA-256 verification.".to_string());
    }

    for raw_line in manifest.lines() {
        let line = raw_line.trim_start_matches('\u{feff}').trim();
        if line.is_empty() || line.starts_with('#') {
            continue;
        }
        let mut split = line.splitn(2, char::is_whitespace);
        let Some(hash_part) = split.next() else {
            continue;
        };
        let Some(rest) = split.next() else {
            continue;
        };
        let hash = hash_part.trim();
        if hash.len() != 64 || !hash.bytes().all(|b| b.is_ascii_hexdigit()) {
            continue;
        }
        let name = rest
            .trim_start()
            .trim_start_matches('*')
            .trim_start_matches("./")
            .trim();
        if name.eq_ignore_ascii_case(target) {
            return Ok(hash.to_ascii_lowercase());
        }
    }

    Err(format!(
        "Checksum manifest {CHECKSUM_MANIFEST_NAME} does not contain an entry for '{target}'."
    ))
}

fn compute_file_sha256(path: &Path) -> Result<String, String> {
    let mut file = fs::File::open(path)
        .map_err(|e| format!("Failed to open downloaded update for SHA-256 verification: {e}"))?;
    let mut hasher = Sha256::new();
    let mut buf = [0u8; 64 * 1024];
    loop {
        let n = file
            .read(&mut buf)
            .map_err(|e| format!("Failed to read downloaded update for SHA-256 verification: {e}"))?;
        if n == 0 {
            break;
        }
        hasher.update(&buf[..n]);
    }
    let digest = hasher.finalize();
    let mut hex = String::with_capacity(64);
    for byte in digest {
        use std::fmt::Write;
        let _ = write!(&mut hex, "{byte:02x}");
    }
    Ok(hex)
}

fn is_valid_pe_file(path: &Path) -> bool {
    fs::read(path)
        .map(|bytes| bytes.len() > 100_000 && bytes.starts_with(b"MZ"))
        .unwrap_or(false)
}

fn verify_file_sha256(path: &Path, manifest: &str, asset_name: &str) -> Result<String, String> {
    let expected = parse_expected_sha256(manifest, asset_name)?;
    let actual = compute_file_sha256(path)?;
    if actual != expected {
        return Err(format!(
            "SHA-256 integrity check failed for '{asset_name}': expected {expected}, got {actual}."
        ));
    }
    Ok(actual)
}

fn download_checksum_manifest(checksum_api_url: &str, token: &str) -> Result<String, String> {
    let url = checksum_api_url.trim();
    if url.is_empty() {
        return Err(format!(
            "Release is missing {CHECKSUM_MANIFEST_NAME}; aborting update because integrity cannot be verified."
        ));
    }

    let mut cmd = hidden_cmd(curl_bin());
    cmd.args([
        "-fsSL",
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
    cmd.arg(url);

    let out = cmd
        .output()
        .map_err(|e| format!("Failed to download {CHECKSUM_MANIFEST_NAME} (curl): {e}"))?;
    if !out.status.success() {
        let err = String::from_utf8_lossy(&out.stderr);
        let detail = err.trim();
        return Err(if detail.is_empty() {
            format!("Failed to download {CHECKSUM_MANIFEST_NAME} from release.")
        } else {
            format!("Failed to download {CHECKSUM_MANIFEST_NAME}: {detail}")
        });
    }

    String::from_utf8(out.stdout)
        .map_err(|e| format!("{CHECKSUM_MANIFEST_NAME} was not valid UTF-8: {e}"))
}

fn verify_and_swap_binary(
    exe_path: &Path,
    new_path: &Path,
    old_path: &Path,
    manifest: &str,
    asset_name: &str,
) -> Result<(), String> {
    if !is_valid_pe_file(new_path) {
        let _ = fs::remove_file(new_path);
        return Err(
            "Downloaded file was not a valid Windows executable (check token/network)."
                .to_string(),
        );
    }

    if let Err(err) = verify_file_sha256(new_path, manifest, asset_name) {
        let _ = fs::remove_file(new_path);
        return Err(err);
    }

    let _ = fs::remove_file(old_path);
    if let Err(e) = fs::rename(exe_path, old_path) {
        let _ = fs::remove_file(new_path);
        return Err(format!("Could not stage current exe for replacement: {e}"));
    }

    if let Err(e) = fs::rename(new_path, exe_path) {
        let _ = fs::rename(old_path, exe_path);
        return Err(format!("Could not activate new exe (rolled back): {e}"));
    }

    Ok(())
}

pub fn apply_update(
    tx: Sender<BackendEvent>,
    asset_name: String,
    asset_api_url: String,
    checksum_api_url: String,
    new_version: String,
    expected_size: u64,
    token_override: String,
) {
    thread::spawn(move || {
        let exe_path = match std::env::current_exe() {
            Ok(p) => p,
            Err(e) => {
                let _ = tx.send(BackendEvent::UpdateApplied {
                    ok: false,
                    message: format!("Cannot locate current executable: {e}"),
                    restart_exe: None,
                });
                return;
            }
        };

        let new_path = PathBuf::from(format!("{}.new", exe_path.display()));
        let old_path = PathBuf::from(format!("{}.old", exe_path.display()));
        let _ = fs::remove_file(&new_path);
        let cleaned_override = sanitize_token(&token_override);
        let token = if !cleaned_override.is_empty() {
            cleaned_override
        } else {
            read_github_token()
        };

        let _ = tx.send(BackendEvent::LogLine(format!(
            "[INFO] Downloading CloudRig {new_version}..."
        )));
        let _ = tx.send(BackendEvent::UpdateProgress {
            percent: 0,
            downloaded_bytes: 0,
            total_bytes: expected_size,
            stage: format!("Downloading CloudRig {new_version}..."),
        });

        let mut cmd = hidden_cmd(curl_bin());
        cmd.args([
            "-fsSL",
            "--connect-timeout",
            "15",
            "--max-time",
            "300",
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
        cmd.args(["-o", &new_path.display().to_string(), &asset_api_url]);
        cmd.stdout(Stdio::null());
        cmd.stderr(Stdio::piped());

        let mut child = match cmd.spawn() {
            Ok(c) => c,
            Err(e) => {
                let _ = fs::remove_file(&new_path);
                let _ = tx.send(BackendEvent::UpdateApplied {
                    ok: false,
                    message: format!("Failed to invoke curl: {e}"),
                    restart_exe: None,
                });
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
                    let _ = fs::remove_file(&new_path);
                    let _ = tx.send(BackendEvent::UpdateApplied {
                        ok: false,
                        message: format!("Download wait error: {e}"),
                        restart_exe: None,
                    });
                    return;
                }
            }
        };

        if !status.success() {
            let mut err_buf = String::new();
            if let Some(mut se) = child.stderr.take() {
                let _ = se.read_to_string(&mut err_buf);
            }
            let _ = fs::remove_file(&new_path);
            let _ = tx.send(BackendEvent::UpdateApplied {
                ok: false,
                message: format!("Download failed: {}", err_buf.trim()),
                restart_exe: None,
            });
            return;
        }

        let final_size = fs::metadata(&new_path).map(|m| m.len()).unwrap_or(expected_size);
        let _ = tx.send(BackendEvent::UpdateProgress {
            percent: 100,
            downloaded_bytes: final_size,
            total_bytes: expected_size.max(final_size),
            stage: format!("Verifying & installing CloudRig {new_version}..."),
        });

        let manifest = match download_checksum_manifest(&checksum_api_url, &token) {
            Ok(m) => m,
            Err(message) => {
                let _ = fs::remove_file(&new_path);
                let _ = tx.send(BackendEvent::UpdateApplied {
                    ok: false,
                    message,
                    restart_exe: None,
                });
                return;
            }
        };

        if let Err(message) =
            verify_and_swap_binary(&exe_path, &new_path, &old_path, &manifest, &asset_name)
        {
            let _ = tx.send(BackendEvent::UpdateApplied {
                ok: false,
                message,
                restart_exe: None,
            });
            return;
        }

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
    use std::sync::atomic::{AtomicU64, Ordering};

    static TEST_COUNTER: AtomicU64 = AtomicU64::new(0);

    fn temp_test_dir(label: &str) -> PathBuf {
        let id = TEST_COUNTER.fetch_add(1, Ordering::Relaxed);
        let dir = std::env::temp_dir().join(format!(
            "cloudrig-updater-test-{label}-{}-{id}",
            std::process::id()
        ));
        let _ = fs::remove_dir_all(&dir);
        fs::create_dir_all(&dir).expect("create temp test dir");
        dir
    }

    fn make_fake_pe(fill: u8) -> Vec<u8> {
        let mut bytes = vec![fill; 100_064];
        bytes[0] = b'M';
        bytes[1] = b'Z';
        bytes
    }

    #[test]
    fn parses_standard_and_variant_checksum_manifests() {
        let hash_setup = "a".repeat(64);
        let hash_gui = "0123456789ABCDEF".repeat(4);
        let hash_cli = "c".repeat(64);
        let manifest = format!(
            "\u{feff}# SHA-256 checksums\r\n\
             {hash_setup}  cloudrig-setup-v1.2.3.exe\r\n\
             {hash_gui}  *cloudrig-slint-gui-v1.2.3.exe\r\n\
             not-a-valid-hash  cloudrig-slint-gui-v1.2.3.exe\r\n\
             {hash_cli}  ./cloudrig-slint-cli-v1.2.3.exe\n"
        );

        assert_eq!(
            parse_expected_sha256(&manifest, "cloudrig-setup-v1.2.3.exe").unwrap(),
            hash_setup
        );
        assert_eq!(
            parse_expected_sha256(&manifest, "cloudrig-slint-gui-v1.2.3.exe").unwrap(),
            hash_gui.to_ascii_lowercase()
        );
        assert_eq!(
            parse_expected_sha256(&manifest, "CLOUDRIG-SLINT-CLI-V1.2.3.EXE").unwrap(),
            hash_cli
        );
    }

    #[test]
    fn rejects_missing_manifest_entry() {
        let hash_other = "b".repeat(64);
        let manifest = format!("{hash_other}  cloudrig-setup-v1.2.3.exe\n");

        let err = parse_expected_sha256(&manifest, "cloudrig-slint-gui-v1.2.3.exe").unwrap_err();
        assert!(err.contains("does not contain an entry"));
        assert!(err.contains("cloudrig-slint-gui-v1.2.3.exe"));
    }

    #[test]
    fn verifies_matching_sha256_digest() {
        let dir = temp_test_dir("match");
        let file_path = dir.join("cloudrig-slint-gui-v1.2.3.exe");
        fs::write(&file_path, b"cloudrig binary payload").unwrap();

        let digest = compute_file_sha256(&file_path).unwrap();
        assert_eq!(digest.len(), 64);
        let manifest = format!("{digest}  cloudrig-slint-gui-v1.2.3.exe\n");

        let verified =
            verify_file_sha256(&file_path, &manifest, "cloudrig-slint-gui-v1.2.3.exe").unwrap();
        assert_eq!(verified, digest);

        let _ = fs::remove_dir_all(&dir);
    }

    #[test]
    fn rejects_mismatched_sha256_digest_and_leaves_existing_exe_untouched() {
        let dir = temp_test_dir("mismatch");
        let exe_path = dir.join("cloudrig-gui.exe");
        let new_path = dir.join("cloudrig-gui.exe.new");
        let old_path = dir.join("cloudrig-gui.exe.old");

        let original_bytes = make_fake_pe(0x11);
        let tampered_bytes = make_fake_pe(0x22);
        fs::write(&exe_path, &original_bytes).unwrap();
        fs::write(&new_path, &tampered_bytes).unwrap();

        let wrong_hash = "f".repeat(64);
        let manifest = format!("{wrong_hash}  cloudrig-slint-gui-v1.2.3.exe\n");

        let err = verify_and_swap_binary(
            &exe_path,
            &new_path,
            &old_path,
            &manifest,
            "cloudrig-slint-gui-v1.2.3.exe",
        )
        .unwrap_err();
        assert!(err.contains("SHA-256 integrity check failed"));
        assert!(!new_path.exists(), "tampered .new file should be deleted");
        assert!(!old_path.exists(), "existing exe should not have been moved");
        assert_eq!(
            fs::read(&exe_path).unwrap(),
            original_bytes,
            "existing executable must remain untouched"
        );

        let _ = fs::remove_dir_all(&dir);
    }

    #[test]
    fn rejects_missing_manifest_entry_and_leaves_existing_exe_untouched() {
        let dir = temp_test_dir("missing-entry");
        let exe_path = dir.join("cloudrig-gui.exe");
        let new_path = dir.join("cloudrig-gui.exe.new");
        let old_path = dir.join("cloudrig-gui.exe.old");

        let original_bytes = make_fake_pe(0x33);
        let candidate_bytes = make_fake_pe(0x44);
        fs::write(&exe_path, &original_bytes).unwrap();
        fs::write(&new_path, &candidate_bytes).unwrap();

        let other_hash = "d".repeat(64);
        let manifest = format!("{other_hash}  cloudrig-setup-v1.2.3.exe\n");

        let err = verify_and_swap_binary(
            &exe_path,
            &new_path,
            &old_path,
            &manifest,
            "cloudrig-slint-gui-v1.2.3.exe",
        )
        .unwrap_err();
        assert!(err.contains("does not contain an entry"));
        assert!(!new_path.exists(), "unverified .new file should be deleted");
        assert_eq!(fs::read(&exe_path).unwrap(), original_bytes);

        let _ = fs::remove_dir_all(&dir);
    }

    #[test]
    fn swaps_binary_when_pe_and_sha256_match() {
        let dir = temp_test_dir("valid-swap");
        let exe_path = dir.join("cloudrig-gui.exe");
        let new_path = dir.join("cloudrig-gui.exe.new");
        let old_path = dir.join("cloudrig-gui.exe.old");

        let original_bytes = make_fake_pe(0x55);
        let updated_bytes = make_fake_pe(0x66);
        fs::write(&exe_path, &original_bytes).unwrap();
        fs::write(&new_path, &updated_bytes).unwrap();

        let digest = compute_file_sha256(&new_path).unwrap();
        let manifest = format!("{digest}  cloudrig-slint-gui-v1.2.3.exe\n");

        verify_and_swap_binary(
            &exe_path,
            &new_path,
            &old_path,
            &manifest,
            "cloudrig-slint-gui-v1.2.3.exe",
        )
        .unwrap();

        assert!(!new_path.exists());
        assert_eq!(fs::read(&exe_path).unwrap(), updated_bytes);
        assert_eq!(fs::read(&old_path).unwrap(), original_bytes);

        let _ = fs::remove_dir_all(&dir);
    }

    #[test]
    fn rejects_missing_checksum_manifest_url() {
        let err = download_checksum_manifest("", "").unwrap_err();
        assert!(err.contains("SHA256SUMS.txt"));
    }
}
