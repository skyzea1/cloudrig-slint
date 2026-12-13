use crate::state::{BackendEvent, UpdateInfo};
use serde::Deserialize;
use std::fs;
use std::io::Read;
use std::path::PathBuf;
use std::process::{Command, Stdio};
use std::sync::mpsc::Sender;
use std::thread;
use std::time::Duration;

pub const GITHUB_REPO: &str = "skyzea1/cloudrig-slint";
pub const RELEASES_PAGE_URL: &str = "https://github.com/skyzea1/cloudrig-slint/releases";

fn is_gui_exe_asset(name: &str) -> bool {
    let low = name.to_ascii_lowercase();
    low == "cloudrig-slint-gui.exe"
        || (low.starts_with("cloudrig-slint-gui-") && low.ends_with(".exe"))
        || low == "cloudrig-gui.exe"
        || (low.starts_with("cloudrig-gui-") && low.ends_with(".exe"))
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

fn sanitize_release_url(url: &str) -> String {
    if url.starts_with("https://github.com/") && crate::backend::validate_https_url(url).is_some() {
        url.to_string()
    } else {
        RELEASES_PAGE_URL.to_string()
    }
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
                            info.release_url = sanitize_release_url(&rel.html_url);
                            info.release_notes = rel.body;
                            info.update_available = is_newer(&current_version, &rel.tag_name);
                            if let Some(asset) = rel
                                .assets
                                .iter()
                                .find(|a| is_gui_exe_asset(&a.name))
                            {
                                info.asset_api_url = asset.url.clone();
                                info.asset_size = asset.size;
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

pub fn apply_update(
    tx: Sender<BackendEvent>,
    asset_api_url: String,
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

        let valid_pe = fs::read(&new_path)
            .map(|bytes| bytes.len() > 100_000 && bytes.starts_with(b"MZ"))
            .unwrap_or(false);
        if !valid_pe {
            let _ = fs::remove_file(&new_path);
            let _ = tx.send(BackendEvent::UpdateApplied {
                ok: false,
                message: "Downloaded file was not a valid Windows executable (check token/network)."
                    .to_string(),
                restart_exe: None,
            });
            return;
        }

        let _ = fs::remove_file(&old_path);
        if let Err(e) = fs::rename(&exe_path, &old_path) {
            let _ = fs::remove_file(&new_path);
            let _ = tx.send(BackendEvent::UpdateApplied {
                ok: false,
                message: format!("Could not stage current exe for replacement: {e}"),
                restart_exe: None,
            });
            return;
        }

        if let Err(e) = fs::rename(&new_path, &exe_path) {
            let _ = fs::rename(&old_path, &exe_path);
            let _ = tx.send(BackendEvent::UpdateApplied {
                ok: false,
                message: format!("Could not activate new exe (rolled back): {e}"),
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

    #[test]
    fn sanitize_release_url_accepts_valid_github_https_urls() {
        let valid = "https://github.com/skyzea1/cloudrig-slint/releases/tag/v0.5.1";
        assert_eq!(sanitize_release_url(valid), valid);
    }

    #[test]
    fn sanitize_release_url_rejects_untrusted_or_malformed_urls() {
        for bad in [
            "",
            "http://github.com/skyzea1/cloudrig-slint/releases",
            "https://github.com.evil.com/skyzea1/cloudrig-slint/releases",
            "https://evil.example/releases",
            "file:///C:/Windows/System32/calc.exe",
            "javascript:alert(1)",
            "https://github.com/skyzea1/cloudrig-slint/releases&calc",
            "https://github.com/skyzea1/cloudrig-slint/releases|calc",
            "https://github.com/skyzea1/cloudrig-slint/releases^calc",
            "https://github.com/skyzea1/cloudrig-slint/releases calc",
        ] {
            assert_eq!(
                sanitize_release_url(bad),
                RELEASES_PAGE_URL,
                "expected fallback for {bad:?}"
            );
        }
    }
}
