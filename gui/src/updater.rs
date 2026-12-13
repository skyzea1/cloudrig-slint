use crate::state::{BackendEvent, UpdateInfo};
use serde::Deserialize;
use std::fs::{self, OpenOptions};
use std::io::{ErrorKind, Read, Write};
use std::path::{Path, PathBuf};
use std::process::{Command, Stdio};
use std::sync::atomic::{AtomicU64, Ordering};
use std::sync::mpsc::Sender;
use std::thread;
use std::time::{Duration, SystemTime, UNIX_EPOCH};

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
    #[cfg_attr(not(windows), allow(unused_mut))]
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
            if buf_len == 0 {
                return Err(format!(
                    "query token user size: {}",
                    std::io::Error::last_os_error()
                ));
            }
            let mut buf = vec![0u8; buf_len as usize];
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
            let token_user = &*(buf.as_ptr() as *const TokenUser);
            let mut sid_ptr: *mut u16 = null_mut();
            if ConvertSidToStringSidW(token_user.user.sid, &mut sid_ptr) == 0 || sid_ptr.is_null()
            {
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
                if GetSecurityDescriptorDacl(
                    sd,
                    &mut dacl_present,
                    &mut dacl,
                    &mut dacl_defaulted,
                ) == 0
                    || dacl_present == 0
                {
                    return Err(format!(
                        "extract DACL: {}",
                        std::io::Error::last_os_error()
                    ));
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

fn write_direct_restricted(path: &Path, contents: &str) -> Result<(), String> {
    let mut opts = OpenOptions::new();
    opts.write(true).create(true).truncate(true);
    #[cfg(unix)]
    {
        use std::os::unix::fs::OpenOptionsExt;
        opts.mode(0o600);
    }
    let mut file = opts.open(path).map_err(|e| format!("write .env: {e}"))?;
    restrict_env_permissions(path, Some(&file))?;
    file.write_all(contents.as_bytes())
        .map_err(|e| format!("write .env: {e}"))?;
    file.flush().map_err(|e| format!("flush .env: {e}"))?;
    Ok(())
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
        Some(p) if !p.as_os_str().is_empty() => p,
        _ => Path::new("."),
    };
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
    if fs::rename(&tmp, &path).is_err() {
        let _ = fs::remove_file(&tmp);
        write_direct_restricted(&path, &out)?;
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

/// Formats a `curl -K -` stdin config line carrying the GitHub Bearer token,
/// stripping CR/LF/NUL and escaping backslashes and double quotes.
pub fn format_curl_auth_config(raw_token: &str) -> Option<String> {
    let clean = sanitize_token(raw_token).replace(['\r', '\n', '\0'], "");
    if clean.is_empty() {
        return None;
    }
    let escaped = clean.replace('\\', "\\\\").replace('"', "\\\"");
    Some(format!("header = \"Authorization: Bearer {escaped}\"\n"))
}

fn build_check_update_args(url: &str, has_token: bool) -> Vec<String> {
    let mut args: Vec<String> = [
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
    ]
    .into_iter()
    .map(String::from)
    .collect();
    if has_token {
        args.push("-K".into());
        args.push("-".into());
    }
    args.push(url.into());
    args
}

fn build_apply_update_args(out_path: &str, asset_api_url: &str, has_token: bool) -> Vec<String> {
    let mut args: Vec<String> = [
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
    ]
    .into_iter()
    .map(String::from)
    .collect();
    if has_token {
        args.push("-K".into());
        args.push("-".into());
    }
    args.push("-o".into());
    args.push(out_path.into());
    args.push(asset_api_url.into());
    args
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
        let auth_cfg = format_curl_auth_config(&token);
        let url = format!("https://api.github.com/repos/{GITHUB_REPO}/releases/latest");
        let args = build_check_update_args(&url, auth_cfg.is_some());
        let mut cmd = hidden_cmd(curl_bin());
        cmd.args(&args)
            .stdout(Stdio::piped())
            .stderr(Stdio::piped());
        if auth_cfg.is_some() {
            cmd.stdin(Stdio::piped());
        } else {
            cmd.stdin(Stdio::null());
        }

        let mut info = UpdateInfo {
            release_url: RELEASES_PAGE_URL.to_string(),
            ..Default::default()
        };

        let output_res = cmd.spawn().and_then(|mut child| {
            if let Some(cfg) = &auth_cfg {
                if let Some(mut stdin) = child.stdin.take() {
                    let _ = stdin.write_all(cfg.as_bytes());
                }
            }
            child.wait_with_output()
        });

        match output_res {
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

        let auth_cfg = format_curl_auth_config(&token);
        let out_path_str = new_path.display().to_string();
        let args = build_apply_update_args(&out_path_str, &asset_api_url, auth_cfg.is_some());
        let mut cmd = hidden_cmd(curl_bin());
        cmd.args(&args);
        if auth_cfg.is_some() {
            cmd.stdin(Stdio::piped());
        } else {
            cmd.stdin(Stdio::null());
        }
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

        if let Some(cfg) = &auth_cfg {
            if let Some(mut stdin) = child.stdin.take() {
                let _ = stdin.write_all(cfg.as_bytes());
                // Drop stdin immediately so curl reads the config and starts downloading.
            }
        }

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
    use std::sync::Mutex;

    #[test]
    fn format_curl_auth_config_escapes_and_sanitizes() {
        assert_eq!(format_curl_auth_config("   \r\n "), None);
        assert_eq!(
            format_curl_auth_config("Bearer ghp_abc123\r\n"),
            Some("header = \"Authorization: Bearer ghp_abc123\"\n".to_string())
        );
        // Embedded quotes, backslashes, CR/LF must be escaped or stripped
        let tricky = "ghp_a\"b\\c\r\nd";
        let cfg = format_curl_auth_config(tricky).expect("non-empty token");
        assert_eq!(
            cfg,
            "header = \"Authorization: Bearer ghp_a\\\"b\\\\cd\"\n"
        );
        assert!(!cfg.trim_end_matches('\n').contains('\n'));
        assert!(!cfg.contains('\r'));
    }

    #[test]
    fn curl_args_never_contain_token_and_use_stdin_config() {
        let token = "ghp_super_secret_token_999";
        let check_args =
            build_check_update_args("https://api.github.com/repos/a/b/releases/latest", true);
        assert!(check_args.windows(2).any(|w| w == ["-K", "-"]));
        assert!(!check_args
            .iter()
            .any(|a| a.contains(token) || a.contains("Authorization:")));

        let apply_args = build_apply_update_args(
            "/tmp/app.new",
            "https://api.github.com/repos/a/b/releases/assets/1",
            true,
        );
        assert!(apply_args.windows(2).any(|w| w == ["-K", "-"]));
        assert!(!apply_args
            .iter()
            .any(|a| a.contains(token) || a.contains("Authorization:")));

        let no_tok_args =
            build_check_update_args("https://api.github.com/repos/a/b/releases/latest", false);
        assert!(!no_tok_args.iter().any(|a| a == "-K"));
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
    #[test]
    fn save_github_token_preserves_0600_and_ignores_predictable_tmp() {
        use std::os::unix::fs::{symlink, PermissionsExt};

        let _lock = ENV_LOCK.lock().unwrap();
        let dir = make_test_dir("perms");
        let env_path = dir.join(".env");
        fs::write(&env_path, "SUNSHINE_PASS=MARKER_SECRET\n").expect("seed .env");
        fs::set_permissions(&env_path, fs::Permissions::from_mode(0o600)).expect("chmod 0600");

        // Pre-create a predictable {path}.tmp symlink pointing to a decoy file.
        let decoy = dir.join("decoy.txt");
        fs::write(&decoy, "untouched").expect("write decoy");
        let predictable_tmp = PathBuf::from(format!("{}.tmp", env_path.display()));
        symlink(&decoy, &predictable_tmp).expect("create .env.tmp symlink");

        let _guard = EnvGuard::set(&env_path);
        save_github_token("MARKER_TOK").expect("save_github_token failed");

        let mode = fs::metadata(&env_path)
            .expect("stat .env")
            .permissions()
            .mode()
            & 0o777;
        assert_eq!(mode, 0o600, "expected .env mode 0600, got {:o}", mode);

        let content = fs::read_to_string(&env_path).expect("read .env");
        assert!(content.contains("SUNSHINE_PASS=MARKER_SECRET"));
        assert!(content.contains("GITHUB_TOKEN=MARKER_TOK"));

        let decoy_content = fs::read_to_string(&decoy).expect("read decoy");
        assert_eq!(decoy_content, "untouched", "predictable .tmp symlink was followed");

        let _ = fs::remove_dir_all(&dir);
    }

    #[cfg(unix)]
    #[test]
    fn write_direct_restricted_tightens_loose_permissions() {
        use std::os::unix::fs::PermissionsExt;

        let dir = make_test_dir("direct");
        let env_path = dir.join(".env");
        fs::write(&env_path, "OLD=1\n").expect("seed loose .env");
        fs::set_permissions(&env_path, fs::Permissions::from_mode(0o644)).expect("chmod 0644");

        write_direct_restricted(&env_path, "GITHUB_TOKEN=DIRECT_TOK\n")
            .expect("write_direct_restricted failed");

        let mode = fs::metadata(&env_path)
            .expect("stat .env")
            .permissions()
            .mode()
            & 0o777;
        assert_eq!(mode, 0o600, "expected mode 0600 after direct write, got {:o}", mode);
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
}
