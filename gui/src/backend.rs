use crate::state::{
    BackendEvent, BackendSource, ClipboardCopyKind, ContractPayload, ErrorRecovery, NdjsonEvent,
    PreflightReport, Provider, SessionPhase, StructuredError, EXPECTED_EVENTS_VERSION,
};
#[cfg(any(all(windows, has_bundled_backend), test))]
use sha2::{Digest, Sha256};
use std::collections::VecDeque;
#[cfg(any(windows, test))]
use std::ffi::OsString;
use std::io::{BufRead, BufReader, Read, Write};
use std::path::{Path, PathBuf};
use std::process::{Child, Command, ExitStatus, Output, Stdio};
use std::sync::atomic::{AtomicBool, Ordering};
use std::sync::mpsc::Sender;
use std::sync::{Arc, Mutex, OnceLock};
use std::thread;
use std::time::{Duration, Instant};

#[cfg(windows)]
use std::os::windows::process::CommandExt;

#[cfg(windows)]
const CREATE_NO_WINDOW: u32 = 0x0800_0000;
#[cfg(windows)]
const CREATE_NEW_CONSOLE: u32 = 0x0000_0010;
#[cfg(windows)]
const AWS_CONFIGURE_RAW_ARG: &str = r#"/K ""%CLOUDRIG_AWS_BIN%" configure""#;

/// Bounded timeout for long-running backend actions (VM provisioning, snapshots, etc.).
const ACTION_TIMEOUT: Duration = Duration::from_secs(20 * 60);
/// Bounded boot-readiness timeout for `open` sessions before Moonlight launches.
/// Disarmed as soon as the NDJSON stream reports the streaming phase.
const SESSION_BOOT_TIMEOUT: Duration = Duration::from_secs(10 * 60);
/// Bounded timeout for short JSON query commands (status, discover, quota, config, etc.).
const JSON_CMD_TIMEOUT: Duration = Duration::from_secs(60);
const CHILD_WAIT_POLL_INTERVAL: Duration = Duration::from_millis(25);

fn configured_action_timeout() -> Duration {
    std::env::var("CLOUDRIG_ACTION_TIMEOUT_SECS")
        .ok()
        .and_then(|v| v.trim().parse::<u64>().ok())
        .filter(|&secs| secs > 0)
        .map(Duration::from_secs)
        .unwrap_or(ACTION_TIMEOUT)
}

fn configured_session_boot_timeout() -> Duration {
    std::env::var("CLOUDRIG_SESSION_BOOT_TIMEOUT_SECS")
        .ok()
        .and_then(|v| v.trim().parse::<u64>().ok())
        .filter(|&secs| secs > 0)
        .map(Duration::from_secs)
        .unwrap_or(SESSION_BOOT_TIMEOUT)
}

/// Tracks an active backend CLI subprocess so the GUI can cancel a slow boot
/// wait cleanly without leaving orphaned background processes.
#[derive(Default)]
pub struct ActiveProcess {
    pid: Mutex<Option<u32>>,
    cancelled: AtomicBool,
}

impl ActiveProcess {
    pub fn new() -> Arc<Self> {
        Arc::new(Self::default())
    }

    pub fn set_pid(&self, pid: u32) {
        let should_kill = if let Ok(mut guard) = self.pid.lock() {
            if self.is_cancelled() {
                true
            } else {
                *guard = Some(pid);
                false
            }
        } else {
            self.is_cancelled()
        };
        if should_kill {
            kill_process_tree(pid);
        }
    }

    pub fn is_cancelled(&self) -> bool {
        self.cancelled.load(Ordering::SeqCst)
    }

    pub fn cancel(&self) {
        self.cancelled.store(true, Ordering::SeqCst);
        let pid = self.pid.lock().ok().and_then(|mut guard| guard.take());
        if let Some(pid) = pid {
            thread::spawn(move || {
                kill_process_tree(pid);
            });
        }
    }
}

fn kill_process_tree(pid: u32) {
    #[cfg(windows)]
    {
        if let Ok(taskkill) = crate::sysbin::resolve_system_binary("taskkill.exe") {
            let mut cmd = hidden_command(&taskkill);
            cmd.args(["/PID", &pid.to_string(), "/T", "/F"]);
            let _ = cmd.stdout(Stdio::null()).stderr(Stdio::null()).status();
        }
    }
    #[cfg(not(windows))]
    {
        if let Ok(kill_bin) = crate::sysbin::resolve_system_binary("kill") {
            let _ = Command::new(&kill_bin)
                .args(["-TERM", &pid.to_string()])
                .stdout(Stdio::null())
                .stderr(Stdio::null())
                .status();
        }
    }
}

#[cfg_attr(not(any(all(windows, has_bundled_backend), test)), allow(dead_code))]
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum BackendExtractStage {
    EmptyPayload,
    CreateDir,
    WriteTemp,
    Rename,
}

impl BackendExtractStage {
    pub fn as_str(self) -> &'static str {
        match self {
            Self::EmptyPayload => "empty_payload",
            Self::CreateDir => "create_dir",
            Self::WriteTemp => "write_temp",
            Self::Rename => "rename",
        }
    }
}

#[derive(Debug)]
pub struct BackendExtractError {
    pub stage: BackendExtractStage,
    pub target_path: PathBuf,
    pub source: std::io::Error,
}

impl std::fmt::Display for BackendExtractError {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        write!(
            f,
            "stage={} path={} error={}",
            self.stage.as_str(),
            self.target_path.display(),
            self.source
        )
    }
}

impl std::error::Error for BackendExtractError {
    fn source(&self) -> Option<&(dyn std::error::Error + 'static)> {
        Some(&self.source)
    }
}

#[derive(Debug)]
struct BackendResolution {
    path: PathBuf,
    source: BackendSource,
    extract_error: Option<BackendExtractError>,
}

static BACKEND_RESOLUTION: Mutex<Option<(PathBuf, BackendSource)>> = Mutex::new(None);

#[cfg(all(windows, has_bundled_backend))]
static EMBEDDED_BACKEND: &[u8] = include_bytes!("../assets/cloudrig.exe");

#[cfg(all(windows, has_bundled_backend))]
static EMBEDDED_BACKEND_SHA256: std::sync::OnceLock<[u8; 32]> = std::sync::OnceLock::new();

fn hidden_command(program: &Path) -> Command {
    let mut cmd = Command::new(program);
    cmd.env("CLOUDRIG_ENV", crate::updater::env_file_path());
    #[cfg(windows)]
    cmd.creation_flags(CREATE_NO_WINDOW);
    cmd
}

#[cfg(any(all(windows, has_bundled_backend), test))]
fn sha256_bytes(bytes: &[u8]) -> [u8; 32] {
    let mut hasher = Sha256::new();
    hasher.update(bytes);
    hasher.finalize().into()
}

#[cfg(all(windows, has_bundled_backend))]
fn embedded_backend_sha256() -> [u8; 32] {
    *EMBEDDED_BACKEND_SHA256.get_or_init(|| sha256_bytes(EMBEDDED_BACKEND))
}

#[cfg(any(all(windows, has_bundled_backend), test))]
fn file_matches_sha256(path: &Path, expected_len: u64, expected_digest: &[u8; 32]) -> bool {
    let meta = match std::fs::metadata(path) {
        Ok(m) if m.is_file() && m.len() == expected_len => m,
        _ => return false,
    };
    let _ = meta;
    let mut file = match std::fs::File::open(path) {
        Ok(f) => f,
        Err(_) => return false,
    };
    let mut hasher = Sha256::new();
    let mut buf = [0u8; 64 * 1024];
    loop {
        match file.read(&mut buf) {
            Ok(0) => break,
            Ok(n) => hasher.update(&buf[..n]),
            Err(_) => return false,
        }
    }
    hasher.finalize().as_slice() == expected_digest.as_slice()
}

#[cfg(any(all(windows, has_bundled_backend), test))]
fn extract_backend_to_dir_with_digest(
    dir: &Path,
    version: &str,
    bytes: &[u8],
    expected_digest: [u8; 32],
) -> Result<PathBuf, BackendExtractError> {
    use std::sync::atomic::{AtomicU64, Ordering};

    static TMP_COUNTER: AtomicU64 = AtomicU64::new(0);

    let target_name = format!("cloudrig-{version}.exe");
    let target = dir.join(&target_name);

    if bytes.is_empty() {
        return Err(BackendExtractError {
            stage: BackendExtractStage::EmptyPayload,
            target_path: target,
            source: std::io::Error::new(
                std::io::ErrorKind::InvalidData,
                "embedded backend payload is empty",
            ),
        });
    }

    std::fs::create_dir_all(dir).map_err(|source| BackendExtractError {
        stage: BackendExtractStage::CreateDir,
        target_path: dir.to_path_buf(),
        source,
    })?;

    let expected_len = bytes.len() as u64;

    if !file_matches_sha256(&target, expected_len, &expected_digest) {
        let seq = TMP_COUNTER.fetch_add(1, Ordering::Relaxed);
        let tmp_path = dir.join(format!(
            ".cloudrig-{version}.exe.tmp.{}.{seq}",
            std::process::id()
        ));

        let write_res = std::fs::File::create(&tmp_path).and_then(|mut f| {
            f.write_all(bytes)?;
            f.flush()
        });
        if let Err(source) = write_res {
            let _ = std::fs::remove_file(&tmp_path);
            return Err(BackendExtractError {
                stage: BackendExtractStage::WriteTemp,
                target_path: tmp_path,
                source,
            });
        }

        if let Err(replace_err) = crate::updater::replace_file_atomic(&tmp_path, &target) {
            let _ = std::fs::remove_file(&tmp_path);
            // Another GUI instance may have raced and extracted the exact same version.
            if !file_matches_sha256(&target, expected_len, &expected_digest) {
                return Err(BackendExtractError {
                    stage: BackendExtractStage::Rename,
                    target_path: target,
                    source: std::io::Error::other(replace_err),
                });
            }
        }
    }

    // Best-effort pruning of older versioned binaries; ignore locked-file errors on Windows.
    let target_name_lower = target_name.to_ascii_lowercase();
    if let Ok(entries) = std::fs::read_dir(dir) {
        for entry in entries.flatten() {
            let file_name = entry.file_name();
            if let Some(name) = file_name.to_str() {
                let lower = name.to_ascii_lowercase();
                if lower.starts_with("cloudrig-")
                    && lower.ends_with(".exe")
                    && lower != target_name_lower
                {
                    let _ = std::fs::remove_file(entry.path());
                }
            }
        }
    }

    Ok(target)
}

#[cfg(test)]
fn extract_backend_to_dir(
    dir: &Path,
    version: &str,
    bytes: &[u8],
) -> Result<PathBuf, BackendExtractError> {
    let expected_digest = sha256_bytes(bytes);
    extract_backend_to_dir_with_digest(dir, version, bytes, expected_digest)
}

#[cfg(all(windows, has_bundled_backend))]
fn extract_embedded_backend() -> Result<PathBuf, BackendExtractError> {
    let base = std::env::var_os("LOCALAPPDATA")
        .map(PathBuf::from)
        .unwrap_or_else(std::env::temp_dir);
    let dir = base.join("CloudRig").join("bin");
    extract_backend_to_dir_with_digest(
        &dir,
        crate::APP_VERSION,
        EMBEDDED_BACKEND,
        embedded_backend_sha256(),
    )
}

#[cfg(test)]
static TEST_BACKEND_OVERRIDE: std::sync::Mutex<Option<PathBuf>> = std::sync::Mutex::new(None);

#[cfg(test)]
pub fn set_test_backend_override(path: Option<PathBuf>) {
    *TEST_BACKEND_OVERRIDE.lock().unwrap() = path;
}

fn backend_path_from_env_value(val: Option<std::ffi::OsString>) -> Option<PathBuf> {
    let raw = val?;
    match raw.to_str() {
        Some(s) => {
            let trimmed = s.trim();
            if trimmed.is_empty() {
                None
            } else {
                Some(PathBuf::from(trimmed))
            }
        }
        None => {
            if raw.is_empty() {
                None
            } else {
                Some(PathBuf::from(raw))
            }
        }
    }
}

fn resolve_backend_with<F>(
    env_override: Option<PathBuf>,
    exe_dir: Option<&Path>,
    extract_bundled: Option<F>,
    bin_name: &str,
) -> BackendResolution
where
    F: FnOnce() -> Result<PathBuf, BackendExtractError>,
{
    if let Some(override_path) = env_override {
        return BackendResolution {
            path: override_path,
            source: BackendSource::EnvOverride,
            extract_error: None,
        };
    }

    if let Some(extract_fn) = extract_bundled {
        return match extract_fn() {
            Ok(extracted) => BackendResolution {
                path: extracted,
                source: BackendSource::Embedded,
                extract_error: None,
            },
            Err(err) => BackendResolution {
                path: err.target_path.clone(),
                source: BackendSource::Embedded,
                extract_error: Some(err),
            },
        };
    }

    if let Some(dir) = exe_dir {
        let sibling = dir.join(bin_name);
        if sibling.exists() {
            return BackendResolution {
                path: sibling,
                source: BackendSource::Sibling,
                extract_error: None,
            };
        }
    }

    BackendResolution {
        path: PathBuf::from(bin_name),
        source: BackendSource::PathLookup,
        extract_error: None,
    }
}

fn resolve_backend_path() -> BackendResolution {
    let env_override = backend_path_from_env_value(std::env::var_os("CLOUDRIG_BACKEND_PATH"));
    let current_exe = std::env::current_exe().ok();
    let exe_dir = current_exe.as_deref().and_then(Path::parent);
    let bin_name = if cfg!(windows) {
        "cloudrig.exe"
    } else {
        "cloudrig"
    };

    #[cfg(all(windows, has_bundled_backend))]
    {
        resolve_backend_with(
            env_override,
            exe_dir,
            Some(extract_embedded_backend),
            bin_name,
        )
    }

    #[cfg(not(all(windows, has_bundled_backend)))]
    {
        resolve_backend_with(
            env_override,
            exe_dir,
            None::<fn() -> Result<PathBuf, BackendExtractError>>,
            bin_name,
        )
    }
}

#[cfg(test)]
fn probe_backend(bin: &Path) -> bool {
    hidden_command(bin)
        .arg("--version")
        .stdout(Stdio::null())
        .stderr(Stdio::null())
        .status()
        .map(|s| s.success())
        .unwrap_or(false)
}

/// Clears any cached backend path so the next check or retry re-extracts and re-probes.
pub fn reset_backend_cache() {
    let mut guard = BACKEND_RESOLUTION.lock().unwrap_or_else(|e| e.into_inner());
    *guard = None;
}

fn cache_verified_backend(bin: PathBuf, source: BackendSource) {
    #[cfg(test)]
    let is_override = TEST_BACKEND_OVERRIDE
        .lock()
        .unwrap_or_else(|e| e.into_inner())
        .is_some();
    #[cfg(not(test))]
    let is_override = false;

    if !is_override {
        let mut guard = BACKEND_RESOLUTION.lock().unwrap_or_else(|e| e.into_inner());
        *guard = Some((bin, source));
    }
}

pub fn find_backend() -> PathBuf {
    #[cfg(test)]
    if let Some(override_path) = TEST_BACKEND_OVERRIDE.lock().unwrap().clone() {
        return override_path;
    }
    if let Some((cached, _)) = BACKEND_RESOLUTION
        .lock()
        .unwrap_or_else(|e| e.into_inner())
        .clone()
    {
        return cached;
    }
    resolve_backend_path().path
}

/// Bounded timeout for the startup `--contract` handshake.
const CONTRACT_HANDSHAKE_TIMEOUT: Duration = Duration::from_secs(10);

fn is_missing_binary_spawn_error(err: &str) -> bool {
    let lower = err.to_ascii_lowercase();
    lower.contains("not found")
        || lower.contains("no such file")
        || lower.contains("os error 2")
        || lower.contains("os error 3")
        || lower.contains("cannot find the file")
        || lower.contains("cannot find the path")
}

pub fn check_backend_contract(bin: &Path) -> Result<ContractPayload, String> {
    let mut cmd = hidden_command(bin);
    cmd.arg("--contract");
    let out = match run_command_with_timeout(cmd, CONTRACT_HANDSHAKE_TIMEOUT) {
        Ok(out) => out,
        Err(err) => {
            if is_missing_binary_spawn_error(&err) {
                return Err(
                    "Backend binary (cloudrig.exe) not found next to GUI or on PATH.".to_string(),
                );
            }
            return Err(format!(
                "Failed to run backend contract handshake ({}): {err}",
                bin.display()
            ));
        }
    };
    if !out.status.success() {
        let stderr = String::from_utf8_lossy(&out.stderr).trim().to_string();
        let clean = extract_clean_stderr(&stderr);
        let detail = if clean.is_empty() {
            format!("exit status {}", out.status)
        } else {
            clean
        };
        return Err(format!(
            "Incompatible cloudrig CLI binary ({}): `--contract` failed ({detail}). Rebuild or reinstall matching CLI and GUI binaries.",
            bin.display()
        ));
    }
    let stdout = String::from_utf8_lossy(&out.stdout);
    let contract: ContractPayload = serde_json::from_str(stdout.trim()).map_err(|e| {
        format!(
            "Incompatible cloudrig CLI binary ({}): invalid `--contract` JSON (expected events_version={EXPECTED_EVENTS_VERSION}): {e}",
            bin.display()
        )
    })?;
    if contract.events_version != EXPECTED_EVENTS_VERSION {
        return Err(format!(
            "Incompatible cloudrig CLI binary ({}): events_version={} does not match GUI expected events_version={EXPECTED_EVENTS_VERSION}. Rebuild or reinstall matching CLI and GUI binaries.",
            bin.display(),
            contract.events_version
        ));
    }
    Ok(contract)
}

pub fn check_backend_async(tx: Sender<BackendEvent>) {
    thread::spawn(move || {
        #[cfg(test)]
        if let Some(override_path) = TEST_BACKEND_OVERRIDE.lock().unwrap().clone() {
            let bin_path = override_path.display().to_string();
            let (available, error) = match check_backend_contract(&override_path) {
                Ok(_) => (true, None),
                Err(err) => (false, Some(err)),
            };
            let _ = tx.send(BackendEvent::BackendChecked {
                available,
                bin_path,
                source: BackendSource::EnvOverride,
                extract_error: None,
                error,
            });
            return;
        }

        let (path, source, extract_error) = if let Some((cached_path, cached_source)) =
            BACKEND_RESOLUTION
                .lock()
                .unwrap_or_else(|e| e.into_inner())
                .clone()
        {
            (cached_path, cached_source, None)
        } else {
            let res = resolve_backend_path();
            (res.path, res.source, res.extract_error)
        };

        let bin_path = path.display().to_string();
        if let Some(err) = extract_error {
            reset_backend_cache();
            let _ = tx.send(BackendEvent::BackendChecked {
                available: false,
                bin_path,
                source,
                extract_error: Some(err.to_string()),
                error: None,
            });
            return;
        }

        let (available, error) = match check_backend_contract(&path) {
            Ok(_) => (true, None),
            Err(err) => (false, Some(err)),
        };
        if available {
            cache_verified_backend(path, source);
        } else {
            reset_backend_cache();
        }
        let _ = tx.send(BackendEvent::BackendChecked {
            available,
            bin_path,
            source,
            extract_error: None,
            error,
        });
    });
}

/// Resets the cached backend path, re-resolves/re-extracts, and re-probes asynchronously.
pub fn retry_backend_async(tx: Sender<BackendEvent>) {
    reset_backend_cache();
    check_backend_async(tx);
}
pub fn copy_text_to_clipboard(text: &str) -> Result<(), String> {
    #[cfg(windows)]
    {
        let clip_path = crate::sysbin::resolve_system_binary("clip.exe")
            .map_err(|e| format!("failed to locate trusted clip.exe: {e}"))?;
        let mut cmd = hidden_command(&clip_path);
        cmd.stdin(Stdio::piped())
            .stdout(Stdio::null())
            .stderr(Stdio::piped());
        let mut child = cmd
            .spawn()
            .map_err(|e| format!("failed to launch clip.exe: {e}"))?;
        if let Some(mut stdin) = child.stdin.take() {
            stdin
                .write_all(text.as_bytes())
                .map_err(|e| format!("failed to write to clipboard: {e}"))?;
        }
        let out = child
            .wait_with_output()
            .map_err(|e| format!("clip.exe wait failed: {e}"))?;
        if out.status.success() {
            Ok(())
        } else {
            Err(format!(
                "clip.exe exited with {}: {}",
                out.status,
                String::from_utf8_lossy(&out.stderr).trim()
            ))
        }
    }
    #[cfg(not(windows))]
    {
        for (bin, args) in [
            ("wl-copy", &[][..]),
            ("xclip", &["-selection", "clipboard"][..]),
            ("pbcopy", &[][..]),
        ] {
            let Ok(bin_path) = crate::sysbin::resolve_system_binary(bin) else {
                continue;
            };
            if let Ok(mut child) = Command::new(&bin_path)
                .args(args)
                .stdin(Stdio::piped())
                .stdout(Stdio::null())
                .stderr(Stdio::null())
                .spawn()
            {
                if let Some(mut stdin) = child.stdin.take() {
                    let _ = stdin.write_all(text.as_bytes());
                }
                if let Ok(st) = child.wait() {
                    if st.success() {
                        return Ok(());
                    }
                }
            }
        }
        Err("no clipboard utility found (wl-copy, xclip, or pbcopy)".into())
    }
}

pub fn copy_text_to_clipboard_async(
    tx: Sender<BackendEvent>,
    text: String,
    line_count: usize,
    kind: ClipboardCopyKind,
) {
    thread::spawn(move || match copy_text_to_clipboard(&text) {
        Ok(()) => {
            let _ = tx.send(BackendEvent::ClipboardCopied {
                kind,
                ok: true,
                line_count,
                error: None,
            });
        }
        Err(err) => {
            let _ = tx.send(BackendEvent::ClipboardCopied {
                kind,
                ok: false,
                line_count,
                error: Some(err),
            });
        }
    });
}

pub fn copy_labeled_text_to_clipboard_async(
    tx: Sender<BackendEvent>,
    text: String,
    label: impl Into<String>,
) {
    let label = label.into();
    thread::spawn(move || match copy_text_to_clipboard(&text) {
        Ok(()) => {
            let _ = tx.send(BackendEvent::TextCopied {
                label,
                ok: true,
                error: None,
            });
        }
        Err(err) => {
            let _ = tx.send(BackendEvent::TextCopied {
                label,
                ok: false,
                error: Some(err),
            });
        }
    });
}

pub(crate) fn validate_https_url(url: &str) -> Option<&str> {
    let rest = url.strip_prefix("https://")?;
    let authority = rest.split(['/', '?', '#']).next().unwrap_or("");
    if authority.is_empty() || authority.contains('@') {
        return None;
    }
    let host = authority.split(':').next().unwrap_or("");
    if host.is_empty() {
        return None;
    }
    if url.chars().any(|c| {
        c.is_control()
            || c.is_whitespace()
            || matches!(
                c,
                '"' | '\'' | '&' | '|' | '^' | '%' | '<' | '>' | '`' | ';'
            )
    }) {
        return None;
    }
    Some(url)
}

#[cfg(windows)]
mod win_shell {
    use std::ffi::c_void;
    use std::ptr;

    const SW_SHOWNORMAL: i32 = 1;

    #[link(name = "shell32")]
    extern "system" {
        fn ShellExecuteW(
            hwnd: *mut c_void,
            lp_operation: *const u16,
            lp_file: *const u16,
            lp_parameters: *const u16,
            lp_directory: *const u16,
            n_show_cmd: i32,
        ) -> isize;
    }

    fn to_wide_null(s: &str) -> Vec<u16> {
        s.encode_utf16().chain(std::iter::once(0)).collect()
    }

    pub fn open_https_url(url: &str) -> bool {
        let operation = to_wide_null("open");
        let target = to_wide_null(url);
        // SAFETY: `operation` and `target` are valid NUL-terminated UTF-16 buffers
        // that remain alive for the duration of the `ShellExecuteW` call.
        let result = unsafe {
            ShellExecuteW(
                ptr::null_mut(),
                operation.as_ptr(),
                target.as_ptr(),
                ptr::null(),
                ptr::null(),
                SW_SHOWNORMAL,
            )
        };
        result > 32
    }
}

pub(crate) fn open_url_checked(url: &str) -> Result<(), String> {
    let valid_url =
        validate_https_url(url).ok_or_else(|| "refusing to open invalid HTTPS URL".to_string())?;
    #[cfg(windows)]
    {
        if win_shell::open_https_url(valid_url) {
            Ok(())
        } else {
            Err("Windows ShellExecuteW failed to open the default browser".into())
        }
    }
    #[cfg(not(windows))]
    {
        let xdg_open = crate::sysbin::resolve_system_binary("xdg-open")
            .map_err(|e| format!("failed to locate trusted xdg-open: {e}"))?;
        Command::new(xdg_open)
            .arg(valid_url)
            .spawn()
            .map(|_| ())
            .map_err(|e| format!("failed to launch browser via xdg-open: {e}"))
    }
}

pub fn open_url(url: &str) {
    let _ = open_url_checked(url);
}

fn is_valid_dns_label(label: &str) -> bool {
    if label.is_empty() || label.len() > 63 {
        return false;
    }
    if label.starts_with('-') || label.ends_with('-') {
        return false;
    }
    label
        .bytes()
        .all(|b| b.is_ascii_lowercase() || b.is_ascii_digit() || b == b'-')
}

fn is_numeric_or_hex_label(label: &str) -> bool {
    if label.is_empty() {
        return false;
    }
    if label.bytes().all(|b| b.is_ascii_digit()) {
        return true;
    }
    if let Some(hex) = label.strip_prefix("0x") {
        return !hex.is_empty()
            && hex
                .bytes()
                .all(|b| b.is_ascii_digit() || (b'a'..=b'f').contains(&b));
    }
    false
}

fn is_private_or_tailscale_ip(ip: std::net::IpAddr) -> bool {
    match ip {
        std::net::IpAddr::V4(v4) => {
            let o = v4.octets();
            let is_tailscale_cgnat = o[0] == 100 && (o[1] & 0xC0) == 64;
            v4.is_loopback() || v4.is_private() || v4.is_link_local() || is_tailscale_cgnat
        }
        std::net::IpAddr::V6(v6) => {
            let seg = v6.segments();
            let is_unique_local = (seg[0] & 0xFE00) == 0xFC00; // includes Tailscale fd7a:115c:a1e0::/48
            let is_link_local = (seg[0] & 0xFFC0) == 0xFE80;
            v6.is_loopback() || is_unique_local || is_link_local
        }
    }
}

/// Strictly validates a remote host (IPv4, IPv6, or DNS hostname) before passing
/// it to `mstsc.exe`, `ssh`, or `ShellExecuteW`, rejecting whitespace, control
/// characters, shell metacharacters, and leading dashes.
pub fn validate_remote_host(host: &str) -> Result<String, String> {
    let trimmed = host.trim();
    if trimmed.is_empty() {
        return Err("host address is empty".into());
    }
    if trimmed.starts_with('-') {
        return Err(format!("invalid host '{trimmed}': must not start with '-'"));
    }
    if trimmed.chars().any(|c| {
        c.is_control()
            || c.is_whitespace()
            || matches!(
                c,
                '"' | '\''
                    | '&'
                    | '|'
                    | '^'
                    | '%'
                    | '<'
                    | '>'
                    | '`'
                    | ';'
                    | '$'
                    | '('
                    | ')'
                    | '!'
                    | '\\'
                    | '/'
                    | '?'
                    | '#'
                    | '@'
                    | '*'
                    | '~'
            )
    }) {
        return Err(format!(
            "invalid host '{trimmed}': contains disallowed characters"
        ));
    }

    if trimmed.starts_with('[') || trimmed.ends_with(']') {
        let Some(inner) = trimmed.strip_prefix('[').and_then(|s| s.strip_suffix(']')) else {
            return Err(format!("invalid IPv6 host '{trimmed}'"));
        };
        let ip: std::net::Ipv6Addr = inner
            .parse()
            .map_err(|_| format!("invalid IPv6 host '{trimmed}'"))?;
        return Ok(ip.to_string());
    }
    if trimmed.contains(['[', ']']) {
        return Err(format!("invalid host '{trimmed}'"));
    }

    if let Ok(ip) = trimmed.parse::<std::net::IpAddr>() {
        return Ok(ip.to_string());
    }

    if trimmed.contains(':') || trimmed.starts_with('.') || trimmed.ends_with('.') {
        return Err(format!("invalid hostname '{trimmed}'"));
    }

    let lower = trimmed.to_ascii_lowercase();
    if lower.len() > 253 {
        return Err(format!("hostname '{trimmed}' is too long"));
    }
    let labels: Vec<&str> = lower.split('.').collect();
    if labels.iter().any(|l| !is_valid_dns_label(l)) {
        return Err(format!("invalid hostname '{trimmed}'"));
    }
    if labels.len() == 1 && is_numeric_or_hex_label(labels[0]) {
        return Err(format!("invalid hostname '{trimmed}'"));
    }
    Ok(lower)
}

/// Validates that `host` is a strict Tailscale, private LAN, or loopback address
/// (mirroring `internal/stream/pair.go:parsePrivateOrTailscaleHost`).
pub fn validate_private_or_tailscale_host(host: &str) -> Result<String, String> {
    let clean = validate_remote_host(host)?;
    if let Ok(ip) = clean.parse::<std::net::IpAddr>() {
        if is_private_or_tailscale_ip(ip) {
            return Ok(clean);
        }
        return Err(format!(
            "refusing to connect over public IP '{clean}'; wait for Tailscale IP (100.x) or connect over private LAN"
        ));
    }
    let is_private_name = clean == "localhost"
        || clean.ends_with(".ts.net")
        || clean.ends_with(".local")
        || clean.ends_with(".lan")
        || !clean.contains('.');
    if is_private_name {
        Ok(clean)
    } else {
        Err(format!(
            "refusing to connect to public host '{clean}'; use a Tailscale IP/MagicDNS name or private LAN host"
        ))
    }
}

fn format_host_for_endpoint(clean_host: &str) -> String {
    if clean_host.contains(':') {
        format!("[{clean_host}]")
    } else {
        clean_host.to_string()
    }
}

pub(crate) fn build_rdp_args(host: &str) -> Result<Vec<String>, String> {
    let clean = validate_private_or_tailscale_host(host)?;
    Ok(vec![format!("/v:{}", format_host_for_endpoint(&clean))])
}

pub fn launch_rdp(host: &str) -> Result<String, String> {
    let clean = validate_private_or_tailscale_host(host)?;
    let args = build_rdp_args(&clean)?;
    #[cfg(windows)]
    {
        let mstsc_path = crate::sysbin::resolve_system_binary("mstsc.exe")
            .map_err(|e| format!("failed to locate trusted mstsc.exe: {e}"))?;
        Command::new(&mstsc_path)
            .args(&args)
            .spawn()
            .map_err(|e| format!("failed to launch mstsc.exe: {e}"))?;
        Ok(clean)
    }
    #[cfg(not(windows))]
    {
        let _ = args;
        Err("Remote Desktop (mstsc.exe) launch is only supported on Windows".into())
    }
}

pub(crate) fn build_ssh_target(host: &str, windows_mode: bool) -> Result<String, String> {
    let clean = validate_remote_host(host)?;
    let user = if windows_mode {
        "Administrator"
    } else {
        "gamer"
    };
    Ok(format!("{user}@{clean}"))
}

#[cfg(any(windows, test))]
pub(crate) fn build_windows_ssh_terminal_specs(target: &str) -> [(&'static str, Vec<String>); 2] {
    [
        (
            "wt.exe",
            vec![
                "new-tab".into(),
                "--".into(),
                "ssh".into(),
                "-o".into(),
                "StrictHostKeyChecking=accept-new".into(),
                target.into(),
            ],
        ),
        (
            "cmd.exe",
            vec![
                "/K".into(),
                "ssh".into(),
                "-o".into(),
                "StrictHostKeyChecking=accept-new".into(),
                target.into(),
            ],
        ),
    ]
}

pub fn launch_ssh_terminal(host: &str, windows_mode: bool) -> Result<String, String> {
    let target = build_ssh_target(host, windows_mode)?;
    #[cfg(windows)]
    {
        let specs = build_windows_ssh_terminal_specs(&target);
        if Command::new(specs[0].0).args(&specs[0].1).spawn().is_ok() {
            return Ok(target);
        }
        let cmd_path = crate::sysbin::resolve_system_binary(specs[1].0)
            .map_err(|e| format!("failed to locate trusted cmd.exe: {e}"))?;
        let mut fallback = Command::new(&cmd_path);
        fallback.args(&specs[1].1);
        fallback.creation_flags(CREATE_NEW_CONSOLE);
        fallback
            .spawn()
            .map_err(|e| format!("failed to launch SSH terminal (wt.exe / cmd.exe): {e}"))?;
        Ok(target)
    }
    #[cfg(not(windows))]
    {
        for (term, args) in [
            (
                "x-terminal-emulator",
                vec![
                    "-e",
                    "ssh",
                    "-o",
                    "StrictHostKeyChecking=accept-new",
                    &target,
                ],
            ),
            (
                "gnome-terminal",
                vec![
                    "--",
                    "ssh",
                    "-o",
                    "StrictHostKeyChecking=accept-new",
                    &target,
                ],
            ),
            (
                "konsole",
                vec![
                    "-e",
                    "ssh",
                    "-o",
                    "StrictHostKeyChecking=accept-new",
                    &target,
                ],
            ),
            (
                "xterm",
                vec![
                    "-e",
                    "ssh",
                    "-o",
                    "StrictHostKeyChecking=accept-new",
                    &target,
                ],
            ),
        ] {
            let Ok(term_path) = crate::sysbin::resolve_system_binary(term) else {
                continue;
            };
            if Command::new(&term_path).args(&args).spawn().is_ok() {
                return Ok(target.clone());
            }
        }
        Err(format!(
            "no interactive terminal emulator found to run `ssh {target}`"
        ))
    }
}

pub(crate) fn build_sunshine_web_ui_url(host: &str) -> Result<String, String> {
    let clean = validate_private_or_tailscale_host(host)?;
    let url = format!("https://{}:47990", format_host_for_endpoint(&clean));
    if validate_https_url(&url).is_none() {
        return Err(format!("invalid Sunshine web UI URL for host '{clean}'"));
    }
    Ok(url)
}

pub fn open_sunshine_web_ui(host: &str) -> Result<String, String> {
    let url = build_sunshine_web_ui_url(host)?;
    open_url_checked(&url)?;
    Ok(url)
}

const WINGET_LOG_RING_CAP: usize = 30;

#[derive(Debug, Clone, PartialEq, Eq)]
enum WingetExitOutcome {
    Installed,
    AlreadyInstalled,
    RebootRequired,
    Cancelled,
    PackageNotFound,
    Failed { code: Option<u32> },
}

fn classify_winget_exit_code(code: Option<i32>) -> WingetExitOutcome {
    let Some(raw) = code else {
        return WingetExitOutcome::Failed { code: None };
    };
    match raw as u32 {
        0 => WingetExitOutcome::Installed,
        // APPINSTALLER_CLI_ERROR_UPDATE_NOT_APPLICABLE / PACKAGE_ALREADY_INSTALLED
        0x8A15_002B | 0x8A15_0011 => WingetExitOutcome::AlreadyInstalled,
        // ERROR_SUCCESS_REBOOT_REQUIRED / ERROR_SUCCESS_REBOOT_INITIATED
        3010 | 1641 => WingetExitOutcome::RebootRequired,
        // APPINSTALLER_CLI_ERROR_INSTALLER_ABORTED / ERROR_INSTALL_USEREXIT / ERROR_CANCELLED
        0x8A15_0048 | 1602 | 1223 => WingetExitOutcome::Cancelled,
        // APPINSTALLER_CLI_ERROR_NO_APPLICATIONS_FOUND
        0x8A15_0014 => WingetExitOutcome::PackageNotFound,
        other => WingetExitOutcome::Failed { code: Some(other) },
    }
}

fn drain_utf8_bytes(buf: &mut Vec<u8>, out: &mut String) {
    loop {
        match std::str::from_utf8(buf) {
            Ok(valid) => {
                out.push_str(valid);
                buf.clear();
                break;
            }
            Err(err) => {
                let valid_up_to = err.valid_up_to();
                if valid_up_to > 0 {
                    if let Ok(valid) = std::str::from_utf8(&buf[..valid_up_to]) {
                        out.push_str(valid);
                    }
                }
                match err.error_len() {
                    Some(invalid_len) => {
                        out.push(char::REPLACEMENT_CHARACTER);
                        buf.drain(..valid_up_to + invalid_len);
                    }
                    None => {
                        if valid_up_to > 0 {
                            buf.drain(..valid_up_to);
                        }
                        break;
                    }
                }
            }
        }
    }
}

fn flush_utf8_bytes(buf: &mut Vec<u8>, out: &mut String) {
    if !buf.is_empty() {
        out.push_str(&String::from_utf8_lossy(buf));
        buf.clear();
    }
}

fn push_winget_log_line(ring: &mut VecDeque<String>, line: String, cap: usize) -> bool {
    if ring.back().map(String::as_str) == Some(line.as_str()) {
        return false;
    }
    if cap > 0 && ring.len() >= cap {
        ring.pop_front();
    }
    if cap > 0 {
        ring.push_back(line);
    }
    true
}

fn strip_ansi_codes(input: &str) -> String {
    let mut out = String::with_capacity(input.len());
    let mut chars = input.chars().peekable();
    while let Some(c) = chars.next() {
        if c == '\x1b' {
            match chars.peek() {
                Some('[') => {
                    let _ = chars.next();
                    for ch in chars.by_ref() {
                        if ('@'..='~').contains(&ch) {
                            break;
                        }
                    }
                }
                Some(']') => {
                    let _ = chars.next();
                    while let Some(ch) = chars.next() {
                        if ch == '\x07' {
                            break;
                        }
                        if ch == '\x1b' && matches!(chars.peek(), Some('\\')) {
                            let _ = chars.next();
                            break;
                        }
                    }
                }
                _ => {}
            }
        } else {
            out.push(c);
        }
    }
    out
}

fn extract_osc_9_4_progress(input: &str) -> Option<u8> {
    let mut latest = None;
    let mut rest = input;
    while let Some(start) = rest.find("\x1b]9;4;") {
        let after_prefix = &rest[start + "\x1b]9;4;".len()..];
        let bel_pos = after_prefix.find('\x07');
        let st_pos = after_prefix.find("\x1b\\");
        let (end, term_len) = match (bel_pos, st_pos) {
            (Some(b), Some(s)) if b < s => (b, 1),
            (Some(_), Some(s)) => (s, 2),
            (Some(b), None) => (b, 1),
            (None, Some(s)) => (s, 2),
            (None, None) => break,
        };
        let payload = &after_prefix[..end];
        let mut parts = payload.split(';');
        if let (Some(state), Some(pct_str)) = (parts.next(), parts.next()) {
            if state.trim() == "1" {
                if let Ok(pct) = pct_str.trim().parse::<u16>() {
                    if pct <= 100 {
                        latest = Some(pct as u8);
                    }
                }
            }
        }
        rest = &after_prefix[end + term_len..];
    }
    latest
}

fn parse_size_bytes(val: &str, unit: &str) -> Option<f64> {
    let normalized = val.trim().replace(',', ".");
    let num: f64 = normalized.parse().ok()?;
    if !num.is_finite() || num < 0.0 {
        return None;
    }
    let mult = match unit.trim().to_ascii_uppercase().as_str() {
        "B" | "O" => 1.0,
        "KB" | "KIB" | "KO" | "KIO" => 1024.0,
        "MB" | "MIB" | "MO" | "MIO" => 1024.0 * 1024.0,
        "GB" | "GIB" | "GO" | "GIO" => 1024.0 * 1024.0 * 1024.0,
        _ => return None,
    };
    Some(num * mult)
}

fn parse_winget_progress(line: &str, current_pct: u8, tool_name: &str) -> Option<(u8, String)> {
    let osc_pct = extract_osc_9_4_progress(line);
    let clean_owned;
    let clean = if line.contains('\x1b') {
        clean_owned = strip_ansi_codes(line);
        clean_owned.as_str()
    } else {
        line
    };
    let lower = clean.to_ascii_lowercase();

    // 1. Check explicit download percentage like "  ██████░░ 68%" or "68 %"
    let tokens: Vec<&str> = clean.split_whitespace().collect();
    for (idx, token) in tokens.iter().enumerate() {
        let num_str = if let Some(prefix) = token.strip_suffix('%') {
            if prefix.is_empty() {
                idx.checked_sub(1).map(|prev| tokens[prev])
            } else {
                Some(prefix)
            }
        } else {
            None
        };
        if let Some(num_str) = num_str {
            if let Ok(dl_pct) = num_str.trim().parse::<u16>() {
                if dl_pct <= 100 {
                    let mapped = 15u8.saturating_add(((dl_pct as u32 * 65) / 100) as u8);
                    return Some((
                        mapped.max(current_pct),
                        format!("Downloading {tool_name}... {dl_pct}%"),
                    ));
                }
            }
        }
    }

    // 2. Check winget size progress like "12.4 MB / 31.2 MB" or "12,4 Mo / 31,2 Mo"
    if let Some((left, right)) = clean.split_once('/') {
        let l_parts: Vec<&str> = left.split_whitespace().collect();
        let r_parts: Vec<&str> = right.split_whitespace().collect();
        if l_parts.len() >= 2 && r_parts.len() >= 2 {
            let l_val = l_parts[l_parts.len() - 2];
            let l_unit = l_parts[l_parts.len() - 1];
            let r_val = r_parts[0];
            let r_unit = r_parts[1];
            if let (Some(done), Some(total)) = (
                parse_size_bytes(l_val, l_unit),
                parse_size_bytes(r_val, r_unit),
            ) {
                if total > 0.0 {
                    let dl_pct = ((done / total) * 100.0).clamp(0.0, 100.0) as u32;
                    let mapped = 15u8.saturating_add(((dl_pct * 65) / 100) as u8);
                    return Some((
                        mapped.max(current_pct),
                        format!("Downloading {tool_name} ({l_val} {l_unit} / {r_val} {r_unit})"),
                    ));
                }
            }
        }
    }

    // 3. Check optional OSC 9;4 progress values (locale-independent)
    if let Some(dl_pct) = osc_pct {
        let mapped = 15u8.saturating_add(((dl_pct as u32 * 65) / 100) as u8);
        return Some((
            mapped.max(current_pct),
            format!("Downloading {tool_name}... {dl_pct}%"),
        ));
    }

    // 4. Stage transitions
    if lower.contains("successfully installed") {
        return Some((
            98u8.max(current_pct),
            format!("Verifying {tool_name} installation..."),
        ));
    }
    if lower.contains("starting package install") || lower.contains("installing") {
        return Some((
            88u8.max(current_pct),
            format!("Installing {tool_name}... (approve UAC prompt if shown)"),
        ));
    }
    if lower.contains("successfully verified installer hash") || lower.contains("verifying") {
        return Some((
            82u8.max(current_pct),
            format!("Verified {tool_name} installer hash..."),
        ));
    }
    if lower.contains("downloading ") {
        return Some((15u8.max(current_pct), format!("Downloading {tool_name}...")));
    }
    if lower.contains("found ") {
        return Some((
            10u8.max(current_pct),
            format!("Found {tool_name}, preparing download..."),
        ));
    }

    None
}

struct WingetInstallSpec {
    winget_id: String,
    tool_name: String,
    force_reinstall: bool,
}

fn build_winget_install_args(winget_id: &str, force_reinstall: bool) -> Vec<&str> {
    let mut args: Vec<&str> = vec![
        "install",
        "-e",
        "--id",
        winget_id,
        "--accept-package-agreements",
        "--accept-source-agreements",
    ];
    if force_reinstall {
        args.push("--force");
    }
    args
}

pub fn run_winget_install(
    tx: Sender<BackendEvent>,
    action_id: u64,
    winget_id: String,
    tool_name: String,
    force_reinstall: bool,
) -> Arc<ActiveProcess> {
    let args = build_winget_install_args(&winget_id, force_reinstall);
    let mut cmd = Command::new("winget");
    cmd.args(&args);
    #[cfg(windows)]
    cmd.creation_flags(CREATE_NO_WINDOW);
    run_winget_install_with_command(
        tx,
        action_id,
        cmd,
        WingetInstallSpec {
            winget_id,
            tool_name,
            force_reinstall,
        },
        configured_action_timeout(),
    )
}

fn run_winget_install_with_command(
    tx: Sender<BackendEvent>,
    action_id: u64,
    cmd: Command,
    spec: WingetInstallSpec,
    timeout: Duration,
) -> Arc<ActiveProcess> {
    let proc_handle = ActiveProcess::new();
    let worker_handle = Arc::clone(&proc_handle);
    thread::spawn(move || {
        run_winget_install_command_blocking(tx, action_id, cmd, spec, timeout, worker_handle);
    });
    proc_handle
}

fn run_winget_install_command_blocking(
    tx: Sender<BackendEvent>,
    action_id: u64,
    mut cmd: Command,
    spec: WingetInstallSpec,
    timeout: Duration,
    worker_handle: Arc<ActiveProcess>,
) {
    let WingetInstallSpec {
        winget_id,
        tool_name,
        force_reinstall,
    } = spec;

    if worker_handle.is_cancelled() {
        let _ = tx.send(BackendEvent::ActionFinished {
            action_id,
            ok: false,
            cancelled: true,
            message: format!("Cancelled {tool_name} installation."),
            error: None,
        });
        return;
    }

    let verb = if force_reinstall {
        "Reinstalling"
    } else {
        "Installing"
    };
    let _ = tx.send(BackendEvent::LogLine(format!(
        "[INFO] {verb} {tool_name} via winget ({winget_id})..."
    )));
    let _ = tx.send(BackendEvent::DepInstallProgress {
        action_id,
        tool_name: tool_name.clone(),
        percent: 5,
        stage: format!("{verb} {tool_name} via winget..."),
    });

    cmd.stdout(Stdio::piped()).stderr(Stdio::piped());

    let mut child = match cmd.spawn() {
        Ok(c) => c,
        Err(e) => {
            let _ = tx.send(BackendEvent::ActionFinished {
                action_id,
                ok: false,
                cancelled: false,
                message: format!("Could not run winget: {e}"),
                error: Some(StructuredError {

                    message: String::new(),

                    code: Some("WINGET_INSTALL_FAILED".to_string()),

                    category: None,

                    hint: Some(
                    "Make sure Windows App Installer (winget) is installed from the Microsoft Store."
                        .to_string(),
                ),

                    recovery: Some(ErrorRecovery::WingetInstallFailed {
                        winget_id: winget_id.clone(),
                        tool_name: tool_name.clone(),
                        force_reinstall,
                        winget_missing: true,
                    }),
                }),
            });
            return;
        }
    };

    worker_handle.set_pid(child.id());

    // Drain stdout and stderr concurrently on dedicated helper threads so
    // large output on either pipe can never deadlock on OS pipe buffers.
    let stdout_tx = tx.clone();
    let stdout_tool_name = tool_name.clone();
    let stdout_cancel = Arc::clone(&worker_handle);
    let stdout_handle = child.stdout.take().map(|mut out_pipe| {
        thread::spawn(move || {
            let mut last_pct: u8 = 5;
            let mut last_stage = String::new();
            let mut logged_lines: VecDeque<String> = VecDeque::with_capacity(WINGET_LOG_RING_CAP);
            let mut skipped_already_installed = false;
            let mut chunk = [0u8; 1024];
            let mut utf8_buf: Vec<u8> = Vec::new();
            let mut pending = String::new();
            loop {
                match out_pipe.read(&mut chunk) {
                    Ok(0) => break,
                    Ok(n) => {
                        utf8_buf.extend_from_slice(&chunk[..n]);
                        drain_utf8_bytes(&mut utf8_buf, &mut pending);
                        while let Some(pos) = pending.find(['\r', '\n']) {
                            let raw_line: String = pending.drain(..=pos).collect();
                            let clean = strip_ansi_codes(&raw_line).trim().to_string();
                            let is_noise = clean.is_empty()
                                || clean.chars().all(|c| {
                                    matches!(c, '-' | '\\' | '|' | '/' | ' ' | '█' | '▒' | '░')
                                });
                            if !is_noise {
                                let lower = clean.to_ascii_lowercase();
                                if lower.contains("no available upgrade found")
                                    || lower.contains("no newer package versions")
                                {
                                    skipped_already_installed = true;
                                }
                            }
                            if let Some((pct, stage)) =
                                parse_winget_progress(&raw_line, last_pct, &stdout_tool_name)
                            {
                                if pct > last_pct || stage != last_stage {
                                    last_pct = pct;
                                    last_stage = stage.clone();
                                    if !stdout_cancel.is_cancelled() {
                                        let _ = stdout_tx.send(BackendEvent::DepInstallProgress {
                                            action_id,
                                            tool_name: stdout_tool_name.clone(),
                                            percent: pct,
                                            stage,
                                        });
                                    }
                                }
                            } else if !is_noise
                                && push_winget_log_line(
                                    &mut logged_lines,
                                    clean.clone(),
                                    WINGET_LOG_RING_CAP,
                                )
                                && !stdout_cancel.is_cancelled()
                            {
                                let _ = stdout_tx.send(BackendEvent::LogLine(clean));
                            }
                        }
                    }
                    Err(_) => break,
                }
            }
            flush_utf8_bytes(&mut utf8_buf, &mut pending);
            let tail = strip_ansi_codes(&pending).trim().to_string();
            if !tail.is_empty() {
                let lower = tail.to_ascii_lowercase();
                if lower.contains("no available upgrade found")
                    || lower.contains("no newer package versions")
                {
                    skipped_already_installed = true;
                }
                if push_winget_log_line(&mut logged_lines, tail.clone(), WINGET_LOG_RING_CAP)
                    && !stdout_cancel.is_cancelled()
                {
                    let _ = stdout_tx.send(BackendEvent::LogLine(tail));
                }
            }
            (logged_lines, skipped_already_installed)
        })
    });

    let stderr_handle = child.stderr.take().map(|mut err_pipe| {
        thread::spawn(move || {
            let mut buf = String::new();
            let _ = err_pipe.read_to_string(&mut buf);
            buf
        })
    });

    let force_flag = if force_reinstall { " --force" } else { "" };

    match wait_child_with_timeout(&mut child, timeout, Some(&worker_handle)) {
        WaitOutcome::Cancelled => {
            let _ = tx.send(BackendEvent::ActionFinished {
                action_id,
                ok: false,
                cancelled: true,
                message: format!("Cancelled {tool_name} installation."),
                error: None,
            });
        }
        WaitOutcome::TimedOut => {
            let _ = tx.send(BackendEvent::ActionFinished {
                action_id,
                ok: false,
                cancelled: false,
                message: format!(
                    "winget install for {tool_name} timed out after {}.",
                    format_timeout(timeout)
                ),
                error: Some(StructuredError {

                    message: String::new(),

                    code: Some("WINGET_INSTALL_FAILED".to_string()),

                    category: None,

                    hint: Some(format!(
                    "winget install exceeded the {} timeout and was terminated. Try running `winget install -e --id {winget_id}{force_flag}` in Windows Terminal (as Administrator if prompted).",
                    format_timeout(timeout)
                )),

                    recovery: Some(ErrorRecovery::WingetInstallFailed {
                        winget_id: winget_id.clone(),
                        tool_name: tool_name.clone(),
                        force_reinstall,
                        winget_missing: false,
                    }),
                }),
            });
        }
        WaitOutcome::WaitError(e) => {
            let _ = tx.send(BackendEvent::ActionFinished {
                action_id,
                ok: false,
                cancelled: worker_handle.is_cancelled(),
                message: format!("winget process wait error for {tool_name}: {e}"),
                error: Some(StructuredError {

                    message: String::new(),

                    code: Some("WINGET_INSTALL_FAILED".to_string()),

                    category: None,

                    hint: Some(format!(
                    "winget exited unexpectedly while installing {tool_name}. Retry the install or check Config -> Tools & Updates."
                )),

                    recovery: Some(ErrorRecovery::WingetInstallFailed {
                        winget_id: winget_id.clone(),
                        tool_name: tool_name.clone(),
                        force_reinstall,
                        winget_missing: false,
                    }),
                }),
            });
        }
        WaitOutcome::Exited(st) => {
            if worker_handle.is_cancelled() {
                let _ = tx.send(BackendEvent::ActionFinished {
                    action_id,
                    ok: false,
                    cancelled: true,
                    message: format!("Cancelled {tool_name} installation."),
                    error: None,
                });
                return;
            }
            let (logged_lines, skipped_already_installed) = stdout_handle
                .and_then(|h| h.join().ok())
                .unwrap_or_default();
            let stderr_text = stderr_handle
                .and_then(|h| h.join().ok())
                .unwrap_or_default();

            let outcome = match classify_winget_exit_code(st.code()) {
                WingetExitOutcome::Installed if skipped_already_installed => {
                    WingetExitOutcome::AlreadyInstalled
                }
                other => other,
            };
            match outcome {
                WingetExitOutcome::Installed => {
                    let _ = tx.send(BackendEvent::DepInstallProgress {
                        action_id,
                        tool_name: tool_name.clone(),
                        percent: 100,
                        stage: format!("Installed {tool_name}."),
                    });
                    let _ = tx.send(BackendEvent::ActionFinished {
                        action_id,
                        ok: true,
                        cancelled: false,
                        message: format!("Installed {tool_name}. Refreshing tool check..."),
                        error: None,
                    });
                }
                WingetExitOutcome::AlreadyInstalled => {
                    let _ = tx.send(BackendEvent::DepInstallProgress {
                        action_id,
                        tool_name: tool_name.clone(),
                        percent: 100,
                        stage: format!("{tool_name} is already installed."),
                    });
                    let _ = tx.send(BackendEvent::ActionFinished {
                        action_id,
                        ok: true,
                        cancelled: false,
                        message: format!(
                            "{tool_name} is already installed via winget. Refreshing tool check..."
                        ),
                        error: None,
                    });
                }
                WingetExitOutcome::RebootRequired => {
                    let _ = tx.send(BackendEvent::DepInstallProgress {
                        action_id,
                        tool_name: tool_name.clone(),
                        percent: 100,
                        stage: format!("Installed {tool_name} (restart required)."),
                    });
                    let _ = tx.send(BackendEvent::ActionFinished {
                        action_id,
                        ok: true,
                        cancelled: false,
                        message: format!(
                            "Installed {tool_name}. Restart Windows to complete setup."
                        ),
                        error: Some(StructuredError {

                            message: String::new(),

                            code: None,

                            category: None,

                            hint: Some(format!(
                            "{tool_name} was installed, but Windows requires a restart to finish setup."
                        )),

                            recovery: None,

                        }),
                    });
                }
                WingetExitOutcome::Cancelled => {
                    let _ = tx.send(BackendEvent::ActionFinished {
                        action_id,
                        ok: false,
                        cancelled: true,
                        message: format!("Installation of {tool_name} was cancelled."),
                        error: None,
                    });
                }
                WingetExitOutcome::PackageNotFound => {
                    let _ = tx.send(BackendEvent::ActionFinished {
                        action_id,
                        ok: false,
                        cancelled: false,
                        message: format!(
                            "winget could not find package `{winget_id}` for {tool_name}."
                        ),
                        error: Some(StructuredError {

                            message: String::new(),

                            code: None,

                            category: None,

                            hint: Some(format!(
                            "Package `{winget_id}` was not found in winget sources. Try running `winget source update` and then `winget install -e --id {winget_id}{force_flag}` in Windows Terminal."
                        )),

                            recovery: None,

                        }),
                    });
                }
                WingetExitOutcome::Failed { code } => {
                    let code_str = code
                        .map(|c| format!("0x{c:08X}"))
                        .unwrap_or_else(|| "unknown".to_string());
                    let err_clean = strip_ansi_codes(&stderr_text).trim().to_string();
                    let detail = if !err_clean.is_empty() {
                        Some(err_clean)
                    } else {
                        logged_lines.back().cloned()
                    };
                    let message = match detail {
                        Some(d) => {
                            format!("winget install for {tool_name} failed ({code_str}): {d}")
                        }
                        None => {
                            format!("winget install for {tool_name} failed (exit code {code_str})")
                        }
                    };
                    let _ = tx.send(BackendEvent::ActionFinished {
                        action_id,
                        ok: false,
                        cancelled: false,
                        message,
                        error: Some(StructuredError {

                            message: String::new(),

                            code: Some("WINGET_INSTALL_FAILED".to_string()),

                            category: None,

                            hint: Some(format!(
                            "Try running `winget install -e --id {winget_id}{force_flag}` in Windows Terminal (as Administrator if prompted)."
                        )),

                            recovery: Some(ErrorRecovery::WingetInstallFailed {
                            winget_id,
                            tool_name,
                            force_reinstall,
                            winget_missing: false,
                        }),

                        }),
                    });
                }
            }
        }
    }
}

#[cfg(any(windows, test))]
fn resolve_aws_cli_bin_from(
    program_files: Option<OsString>,
    program_files_x86: Option<OsString>,
) -> PathBuf {
    [program_files, program_files_x86]
        .into_iter()
        .flatten()
        .map(|p| {
            PathBuf::from(p)
                .join("Amazon")
                .join("AWSCLIV2")
                .join("aws.exe")
        })
        .find(|p| p.exists())
        .unwrap_or_else(|| PathBuf::from("aws"))
}

#[cfg(windows)]
fn build_aws_configure_command(cmd_path: &Path, aws_bin: &Path) -> Command {
    let mut cmd = Command::new(cmd_path);
    cmd.creation_flags(CREATE_NEW_CONSOLE)
        .env("CLOUDRIG_AWS_BIN", aws_bin)
        .raw_arg(AWS_CONFIGURE_RAW_ARG);
    cmd
}

#[cfg(windows)]
fn spawn_aws_configure_cmd() -> Result<(), String> {
    let aws_bin = resolve_aws_cli_bin_from(
        std::env::var_os("ProgramFiles"),
        std::env::var_os("ProgramFiles(x86)"),
    );
    let cmd_path = crate::sysbin::resolve_system_binary("cmd.exe")
        .map_err(|e| format!("Could not resolve cmd.exe for `aws configure`: {e}"))?;
    let mut cmd = build_aws_configure_command(&cmd_path, &aws_bin);
    cmd.spawn().map(|_| ()).map_err(|e| {
        format!(
            "Failed to launch terminal for `aws configure` ({}): {e}",
            aws_bin.display()
        )
    })
}

#[cfg(not(windows))]
fn spawn_aws_configure_cmd() -> Result<(), String> {
    Err("Launching `aws configure` terminal is only supported on Windows.".to_string())
}

fn dispatch_aws_configure_result(tx: &Sender<BackendEvent>, result: Result<(), String>) {
    match result {
        Ok(()) => {
            let _ = tx.send(BackendEvent::AwsConfigureResult {
                ok: true,
                message: "Opened terminal for `aws configure`. Click Sync Cloud after finishing."
                    .to_string(),
            });
        }
        Err(message) => {
            let _ = tx.send(BackendEvent::AwsConfigureResult { ok: false, message });
        }
    }
}

pub fn run_aws_configure(tx: Sender<BackendEvent>) {
    thread::spawn(move || {
        dispatch_aws_configure_result(&tx, spawn_aws_configure_cmd());
    });
}

fn extract_exhausted_zones(raw: &str) -> Vec<String> {
    let lower = raw.to_ascii_lowercase();
    let Some(across_idx) = lower.find("across ") else {
        return Vec::new();
    };
    let rest = &raw[across_idx + "across ".len()..];
    let rest_lower = &lower[across_idx + "across ".len()..];
    let end_idx = rest_lower
        .find(" for ")
        .or_else(|| rest_lower.find(" ("))
        .unwrap_or(rest.len());
    let zone_segment = rest[..end_idx].trim();
    if zone_segment.is_empty() {
        return Vec::new();
    }
    let normalized = zone_segment.replace(", and ", ", ").replace(" and ", ", ");
    normalized
        .split(',')
        .map(|s| s.trim().trim_matches('.'))
        .filter(|s| !s.is_empty() && s.contains('-'))
        .map(String::from)
        .collect()
}

#[derive(Debug, Clone, Default, PartialEq, Eq)]
pub struct ActionContext {
    pub provider: Option<String>,
    pub verb: Option<String>,
    pub is_on_demand: bool,
}

impl ActionContext {
    pub fn from_args(args: &[String]) -> Self {
        let mut positional = args
            .iter()
            .filter(|a| !a.starts_with('-'))
            .map(|a| a.to_ascii_lowercase());
        let provider = positional.next();
        let verb = positional.next();
        let is_on_demand = args.iter().any(|a| a.eq_ignore_ascii_case("--on-demand"));
        Self {
            provider,
            verb,
            is_on_demand,
        }
    }

    pub fn is_empty(&self) -> bool {
        self.provider.is_none() && self.verb.is_none() && !self.is_on_demand
    }

    pub fn is_vm_create(&self) -> bool {
        matches!(self.provider.as_deref(), Some("gcp" | "aws"))
            && matches!(self.verb.as_deref(), Some("create" | "init"))
    }

    pub fn is_start_or_open(&self) -> bool {
        matches!(self.provider.as_deref(), Some("gcp" | "aws"))
            && matches!(self.verb.as_deref(), Some("start" | "open"))
    }

    pub fn allows_spot_stockout_recovery(&self) -> bool {
        if self.is_on_demand {
            return false;
        }
        self.is_empty() || self.is_vm_create() || self.is_start_or_open()
    }
}

pub fn classify_error_hint(raw: &str) -> (Option<String>, Option<ErrorRecovery>) {
    classify_error_hint_for_action(raw, &ActionContext::default())
}

pub fn classify_error_hint_for_action(
    raw: &str,
    action: &ActionContext,
) -> (Option<String>, Option<ErrorRecovery>) {
    let err = classify_structured_error_for_action(raw, action);
    (err.hint, err.recovery)
}

pub fn classify_structured_error(raw: &str) -> StructuredError {
    classify_structured_error_for_action(raw, &ActionContext::default())
}

pub fn classify_structured_error_for_action(raw: &str, action: &ActionContext) -> StructuredError {
    let lower = raw.to_lowercase();
    let is_gcp_stockout = lower.contains("zone_resource_pool_exhausted")
        || lower.contains("resource_exhausted")
        || lower.contains("stockout");
    let is_aws_stockout = lower.contains("insufficientinstancecapacity")
        || lower.contains("insufficient instance capacity")
        || lower.contains("insufficientcapacity")
        || lower.contains("spotmaxpricetoolow");
    let is_generic_stockout = lower.contains("spot capacity exhausted")
        || lower.contains("on-demand capacity exhausted")
        || lower.contains("on-demand capacity unavailable");

    if is_gcp_stockout || is_aws_stockout || is_generic_stockout {
        let exhausted_zones = extract_exhausted_zones(raw);
        let mentions_on_demand_exhaustion = lower.contains("on-demand capacity exhausted")
            || lower.contains("on-demand capacity unavailable")
            || (lower.contains("on-demand")
                && !lower.contains("spot capacity exhausted")
                && !lower.contains("spot capacity unavailable")
                && !lower.contains("--on-demand")
                && !lower.contains("switch to on-demand"));
        let is_on_demand = action.is_on_demand || mentions_on_demand_exhaustion;
        let is_aws = is_aws_stockout || action.provider.as_deref() == Some("aws");

        if is_on_demand {
            let hint = if !exhausted_zones.is_empty() {
                format!(
                    "On-Demand GPU capacity is temporarily exhausted across {}. Try another region/zone or GPU shape in the Machine tab, or retry later.",
                    exhausted_zones.join(", ")
                )
            } else if is_aws {
                "AWS On-Demand GPU capacity is temporarily exhausted in this region. Try another region/AZ or GPU shape in the Machine tab, or retry later."
                    .to_string()
            } else {
                "GCP On-Demand GPU capacity is temporarily exhausted in this region. Try another region/zone or GPU shape in the Machine tab, or retry later."
                    .to_string()
            };
            return StructuredError {
                message: raw.to_string(),
                code: Some("SPOT_STOCKOUT".to_string()),
                category: Some("capacity".to_string()),
                hint: Some(hint),
                recovery: None,
            };
        }

        if action.is_start_or_open() {
            let verb_label = if action.verb.as_deref() == Some("open") {
                "start and connect to"
            } else {
                "start"
            };
            let provider_label = if is_aws { "AWS" } else { "GCP" };
            let hint = if !exhausted_zones.is_empty() {
                format!(
                    "{provider_label} GPU capacity is temporarily unavailable in {} while trying to {verb_label} your existing VM. Retry in a few minutes, or delete the VM (keeping your games disk) and recreate it in another zone.",
                    exhausted_zones.join(", ")
                )
            } else {
                format!(
                    "{provider_label} GPU capacity is temporarily unavailable in your VM's zone while trying to {verb_label} your existing VM. Retry in a few minutes, or delete the VM (keeping your games disk) and recreate it in another zone."
                )
            };
            return StructuredError {
                message: raw.to_string(),
                code: Some("SPOT_STOCKOUT".to_string()),
                category: Some("capacity".to_string()),
                hint: Some(hint),
                recovery: None,
            };
        }

        if action.is_empty() || action.is_vm_create() {
            let hint = if lower.contains("existing games disk") {
                raw.trim().to_string()
            } else if !exhausted_zones.is_empty() {
                format!(
                    "Spot capacity exhausted across {}. Retry Spot or launch On-Demand.",
                    exhausted_zones.join(", ")
                )
            } else if is_aws {
                "AWS Spot GPU capacity is temporarily exhausted in this region. Retry Spot or launch On-Demand."
                    .to_string()
            } else {
                "GCP Spot GPU capacity is temporarily exhausted in this region. Retry Spot or launch On-Demand."
                    .to_string()
            };
            return StructuredError {
                message: raw.to_string(),
                code: Some("SPOT_STOCKOUT".to_string()),
                category: Some("capacity".to_string()),
                hint: Some(hint),
                recovery: Some(ErrorRecovery::SpotStockout { exhausted_zones }),
            };
        }

        let provider_label = if is_aws { "AWS" } else { "GCP" };
        let hint = if !exhausted_zones.is_empty() {
            format!(
                "{provider_label} capacity is temporarily exhausted in {}. Retry in a few minutes or try another zone.",
                exhausted_zones.join(", ")
            )
        } else {
            format!(
                "{provider_label} capacity is temporarily exhausted in this zone. Retry in a few minutes or try another zone."
            )
        };
        return StructuredError {
            message: raw.to_string(),
            code: Some("SPOT_STOCKOUT".to_string()),
            category: Some("capacity".to_string()),
            hint: Some(hint),
            recovery: if action.allows_spot_stockout_recovery() {
                Some(ErrorRecovery::SpotStockout { exhausted_zones })
            } else {
                None
            },
        };
    }
    if lower.contains("quota") || lower.contains("vcpu limit") {
        return StructuredError {
            message: raw.to_string(),
            code: Some("GPU_QUOTA_EXCEEDED".to_string()),
            category: Some("quota".to_string()),
            hint: Some(
                "Your cloud GPU quota is 0 or full. Open the Safety tab -> Check Live GPU Quotas to see which quota needs a limit increase."
                    .to_string(),
            ),
            recovery: Some(ErrorRecovery::QuotaExceeded),
        };
    }
    if lower.contains("modulenotfounderror: no module named 'awscli'")
        || lower.contains("broken python awscli shim")
        || lower.contains("aws cli is broken")
        || (lower.contains("aws.cmd")
            && (lower.contains("error")
                || lower.contains("failed")
                || lower.contains("broken")
                || lower.contains("not found")))
    {
        return StructuredError {
            message: raw.to_string(),
            code: Some("AWS_CLI_BROKEN".to_string()),
            category: Some("tool".to_string()),
            hint: Some(
                "Your AWS CLI shim is broken (missing Python awscli module). Reinstall AWS CLI v2 in Config -> Tools & Updates."
                    .to_string(),
            ),
            recovery: None,
        };
    }
    if lower.contains("gcp auth failed")
        || lower.contains("gcloud auth login")
        || lower.contains("empty access token")
        || lower.contains("read gcp credentials file")
        || lower.contains("parse gcp service account json")
        || lower.contains("missing client_email or private_key")
        || lower.contains("gcp oauth2 error")
        || lower.contains("invalid_grant")
        || lower.contains("token has been expired or revoked")
        || lower.contains("invalid pem private_key")
        || lower.contains("gcp private_key")
        || lower.contains("reauthentication failed")
    {
        return StructuredError {
            message: raw.to_string(),
            code: Some("GCP_AUTH_EXPIRED".to_string()),
            category: Some("auth".to_string()),
            hint: Some(
                "Your GCP credentials expired or are missing. Set a service account JSON key in Config or run gcloud auth login."
                    .to_string(),
            ),
            recovery: Some(ErrorRecovery::CloudPermissionDenied),
        };
    }
    if lower.contains("tailscale") && (lower.contains("auth") || lower.contains("key")) {
        return StructuredError {
            message: raw.to_string(),
            code: Some("TAILSCALE_AUTH_EXPIRED".to_string()),
            category: Some("auth".to_string()),
            hint: Some(
                "Your Tailscale Auth Key is missing or expired. Generate a reusable key at login.tailscale.com/admin/settings/keys and paste it in Config."
                    .to_string(),
            ),
            recovery: Some(ErrorRecovery::TailscaleAuthKey),
        };
    }
    if lower.contains("moonlight") && lower.contains("not found") {
        return StructuredError {
            message: raw.to_string(),
            code: Some("MOONLIGHT_NOT_FOUND".to_string()),
            category: Some("tool".to_string()),
            hint: Some(
                "Moonlight PC client was not found. Install it with 1 click in Config -> Tools & Updates."
                    .to_string(),
            ),
            recovery: Some(ErrorRecovery::MoonlightMissing),
        };
    }
    if lower.contains("timed out after") || lower.contains("last completed stage") {
        return StructuredError {
            message: raw.to_string(),
            code: Some("ACTION_TIMEOUT".to_string()),
            category: Some("timeout".to_string()),
            hint: Some(raw.trim().to_string()),
            recovery: Some(ErrorRecovery::BootTimeout),
        };
    }
    if lower.contains("sunshine")
        && (lower.contains("authentication failed")
            || lower.contains("401")
            || lower.contains("403")
            || lower.contains("unauthorized")
            || lower.contains("sunshine_user")
            || lower.contains("sunshine_pass"))
    {
        return StructuredError {
            message: raw.to_string(),
            code: Some("SUNSHINE_PAIR_FAILED".to_string()),
            category: Some("pairing".to_string()),
            hint: Some(
                "Sunshine pairing failed: Sunshine rejected the pairing credentials. Verify SUNSHINE_USER and SUNSHINE_PASS in Config match the VM's Sunshine Web UI login."
                    .to_string(),
            ),
            recovery: None,
        };
    }
    if lower.contains("status=false")
        || (lower.contains("sunshine")
            && (lower.contains("pin rejected")
                || lower.contains("expired pin")
                || lower.contains("rejected pin")))
    {
        return StructuredError {
            message: raw.to_string(),
            code: Some("SUNSHINE_PAIR_FAILED".to_string()),
            category: Some("pairing".to_string()),
            hint: Some(
                "Sunshine pairing failed: Sunshine rejected the PIN (it may have expired). Re-open the Moonlight PIN dialog and submit the new 4-digit PIN immediately."
                    .to_string(),
            ),
            recovery: None,
        };
    }
    if (lower.contains("sunshine") || lower.contains("47990") || lower.contains("/api/pin"))
        && (lower.contains("timeout")
            || lower.contains("timed out")
            || lower.contains("deadline exceeded")
            || lower.contains("i/o timeout"))
    {
        return StructuredError {
            message: raw.to_string(),
            code: Some("SUNSHINE_PAIR_FAILED".to_string()),
            category: Some("pairing".to_string()),
            hint: Some(
                "Timed out connecting to Sunshine's pairing API (port 47990). Check that Tailscale is connected and Sunshine is running, then try pairing again."
                    .to_string(),
            ),
            recovery: None,
        };
    }
    if lower.contains("47990")
        && (lower.contains("not listening")
            || lower.contains("connection refused")
            || lower.contains("unreachable")
            || lower.contains("closed"))
    {
        return StructuredError {
            message: raw.to_string(),
            code: Some("SUNSHINE_PAIR_FAILED".to_string()),
            category: Some("pairing".to_string()),
            hint: Some(
                "Sunshine's pairing port (47990) is not reachable yet. Wait for VM bootstrap to finish or click 'Check Bootstrap', and ensure Tailscale is connected."
                    .to_string(),
            ),
            recovery: None,
        };
    }
    if lower.contains("sunshine rejected pin")
        || lower.contains("sunshine pairing returned status=false")
        || lower.contains("connect to sunshine at")
        || lower.contains("moonlight pin must be 4 digits")
        || lower.contains("refusing to send sunshine credentials")
        || lower.contains("read sunshine response")
        || (lower.contains("target host ip is empty") && lower.contains("tailscale"))
    {
        return StructuredError {
            message: raw.to_string(),
            code: Some("SUNSHINE_PAIR_FAILED".to_string()),
            category: Some("pairing".to_string()),
            hint: Some(
                "Sunshine pairing failed. Ensure the VM is running, Tailscale is connected, and Moonlight is waiting on the 4-digit PIN screen before submitting."
                    .to_string(),
            ),
            recovery: None,
        };
    }
    if (lower.contains("ssh to ") && lower.contains("failed"))
        || lower.contains("no tailscale/external host ip")
        || (lower.contains("ssh")
            && (lower.contains("connection refused")
                || lower.contains("connection timed out")
                || lower.contains("permission denied")
                || lower.contains("host key verification failed")))
    {
        return StructuredError {
            message: raw.to_string(),
            code: Some("SSH_CONNECT_FAILED".to_string()),
            category: Some("ssh".to_string()),
            hint: Some(
                "SSH connection to the VM failed. Ensure the VM is running, Tailscale is connected on both ends, and click Check Bootstrap or retry."
                    .to_string(),
            ),
            recovery: None,
        };
    }
    if lower.contains("not listening on port 47989") || lower.contains("not online yet") {
        return StructuredError {
            message: raw.to_string(),
            code: Some("SUNSHINE_NOT_READY".to_string()),
            category: Some("bootstrap".to_string()),
            hint: Some(
                "First-boot VM setup (NVIDIA driver + reboot + Tailscale + Sunshine) takes ~4-6 min. Click 'Check Bootstrap' to watch progress; your VM was left running."
                    .to_string(),
            ),
            recovery: Some(ErrorRecovery::BootTimeout),
        };
    }
    if lower.contains("oauth2")
        || lower.contains("token expired")
        || lower.contains("expiredtoken")
        || lower.contains("expired token")
        || lower.contains("unauthenticated")
        || lower.contains("no credentials")
        || lower.contains("unable to locate credentials")
        || lower.contains("invalidclienttokenid")
        || lower.contains("signaturedoesnotmatch")
        || (lower.contains("credentials")
            && (lower.contains("expired")
                || lower.contains("missing")
                || lower.contains("invalid")
                || lower.contains("parse")
                || lower.contains("read")))
    {
        return StructuredError {
            message: raw.to_string(),
            code: Some("CLOUD_AUTH_EXPIRED".to_string()),
            category: Some("auth".to_string()),
            hint: Some(
                "Cloud credentials expired or missing. Re-authenticate in Setup, then retry cloud sync."
                    .to_string(),
            ),
            recovery: Some(ErrorRecovery::CloudPermissionDenied),
        };
    }
    if lower.contains("accessdenied") || lower.contains("unauthorized") || lower.contains("403") {
        return StructuredError {
            message: raw.to_string(),
            code: Some("CLOUD_IAM_DENIED".to_string()),
            category: Some("auth".to_string()),
            hint: Some(
                "Cloud credentials lack permission. Verify your GCP Service Account has Compute Admin, or check your AWS IAM permissions."
                    .to_string(),
            ),
            recovery: Some(ErrorRecovery::CloudPermissionDenied),
        };
    }
    StructuredError::from_message(raw)
}

pub fn classify_error_kind(raw: &str) -> &'static str {
    let lower = raw.to_lowercase();
    if lower.contains("zone_resource_pool_exhausted")
        || lower.contains("resource_exhausted")
        || lower.contains("stockout")
        || lower.contains("insufficientinstancecapacity")
        || lower.contains("insufficient instance capacity")
        || lower.contains("insufficientcapacity")
        || lower.contains("spotmaxpricetoolow")
        || lower.contains("spot capacity exhausted")
    {
        return "stockout";
    }
    if lower.contains("not listening on port 47989")
        || lower.contains("not online yet")
        || lower.contains("bootstrap")
        || lower.contains("timed out after")
        || lower.contains("last completed stage")
    {
        return "bootstrap";
    }
    if lower.contains("oauth2")
        || lower.contains("invalid_grant")
        || lower.contains("token expired")
        || lower.contains("expiredtoken")
        || lower.contains("expired token")
        || lower.contains("unauthenticated")
        || lower.contains("no credentials")
        || lower.contains("unable to locate credentials")
        || lower.contains("invalidclienttokenid")
        || lower.contains("signaturedoesnotmatch")
        || lower.contains("accessdenied")
        || lower.contains("unauthorized")
        || lower.contains("403")
        || (lower.contains("credentials")
            && (lower.contains("expired")
                || lower.contains("missing")
                || lower.contains("invalid")
                || lower.contains("parse")
                || lower.contains("read")))
    {
        return "auth";
    }
    "generic"
}

fn recovery_from_backend(recovery: &str, text: &str, hint: &str) -> Option<ErrorRecovery> {
    if recovery.eq_ignore_ascii_case("spot_stockout") {
        let mut exhausted_zones = extract_exhausted_zones(text);
        if exhausted_zones.is_empty() {
            exhausted_zones = extract_exhausted_zones(hint);
        }
        return Some(ErrorRecovery::SpotStockout { exhausted_zones });
    }
    None
}

pub fn resolve_structured_error(message: String, ev: Option<&NdjsonEvent>) -> StructuredError {
    resolve_structured_error_for_action(message, ev, &ActionContext::default())
}

pub fn resolve_structured_error_for_action(
    message: String,
    ev: Option<&NdjsonEvent>,
    action_ctx: &ActionContext,
) -> StructuredError {
    let fallback = classify_structured_error_for_action(&message, action_ctx);
    let Some(ev) = ev else {
        return fallback;
    };
    let code = (!ev.code.trim().is_empty())
        .then(|| ev.code.trim().to_string())
        .or(fallback.code);
    let category = (!ev.category.trim().is_empty())
        .then(|| ev.category.trim().to_string())
        .or(fallback.category);
    let hint = (!ev.hint.trim().is_empty())
        .then(|| ev.hint.trim().to_string())
        .or(fallback.hint);
    let recovery = if !ev.recovery.trim().is_empty() {
        recovery_from_backend(ev.recovery.trim(), &ev.text, &ev.hint)
    } else {
        fallback.recovery
    };
    StructuredError {
        message,
        code,
        category,
        hint,
        recovery,
    }
}

pub fn translate_error_hint(raw: &str) -> Option<String> {
    classify_error_hint(raw).0
}

fn collapse_whitespace(s: &str) -> String {
    s.split_whitespace().collect::<Vec<_>>().join(" ")
}

fn extract_json_error_summary(raw: &str) -> Option<String> {
    let trimmed = raw.trim();
    let brace_idx = trimmed.find('{')?;
    let prefix = trimmed[..brace_idx].trim().trim_end_matches(':').trim();
    let json_part = trimmed[brace_idx..].trim();
    let val: serde_json::Value = serde_json::from_str(json_part).ok()?;
    let obj = val.as_object()?;

    // Do not hijack valid NDJSON events that have a non-empty "t" field.
    if obj
        .get("t")
        .and_then(|v| v.as_str())
        .is_some_and(|t| !t.is_empty())
    {
        return None;
    }

    let summary = if let Some(err_obj) = obj.get("error").and_then(|v| v.as_object()) {
        let code = err_obj.get("code").and_then(|v| v.as_i64());
        let status = err_obj
            .get("status")
            .and_then(|v| v.as_str())
            .map(str::trim)
            .filter(|s| !s.is_empty());
        let first_err = err_obj
            .get("errors")
            .and_then(|v| v.as_array())
            .and_then(|arr| arr.first())
            .and_then(|v| v.as_object());
        let reason = first_err
            .and_then(|e| e.get("reason"))
            .and_then(|v| v.as_str())
            .map(str::trim)
            .filter(|s| !s.is_empty());
        let message = err_obj
            .get("message")
            .and_then(|v| v.as_str())
            .or_else(|| {
                first_err
                    .and_then(|e| e.get("message"))
                    .and_then(|v| v.as_str())
            })
            .map(collapse_whitespace)
            .filter(|s| !s.is_empty());

        let mut tags = Vec::new();
        if let Some(c) = code {
            tags.push(c.to_string());
        }
        if let Some(st) = status {
            tags.push(st.to_string());
        }
        if let Some(r) = reason {
            if status.is_none_or(|st| !st.eq_ignore_ascii_case(r)) {
                tags.push(r.to_string());
            }
        }

        match (tags.is_empty(), message) {
            (false, Some(msg)) => format!("({}) {}", tags.join(" "), msg),
            (false, None) => format!("({})", tags.join(" ")),
            (true, Some(msg)) => msg,
            (true, None) => collapse_whitespace(json_part),
        }
    } else if let Some(msg) = obj
        .get("message")
        .and_then(|v| v.as_str())
        .or_else(|| obj.get("error").and_then(|v| v.as_str()))
        .map(collapse_whitespace)
        .filter(|s| !s.is_empty())
    {
        msg
    } else {
        collapse_whitespace(json_part)
    };

    if prefix.is_empty() {
        Some(summary)
    } else {
        Some(format!("{prefix}: {summary}"))
    }
}

/// Simplifies noisy Python/CLI tracebacks and multi-line JSON errors into a single concise diagnostic line.
pub fn clean_log_message(raw: &str) -> String {
    if raw.contains("ModuleNotFoundError: No module named 'awscli'") {
        return "AWS CLI is broken (missing Python awscli module). Install AWS CLI v2 in Config -> Tools & Updates."
            .to_string();
    }
    if let Some(idx) = raw.find("Traceback (most recent call last):") {
        let prefix = raw[..idx].trim().trim_end_matches(':');
        let last = raw
            .lines()
            .rev()
            .find(|l| !l.trim().is_empty())
            .unwrap_or("")
            .trim();
        if !prefix.is_empty() && !last.is_empty() {
            return format!("{prefix}: {last}");
        }
        if !last.is_empty() {
            return last.to_string();
        }
    }
    if let Some(json_summary) = extract_json_error_summary(raw) {
        return json_summary;
    }
    let first = raw
        .lines()
        .map(str::trim)
        .find(|l| !l.is_empty())
        .unwrap_or(raw.trim());
    if first == "{" || first == "[" {
        return collapse_whitespace(raw);
    }
    first.to_string()
}

/// Extracts a clean, human-readable error message from backend NDJSON or raw stderr.
#[cfg_attr(not(test), allow(dead_code))]
fn extract_clean_stderr(raw_stderr: &str) -> String {
    extract_structured_stderr(raw_stderr).message
}

fn extract_structured_stderr(raw_stderr: &str) -> StructuredError {
    if let Some(json_summary) = extract_json_error_summary(raw_stderr) {
        return classify_structured_error(&json_summary);
    }
    let mut messages = Vec::new();
    let mut last_error_event: Option<NdjsonEvent> = None;
    let mut last_warn_event: Option<NdjsonEvent> = None;
    for line in raw_stderr.lines() {
        let trimmed = line.trim();
        if trimmed.is_empty() {
            continue;
        }
        if let Ok(ev) = serde_json::from_str::<NdjsonEvent>(trimmed) {
            if !ev.t.is_empty() {
                if ev.t == "error" {
                    last_error_event = Some(ev.clone());
                } else if ev.t == "warn" && (!ev.hint.is_empty() || !ev.code.is_empty()) {
                    last_warn_event = Some(ev.clone());
                }
                if !ev.text.is_empty() {
                    messages.push(clean_log_message(&ev.text));
                }
                continue;
            }
        }
        if let Some(json_summary) = extract_json_error_summary(trimmed) {
            messages.push(json_summary);
        } else {
            messages.push(clean_log_message(trimmed));
        }
    }
    let message = if messages.is_empty() {
        clean_log_message(raw_stderr)
    } else {
        messages.join(" — ")
    };
    let meta_ev = last_error_event.as_ref().or(last_warn_event.as_ref());
    resolve_structured_error(message, meta_ev)
}

pub fn parse_ndjson_line(line: &str) -> Option<NdjsonEvent> {
    let trimmed = line.trim();
    if trimmed.is_empty() {
        return None;
    }
    serde_json::from_str::<NdjsonEvent>(trimmed)
        .ok()
        .filter(|ev| !ev.t.is_empty())
}

enum WaitOutcome {
    Exited(ExitStatus),
    Cancelled,
    TimedOut,
    WaitError(std::io::Error),
}

fn format_timeout(timeout: Duration) -> String {
    if timeout.as_secs() > 0 {
        format!("{}s", timeout.as_secs())
    } else {
        format!("{}ms", timeout.as_millis())
    }
}

fn wait_child_with_timeout(
    child: &mut Child,
    timeout: Duration,
    cancel_handle: Option<&ActiveProcess>,
) -> WaitOutcome {
    let deadline = Instant::now() + timeout;
    loop {
        match child.try_wait() {
            Ok(Some(status)) => return WaitOutcome::Exited(status),
            Ok(None) => {
                if cancel_handle.is_some_and(|h| h.is_cancelled()) {
                    let _ = child.kill();
                    let _ = child.wait();
                    return WaitOutcome::Cancelled;
                }
                let now = Instant::now();
                if now >= deadline {
                    kill_process_tree(child.id());
                    let _ = child.kill();
                    let _ = child.wait();
                    return WaitOutcome::TimedOut;
                }
                let remaining = deadline.saturating_duration_since(now);
                thread::sleep(CHILD_WAIT_POLL_INTERVAL.min(remaining));
            }
            Err(e) => return WaitOutcome::WaitError(e),
        }
    }
}

pub fn run_action(
    tx: Sender<BackendEvent>,
    action_id: u64,
    args: Vec<String>,
    label: impl Into<String>,
) -> Arc<ActiveProcess> {
    let label = label.into();
    let timeout = configured_action_timeout();
    let action_ctx = ActionContext::from_args(&args);
    let proc_handle = ActiveProcess::new();
    let worker_handle = Arc::clone(&proc_handle);
    let bin = find_backend();
    thread::spawn(move || {
        let mut cmd = hidden_command(&bin);
        cmd.arg("--json").args(&args);
        run_action_command_blocking(
            tx,
            action_id,
            cmd,
            label,
            timeout,
            worker_handle,
            action_ctx,
        );
    });
    proc_handle
}

#[cfg(test)]
fn run_action_with_command(
    tx: Sender<BackendEvent>,
    action_id: u64,
    cmd: Command,
    label: impl Into<String>,
    timeout: Duration,
) -> Arc<ActiveProcess> {
    run_action_with_command_and_context(
        tx,
        action_id,
        cmd,
        label,
        timeout,
        ActionContext::default(),
    )
}

#[cfg(test)]
fn run_action_with_command_and_context(
    tx: Sender<BackendEvent>,
    action_id: u64,
    cmd: Command,
    label: impl Into<String>,
    timeout: Duration,
    action_ctx: ActionContext,
) -> Arc<ActiveProcess> {
    let label = label.into();
    let proc_handle = ActiveProcess::new();
    let worker_handle = Arc::clone(&proc_handle);
    thread::spawn(move || {
        run_action_command_blocking(
            tx,
            action_id,
            cmd,
            label,
            timeout,
            worker_handle,
            action_ctx,
        );
    });
    proc_handle
}

const MAX_DIAG_DETAIL_BYTES: usize = 512;

fn sanitize_bounded_detail(raw: &str) -> String {
    let mut cleaned = String::with_capacity(raw.len().min(MAX_DIAG_DETAIL_BYTES));
    let mut last_space = true;
    for ch in raw.chars() {
        if ch == '\n' || ch == '\r' || ch == '\t' || ch == ' ' {
            if !last_space {
                cleaned.push(' ');
                last_space = true;
            }
        } else if !ch.is_control() {
            cleaned.push(ch);
            last_space = false;
        }
    }
    let trimmed = cleaned.trim();
    if trimmed.len() <= MAX_DIAG_DETAIL_BYTES {
        return trimmed.to_string();
    }
    let mut end = MAX_DIAG_DETAIL_BYTES.saturating_sub(3);
    while end > 0 && !trimmed.is_char_boundary(end) {
        end -= 1;
    }
    format!("{}...", trimmed[..end].trim_end())
}

#[cfg(test)]
fn resolve_action_error_hint(
    code: &str,
    hint: &str,
    last_error_text: &str,
) -> (Option<String>, Option<ErrorRecovery>) {
    let is_stockout_code = matches!(code, "GCP_ZONE_STOCKOUT" | "AWS_SPOT_STOCKOUT");
    let structured_hint = hint.trim();
    if !structured_hint.is_empty() {
        let recovery = if is_stockout_code {
            Some(ErrorRecovery::SpotStockout {
                exhausted_zones: extract_exhausted_zones(last_error_text),
            })
        } else {
            classify_error_hint(last_error_text).1
        };
        return (Some(structured_hint.to_string()), recovery);
    }
    if is_stockout_code {
        let exhausted_zones = extract_exhausted_zones(last_error_text);
        let fallback_hint = if code == "AWS_SPOT_STOCKOUT" {
            "AWS Spot GPU capacity is temporarily exhausted in this region. Retry Spot or launch On-Demand."
                .to_string()
        } else {
            "GCP Spot GPU capacity is temporarily exhausted in this region. Retry Spot or launch On-Demand."
                .to_string()
        };
        return (
            Some(fallback_hint),
            Some(ErrorRecovery::SpotStockout { exhausted_zones }),
        );
    }
    classify_error_hint(last_error_text)
}

#[derive(Default)]
struct StderrOutcome {
    last_error_text: String,
    last_error_code: String,
    last_error_hint: String,
}

fn run_action_command_blocking(
    tx: Sender<BackendEvent>,
    action_id: u64,
    mut cmd: Command,
    label: String,
    timeout: Duration,
    worker_handle: Arc<ActiveProcess>,
    action_ctx: ActionContext,
) {
    if worker_handle.is_cancelled() {
        let _ = tx.send(BackendEvent::ActionFinished {
            action_id,
            ok: false,
            cancelled: true,
            message: format!("{label} cancelled."),
            error: None,
        });
        return;
    }

    cmd.stdout(Stdio::piped()).stderr(Stdio::piped());

    let mut child = match cmd.spawn() {
        Ok(c) => c,
        Err(e) => {
            let msg = format!("Failed to start backend: {e}");
            let _ = tx.send(BackendEvent::ActionFinished {
                action_id,
                ok: false,
                cancelled: false,
                message: msg.clone(),
                error: Some(StructuredError::with_hint(
                    msg,
                    "Check that cloudrig.exe is available.",
                )),
            });
            return;
        }
    };

    worker_handle.set_pid(child.id());

    // Drain stdout and stderr concurrently on dedicated helper threads so
    // large output on either pipe can never deadlock on OS pipe buffers.
    let stdout_tx = tx.clone();
    let stdout_handle = child.stdout.take().map(|stdout| {
        thread::spawn(move || {
            let reader = BufReader::new(stdout);
            for line in reader.lines().map_while(Result::ok) {
                let trimmed = line.trim();
                if !trimmed.is_empty() {
                    let _ = stdout_tx.send(BackendEvent::LogLine(trimmed.to_string()));
                }
            }
        })
    });

    let stderr_tx = tx.clone();
    let stderr_handle = child.stderr.take().map(|stderr| {
        thread::spawn(move || {
            let mut outcome = StderrOutcome::default();
            let mut last_error_event: Option<NdjsonEvent> = None;
            let mut last_warn_event: Option<NdjsonEvent> = None;
            let mut raw_non_ndjson = Vec::new();
            let reader = BufReader::new(stderr);
            for line in reader.lines().map_while(Result::ok) {
                let trimmed = line.trim();
                if trimmed.is_empty() {
                    continue;
                }
                if let Some(ev) = parse_ndjson_line(trimmed) {
                    if ev.t == "step" && !ev.id.is_empty() {
                        let _ = stderr_tx.send(BackendEvent::StageEvent {
                            action_id,
                            id: ev.id.clone(),
                            state: ev.state.clone(),
                            text: ev.text.clone(),
                        });
                    }
                    if ev.t == "error" {
                        last_error_event = Some(ev.clone());
                    } else if ev.t == "warn" && (!ev.hint.is_empty() || !ev.code.is_empty()) {
                        last_warn_event = Some(ev.clone());
                    }
                    if !ev.text.is_empty() {
                        let clean = clean_log_message(&ev.text);
                        if ev.t == "error" {
                            outcome.last_error_text = clean.clone();
                            outcome.last_error_code = ev.code.trim().to_string();
                            outcome.last_error_hint = ev.hint.trim().to_string();
                        } else if ev.t == "warn" {
                            let _ = stderr_tx.send(BackendEvent::WarnEvent {
                                action_id,
                                message: clean.clone(),
                            });
                        }
                        let prefix = if ev.t == "error" {
                            "[ERROR]"
                        } else if ev.t == "warn" {
                            "[WARN]"
                        } else if ev.state == "ok" {
                            "[OK]"
                        } else {
                            "[INFO]"
                        };
                        let _ = stderr_tx.send(BackendEvent::LogLine(format!("{prefix} {clean}")));
                    } else if ev.t == "error" {
                        if !ev.code.trim().is_empty() {
                            outcome.last_error_code = ev.code.trim().to_string();
                        }
                        if !ev.hint.trim().is_empty() {
                            outcome.last_error_hint = ev.hint.trim().to_string();
                        }
                    }
                    if ev.t == "error" && !ev.detail.trim().is_empty() {
                        let bounded = sanitize_bounded_detail(&ev.detail);
                        if !bounded.is_empty() {
                            let _ = stderr_tx
                                .send(BackendEvent::LogLine(format!("[DETAIL] {bounded}")));
                        }
                    }
                } else {
                    let clean = clean_log_message(trimmed);
                    raw_non_ndjson.push(line);
                    outcome.last_error_text = clean.clone();
                    outcome.last_error_code.clear();
                    outcome.last_error_hint.clear();
                    let _ = stderr_tx.send(BackendEvent::LogLine(clean));
                }
            }
            if !raw_non_ndjson.is_empty() {
                let joined = raw_non_ndjson.join("\n");
                if let Some(json_summary) = extract_json_error_summary(&joined) {
                    outcome.last_error_text = json_summary;
                }
            }
            (outcome, last_error_event.or(last_warn_event))
        })
    });

    match wait_child_with_timeout(&mut child, timeout, Some(&worker_handle)) {
        WaitOutcome::Cancelled => {
            let _ = tx.send(BackendEvent::ActionFinished {
                action_id,
                ok: false,
                cancelled: true,
                message: format!("{label} cancelled."),
                error: None,
            });
        }
        WaitOutcome::TimedOut => {
            let msg = format!("{label} timed out after {}.", format_timeout(timeout));
            let hint = format!(
                "{label} exceeded the {} timeout and was terminated. Check your network connection or cloud console and try again.",
                format_timeout(timeout)
            );
            let _ = tx.send(BackendEvent::ActionFinished {
                action_id,
                ok: false,
                cancelled: false,
                message: msg.clone(),
                error: Some(StructuredError {
                    message: msg,
                    code: Some("ACTION_TIMEOUT".to_string()),
                    category: Some("timeout".to_string()),
                    hint: Some(hint),
                    recovery: None,
                }),
            });
        }
        WaitOutcome::WaitError(e) => {
            let msg = format!("{label} failed: {e}");
            let _ = tx.send(BackendEvent::ActionFinished {
                action_id,
                ok: false,
                cancelled: worker_handle.is_cancelled(),
                message: msg.clone(),
                error: Some(StructuredError::from_message(msg)),
            });
        }
        WaitOutcome::Exited(status) => {
            let cancelled = worker_handle.is_cancelled();
            if cancelled {
                let _ = tx.send(BackendEvent::ActionFinished {
                    action_id,
                    ok: false,
                    cancelled: true,
                    message: format!("{label} cancelled."),
                    error: None,
                });
                return;
            }
            if let Some(h) = stdout_handle {
                let _ = h.join();
            }
            let (stderr_outcome, last_error_event) = stderr_handle
                .and_then(|h| h.join().ok())
                .unwrap_or_default();
            let ok = status.success();
            let error = if ok {
                None
            } else {
                let mut structured = resolve_structured_error_for_action(
                    stderr_outcome.last_error_text.clone(),
                    last_error_event.as_ref(),
                    &action_ctx,
                );
                if matches!(
                    structured.recovery,
                    Some(ErrorRecovery::SpotStockout { .. })
                ) && !action_ctx.allows_spot_stockout_recovery()
                {
                    let action_classified = classify_structured_error_for_action(
                        &stderr_outcome.last_error_text,
                        &action_ctx,
                    );
                    if action_classified.hint.is_some() {
                        structured.hint = action_classified.hint;
                    }
                    structured.recovery = None;
                }
                Some(structured)
            };
            let message = if ok {
                format!("{label} completed.")
            } else if !stderr_outcome.last_error_text.is_empty() {
                format!("{label} failed: {}", stderr_outcome.last_error_text)
            } else {
                format!("{label} failed.")
            };

            let _ = tx.send(BackendEvent::ActionFinished {
                action_id,
                ok,
                cancelled: false,
                message,
                error,
            });
        }
    }
}

fn extract_session_target(text: &str) -> Option<String> {
    let after = text
        .split_once("streaming to ")
        .map(|(_, rest)| rest)
        .or_else(|| text.split_once("-> ").map(|(_, rest)| rest))?;
    let token = after
        .split_whitespace()
        .next()?
        .trim_matches(|c: char| matches!(c, '(' | ')' | ',' | '.' | ';' | '—' | '-'));
    if token.is_empty() {
        None
    } else {
        Some(token.to_string())
    }
}

fn is_streaming_phase_event(ev: &NdjsonEvent) -> bool {
    ev.t == "step"
        && (ev.id == "session-live"
            || (ev.id == "moonlight" && ev.state.eq_ignore_ascii_case("running")))
}

fn wait_session_child(
    child: &mut Child,
    boot_timeout: Duration,
    streaming_live: &AtomicBool,
    cancel_handle: &ActiveProcess,
) -> WaitOutcome {
    let boot_deadline = Instant::now() + boot_timeout;
    loop {
        match child.try_wait() {
            Ok(Some(status)) => return WaitOutcome::Exited(status),
            Ok(None) => {
                if cancel_handle.is_cancelled() {
                    kill_process_tree(child.id());
                    let _ = child.kill();
                    let _ = child.wait();
                    return WaitOutcome::Cancelled;
                }
                if !streaming_live.load(Ordering::SeqCst) {
                    let now = Instant::now();
                    if now >= boot_deadline {
                        kill_process_tree(child.id());
                        let _ = child.kill();
                        let _ = child.wait();
                        return WaitOutcome::TimedOut;
                    }
                    let remaining = boot_deadline.saturating_duration_since(now);
                    thread::sleep(CHILD_WAIT_POLL_INTERVAL.min(remaining));
                } else {
                    // Timeout disarmed once Moonlight streaming is live so multi-hour
                    // sessions keep Layer 1 auto-stop armed until Moonlight closes.
                    thread::sleep(CHILD_WAIT_POLL_INTERVAL);
                }
            }
            Err(e) => return WaitOutcome::WaitError(e),
        }
    }
}

pub fn run_session(
    tx: Sender<BackendEvent>,
    session_id: u64,
    args: Vec<String>,
    label: impl Into<String>,
) -> Arc<ActiveProcess> {
    let label = label.into();
    let boot_timeout = configured_session_boot_timeout();
    let proc_handle = ActiveProcess::new();
    let worker_handle = Arc::clone(&proc_handle);
    let bin = find_backend();
    thread::spawn(move || {
        let mut cmd = hidden_command(&bin);
        cmd.arg("--json").args(&args);
        run_session_command_blocking(tx, session_id, cmd, label, boot_timeout, worker_handle);
    });
    proc_handle
}

#[cfg(all(test, unix))]
fn run_session_with_command(
    tx: Sender<BackendEvent>,
    session_id: u64,
    cmd: Command,
    label: impl Into<String>,
    boot_timeout: Duration,
) -> Arc<ActiveProcess> {
    let label = label.into();
    let proc_handle = ActiveProcess::new();
    let worker_handle = Arc::clone(&proc_handle);
    thread::spawn(move || {
        run_session_command_blocking(tx, session_id, cmd, label, boot_timeout, worker_handle);
    });
    proc_handle
}

fn run_session_command_blocking(
    tx: Sender<BackendEvent>,
    session_id: u64,
    mut cmd: Command,
    label: String,
    boot_timeout: Duration,
    worker_handle: Arc<ActiveProcess>,
) {
    if worker_handle.is_cancelled() {
        let _ = tx.send(BackendEvent::SessionFinished {
            session_id,
            ok: false,
            cancelled: true,
            message: format!("{label} cancelled."),
            error_hint: None,
            error_recovery: None,
        });
        return;
    }

    cmd.stdout(Stdio::piped()).stderr(Stdio::piped());

    let mut child = match cmd.spawn() {
        Ok(c) => c,
        Err(e) => {
            let _ = tx.send(BackendEvent::SessionFinished {
                session_id,
                ok: false,
                cancelled: false,
                message: format!("Failed to start backend: {e}"),
                error_hint: Some("Check that cloudrig.exe is available.".to_string()),
                error_recovery: None,
            });
            return;
        }
    };

    worker_handle.set_pid(child.id());
    let streaming_live = Arc::new(AtomicBool::new(false));

    let stdout_tx = tx.clone();
    let stdout_handle = child.stdout.take().map(|stdout| {
        thread::spawn(move || {
            let reader = BufReader::new(stdout);
            for line in reader.lines().map_while(Result::ok) {
                let trimmed = line.trim();
                if !trimmed.is_empty() {
                    let _ = stdout_tx.send(BackendEvent::LogLine(trimmed.to_string()));
                }
            }
        })
    });

    let stderr_tx = tx.clone();
    let stderr_streaming_live = Arc::clone(&streaming_live);
    let stderr_handle = child.stderr.take().map(|stderr| {
        thread::spawn(move || {
            let mut last_error_text = String::new();
            let mut raw_non_ndjson = Vec::new();
            let reader = BufReader::new(stderr);
            for line in reader.lines().map_while(Result::ok) {
                let trimmed = line.trim();
                if trimmed.is_empty() {
                    continue;
                }
                if let Some(ev) = parse_ndjson_line(trimmed) {
                    if ev.t == "step" && !ev.id.is_empty() {
                        let _ = stderr_tx.send(BackendEvent::SessionStageEvent {
                            session_id,
                            id: ev.id.clone(),
                            state: ev.state.clone(),
                            text: ev.text.clone(),
                        });
                        if is_streaming_phase_event(&ev)
                            && !stderr_streaming_live.swap(true, Ordering::SeqCst)
                        {
                            let _ = stderr_tx.send(BackendEvent::SessionPhaseChanged {
                                session_id,
                                phase: SessionPhase::Streaming,
                                target: extract_session_target(&ev.text),
                                text: ev.text.clone(),
                            });
                        } else if ev.id == "auto-stop" && ev.state.eq_ignore_ascii_case("running") {
                            let _ = stderr_tx.send(BackendEvent::SessionPhaseChanged {
                                session_id,
                                phase: SessionPhase::Stopping,
                                target: None,
                                text: ev.text.clone(),
                            });
                        }
                    }
                    if !ev.text.is_empty() {
                        let clean = clean_log_message(&ev.text);
                        if ev.t == "error" {
                            last_error_text = clean.clone();
                        }
                        let prefix = if ev.t == "error" {
                            "[ERROR]"
                        } else if ev.t == "warn" {
                            "[WARN]"
                        } else if ev.state == "ok" {
                            "[OK]"
                        } else {
                            "[INFO]"
                        };
                        let _ = stderr_tx.send(BackendEvent::LogLine(format!("{prefix} {clean}")));
                    }
                } else {
                    let clean = clean_log_message(trimmed);
                    raw_non_ndjson.push(line);
                    last_error_text = clean.clone();
                    let _ = stderr_tx.send(BackendEvent::LogLine(clean));
                }
            }
            if !raw_non_ndjson.is_empty() {
                let joined = raw_non_ndjson.join("\n");
                if let Some(json_summary) = extract_json_error_summary(&joined) {
                    last_error_text = json_summary;
                }
            }
            last_error_text
        })
    });

    match wait_session_child(&mut child, boot_timeout, &streaming_live, &worker_handle) {
        WaitOutcome::Cancelled => {
            let _ = tx.send(BackendEvent::SessionFinished {
                session_id,
                ok: false,
                cancelled: true,
                message: format!("{label} cancelled."),
                error_hint: None,
                error_recovery: None,
            });
        }
        WaitOutcome::TimedOut => {
            let _ = tx.send(BackendEvent::SessionFinished {
                session_id,
                ok: false,
                cancelled: false,
                message: format!(
                    "{label} timed out before Moonlight launched (after {}).",
                    format_timeout(boot_timeout)
                ),
                error_hint: Some(format!(
                    "{label} stalled during startup for {} before Moonlight could launch. Click 'Check Bootstrap' to inspect VM setup logs, or 'Stop VM' if you want to halt billing.",
                    format_timeout(boot_timeout)
                )),
                error_recovery: None,
            });
        }
        WaitOutcome::WaitError(e) => {
            let _ = tx.send(BackendEvent::SessionFinished {
                session_id,
                ok: false,
                cancelled: worker_handle.is_cancelled(),
                message: format!("{label} failed: {e}"),
                error_hint: None,
                error_recovery: None,
            });
        }
        WaitOutcome::Exited(status) => {
            let cancelled = worker_handle.is_cancelled();
            if cancelled {
                let _ = tx.send(BackendEvent::SessionFinished {
                    session_id,
                    ok: false,
                    cancelled: true,
                    message: format!("{label} cancelled."),
                    error_hint: None,
                    error_recovery: None,
                });
                return;
            }
            if let Some(h) = stdout_handle {
                let _ = h.join();
            }
            let last_error_text = stderr_handle
                .and_then(|h| h.join().ok())
                .unwrap_or_default();
            let ok = status.success();
            let (hint, recovery) = if ok {
                (None, None)
            } else {
                classify_error_hint(&last_error_text)
            };
            let message = if ok {
                format!("{label} session ended.")
            } else if !last_error_text.is_empty() {
                format!("{label} failed: {last_error_text}")
            } else {
                format!("{label} failed.")
            };

            let _ = tx.send(BackendEvent::SessionFinished {
                session_id,
                ok,
                cancelled: false,
                message,
                error_hint: hint,
                error_recovery: recovery,
            });
        }
    }
}

fn run_command_with_timeout(mut cmd: Command, timeout: Duration) -> Result<Output, String> {
    cmd.stdout(Stdio::piped()).stderr(Stdio::piped());
    let mut child = cmd.spawn().map_err(|e| format!("spawn backend: {e}"))?;

    let stdout_handle = child.stdout.take().map(|mut pipe| {
        thread::spawn(move || {
            let mut buf = Vec::new();
            let _ = pipe.read_to_end(&mut buf);
            buf
        })
    });
    let stderr_handle = child.stderr.take().map(|mut pipe| {
        thread::spawn(move || {
            let mut buf = Vec::new();
            let _ = pipe.read_to_end(&mut buf);
            buf
        })
    });

    match wait_child_with_timeout(&mut child, timeout, None) {
        WaitOutcome::Exited(status) => {
            let stdout = stdout_handle
                .and_then(|h| h.join().ok())
                .unwrap_or_default();
            let stderr = stderr_handle
                .and_then(|h| h.join().ok())
                .unwrap_or_default();
            Ok(Output {
                status,
                stdout,
                stderr,
            })
        }
        WaitOutcome::TimedOut => Err(format!(
            "backend command timed out after {}",
            format_timeout(timeout)
        )),
        WaitOutcome::Cancelled => Err("backend command cancelled".to_string()),
        WaitOutcome::WaitError(e) => Err(format!("wait backend: {e}")),
    }
}

#[allow(clippy::result_large_err)]
fn run_json_cmd_with_bin(bin: &Path, args: &[&str]) -> Result<String, StructuredError> {
    let mut cmd = hidden_command(bin);
    cmd.args(args);
    let out = run_command_with_timeout(cmd, JSON_CMD_TIMEOUT)
        .map_err(|msg| classify_structured_error(&msg))?;
    let stdout = String::from_utf8_lossy(&out.stdout).trim().to_string();
    if !out.status.success() && stdout.is_empty() {
        let stderr = String::from_utf8_lossy(&out.stderr).trim().to_string();
        let mut structured = extract_structured_stderr(&stderr);
        if structured.message.is_empty() {
            structured.message = format!("backend exited with {}", out.status);
        }
        return Err(structured);
    }
    Ok(stdout)
}

enum JsonFetchErrorPolicy {
    Error {
        parse_prefix: &'static str,
        cmd_prefix: &'static str,
    },
    Status {
        provider: Provider,
        generation: u64,
        target_generation: u64,
    },
    OwnStatus,
    GcpDiscover {
        generation: u64,
    },
    AwsDiscover {
        generation: u64,
    },
    Quota {
        provider: Provider,
        generation: u64,
    },
    AwsSpend,
    GcpSpend,
    Bootstrap,
    PairingStatus {
        generation: u64,
    },
    Latency,
    Deps,
    #[cfg(test)]
    Silent,
}

fn normalize_structured_error(mut err: StructuredError) -> StructuredError {
    let cleaned = clean_log_message(&err.message);
    if err.hint.is_none() && err.code.is_none() && err.recovery.is_none() {
        return classify_structured_error(&cleaned);
    }
    err.message = cleaned;
    err
}

enum JsonFetchFailure {
    Parse(serde_json::Error),
    Command(StructuredError),
}

impl JsonFetchFailure {
    fn into_structured(self, parse_prefix: &str) -> StructuredError {
        match self {
            Self::Parse(e) => StructuredError::from_message(format!("{parse_prefix}: {e}")),
            Self::Command(err) => normalize_structured_error(err),
        }
    }
}

impl JsonFetchErrorPolicy {
    fn into_event(self, failure: JsonFetchFailure) -> Option<BackendEvent> {
        match self {
            Self::Error {
                parse_prefix,
                cmd_prefix,
            } => {
                let line = match failure {
                    JsonFetchFailure::Parse(e) => format!("[ERROR] [BACKEND] {parse_prefix}: {e}"),
                    JsonFetchFailure::Command(err) => {
                        let structured = normalize_structured_error(err);
                        format!("[ERROR] [BACKEND] {cmd_prefix}: {}", structured.message)
                    }
                };
                Some(BackendEvent::LogLine(line))
            }
            Self::Status {
                provider,
                generation,
                target_generation,
            } => Some(BackendEvent::StatusError {
                provider,
                generation,
                target_generation,
                error: failure.into_structured("Could not parse status JSON"),
            }),
            Self::OwnStatus => Some(BackendEvent::OwnStatusError(
                failure
                    .into_structured("Could not parse Own PC status JSON")
                    .message,
            )),
            Self::GcpDiscover { generation } => Some(BackendEvent::GcpDiscoverError {
                generation,
                error: failure.into_structured("Could not parse GCP discovery JSON"),
            }),
            Self::AwsDiscover { generation } => Some(BackendEvent::AwsDiscoverError {
                generation,
                error: failure.into_structured("Could not parse AWS discovery JSON"),
            }),
            Self::Quota {
                provider,
                generation,
            } => Some(BackendEvent::QuotaError {
                provider,
                generation,
                error: failure.into_structured("Could not parse quota JSON"),
            }),
            Self::AwsSpend => Some(BackendEvent::AwsSpendError(
                failure.into_structured("Could not parse AWS spend JSON"),
            )),
            Self::GcpSpend => Some(BackendEvent::GcpSpendError(
                failure
                    .into_structured("Could not parse GCP spend JSON")
                    .message,
            )),
            Self::Bootstrap => Some(BackendEvent::BootstrapError(
                failure.into_structured("Could not parse bootstrap status"),
            )),
            Self::PairingStatus { generation } => Some(BackendEvent::PairingStatusLoaded {
                generation,
                status: crate::state::PairingStatus {
                    status: "unknown".to_string(),
                    error: failure
                        .into_structured("Could not parse pairing status")
                        .message,
                    ..Default::default()
                },
            }),
            Self::Latency => Some(BackendEvent::LatencyError(
                failure.into_structured("Could not parse latency JSON"),
            )),
            Self::Deps => Some(BackendEvent::DepsError(
                failure
                    .into_structured("Could not parse dependency check JSON")
                    .message,
            )),
            #[cfg(test)]
            Self::Silent => None,
        }
    }
}

fn dispatch_json_result<T, F>(
    tx: &Sender<BackendEvent>,
    result: Result<String, StructuredError>,
    on_ok: F,
    error_policy: JsonFetchErrorPolicy,
) where
    T: serde::de::DeserializeOwned,
    F: FnOnce(T) -> BackendEvent,
{
    let failure = match result {
        Ok(raw) => match serde_json::from_str::<T>(&raw) {
            Ok(parsed) => {
                let _ = tx.send(on_ok(parsed));
                return;
            }
            Err(e) => JsonFetchFailure::Parse(e),
        },
        Err(e) => JsonFetchFailure::Command(e),
    };
    if let Some(event) = error_policy.into_event(failure) {
        let _ = tx.send(event);
    }
}

fn spawn_json_fetch<T, F, A>(
    tx: Sender<BackendEvent>,
    pre_log: Option<String>,
    args: A,
    on_ok: F,
    error_policy: JsonFetchErrorPolicy,
) where
    T: serde::de::DeserializeOwned,
    F: FnOnce(T) -> BackendEvent + Send + 'static,
    A: AsRef<[&'static str]> + Send + 'static,
{
    let bin = find_backend();
    thread::spawn(move || {
        if let Some(msg) = pre_log {
            let _ = tx.send(BackendEvent::LogLine(msg));
        }
        let result = run_json_cmd_with_bin(&bin, args.as_ref());
        dispatch_json_result(&tx, result, on_ok, error_policy);
    });
}

pub fn fetch_status(
    tx: Sender<BackendEvent>,
    provider: Provider,
    generation: u64,
    target_generation: u64,
    target_args: Vec<String>,
) {
    let bin = find_backend();
    thread::spawn(move || {
        let mut owned_args: Vec<String> = vec![
            provider.as_str().to_string(),
            "status".to_string(),
            "--json".to_string(),
        ];
        owned_args.extend(target_args);
        let arg_refs: Vec<&str> = owned_args.iter().map(|s| s.as_str()).collect();
        let result = run_json_cmd_with_bin(&bin, &arg_refs);
        dispatch_json_result(
            &tx,
            result,
            move |status| BackendEvent::StatusLoaded {
                provider,
                generation,
                target_generation,
                status,
            },
            JsonFetchErrorPolicy::Status {
                provider,
                generation,
                target_generation,
            },
        );
    });
}

pub fn fetch_own_status(tx: Sender<BackendEvent>) {
    spawn_json_fetch(
        tx,
        None,
        ["own", "status", "--json"],
        BackendEvent::OwnStatusLoaded,
        JsonFetchErrorPolicy::OwnStatus,
    );
}

pub fn fetch_gcp_discover(tx: Sender<BackendEvent>, generation: u64) {
    spawn_json_fetch(
        tx,
        None,
        ["gcp", "discover", "--json"],
        move |discovery| BackendEvent::GcpDiscovered {
            generation,
            discovery,
        },
        JsonFetchErrorPolicy::GcpDiscover { generation },
    );
}

pub fn fetch_aws_discover(tx: Sender<BackendEvent>, generation: u64) {
    spawn_json_fetch(
        tx,
        None,
        ["aws", "discover", "--json"],
        move |discovery| BackendEvent::AwsDiscovered {
            generation,
            discovery,
        },
        JsonFetchErrorPolicy::AwsDiscover { generation },
    );
}

pub fn fetch_quota(tx: Sender<BackendEvent>, provider: Provider, generation: u64) {
    spawn_json_fetch(
        tx,
        Some(format!(
            "[INFO] Checking live {} GPU quotas...",
            provider.short_label()
        )),
        [provider.as_str(), "quota", "--json"],
        move |report| BackendEvent::QuotaLoaded {
            provider,
            generation,
            report,
        },
        JsonFetchErrorPolicy::Quota {
            provider,
            generation,
        },
    );
}

pub fn fetch_aws_spend(tx: Sender<BackendEvent>) {
    spawn_json_fetch(
        tx,
        Some("[INFO] Fetching live AWS month-to-date spend...".to_string()),
        ["aws", "spend", "--json"],
        BackendEvent::AwsSpendLoaded,
        JsonFetchErrorPolicy::AwsSpend,
    );
}

pub fn fetch_gcp_spend(tx: Sender<BackendEvent>) {
    spawn_json_fetch(
        tx,
        None,
        ["gcp", "spend", "--json"],
        BackendEvent::GcpSpendLoaded,
        JsonFetchErrorPolicy::GcpSpend,
    );
}

pub fn fetch_pairing_status(tx: Sender<BackendEvent>, generation: u64) {
    spawn_json_fetch(
        tx,
        None,
        ["pair", "status", "--json"],
        move |status| BackendEvent::PairingStatusLoaded { generation, status },
        JsonFetchErrorPolicy::PairingStatus { generation },
    );
}

fn bootstrap_cmd_args(provider: Provider, target_args: &[String]) -> Vec<String> {
    let mut owned_args: Vec<String> = vec![
        "bootstrap-log".into(),
        "--provider".into(),
        provider.as_str().into(),
        "--json".into(),
    ];
    owned_args.extend(target_args.iter().cloned());
    owned_args
}

pub fn fetch_bootstrap(tx: Sender<BackendEvent>, provider: Provider, target_args: Vec<String>) {
    let bin = find_backend();
    thread::spawn(move || {
        let owned_args = bootstrap_cmd_args(provider, &target_args);
        let arg_refs: Vec<&str> = owned_args.iter().map(|s| s.as_str()).collect();
        let result = run_json_cmd_with_bin(&bin, &arg_refs);
        dispatch_json_result(
            &tx,
            result,
            BackendEvent::BootstrapLoaded,
            JsonFetchErrorPolicy::Bootstrap,
        );
    });
}

pub fn fetch_latency(tx: Sender<BackendEvent>, provider: Provider, regions: Vec<String>) {
    let bin = find_backend();
    thread::spawn(move || {
        let _ = tx.send(BackendEvent::LogLine(format!(
            "[INFO] Measuring TCP latency across {} regions...",
            provider.short_label()
        )));

        let mut owned_args: Vec<String> = vec![
            "latency".to_string(),
            "--provider".to_string(),
            provider.as_str().to_string(),
            "--json".to_string(),
        ];
        if !regions.is_empty() {
            owned_args.push("--regions".to_string());
            owned_args.push(regions.join(","));
        }
        let arg_refs: Vec<&str> = owned_args.iter().map(|s| s.as_str()).collect();

        let result = run_json_cmd_with_bin(&bin, &arg_refs);
        dispatch_json_result(
            &tx,
            result,
            BackendEvent::LatencyLoaded,
            JsonFetchErrorPolicy::Latency,
        );
    });
}

pub fn fetch_deps(tx: Sender<BackendEvent>) {
    spawn_json_fetch(
        tx,
        None,
        ["deps", "--json"],
        BackendEvent::DepsLoaded,
        JsonFetchErrorPolicy::Deps,
    );
}

const CRED_TEST_TIMEOUT: Duration = Duration::from_secs(15);
const PREFLIGHT_TIMEOUT: Duration = Duration::from_secs(10);

fn extract_ndjson_status_message(stderr: &str, ok: bool) -> String {
    let mut last_ok = String::new();
    let mut last_err = String::new();
    for line in stderr.lines() {
        if let Some(ev) = parse_ndjson_line(line) {
            match ev.t.as_str() {
                "step" if ev.state == "ok" && !ev.text.trim().is_empty() => {
                    last_ok = ev.text.trim().to_string();
                }
                "error" if !ev.text.trim().is_empty() => {
                    last_err = ev.text.trim().to_string();
                }
                _ => {}
            }
        }
    }
    if ok {
        if !last_ok.is_empty() {
            return clean_log_message(&last_ok);
        }
    } else if !last_err.is_empty() {
        return clean_log_message(&last_err);
    }
    let fallback = extract_clean_stderr(stderr);
    if !fallback.is_empty() {
        return clean_log_message(&fallback);
    }
    String::new()
}

pub fn test_credentials(tx: Sender<BackendEvent>, provider: Provider) {
    let bin = find_backend();
    thread::spawn(move || {
        let mut cmd = hidden_command(&bin);
        cmd.args([provider.as_str(), "test", "--json"]);
        match run_command_with_timeout(cmd, CRED_TEST_TIMEOUT) {
            Ok(out) => {
                let ok = out.status.success();
                let stderr = String::from_utf8_lossy(&out.stderr);
                let stdout = String::from_utf8_lossy(&out.stdout);
                let mut msg = extract_ndjson_status_message(&stderr, ok);
                if msg.is_empty() {
                    let trimmed_out = stdout.trim();
                    if !trimmed_out.is_empty() {
                        msg = clean_log_message(trimmed_out);
                    }
                }
                if msg.is_empty() {
                    msg = if ok {
                        format!("{} credentials verified.", provider.short_label())
                    } else {
                        format!(
                            "{} credential test failed (exit {}).",
                            provider.short_label(),
                            out.status
                        )
                    };
                }
                let _ = tx.send(BackendEvent::CredentialsTested {
                    provider,
                    ok,
                    message: msg,
                });
            }
            Err(e) => {
                let _ = tx.send(BackendEvent::CredentialsTested {
                    provider,
                    ok: false,
                    message: clean_log_message(&e),
                });
            }
        }
    });
}

pub fn run_preflight(tx: Sender<BackendEvent>, provider: Provider) {
    let bin = find_backend();
    thread::spawn(move || {
        let mut cmd = hidden_command(&bin);
        cmd.args(["preflight", "--provider", provider.as_str(), "--json"]);
        let result = match run_command_with_timeout(cmd, PREFLIGHT_TIMEOUT) {
            Ok(out) => {
                let stdout = String::from_utf8_lossy(&out.stdout).trim().to_string();
                if !stdout.is_empty() {
                    serde_json::from_str::<PreflightReport>(&stdout)
                        .map_err(|e| format!("Could not parse preflight JSON: {e}"))
                } else {
                    let stderr = String::from_utf8_lossy(&out.stderr);
                    let clean = extract_clean_stderr(&stderr);
                    Err(if clean.is_empty() {
                        format!("preflight exited with {}", out.status)
                    } else {
                        clean_log_message(&clean)
                    })
                }
            }
            Err(e) => Err(clean_log_message(&e)),
        };
        let _ = tx.send(BackendEvent::PreflightCompleted { provider, result });
    });
}

fn config_list_args() -> &'static [&'static str] {
    &["config", "list", "--json", "--reveal-secrets"]
}

pub fn fetch_config(tx: Sender<BackendEvent>) {
    let bin = find_backend();
    thread::spawn(move || {
        if let Ok(path) = run_json_cmd_with_bin(&bin, &["config", "path"]) {
            let trimmed = path.trim().to_string();
            if !trimmed.is_empty() {
                let _ = tx.send(BackendEvent::ConfigPathLoaded(trimmed));
            }
        }
        let result = run_json_cmd_with_bin(&bin, config_list_args());
        dispatch_json_result(
            &tx,
            result,
            BackendEvent::ConfigLoaded,
            JsonFetchErrorPolicy::Error {
                parse_prefix: "Failed to parse config JSON",
                cmd_prefix: "Failed to load config",
            },
        );
    });
}

fn is_secret_key(k: &str) -> bool {
    let up = k.to_ascii_uppercase();
    up.contains("KEY") || up.contains("TOKEN") || up.contains("PASS") || up.contains("SECRET")
}

fn config_set_stdin_args() -> &'static [&'static str] {
    &["config", "set", "--json", "--stdin"]
}

fn encode_config_set_stdin(entries: &[(String, String)]) -> Result<String, String> {
    let mut payload = String::new();
    for (k, v) in entries {
        if k.contains(['\r', '\n', '=']) {
            return Err(format!("invalid config key: {k}"));
        }
        if v.contains(['\r', '\n']) {
            return Err(format!(
                "invalid config value for {k}: must not contain newlines"
            ));
        }
        payload.push_str(k);
        payload.push('=');
        payload.push_str(v);
        payload.push('\n');
    }
    Ok(payload)
}

fn run_config_set_stdin(
    bin: &Path,
    entries: &[(String, String)],
) -> Result<std::process::Output, String> {
    let payload = encode_config_set_stdin(entries)?;
    let mut child = hidden_command(bin)
        .args(config_set_stdin_args())
        .stdin(Stdio::piped())
        .stdout(Stdio::piped())
        .stderr(Stdio::piped())
        .spawn()
        .map_err(|e| format!("{e}"))?;

    if let Some(mut stdin) = child.stdin.take() {
        let _ = stdin.write_all(payload.as_bytes());
        // Dropping `stdin` closes the pipe so the backend observes EOF.
    }

    child.wait_with_output().map_err(|e| format!("{e}"))
}

struct ConfigSaveJob {
    bin: PathBuf,
    tx: Sender<BackendEvent>,
    section: String,
    section_label: String,
    entries: Vec<(String, String)>,
    refresh_cloud: bool,
}

struct ConfigSaveWorker {
    tx: Sender<ConfigSaveJob>,
}

impl ConfigSaveWorker {
    fn spawn<F>(runner: F) -> Self
    where
        F: Fn(&Path, &[(String, String)]) -> Result<Output, String> + Send + 'static,
    {
        let (job_tx, job_rx) = std::sync::mpsc::channel::<ConfigSaveJob>();
        thread::Builder::new()
            .name("cloudrig-config-save-worker".into())
            .spawn(move || {
                for job in job_rx {
                    execute_config_save_job(job, &runner);
                }
            })
            .expect("failed to spawn config save worker thread");
        Self { tx: job_tx }
    }

    fn enqueue(&self, job: ConfigSaveJob) {
        if let Err(err) = self.tx.send(job) {
            let job = err.0;
            let _ = job.tx.send(BackendEvent::SettingsSaved {
                section: job.section,
                ok: false,
                message: format!(
                    "Failed to queue save for {}: save worker unavailable",
                    job.section_label
                ),
                detail: "Config save worker channel closed unexpectedly.".into(),
                refresh_cloud: false,
            });
        }
    }
}

fn config_save_worker() -> &'static ConfigSaveWorker {
    static SAVE_WORKER: OnceLock<ConfigSaveWorker> = OnceLock::new();
    SAVE_WORKER.get_or_init(|| ConfigSaveWorker::spawn(run_config_set_stdin))
}

fn execute_config_save_job<F>(job: ConfigSaveJob, runner: &F)
where
    F: Fn(&Path, &[(String, String)]) -> Result<Output, String>,
{
    let bin = job.bin;
    let key_summary: Vec<String> = job
        .entries
        .iter()
        .map(|(k, v)| {
            if is_secret_key(k) {
                if v.is_empty() {
                    format!("{k}=(empty)")
                } else {
                    format!("{k}=***")
                }
            } else {
                format!("{k}={v}")
            }
        })
        .collect();

    match runner(&bin, &job.entries) {
        Ok(out) => {
            let stderr = String::from_utf8_lossy(&out.stderr).trim().to_string();
            let clean = extract_clean_stderr(&stderr);
            if out.status.success() {
                let detail = if clean.is_empty() {
                    format!(
                        "Saved {} key(s) [{}]",
                        job.entries.len(),
                        key_summary.join(", ")
                    )
                } else {
                    format!("{clean} [{}]", key_summary.join(", "))
                };
                let _ = job.tx.send(BackendEvent::SettingsSaved {
                    section: job.section,
                    ok: true,
                    message: format!("{} saved to .env", job.section_label),
                    detail,
                    refresh_cloud: job.refresh_cloud,
                });
            } else {
                let reason = if clean.is_empty() {
                    format!("exit status {}", out.status)
                } else {
                    clean
                };
                let _ = job.tx.send(BackendEvent::SettingsSaved {
                    section: job.section,
                    ok: false,
                    message: format!("Failed to save {}: {reason}", job.section_label),
                    detail: format!(
                        "Save failed ({reason}) for keys: {}",
                        key_summary.join(", ")
                    ),
                    refresh_cloud: false,
                });
            }
        }
        Err(e) => {
            let _ = job.tx.send(BackendEvent::SettingsSaved {
                section: job.section,
                ok: false,
                message: format!("Failed to run backend for {}: {e}", job.section_label),
                detail: format!("Could not spawn {} to save settings: {e}", bin.display()),
                refresh_cloud: false,
            });
        }
    }
}

pub fn save_config_batch(
    tx: Sender<BackendEvent>,
    section: String,
    section_label: String,
    entries: Vec<(String, String)>,
    refresh_cloud: bool,
) {
    let bin = find_backend();
    config_save_worker().enqueue(ConfigSaveJob {
        bin,
        tx,
        section,
        section_label,
        entries,
        refresh_cloud,
    });
}

pub fn sync_watchdog_limits(
    tx: Sender<BackendEvent>,
    provider: Provider,
    generation: u64,
    target_args: Vec<String>,
    vm_name: String,
    vm_running: bool,
) {
    let bin = find_backend();
    thread::spawn(move || {
        let mut owned_args: Vec<String> = vec![
            provider.as_str().to_string(),
            "watchdog".to_string(),
            "--sync-limits".to_string(),
        ];
        owned_args.extend(target_args);

        let output = hidden_command(&bin)
            .args(&owned_args)
            .stdout(Stdio::piped())
            .stderr(Stdio::piped())
            .output();

        match output {
            Ok(out) => {
                let stderr = String::from_utf8_lossy(&out.stderr).trim().to_string();
                let stdout = String::from_utf8_lossy(&out.stdout).trim().to_string();
                let clean_err = extract_clean_stderr(&stderr);
                if out.status.success() {
                    let msg = if !stdout.is_empty() {
                        stdout
                    } else if !clean_err.is_empty() {
                        clean_err
                    } else {
                        "Watchdog limits synced to cloud metadata.".to_string()
                    };
                    let _ = tx.send(BackendEvent::WatchdogLimitsSynced {
                        provider,
                        generation,
                        ok: true,
                        vm_name,
                        vm_running,
                        message: msg,
                    });
                } else {
                    let reason = if !clean_err.is_empty() {
                        clean_err
                    } else if !stdout.is_empty() {
                        stdout
                    } else {
                        format!("exit status {}", out.status)
                    };
                    let _ = tx.send(BackendEvent::WatchdogLimitsSynced {
                        provider,
                        generation,
                        ok: false,
                        vm_name,
                        vm_running,
                        message: reason,
                    });
                }
            }
            Err(e) => {
                let _ = tx.send(BackendEvent::WatchdogLimitsSynced {
                    provider,
                    generation,
                    ok: false,
                    vm_name,
                    vm_running,
                    message: format!("Could not run backend: {e}"),
                });
            }
        }
    });
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::state::{AwsDiscovery, BoxStatus, GcpDiscovery, QuotaReport};
    use std::sync::mpsc;
    #[test]
    fn check_backend_async_returns_non_blocking_and_emits_event() {
        let (tx, rx) = mpsc::channel();
        let start = Instant::now();
        check_backend_async(tx);
        let call_elapsed = start.elapsed();
        assert!(
            call_elapsed < Duration::from_millis(200),
            "check_backend_async blocked caller for {:?}",
            call_elapsed
        );

        let ev = rx
            .recv_timeout(Duration::from_secs(5))
            .expect("expected BackendChecked event");
        match ev {
            BackendEvent::BackendChecked { bin_path, .. } => {
                assert!(!bin_path.is_empty(), "bin_path should be populated");
            }
            other => panic!("expected BackendChecked, got {:?}", other),
        }
    }

    #[test]
    fn copy_text_to_clipboard_async_returns_non_blocking_and_emits_event() {
        let (tx, rx) = mpsc::channel();
        let start = Instant::now();
        copy_text_to_clipboard_async(
            tx,
            "line1\nline2\n".to_string(),
            2,
            ClipboardCopyKind::FullLogs,
        );
        let call_elapsed = start.elapsed();
        assert!(
            call_elapsed < Duration::from_millis(200),
            "copy_text_to_clipboard_async blocked caller for {:?}",
            call_elapsed
        );

        let ev = rx
            .recv_timeout(Duration::from_secs(5))
            .expect("expected ClipboardCopied event");
        match ev {
            BackendEvent::ClipboardCopied {
                kind,
                ok,
                line_count,
                error,
            } => {
                assert_eq!(kind, ClipboardCopyKind::FullLogs);
                assert_eq!(line_count, 2);
                if ok {
                    assert!(error.is_none());
                } else {
                    assert!(error.is_some());
                }
            }
            other => panic!("expected ClipboardCopied, got {:?}", other),
        }
    }

    #[test]
    fn copy_text_to_clipboard_async_single_line_returns_non_blocking_and_emits_kind() {
        let (tx, rx) = mpsc::channel();
        let start = Instant::now();
        copy_text_to_clipboard_async(
            tx,
            "single log entry".to_string(),
            1,
            ClipboardCopyKind::SingleLine,
        );
        let call_elapsed = start.elapsed();
        assert!(
            call_elapsed < Duration::from_millis(200),
            "single-line copy_text_to_clipboard_async blocked caller for {:?}",
            call_elapsed
        );

        let ev = rx
            .recv_timeout(Duration::from_secs(5))
            .expect("expected ClipboardCopied event");
        match ev {
            BackendEvent::ClipboardCopied {
                kind,
                ok,
                line_count,
                error,
            } => {
                assert_eq!(kind, ClipboardCopyKind::SingleLine);
                assert_eq!(line_count, 1);
                if ok {
                    assert!(error.is_none());
                } else {
                    assert!(error.is_some());
                }
            }
            other => panic!("expected ClipboardCopied, got {:?}", other),
        }
    }

    #[test]
    fn clean_log_message_parses_multiline_gce_error() {
        let raw = r#"{
  "error": {
    "code": 403,
    "message": "Required 'compute.instances.start' permission for 'projects/demo'",
    "errors": [
      {
        "message": "Required 'compute.instances.start' permission for 'projects/demo'",
        "domain": "global",
        "reason": "forbidden"
      }
    ],
    "status": "PERMISSION_DENIED"
  }
}"#;
        let cleaned = clean_log_message(raw);
        assert_ne!(cleaned, "{");
        assert!(
            !cleaned.contains('\n'),
            "expected single line, got: {cleaned}"
        );
        assert!(cleaned.contains("403"), "missing code: {cleaned}");
        assert!(
            cleaned.contains("PERMISSION_DENIED"),
            "missing status: {cleaned}"
        );
        assert!(cleaned.contains("forbidden"), "missing reason: {cleaned}");
        assert!(
            cleaned.contains("compute.instances.start"),
            "missing message: {cleaned}"
        );
    }

    #[test]
    fn extract_clean_stderr_handles_multiline_gce_json() {
        let raw = r#"gcp API POST https://compute.googleapis.com/x failed (503): {
  "error": {
    "code": 503,
    "message": "The zone 'asia-southeast1-b' does not have enough resources available.",
    "errors": [
      {
        "reason": "ZONE_RESOURCE_POOL_EXHAUSTED",
        "message": "The zone 'asia-southeast1-b' does not have enough resources available."
      }
    ]
  }
}"#;
        let cleaned = extract_clean_stderr(raw);
        assert_ne!(cleaned, "{");
        assert!(!cleaned.contains('\n'));
        assert!(cleaned.contains("503"));
        assert!(cleaned.contains("ZONE_RESOURCE_POOL_EXHAUSTED"));
        assert!(cleaned.contains("does not have enough resources available"));
        assert!(translate_error_hint(&cleaned).is_some());
    }

    #[test]
    fn fallback_gcp_quota_json_deserializes_cleanly() {
        let raw = r#"{
  "provider": "gcp",
  "project": "demo-project",
  "region": "asia-southeast1",
  "all_ok": false,
  "quotas": [
    {
      "metric": "GPUS_ALL_REGIONS",
      "scope": "global",
      "limit": 0,
      "usage": 0,
      "available": 0,
      "ok": false,
      "note": "Required >= 1 for any GPU VM in any region (live check unavailable)"
    }
  ],
  "console_url": "https://console.cloud.google.com/iam-admin/quotas?project=demo-project",
  "warnings": ["GCP_PROJECT is not set"]
}"#;
        let rep: QuotaReport = serde_json::from_str(raw).expect("QuotaReport should deserialize");
        assert!(!rep.all_ok);
        assert_eq!(
            rep.console_url,
            "https://console.cloud.google.com/iam-admin/quotas?project=demo-project"
        );
        assert_eq!(rep.quotas.len(), 1);
        assert_eq!(rep.quotas[0].metric, "GPUS_ALL_REGIONS");
        assert_eq!(rep.warnings, vec!["GCP_PROJECT is not set"]);
    }

    #[test]
    fn fetch_helpers_emit_paired_error_events() {
        let (tx, rx) = mpsc::channel();
        dispatch_json_result(
            &tx,
            Err("offline".into()),
            |status: BoxStatus| BackendEvent::StatusLoaded {
                provider: Provider::Gcp,
                generation: 3,
                target_generation: 7,
                status,
            },
            JsonFetchErrorPolicy::Status {
                provider: Provider::Gcp,
                generation: 3,
                target_generation: 7,
            },
        );
        assert!(matches!(
            rx.try_recv().expect("expected StatusError"),
            BackendEvent::StatusError {
                provider: Provider::Gcp,
                generation: 3,
                target_generation: 7,
                ..
            }
        ));

        dispatch_json_result(
            &tx,
            Ok("not-json".into()),
            |status: BoxStatus| BackendEvent::StatusLoaded {
                provider: Provider::Aws,
                generation: 4,
                target_generation: 8,
                status,
            },
            JsonFetchErrorPolicy::Status {
                provider: Provider::Aws,
                generation: 4,
                target_generation: 8,
            },
        );
        assert!(matches!(
            rx.try_recv().expect("expected StatusError on parse"),
            BackendEvent::StatusError {
                provider: Provider::Aws,
                generation: 4,
                target_generation: 8,
                ..
            }
        ));

        dispatch_json_result(
            &tx,
            Err("rate limited".into()),
            |discovery: GcpDiscovery| BackendEvent::GcpDiscovered {
                generation: 5,
                discovery,
            },
            JsonFetchErrorPolicy::GcpDiscover { generation: 5 },
        );
        assert!(matches!(
            rx.try_recv().expect("expected GcpDiscoverError"),
            BackendEvent::GcpDiscoverError { generation: 5, .. }
        ));

        dispatch_json_result(
            &tx,
            Ok("{bad".into()),
            |discovery: AwsDiscovery| BackendEvent::AwsDiscovered {
                generation: 6,
                discovery,
            },
            JsonFetchErrorPolicy::AwsDiscover { generation: 6 },
        );
        assert!(matches!(
            rx.try_recv().expect("expected AwsDiscoverError"),
            BackendEvent::AwsDiscoverError { generation: 6, .. }
        ));

        dispatch_json_result(
            &tx,
            Err("no creds".into()),
            |report: QuotaReport| BackendEvent::QuotaLoaded {
                provider: Provider::Gcp,
                generation: 7,
                report,
            },
            JsonFetchErrorPolicy::Quota {
                provider: Provider::Gcp,
                generation: 7,
            },
        );
        assert!(matches!(
            rx.try_recv().expect("expected QuotaError"),
            BackendEvent::QuotaError {
                provider: Provider::Gcp,
                generation: 7,
                ..
            }
        ));

        dispatch_json_result(
            &tx,
            Err("access denied".into()),
            BackendEvent::AwsSpendLoaded,
            JsonFetchErrorPolicy::AwsSpend,
        );
        assert!(matches!(
            rx.try_recv().expect("expected AwsSpendError"),
            BackendEvent::AwsSpendError(_)
        ));
        assert!(rx.try_recv().is_err());
    }

    #[cfg(windows)]
    fn encode_powershell_command(script: &str) -> String {
        const TABLE: &[u8; 64] =
            b"ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/";
        let bytes: Vec<u8> = script
            .encode_utf16()
            .flat_map(|u| u.to_le_bytes())
            .collect();
        let mut out = String::with_capacity(bytes.len().div_ceil(3) * 4);
        for chunk in bytes.chunks(3) {
            let b0 = chunk[0] as u32;
            let b1 = chunk.get(1).copied().unwrap_or(0) as u32;
            let b2 = chunk.get(2).copied().unwrap_or(0) as u32;
            let triple = (b0 << 16) | (b1 << 8) | b2;
            out.push(TABLE[((triple >> 18) & 0x3F) as usize] as char);
            out.push(TABLE[((triple >> 12) & 0x3F) as usize] as char);
            if chunk.len() > 1 {
                out.push(TABLE[((triple >> 6) & 0x3F) as usize] as char);
            } else {
                out.push('=');
            }
            if chunk.len() > 2 {
                out.push(TABLE[(triple & 0x3F) as usize] as char);
            } else {
                out.push('=');
            }
        }
        out
    }

    #[cfg(unix)]
    fn shell_command(unix_script: &str, _windows_ps_script: &str) -> Command {
        let mut cmd = Command::new("/bin/sh");
        cmd.args(["-c", unix_script]);
        cmd
    }

    #[cfg(windows)]
    fn shell_command(_unix_script: &str, windows_ps_script: &str) -> Command {
        let mut cmd = Command::new("powershell.exe");
        cmd.args([
            "-NoProfile",
            "-NonInteractive",
            "-EncodedCommand",
            &encode_powershell_command(windows_ps_script),
        ]);
        cmd
    }

    #[cfg(unix)]
    fn sleep_command(secs: u32) -> Command {
        let mut cmd = Command::new("sleep");
        cmd.arg(secs.to_string());
        cmd
    }

    #[cfg(windows)]
    fn sleep_command(secs: u32) -> Command {
        let mut cmd = Command::new("powershell.exe");
        cmd.args([
            "-NoProfile",
            "-NonInteractive",
            "-Command",
            &format!("Start-Sleep -Seconds {secs}"),
        ]);
        cmd
    }

    #[test]
    fn run_action_drains_over_128kib_stdout_while_stderr_open() {
        let (tx, rx) = mpsc::channel();
        // Write >160 KiB to stdout while keeping stderr open, then emit a stderr line and exit 0.
        let unix_script = r#"
i=0
chunk="0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
while [ "$i" -lt 2600 ]; do
  printf '%s\n' "$chunk"
  i=$((i + 1))
done
printf '{"t":"ok","state":"ok","text":"done"}\n' >&2
"#;
        let ps_script = r#"
$chunk = '0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef'
[Console]::Out.Write(($chunk + "`n") * 2600)
[Console]::Out.Flush()
[Console]::Error.WriteLine('{"t":"ok","state":"ok","text":"done"}')
"#;
        let cmd = shell_command(unix_script, ps_script);
        let _proc =
            run_action_with_command(tx, 1, cmd, "Large Output Test", Duration::from_secs(20));

        let deadline = Instant::now() + Duration::from_secs(20);
        let mut finished = None;
        while Instant::now() < deadline {
            match rx.recv_timeout(Duration::from_millis(200)) {
                Ok(BackendEvent::ActionFinished { ok, message, .. }) => {
                    finished = Some((ok, message));
                    break;
                }
                Ok(_) => continue,
                Err(mpsc::RecvTimeoutError::Timeout) => continue,
                Err(mpsc::RecvTimeoutError::Disconnected) => break,
            }
        }
        let (ok, message) = finished.expect("action should finish without deadlocking");
        assert!(ok, "expected ok=true, got message: {message}");
    }

    #[test]
    fn run_action_timeout_kills_child_and_emits_failure() {
        let (tx, rx) = mpsc::channel();
        let cmd = sleep_command(30);
        let _proc = run_action_with_command(tx, 2, cmd, "Timeout Test", Duration::from_millis(150));

        let started = Instant::now();
        let mut finished = None;
        while started.elapsed() < Duration::from_secs(5) {
            match rx.recv_timeout(Duration::from_millis(100)) {
                Ok(BackendEvent::ActionFinished { ok, message, .. }) => {
                    finished = Some((ok, message));
                    break;
                }
                Ok(_) => continue,
                Err(mpsc::RecvTimeoutError::Timeout) => continue,
                Err(mpsc::RecvTimeoutError::Disconnected) => break,
            }
        }
        let (ok, message) = finished.expect("timed out action should emit ActionFinished");
        assert!(!ok);
        assert!(
            message.contains("timed out"),
            "expected timeout message, got: {message}"
        );
    }

    #[test]
    fn run_action_cancel_kills_child_and_emits_failure() {
        let (tx, rx) = mpsc::channel();
        let cmd = sleep_command(30);
        let proc_handle =
            run_action_with_command(tx, 3, cmd, "Cancel Test", Duration::from_secs(10));

        thread::sleep(Duration::from_millis(80));
        proc_handle.cancel();

        let started = Instant::now();
        let mut finished = None;
        while started.elapsed() < Duration::from_secs(5) {
            match rx.recv_timeout(Duration::from_millis(100)) {
                Ok(BackendEvent::ActionFinished {
                    ok,
                    cancelled,
                    message,
                    ..
                }) => {
                    finished = Some((ok, cancelled, message));
                    break;
                }
                Ok(_) => continue,
                Err(mpsc::RecvTimeoutError::Timeout) => continue,
                Err(mpsc::RecvTimeoutError::Disconnected) => break,
            }
        }
        let (ok, cancelled, message) =
            finished.expect("cancelled action should emit ActionFinished");
        assert!(!ok);
        assert!(cancelled);
        assert!(
            message.contains("cancelled"),
            "expected cancelled message, got: {message}"
        );
    }

    #[test]
    fn dispatch_json_result_sends_parsed_event_on_valid_json() {
        let (tx, rx) = mpsc::channel();
        dispatch_json_result(
            &tx,
            Ok(r#"{"exists":true,"status":"RUNNING","zone":"us-central1-a"}"#.to_string()),
            |status| BackendEvent::StatusLoaded {
                provider: Provider::Gcp,
                generation: 1,
                target_generation: 2,
                status,
            },
            JsonFetchErrorPolicy::Status {
                provider: Provider::Gcp,
                generation: 1,
                target_generation: 2,
            },
        );

        match rx.try_recv().expect("expected StatusLoaded event") {
            BackendEvent::StatusLoaded {
                provider,
                generation,
                target_generation,
                status: st,
            } => {
                assert_eq!(provider, Provider::Gcp);
                assert_eq!(generation, 1);
                assert_eq!(target_generation, 2);
                assert!(st.exists);
                assert_eq!(st.state, "RUNNING");
                assert_eq!(st.zone, "us-central1-a");
            }
            other => panic!("unexpected event: {other:?}"),
        }
        assert!(rx.try_recv().is_err());
    }

    #[test]
    fn dispatch_json_result_status_policy_emits_status_error() {
        let (tx, rx) = mpsc::channel();
        dispatch_json_result(
            &tx,
            Ok("not-json".to_string()),
            |status| BackendEvent::StatusLoaded {
                provider: Provider::Aws,
                generation: 3,
                target_generation: 5,
                status,
            },
            JsonFetchErrorPolicy::Status {
                provider: Provider::Aws,
                generation: 3,
                target_generation: 5,
            },
        );
        match rx.try_recv().expect("expected parse StatusError event") {
            BackendEvent::StatusError {
                provider,
                generation,
                target_generation,
                error,
            } => {
                assert_eq!(provider, Provider::Aws);
                assert_eq!(generation, 3);
                assert_eq!(target_generation, 5);
                assert!(error.message.starts_with("Could not parse status JSON: "));
            }
            other => panic!("unexpected event: {other:?}"),
        }

        dispatch_json_result(
            &tx,
            Err("auth expired".into()),
            |status| BackendEvent::StatusLoaded {
                provider: Provider::Aws,
                generation: 3,
                target_generation: 5,
                status,
            },
            JsonFetchErrorPolicy::Status {
                provider: Provider::Aws,
                generation: 3,
                target_generation: 5,
            },
        );
        match rx.try_recv().expect("expected cmd StatusError event") {
            BackendEvent::StatusError {
                provider,
                generation,
                target_generation,
                error,
            } => {
                assert_eq!(provider, Provider::Aws);
                assert_eq!(generation, 3);
                assert_eq!(target_generation, 5);
                assert_eq!(error.message, "auth expired");
            }
            other => panic!("unexpected event: {other:?}"),
        }
        assert!(rx.try_recv().is_err());
    }

    #[test]
    fn dispatch_json_result_silent_policy_drops_parse_and_cmd_errors() {
        let (tx, rx) = mpsc::channel();
        dispatch_json_result(
            &tx,
            Ok("invalid".to_string()),
            BackendEvent::DepsLoaded,
            JsonFetchErrorPolicy::Silent,
        );
        dispatch_json_result(
            &tx,
            Err("command failed".into()),
            BackendEvent::DepsLoaded,
            JsonFetchErrorPolicy::Silent,
        );
        assert!(rx.try_recv().is_err());
    }

    #[test]
    fn dispatch_json_result_bootstrap_policy_formats_parse_and_cleaned_cmd_errors() {
        let (tx, rx) = mpsc::channel();
        dispatch_json_result(
            &tx,
            Ok("invalid".to_string()),
            BackendEvent::BootstrapLoaded,
            JsonFetchErrorPolicy::Bootstrap,
        );
        match rx.try_recv().expect("expected BootstrapError for parse") {
            BackendEvent::BootstrapError(err) => {
                assert!(err
                    .message
                    .starts_with("Could not parse bootstrap status: "));
            }
            other => panic!("unexpected event: {other:?}"),
        }

        let traceback = "ssh failed: Traceback (most recent call last):\n  File \"a.py\", line 1\nRuntimeError: boom\n";
        dispatch_json_result(
            &tx,
            Err(traceback.into()),
            BackendEvent::BootstrapLoaded,
            JsonFetchErrorPolicy::Bootstrap,
        );
        match rx.try_recv().expect("expected BootstrapError for cmd") {
            BackendEvent::BootstrapError(err) => {
                assert_eq!(err.message, "ssh failed: RuntimeError: boom");
            }
            other => panic!("unexpected event: {other:?}"),
        }
        assert!(rx.try_recv().is_err());
    }

    #[test]
    fn dispatch_json_result_error_policy_formats_config_error_logs() {
        let (tx, rx) = mpsc::channel();
        dispatch_json_result(
            &tx,
            Ok("not-a-map".to_string()),
            BackendEvent::ConfigLoaded,
            JsonFetchErrorPolicy::Error {
                parse_prefix: "Failed to parse config JSON",
                cmd_prefix: "Failed to load config",
            },
        );
        match rx.try_recv().expect("expected config parse error log") {
            BackendEvent::LogLine(line) => {
                assert!(line.starts_with("[ERROR] [BACKEND] Failed to parse config JSON: "));
            }
            other => panic!("unexpected event: {other:?}"),
        }

        dispatch_json_result(
            &tx,
            Err("file missing".into()),
            BackendEvent::ConfigLoaded,
            JsonFetchErrorPolicy::Error {
                parse_prefix: "Failed to parse config JSON",
                cmd_prefix: "Failed to load config",
            },
        );
        match rx.try_recv().expect("expected config load error log") {
            BackendEvent::LogLine(line) => {
                assert_eq!(
                    line,
                    "[ERROR] [BACKEND] Failed to load config: file missing"
                );
            }
            other => panic!("unexpected event: {other:?}"),
        }
        assert!(rx.try_recv().is_err());
    }

    #[test]
    fn dispatch_json_result_latency_policy_formats_parse_and_cleaned_cmd_errors() {
        let (tx, rx) = mpsc::channel();
        dispatch_json_result(
            &tx,
            Ok("invalid".to_string()),
            BackendEvent::LatencyLoaded,
            JsonFetchErrorPolicy::Latency,
        );
        match rx.try_recv().expect("expected LatencyError for parse") {
            BackendEvent::LatencyError(err) => {
                assert!(err.message.starts_with("Could not parse latency JSON: "));
            }
            other => panic!("unexpected event: {other:?}"),
        }

        let traceback = "probe failed: Traceback (most recent call last):\n  File \"a.py\", line 1\nRuntimeError: timeout\n";
        dispatch_json_result(
            &tx,
            Err(traceback.into()),
            BackendEvent::LatencyLoaded,
            JsonFetchErrorPolicy::Latency,
        );
        match rx.try_recv().expect("expected LatencyError for cmd") {
            BackendEvent::LatencyError(err) => {
                assert_eq!(err.message, "probe failed: RuntimeError: timeout");
            }
            other => panic!("unexpected event: {other:?}"),
        }
        assert!(rx.try_recv().is_err());
    }

    fn make_temp_dir(prefix: &str) -> PathBuf {
        use std::sync::atomic::{AtomicU64, Ordering};
        static DIR_COUNTER: AtomicU64 = AtomicU64::new(0);
        let seq = DIR_COUNTER.fetch_add(1, Ordering::Relaxed);
        let dir = std::env::temp_dir().join(format!(
            "cloudrig-backend-test-{prefix}-{}-{seq}",
            std::process::id()
        ));
        let _ = std::fs::remove_dir_all(&dir);
        std::fs::create_dir_all(&dir).expect("create temp test dir");
        dir
    }

    #[test]
    fn parse_ndjson_stage_event_with_id() {
        let line = r#"{"t":"step","id":"ip-refresh","state":"ok","text":"IP Assigned (54.169.42.18)","ts":"2026-12-12T18:00:00Z"}"#;
        let ev = parse_ndjson_line(line).expect("should parse valid NDJSON stage event");
        assert_eq!(ev.t, "step");
        assert_eq!(ev.id, "ip-refresh");
        assert_eq!(ev.state, "ok");
        assert_eq!(ev.text, "IP Assigned (54.169.42.18)");
    }

    #[test]
    fn translate_timeout_error_preserves_last_completed_stage() {
        let raw = "Timed out after 180s waiting for Sunshine on 100.88.14.9:47989 (last completed stage: Tailscale Online (100.88.14.9)).";
        let hint = translate_error_hint(raw).expect("timeout error should produce hint");
        assert!(hint.contains("last completed stage: Tailscale Online"));
    }

    #[test]
    fn active_process_cancel_sets_flag() {
        let handle = ActiveProcess::new();
        assert!(!handle.is_cancelled());
        handle.cancel();
        assert!(handle.is_cancelled());
    }

    #[cfg(unix)]
    #[test]
    fn active_process_cancel_returns_quickly_and_terminates_child() {
        let mut child = Command::new("/bin/sleep")
            .arg("30")
            .stdout(Stdio::null())
            .stderr(Stdio::null())
            .spawn()
            .expect("spawn sleep");

        let handle = ActiveProcess::new();
        handle.set_pid(child.id());

        let start = Instant::now();
        handle.cancel();
        let cancel_elapsed = start.elapsed();
        let cancelled = handle.is_cancelled();

        let deadline = Instant::now() + Duration::from_secs(5);
        let mut exited = false;
        while Instant::now() < deadline {
            if let Ok(Some(_)) = child.try_wait() {
                exited = true;
                break;
            }
            thread::sleep(Duration::from_millis(15));
        }
        if !exited {
            let _ = child.kill();
        }
        let _ = child.wait();

        assert!(
            cancel_elapsed < Duration::from_millis(100),
            "ActiveProcess::cancel blocked caller for {:?}",
            cancel_elapsed
        );
        assert!(cancelled);
        assert!(exited, "expected cancelled child process to terminate");
    }

    #[cfg(unix)]
    #[test]
    fn active_process_cancel_before_set_pid_terminates_child() {
        let mut child = Command::new("/bin/sleep")
            .arg("30")
            .stdout(Stdio::null())
            .stderr(Stdio::null())
            .spawn()
            .expect("spawn sleep");

        let handle = ActiveProcess::new();
        handle.cancel();
        let cancelled = handle.is_cancelled();

        handle.set_pid(child.id());

        let deadline = Instant::now() + Duration::from_secs(5);
        let mut exited = false;
        while Instant::now() < deadline {
            if let Ok(Some(_)) = child.try_wait() {
                exited = true;
                break;
            }
            thread::sleep(Duration::from_millis(15));
        }
        if !exited {
            let _ = child.kill();
        }
        let _ = child.wait();

        assert!(cancelled);
        assert!(
            exited,
            "expected child to terminate immediately when set_pid runs after cancel"
        );
    }

    #[test]
    fn run_action_drains_large_stdout_and_stderr_concurrently_without_deadlock() {
        let (tx, rx) = std::sync::mpsc::channel();
        // Emit >128 KiB to stdout AND NDJSON to stderr so sequential reading would deadlock.
        let unix_script = "i=0; while [ $i -lt 2048 ]; do printf 'stdout-line-%04d-xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx\\n' $i; i=$((i+1)); done; printf '{\"t\":\"step\",\"id\":\"vm-start\",\"state\":\"ok\",\"text\":\"VM ready\"}\\n' >&2";
        let ps_script = r#"
$sb = [System.Text.StringBuilder]::new(200000)
for ($i = 0; $i -lt 2048; $i++) {
  [void]$sb.AppendFormat("stdout-line-{0:D4}-xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx`n", $i)
}
[Console]::Out.Write($sb.ToString())
[Console]::Out.Flush()
[Console]::Error.WriteLine('{"t":"step","id":"vm-start","state":"ok","text":"VM ready"}')
"#;
        let cmd = shell_command(unix_script, ps_script);
        let _handle = run_action_with_command(tx, 7, cmd, "LargePipeTest", Duration::from_secs(20));

        let mut saw_stage = false;
        let mut finished = None;
        let deadline = Instant::now() + Duration::from_secs(20);
        while Instant::now() < deadline {
            if let Ok(ev) = rx.recv_timeout(Duration::from_millis(200)) {
                match ev {
                    BackendEvent::StageEvent {
                        action_id,
                        id,
                        state,
                        ..
                    } => {
                        if action_id == 7 && id == "vm-start" && state == "ok" {
                            saw_stage = true;
                        }
                    }
                    BackendEvent::ActionFinished {
                        action_id,
                        ok,
                        cancelled,
                        ..
                    } => {
                        finished = Some((action_id, ok, cancelled));
                        break;
                    }
                    _ => {}
                }
            }
        }
        assert!(saw_stage, "expected StageEvent from stderr");
        assert_eq!(finished, Some((7, true, false)));
    }

    #[test]
    fn run_action_enforces_bounded_timeout() {
        let (tx, rx) = std::sync::mpsc::channel();
        let cmd = sleep_command(30);
        let _handle =
            run_action_with_command(tx, 9, cmd, "TimeoutTest", Duration::from_millis(150));

        let ev = rx
            .recv_timeout(Duration::from_secs(5))
            .expect("expected ActionFinished on timeout");
        match ev {
            BackendEvent::ActionFinished {
                action_id,
                ok,
                cancelled,
                message,
                ..
            } => {
                assert_eq!(action_id, 9);
                assert!(!ok);
                assert!(!cancelled);
                assert!(
                    message.contains("timed out"),
                    "unexpected message: {message}"
                );
            }
            other => panic!("expected ActionFinished, got {other:?}"),
        }
    }

    #[test]
    fn classifies_gcp_multi_zone_stockout_and_extracts_zones() {
        let raw = "Spot capacity exhausted across asia-southeast1-a, asia-southeast1-b, and asia-southeast1-c for n1-standard-4 + nvidia-tesla-t4 (ZONE_RESOURCE_POOL_EXHAUSTED): pool exhausted";
        let (hint, recovery) = classify_error_hint(raw);
        assert!(hint.is_some());
        assert_eq!(
            recovery,
            Some(ErrorRecovery::SpotStockout {
                exhausted_zones: vec![
                    "asia-southeast1-a".to_string(),
                    "asia-southeast1-b".to_string(),
                    "asia-southeast1-c".to_string(),
                ],
            })
        );
    }

    #[test]
    fn classifies_gcp_existing_games_disk_stockout_guard_and_preserves_recovery_details() {
        let raw = r#"Spot capacity exhausted across asia-southeast1-c for n1-standard-4 + nvidia-tesla-t4 (ZONE_RESOURCE_POOL_EXHAUSTED): fallback to other zones was blocked to protect existing games disk "cloudrig-box-games" in asia-southeast1-c. Recovery options: (1) retry with --on-demand in asia-southeast1-c, (2) migrate via snapshot (see docs/VM_TRANSITIONS_AND_STORAGE.md), or (3) rerun with --allow-new-games-disk to create a new empty games disk in another zone"#;
        let (hint, recovery) = classify_error_hint(raw);
        let hint_str = hint.expect("expected actionable hint for disk-zone stockout guard");
        assert!(hint_str.contains("cloudrig-box-games"));
        assert!(hint_str.contains("asia-southeast1-c"));
        assert!(hint_str.contains("--on-demand"));
        assert!(hint_str.contains("--allow-new-games-disk"));
        assert_eq!(
            recovery,
            Some(ErrorRecovery::SpotStockout {
                exhausted_zones: vec!["asia-southeast1-c".to_string()],
            })
        );
    }

    #[test]
    fn classifies_aws_insufficient_instance_capacity() {
        let raw = "Spot capacity exhausted across ap-southeast-1a and ap-southeast-1b for g4dn.xlarge (InsufficientInstanceCapacity): capacity unavailable";
        let (hint, recovery) = classify_error_hint(raw);
        assert!(hint.is_some());
        assert_eq!(
            recovery,
            Some(ErrorRecovery::SpotStockout {
                exhausted_zones: vec!["ap-southeast-1a".to_string(), "ap-southeast-1b".to_string()],
            })
        );
    }

    #[test]
    fn classifies_raw_aws_capacity_error_without_zone_list() {
        let raw = "An error occurred (InsufficientInstanceCapacity) when calling the RunInstances operation";
        let (hint, recovery) = classify_error_hint(raw);
        assert!(hint.unwrap_or_default().contains("AWS Spot GPU capacity"));
        assert_eq!(
            recovery,
            Some(ErrorRecovery::SpotStockout {
                exhausted_zones: vec![],
            })
        );
    }

    #[test]
    fn non_stockout_quota_error_returns_quota_exceeded_recovery() {
        let raw =
            "Quota 'PREEMPTIBLE_NVIDIA_T4_GPUS' exceeded. Limit: 0.0 in region asia-southeast1.";
        let (hint, recovery) = classify_error_hint(raw);
        assert!(hint.unwrap_or_default().contains("GPU quota"));
        assert_eq!(recovery, Some(ErrorRecovery::QuotaExceeded));
    }

    #[test]
    fn classifies_all_non_stockout_error_recovery_variants() {
        let (hint, recovery) = classify_error_hint("AWS vCPU limit reached for G and VT instances");
        assert!(hint.unwrap_or_default().contains("GPU quota"));
        assert_eq!(recovery, Some(ErrorRecovery::QuotaExceeded));

        let (hint, recovery) = classify_error_hint("tailscale auth key expired or missing");
        assert!(hint.unwrap_or_default().contains("Tailscale Auth Key"));
        assert_eq!(recovery, Some(ErrorRecovery::TailscaleAuthKey));

        let (hint, recovery) = classify_error_hint("Moonlight client binary not found in PATH");
        assert!(hint.unwrap_or_default().contains("Moonlight PC client"));
        assert_eq!(recovery, Some(ErrorRecovery::MoonlightMissing));

        let (hint, recovery) = classify_error_hint(
            "timed out after 4m0s waiting for Sunshine (last completed stage: ip)",
        );
        assert!(hint.unwrap_or_default().contains("timed out after"));
        assert_eq!(recovery, Some(ErrorRecovery::BootTimeout));

        let (hint, recovery) =
            classify_error_hint("Sunshine is not listening on port 47989 on host 100.64.0.5");
        assert!(hint.unwrap_or_default().contains("Check Bootstrap"));
        assert_eq!(recovery, Some(ErrorRecovery::BootTimeout));

        let (hint, recovery) = classify_error_hint(
            "googleapi: Error 403: Required 'compute.instances.list' permission",
        );
        assert!(hint
            .unwrap_or_default()
            .contains("Cloud credentials lack permission"));
        assert_eq!(recovery, Some(ErrorRecovery::CloudPermissionDenied));

        let (hint, recovery) = classify_error_hint("some unrelated transient failure");
        assert_eq!(hint, None);
        assert_eq!(recovery, None);
    }

    #[test]
    fn gcp_ondemand_exhaustion_returns_ondemand_hint_without_spot_recovery() {
        let raw = "On-Demand capacity exhausted across asia-southeast1-a and asia-southeast1-b for n1-standard-4 + nvidia-tesla-t4 (ZONE_RESOURCE_POOL_EXHAUSTED): pool exhausted";
        let action = ActionContext::from_args(&["gcp".into(), "create".into()]);
        let (hint, recovery) = classify_error_hint_for_action(raw, &action);
        let hint_text = hint.unwrap_or_default();
        assert!(
            hint_text.contains("On-Demand GPU capacity"),
            "unexpected hint: {hint_text}"
        );
        assert!(hint_text.contains("asia-southeast1-a, asia-southeast1-b"));
        assert_eq!(recovery, None);
    }

    #[test]
    fn aws_ondemand_exhaustion_returns_ondemand_hint_without_spot_recovery() {
        let raw = "On-Demand capacity exhausted across ap-southeast-1a and ap-southeast-1b for g4dn.xlarge (InsufficientInstanceCapacity): capacity unavailable";
        let (hint, recovery) = classify_error_hint(raw);
        let hint_text = hint.unwrap_or_default();
        assert!(
            hint_text.contains("On-Demand GPU capacity"),
            "unexpected hint: {hint_text}"
        );
        assert!(hint_text.contains("ap-southeast-1a, ap-southeast-1b"));
        assert_eq!(recovery, None);
    }

    #[test]
    fn explicit_ondemand_flag_suppresses_spot_recovery_on_raw_capacity_error() {
        let raw = "An error occurred (InsufficientInstanceCapacity) when calling the RunInstances operation";
        let action =
            ActionContext::from_args(&["aws".into(), "create".into(), "--on-demand".into()]);
        assert!(action.is_on_demand);
        let (hint, recovery) = classify_error_hint_for_action(raw, &action);
        let hint_text = hint.unwrap_or_default();
        assert!(
            hint_text.contains("AWS On-Demand GPU capacity"),
            "unexpected hint: {hint_text}"
        );
        assert_eq!(recovery, None);
    }

    #[test]
    fn start_and_open_capacity_errors_never_emit_spot_stockout_recovery() {
        let gcp_raw = "ZONE_RESOURCE_POOL_EXHAUSTED: The zone does not have enough resources";
        let gcp_start = ActionContext::from_args(&[
            "gcp".into(),
            "start".into(),
            "--name".into(),
            "cloudrig-vm".into(),
        ]);
        let (hint, recovery) = classify_error_hint_for_action(gcp_raw, &gcp_start);
        let hint_text = hint.unwrap_or_default();
        assert!(
            hint_text.contains("trying to start your existing VM"),
            "unexpected hint: {hint_text}"
        );
        assert_eq!(recovery, None);

        let aws_raw = "An error occurred (InsufficientInstanceCapacity) when calling the StartInstances operation";
        let aws_open = ActionContext::from_args(&[
            "aws".into(),
            "open".into(),
            "--instance-id".into(),
            "i-0123456789abcdef0".into(),
        ]);
        let (hint, recovery) = classify_error_hint_for_action(aws_raw, &aws_open);
        let hint_text = hint.unwrap_or_default();
        assert!(
            hint_text.contains("trying to start and connect to your existing VM"),
            "unexpected hint: {hint_text}"
        );
        assert_eq!(recovery, None);
    }

    #[test]
    fn nested_image_and_snapshot_create_actions_do_not_emit_spot_stockout_recovery() {
        let raw = "ZONE_RESOURCE_POOL_EXHAUSTED: temporary pool exhaustion";

        let image_create = ActionContext::from_args(&[
            "gcp".into(),
            "image".into(),
            "create".into(),
            "--name".into(),
            "cloudrig-vm".into(),
        ]);
        assert!(!image_create.is_vm_create());
        let (hint, recovery) = classify_error_hint_for_action(raw, &image_create);
        assert!(hint.is_some());
        assert_eq!(recovery, None);

        let snapshot_create =
            ActionContext::from_args(&["gcp".into(), "snapshot".into(), "create".into()]);
        assert!(!snapshot_create.is_vm_create());
        let (hint, recovery) = classify_error_hint_for_action(raw, &snapshot_create);
        assert!(hint.is_some());
        assert_eq!(recovery, None);
    }

    #[test]
    fn spot_vm_create_still_emits_spot_stockout_recovery() {
        let raw = "Spot capacity exhausted across asia-southeast1-a and asia-southeast1-b for g2-standard-4 (ZONE_RESOURCE_POOL_EXHAUSTED)";
        let action = ActionContext::from_args(&["gcp".into(), "create".into()]);
        assert!(action.is_vm_create());
        let (hint, recovery) = classify_error_hint_for_action(raw, &action);
        assert!(hint.unwrap_or_default().contains("Retry Spot"));
        assert_eq!(
            recovery,
            Some(ErrorRecovery::SpotStockout {
                exhausted_zones: vec![
                    "asia-southeast1-a".to_string(),
                    "asia-southeast1-b".to_string(),
                ],
            })
        );
    }

    #[cfg(unix)]
    #[test]
    fn run_action_command_blocking_gates_spot_stockout_by_action_context() {
        let (tx, rx) = mpsc::channel();
        let mut cmd = Command::new("/bin/sh");
        cmd.args([
            "-c",
            r#"echo '{"t":"error","text":"ZONE_RESOURCE_POOL_EXHAUSTED: pool exhausted"}' >&2; exit 1"#,
        ]);
        let start_ctx = ActionContext::from_args(&["gcp".into(), "start".into()]);
        let _proc = run_action_with_command_and_context(
            tx,
            41,
            cmd,
            "Start VM",
            Duration::from_secs(5),
            start_ctx,
        );

        let deadline = Instant::now() + Duration::from_secs(5);
        let mut finished = None;
        while Instant::now() < deadline {
            match rx.recv_timeout(Duration::from_millis(100)) {
                Ok(BackendEvent::ActionFinished { ok, error, .. }) => {
                    let error_hint = error.as_ref().and_then(|e| e.hint.clone());
                    let error_recovery = error.as_ref().and_then(|e| e.recovery.clone());
                    finished = Some((ok, error_hint, error_recovery));
                    break;
                }
                Ok(_) => continue,
                Err(mpsc::RecvTimeoutError::Timeout) => continue,
                Err(mpsc::RecvTimeoutError::Disconnected) => break,
            }
        }
        let (ok, error_hint, error_recovery) = finished.expect("action should finish");
        assert!(!ok);
        assert!(error_hint
            .unwrap_or_default()
            .contains("trying to start your existing VM"));
        assert_eq!(error_recovery, None);
    }

    #[test]
    fn config_set_args_never_contain_secrets() {
        let args = config_set_stdin_args();
        assert_eq!(args, &["config", "set", "--json", "--stdin"]);
    }

    #[test]
    fn encode_config_set_stdin_formats_kv_and_rejects_newlines() {
        let entries = vec![
            ("GITHUB_TOKEN".to_string(), "ghp_secret_123".to_string()),
            ("SUNSHINE_PASS".to_string(), "pass=with=equals".to_string()),
            ("GCP_PROJECT".to_string(), "my-proj".to_string()),
        ];
        let payload = encode_config_set_stdin(&entries).expect("valid entries should encode");
        assert_eq!(
            payload,
            "GITHUB_TOKEN=ghp_secret_123\nSUNSHINE_PASS=pass=with=equals\nGCP_PROJECT=my-proj\n"
        );

        let bad_val = vec![("GITHUB_TOKEN".to_string(), "line1\nEVIL=1".to_string())];
        let err = encode_config_set_stdin(&bad_val).expect_err("newline in value must fail");
        assert!(!err.contains("line1"), "error must not leak secret value");
    }

    #[test]
    fn validate_https_url_accepts_legitimate_urls() {
        for ok in [
            "https://github.com/skyzea1/cloudrig-slint/releases",
            "https://console.cloud.google.com/iam-admin/quotas?project=my-proj-123",
            "https://ap-southeast-1.console.aws.amazon.com/servicequotas/home/services/ec2/quotas/L-3819A6DF",
            "https://console.aws.amazon.com/billing/home#/",
            "https://login.tailscale.com/admin/settings/keys",
            "https://example.com:8443/path?a=1#frag",
        ] {
            assert_eq!(
                validate_https_url(ok),
                Some(ok),
                "expected valid URL: {ok:?}"
            );
        }
    }

    #[test]
    fn validate_https_url_rejects_schemes_hosts_and_metacharacters() {
        for bad in [
            "",
            "http://example.com",
            "file:///C:/Windows/System32/calc.exe",
            "javascript:alert(1)",
            "https://",
            "https:///no-host",
            "https://:443/path",
            "https://user@example.com/path",
            "https://example.com/has space",
            " https://example.com",
            "https://example.com\t",
            "https://example.com/a\nb",
            "https://example.com/a\0b",
            "https://example.com/a\"b",
            "https://example.com/a'b",
            "https://example.com/a&calc",
            "https://example.com/a|calc",
            "https://example.com/a^calc",
            "https://example.com/a%PATH%",
            "https://example.com/a<b",
            "https://example.com/a>b",
            "https://example.com/a`calc`",
            "https://example.com/a;calc",
        ] {
            assert_eq!(
                validate_https_url(bad),
                None,
                "expected invalid URL to be rejected: {bad:?}"
            );
        }
    }

    #[test]
    fn atomic_extraction_writes_target_and_prunes_stale_versions() {
        let dir = make_temp_dir("extract");
        let old_v1 = dir.join("cloudrig-v0.4.0.exe");
        let old_v2 = dir.join("cloudrig-v0.4.9.exe");
        let unrelated = dir.join("keep.txt");
        std::fs::write(&old_v1, b"old1").unwrap();
        std::fs::write(&old_v2, b"old2").unwrap();
        std::fs::write(&unrelated, b"keep").unwrap();

        let payload = b"fake-cloudrig-binary-v0.5.0-payload";
        let extracted =
            extract_backend_to_dir(&dir, "v0.5.0", payload).expect("extraction should succeed");
        assert_eq!(extracted, dir.join("cloudrig-v0.5.0.exe"));
        assert_eq!(std::fs::read(&extracted).unwrap(), payload);

        // Older versioned binaries pruned; unrelated file preserved; no temp files left behind
        assert!(!old_v1.exists(), "old v0.4.0 binary should be pruned");
        assert!(!old_v2.exists(), "old v0.4.9 binary should be pruned");
        assert!(unrelated.exists(), "unrelated files should be preserved");

        let remaining: Vec<String> = std::fs::read_dir(&dir)
            .unwrap()
            .flatten()
            .filter_map(|e| e.file_name().into_string().ok())
            .collect();
        assert!(
            !remaining.iter().any(|n| n.contains(".tmp.")),
            "no temp files should remain: {remaining:?}"
        );

        // Corrupt/truncate target and re-extract -> atomically replaced
        std::fs::write(&extracted, b"short").unwrap();
        let re_extracted = extract_backend_to_dir(&dir, "v0.5.0", payload)
            .expect("re-extraction should replace size-mismatched file");
        assert_eq!(std::fs::read(&re_extracted).unwrap(), payload);

        // Empty payload returns structured empty_payload error
        let empty_err = extract_backend_to_dir(&dir, "v0.5.1", b"")
            .expect_err("empty payload should fail with structured error");
        assert_eq!(empty_err.stage, BackendExtractStage::EmptyPayload);
        assert_eq!(empty_err.target_path, dir.join("cloudrig-v0.5.1.exe"));
        assert!(empty_err.to_string().contains("stage=empty_payload"));

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[test]
    fn same_length_corrupted_cache_triggers_reextraction() {
        let dir = make_temp_dir("sha256-cache");
        let payload = b"valid-cloudrig-embedded-binary-payload-v0.9.0";
        let extracted =
            extract_backend_to_dir(&dir, "v0.9.0", payload).expect("initial extract should pass");
        assert_eq!(std::fs::read(&extracted).unwrap(), payload);

        // Overwrite cached file with different bytes of the exact same length
        let mut corrupted = payload.to_vec();
        let last = corrupted.len() - 1;
        corrupted[0] ^= 0xFF;
        corrupted[last] ^= 0x55;
        assert_eq!(corrupted.len(), payload.len());
        assert_ne!(corrupted.as_slice(), payload);
        std::fs::write(&extracted, &corrupted).unwrap();

        let restored = extract_backend_to_dir(&dir, "v0.9.0", payload)
            .expect("SHA-256 mismatch should trigger re-extraction");
        assert_eq!(restored, extracted);
        assert_eq!(std::fs::read(&restored).unwrap(), payload);

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[test]
    fn extraction_reports_structured_errors_for_invalid_dir_and_rename_failure() {
        let dir = make_temp_dir("extract-errors");

        // 1. create_dir failure: cache dir path points to an existing regular file
        let file_as_dir = dir.join("not-a-directory");
        std::fs::write(&file_as_dir, b"blocker").unwrap();
        let create_err = extract_backend_to_dir(&file_as_dir, "v0.9.0", b"payload")
            .expect_err("file blocking cache directory should fail at create_dir");
        assert_eq!(create_err.stage, BackendExtractStage::CreateDir);
        assert_eq!(create_err.target_path, file_as_dir);
        let msg = create_err.to_string();
        assert!(msg.contains("stage=create_dir"), "got: {msg}");
        assert!(msg.contains("not-a-directory"), "got: {msg}");

        // 2. rename failure: target binary path is a non-empty directory
        let rename_dir = dir.join("rename-case");
        let blocking_target = rename_dir.join("cloudrig-v0.9.0.exe");
        std::fs::create_dir_all(&blocking_target).unwrap();
        std::fs::write(blocking_target.join("nested"), b"occupied").unwrap();
        let rename_err = extract_backend_to_dir(&rename_dir, "v0.9.0", b"payload")
            .expect_err("non-empty directory at target path should fail at rename");
        assert_eq!(rename_err.stage, BackendExtractStage::Rename);
        assert_eq!(rename_err.target_path, blocking_target);
        assert!(rename_err.to_string().contains("stage=rename"));

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[test]
    fn resolve_backend_prefers_embedded_over_sibling_and_preserves_sibling() {
        let dir = make_temp_dir("resolve-embedded-first");
        let exe_dir = dir.join("portable");
        let cache_dir = dir.join("cache");
        std::fs::create_dir_all(&exe_dir).unwrap();

        let sibling = exe_dir.join("cloudrig.exe");
        let stale_sibling_bytes = b"stale-sibling-v0.1.0";
        std::fs::write(&sibling, stale_sibling_bytes).unwrap();

        let embedded_payload = b"embedded-backend-v0.9.0";
        let res = resolve_backend_with(
            None,
            Some(&exe_dir),
            Some(|| extract_backend_to_dir(&cache_dir, "v0.9.0", embedded_payload)),
            "cloudrig.exe",
        );

        assert_eq!(res.source, BackendSource::Embedded);
        assert!(res.extract_error.is_none());
        assert_eq!(res.path, cache_dir.join("cloudrig-v0.9.0.exe"));
        assert_eq!(std::fs::read(&res.path).unwrap(), embedded_payload);
        // Existing user sibling binary on disk must remain untouched
        assert_eq!(std::fs::read(&sibling).unwrap(), stale_sibling_bytes);

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[test]
    fn resolve_backend_bundled_extraction_error_does_not_fall_back_to_sibling() {
        let dir = make_temp_dir("resolve-bundled-err");
        let exe_dir = dir.join("portable");
        std::fs::create_dir_all(&exe_dir).unwrap();
        let sibling = exe_dir.join("cloudrig.exe");
        std::fs::write(&sibling, b"stale-sibling").unwrap();

        let invalid_cache_dir = dir.join("blocked-cache");
        std::fs::write(&invalid_cache_dir, b"file-not-dir").unwrap();

        let res = resolve_backend_with(
            None,
            Some(&exe_dir),
            Some(|| extract_backend_to_dir(&invalid_cache_dir, "v0.9.0", b"embedded-payload")),
            "cloudrig.exe",
        );

        assert_eq!(res.source, BackendSource::Embedded);
        let err = res
            .extract_error
            .expect("bundled extraction failure must be surfaced");
        assert_eq!(err.stage, BackendExtractStage::CreateDir);
        assert_eq!(res.path, invalid_cache_dir);
        assert_ne!(res.path, sibling);
        assert_ne!(res.path, PathBuf::from("cloudrig.exe"));

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[test]
    fn resolve_backend_env_override_takes_precedence_over_embedded_and_sibling() {
        let dir = make_temp_dir("resolve-env-override");
        let exe_dir = dir.join("portable");
        std::fs::create_dir_all(&exe_dir).unwrap();
        std::fs::write(exe_dir.join("cloudrig.exe"), b"sibling").unwrap();

        let custom = dir.join("custom-cloudrig.exe");
        let env_val = backend_path_from_env_value(Some(std::ffi::OsString::from(format!(
            "  {}  ",
            custom.display()
        ))));
        assert_eq!(env_val.as_ref(), Some(&custom));
        assert_eq!(
            backend_path_from_env_value(Some(std::ffi::OsString::from("   "))),
            None
        );

        let res = resolve_backend_with(
            env_val,
            Some(&exe_dir),
            Some(|| -> Result<PathBuf, BackendExtractError> {
                panic!("embedded extraction should not run when CLOUDRIG_BACKEND_PATH is set");
            }),
            "cloudrig.exe",
        );

        assert_eq!(res.source, BackendSource::EnvOverride);
        assert!(res.extract_error.is_none());
        assert_eq!(res.path, custom);

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[test]
    fn resolve_backend_unbundled_uses_sibling_then_path_fallback() {
        let dir = make_temp_dir("resolve-unbundled");
        let exe_dir = dir.join("dev");
        std::fs::create_dir_all(&exe_dir).unwrap();

        // Without sibling -> PATH lookup
        let path_res = resolve_backend_with(
            None,
            Some(&exe_dir),
            None::<fn() -> Result<PathBuf, BackendExtractError>>,
            "cloudrig.exe",
        );
        assert_eq!(path_res.source, BackendSource::PathLookup);
        assert!(path_res.extract_error.is_none());
        assert_eq!(path_res.path, PathBuf::from("cloudrig.exe"));

        // With sibling -> Sibling
        let sibling = exe_dir.join("cloudrig.exe");
        std::fs::write(&sibling, b"dev-build").unwrap();
        let sibling_res = resolve_backend_with(
            None,
            Some(&exe_dir),
            None::<fn() -> Result<PathBuf, BackendExtractError>>,
            "cloudrig.exe",
        );
        assert_eq!(sibling_res.source, BackendSource::Sibling);
        assert!(sibling_res.extract_error.is_none());
        assert_eq!(sibling_res.path, sibling);

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[test]
    fn pruning_skips_unremovable_stale_entries_and_keeps_cleaning() {
        let dir = make_temp_dir("extract-locked");
        // A directory named like a stale binary cannot be removed by fs::remove_file on any OS,
        // simulating a locked/in-use older binary during pruning.
        let locked_stale = dir.join("cloudrig-v0.3.0.exe");
        std::fs::create_dir_all(&locked_stale).unwrap();
        let removable_stale = dir.join("cloudrig-v0.4.0.exe");
        std::fs::write(&removable_stale, b"old-binary").unwrap();

        let payload = b"fake-cloudrig-binary-v0.5.0-payload";
        let extracted = extract_backend_to_dir(&dir, "v0.5.0", payload)
            .expect("extraction should succeed even when one stale entry cannot be removed");

        assert_eq!(extracted, dir.join("cloudrig-v0.5.0.exe"));
        assert!(extracted.exists(), "active binary should exist");
        assert!(
            !removable_stale.exists(),
            "other removable stale binaries should still be pruned"
        );
        assert!(
            locked_stale.exists(),
            "unremovable entry should be skipped without failing extraction"
        );

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[test]
    fn concurrent_extraction_succeeds_without_corruption() {
        let dir = make_temp_dir("concurrent-extract");
        let payload = vec![0x5Au8; 64 * 1024];

        let mut handles = Vec::new();
        for _ in 0..8 {
            let d = dir.clone();
            let p = payload.clone();
            handles.push(thread::spawn(move || {
                extract_backend_to_dir(&d, "v0.5.0", &p)
            }));
        }

        for h in handles {
            let path = h.join().expect("thread panicked").expect("extract failed");
            assert_eq!(path, dir.join("cloudrig-v0.5.0.exe"));
            assert_eq!(std::fs::read(&path).unwrap().len(), payload.len());
        }

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[test]
    fn action_timeout_exceeds_json_cmd_timeout() {
        assert!(ACTION_TIMEOUT > JSON_CMD_TIMEOUT);
    }

    #[test]
    fn run_action_drains_large_stdout_and_stderr_without_deadlock() {
        // Emit >256 KB to stdout (exceeding OS pipe buffer) before stderr closes,
        // alongside NDJSON stderr lines. Sequential stderr-then-stdout draining would deadlock.
        let unix_script = r#"
            printf '{"t":"info","state":"ok","text":"starting job"}\n' >&2
            yes "stdout-line-0123456789abcdef0123456789abcdef" | head -n 6000
            printf '{"t":"warn","state":"","text":"almost done"}\n' >&2
            "#;
        let ps_script = r#"
[Console]::Error.WriteLine('{"t":"info","state":"ok","text":"starting job"}')
[Console]::Error.Flush()
[Console]::Out.Write(("stdout-line-0123456789abcdef0123456789abcdef`n") * 6000)
[Console]::Out.Flush()
[Console]::Error.WriteLine('{"t":"warn","state":"","text":"almost done"}')
[Console]::Error.Flush()
"#;
        let cmd = shell_command(unix_script, ps_script);

        let (tx, rx) = mpsc::channel();
        let start = Instant::now();
        let _handle =
            run_action_with_command(tx, 101, cmd, "Large output test", Duration::from_secs(20));

        let mut stdout_count = 0usize;
        let mut saw_ok_ndjson = false;
        let mut saw_warn_ndjson = false;
        let mut saw_warn_event = false;
        let mut finished = None;

        let deadline = Instant::now() + Duration::from_secs(20);
        while Instant::now() < deadline {
            if let Ok(ev) = rx.recv_timeout(Duration::from_millis(200)) {
                match ev {
                    BackendEvent::LogLine(line) => {
                        if line == "stdout-line-0123456789abcdef0123456789abcdef" {
                            stdout_count += 1;
                        } else if line == "[OK] starting job" {
                            saw_ok_ndjson = true;
                        } else if line == "[WARN] almost done" {
                            saw_warn_ndjson = true;
                        }
                    }
                    BackendEvent::WarnEvent { action_id, message } => {
                        if action_id == 101 && message == "almost done" {
                            saw_warn_event = true;
                        }
                    }
                    BackendEvent::ActionFinished {
                        ok, message, error, ..
                    } => {
                        finished = Some((ok, message, error.and_then(|e| e.hint)));
                        break;
                    }
                    _ => {}
                }
            }
        }
        assert!(
            start.elapsed() < Duration::from_secs(20),
            "should finish quickly without pipe deadlock"
        );

        assert_eq!(stdout_count, 6000);
        assert!(saw_ok_ndjson, "expected formatted NDJSON [OK] log line");
        assert!(saw_warn_ndjson, "expected formatted NDJSON [WARN] log line");
        assert!(saw_warn_event, "expected WarnEvent for NDJSON warn line");
        let (ok, message, error_hint) = finished.expect("ActionFinished must be emitted");
        assert!(ok, "action should succeed: {message}");
        assert_eq!(message, "Large output test completed.");
        assert!(error_hint.is_none());
    }

    #[test]
    fn run_action_terminates_stalled_subprocess_on_timeout() {
        let cmd = sleep_command(30);

        let (tx, rx) = mpsc::channel();
        let start = Instant::now();
        let _handle =
            run_action_with_command(tx, 102, cmd, "Stalled action", Duration::from_millis(200));

        let ev = rx
            .recv_timeout(Duration::from_secs(5))
            .expect("ActionFinished must be emitted on timeout");
        let elapsed = start.elapsed();
        assert!(
            elapsed < Duration::from_secs(5),
            "timed-out action took too long: {elapsed:?}"
        );

        let (ok, message, error_hint) = match ev {
            BackendEvent::ActionFinished {
                ok, message, error, ..
            } => (ok, message, error.and_then(|e| e.hint)),
            other => panic!("expected ActionFinished on timeout, got {other:?}"),
        };
        assert!(!ok, "timed-out action must report ok=false");
        assert!(
            message.contains("timed out"),
            "expected timeout message, got: {message}"
        );
        assert!(error_hint.is_some());
    }

    #[test]
    fn parse_ndjson_line_deserializes_v6_and_v7_error_events() {
        let v6 = r#"{"t":"error","text":"gcp auth failed","ts":"2026-01-01T00:00:00Z"}"#;
        let ev6 = parse_ndjson_line(v6).expect("v6 error line should parse");
        assert_eq!(ev6.t, "error");
        assert_eq!(ev6.text, "gcp auth failed");
        assert!(ev6.code.is_empty());
        assert!(ev6.category.is_empty());
        assert!(ev6.hint.is_empty());
        assert!(ev6.recovery.is_empty());

        let v7 = r#"{"t":"error","text":"gcp auth failed","code":"GCP_AUTH_EXPIRED","category":"auth","hint":"Backend custom auth hint","recovery":"refresh_gcp_auth","ts":"2026-01-01T00:00:00Z"}"#;
        let ev7 = parse_ndjson_line(v7).expect("v7 error line should parse");
        assert_eq!(ev7.t, "error");
        assert_eq!(ev7.code, "GCP_AUTH_EXPIRED");
        assert_eq!(ev7.category, "auth");
        assert_eq!(ev7.hint, "Backend custom auth hint");
        assert_eq!(ev7.recovery, "refresh_gcp_auth");

        let resolved = extract_structured_stderr(v7);
        assert_eq!(resolved.code.as_deref(), Some("GCP_AUTH_EXPIRED"));
        assert_eq!(resolved.category.as_deref(), Some("auth"));
        assert_eq!(resolved.hint.as_deref(), Some("Backend custom auth hint"));
    }

    #[test]
    fn classify_error_hint_covers_new_fallback_failure_modes() {
        let gcp_auth = classify_structured_error(
            "gcp auth failed: set GCP_CREDENTIALS_FILE to a service account JSON key or run `gcloud auth login`",
        );
        assert_eq!(gcp_auth.code.as_deref(), Some("GCP_AUTH_EXPIRED"));
        assert!(gcp_auth
            .hint
            .as_deref()
            .is_some_and(|h| h.contains("gcloud auth login")));

        let aws_shim = classify_structured_error(
            "aws.cmd failed: ModuleNotFoundError: No module named 'awscli'",
        );
        assert_eq!(aws_shim.code.as_deref(), Some("AWS_CLI_BROKEN"));
        assert!(aws_shim
            .hint
            .as_deref()
            .is_some_and(|h| h.contains("AWS CLI v2")));

        let ssh_err = classify_structured_error(
            "ssh to gamer@100.64.0.10 failed (VM may still be booting): Connection refused",
        );
        assert_eq!(ssh_err.code.as_deref(), Some("SSH_CONNECT_FAILED"));
        assert!(ssh_err
            .hint
            .as_deref()
            .is_some_and(|h| h.contains("Check Bootstrap")));

        let pair_err = classify_structured_error("sunshine rejected PIN (401): unauthorized");
        assert_eq!(pair_err.code.as_deref(), Some("SUNSHINE_PAIR_FAILED"));
        assert!(pair_err
            .hint
            .as_deref()
            .is_some_and(|h| h.contains("Sunshine pairing failed")));
    }

    #[test]
    fn run_command_with_timeout_drains_large_output_and_enforces_timeout() {
        // Large output succeeds without deadlock
        let unix_script =
            "yes '0123456789abcdef0123456789abcdef' | head -n 8000; yes 'err-line' | head -n 4000 >&2";
        let ps_script = r#"
[Console]::Out.Write(("0123456789abcdef0123456789abcdef`n") * 8000)
[Console]::Out.Flush()
[Console]::Error.Write(("err-line`n") * 4000)
[Console]::Error.Flush()
"#;
        let large_cmd = shell_command(unix_script, ps_script);
        let out = run_command_with_timeout(large_cmd, Duration::from_secs(20))
            .expect("large output command should succeed");
        assert!(out.status.success());
        assert!(out.stdout.len() > 256 * 1024);
        assert!(out.stderr.len() > 32 * 1024);

        // Stalled command times out and is terminated
        let slow_cmd = sleep_command(30);
        let start = Instant::now();
        let err = run_command_with_timeout(slow_cmd, Duration::from_millis(200))
            .expect_err("stalled command should time out");
        assert!(start.elapsed() < Duration::from_secs(5));
        assert!(
            err.contains("timed out"),
            "expected timeout error, got: {err}"
        );
    }

    #[cfg(unix)]
    fn fake_exit_status(code: i32) -> ExitStatus {
        use std::os::unix::process::ExitStatusExt;
        ExitStatus::from_raw(code << 8)
    }

    #[cfg(windows)]
    fn fake_exit_status(code: i32) -> ExitStatus {
        use std::os::windows::process::ExitStatusExt;
        ExitStatus::from_raw(code as u32)
    }

    #[test]
    fn config_save_worker_executes_jobs_strictly_sequentially_in_fifo_order() {
        use std::sync::atomic::AtomicUsize;

        let in_flight = Arc::new(AtomicUsize::new(0));
        let max_in_flight = Arc::new(AtomicUsize::new(0));
        let executed_keys = Arc::new(Mutex::new(Vec::<String>::new()));

        let in_flight_cb = Arc::clone(&in_flight);
        let max_in_flight_cb = Arc::clone(&max_in_flight);
        let executed_keys_cb = Arc::clone(&executed_keys);

        let worker = ConfigSaveWorker::spawn(move |_bin, entries| {
            let current = in_flight_cb.fetch_add(1, Ordering::SeqCst) + 1;
            max_in_flight_cb.fetch_max(current, Ordering::SeqCst);
            thread::sleep(Duration::from_millis(20));
            if let Ok(mut guard) = executed_keys_cb.lock() {
                for (k, v) in entries {
                    guard.push(format!("{k}={v}"));
                }
            }
            in_flight_cb.fetch_sub(1, Ordering::SeqCst);
            Ok(Output {
                status: fake_exit_status(0),
                stdout: Vec::new(),
                stderr: Vec::new(),
            })
        });

        let (tx, rx) = mpsc::channel();
        for idx in 1..=4 {
            worker.enqueue(ConfigSaveJob {
                bin: PathBuf::from("cloudrig"),
                tx: tx.clone(),
                section: format!("sec-{idx}"),
                section_label: format!("Section {idx}"),
                entries: vec![(format!("KEY_{idx}"), format!("val-{idx}"))],
                refresh_cloud: idx == 4,
            });
        }

        let mut received = Vec::new();
        for _ in 0..4 {
            let ev = rx
                .recv_timeout(Duration::from_secs(5))
                .expect("expected SettingsSaved event");
            match ev {
                BackendEvent::SettingsSaved {
                    section,
                    ok,
                    refresh_cloud,
                    ..
                } => received.push((section, ok, refresh_cloud)),
                other => panic!("expected SettingsSaved, got {other:?}"),
            }
        }

        assert_eq!(
            max_in_flight.load(Ordering::SeqCst),
            1,
            "save worker must never run two config saves concurrently"
        );
        assert_eq!(
            executed_keys.lock().unwrap().as_slice(),
            &["KEY_1=val-1", "KEY_2=val-2", "KEY_3=val-3", "KEY_4=val-4"]
        );
        assert_eq!(
            received,
            vec![
                ("sec-1".to_string(), true, false),
                ("sec-2".to_string(), true, false),
                ("sec-3".to_string(), true, false),
                ("sec-4".to_string(), true, true),
            ]
        );
    }

    #[test]
    fn config_save_worker_continues_after_spawn_error_and_nonzero_exit() {
        let worker = ConfigSaveWorker::spawn(|_bin, entries| {
            let key = entries.first().map(|(k, _)| k.as_str()).unwrap_or("");
            match key {
                "SPAWN_ERR" => Err("simulated spawn failure".into()),
                "NONZERO_EXIT" => Ok(Output {
                    status: fake_exit_status(1),
                    stdout: Vec::new(),
                    stderr: b"invalid config value".to_vec(),
                }),
                _ => Ok(Output {
                    status: fake_exit_status(0),
                    stdout: Vec::new(),
                    stderr: Vec::new(),
                }),
            }
        });

        let (tx, rx) = mpsc::channel();
        worker.enqueue(ConfigSaveJob {
            bin: PathBuf::from("cloudrig"),
            tx: tx.clone(),
            section: "first".into(),
            section_label: "First".into(),
            entries: vec![("SPAWN_ERR".into(), "1".into())],
            refresh_cloud: true,
        });
        worker.enqueue(ConfigSaveJob {
            bin: PathBuf::from("cloudrig"),
            tx: tx.clone(),
            section: "second".into(),
            section_label: "Second".into(),
            entries: vec![("NONZERO_EXIT".into(), "2".into())],
            refresh_cloud: true,
        });
        worker.enqueue(ConfigSaveJob {
            bin: PathBuf::from("cloudrig"),
            tx: tx.clone(),
            section: "third".into(),
            section_label: "Third".into(),
            entries: vec![("GOOD_KEY".into(), "ok".into())],
            refresh_cloud: true,
        });

        let ev1 = rx.recv_timeout(Duration::from_secs(5)).expect("event 1");
        let ev2 = rx.recv_timeout(Duration::from_secs(5)).expect("event 2");
        let ev3 = rx.recv_timeout(Duration::from_secs(5)).expect("event 3");

        match ev1 {
            BackendEvent::SettingsSaved {
                section,
                ok,
                message,
                refresh_cloud,
                ..
            } => {
                assert_eq!(section, "first");
                assert!(!ok);
                assert!(!refresh_cloud);
                assert!(message.contains("simulated spawn failure"));
            }
            other => panic!("expected SettingsSaved for job 1, got {other:?}"),
        }

        match ev2 {
            BackendEvent::SettingsSaved {
                section,
                ok,
                message,
                refresh_cloud,
                ..
            } => {
                assert_eq!(section, "second");
                assert!(!ok);
                assert!(!refresh_cloud);
                assert!(message.contains("invalid config value"));
            }
            other => panic!("expected SettingsSaved for job 2, got {other:?}"),
        }

        match ev3 {
            BackendEvent::SettingsSaved {
                section,
                ok,
                refresh_cloud,
                ..
            } => {
                assert_eq!(section, "third");
                assert!(ok);
                assert!(refresh_cloud);
            }
            other => panic!("expected SettingsSaved for job 3, got {other:?}"),
        }
    }

    #[test]
    fn is_missing_binary_spawn_error_matches_unix_and_windows_not_found_errors() {
        assert!(is_missing_binary_spawn_error(
            "spawn backend: No such file or directory (os error 2)"
        ));
        assert!(is_missing_binary_spawn_error(
            "spawn backend: The system cannot find the file specified. (os error 2)"
        ));
        assert!(is_missing_binary_spawn_error(
            "spawn backend: The system cannot find the path specified. (os error 3)"
        ));
        assert!(!is_missing_binary_spawn_error(
            "spawn backend: Permission denied (os error 13)"
        ));
        assert!(!is_missing_binary_spawn_error(
            "command timed out after 10s"
        ));
    }

    #[test]
    fn check_backend_contract_reports_missing_binary() {
        // Missing parent directory triggers ERROR_PATH_NOT_FOUND (os error 3) on Windows
        // and ENOENT (os error 2) on Unix.
        let missing_dir = PathBuf::from("/nonexistent/cloudrig-missing-binary-for-test");
        let err = check_backend_contract(&missing_dir).expect_err("missing binary must fail");
        assert!(
            err.contains("not found"),
            "expected not found error for missing dir, got: {err}"
        );

        // Missing file in an existing directory triggers ERROR_FILE_NOT_FOUND (os error 2) on Windows.
        let missing_file = std::env::temp_dir().join("cloudrig-missing-binary-for-test.exe");
        let err = check_backend_contract(&missing_file).expect_err("missing binary must fail");
        assert!(
            err.contains("not found"),
            "expected not found error for missing file, got: {err}"
        );
    }

    #[cfg(unix)]
    fn write_temp_contract_script(name: &str, body: &str) -> PathBuf {
        use std::os::unix::fs::PermissionsExt;
        let dir = std::env::temp_dir().join(format!(
            "cloudrig-contract-test-{}-{}",
            std::process::id(),
            name
        ));
        let _ = std::fs::create_dir_all(&dir);
        let script = dir.join("cloudrig");
        std::fs::write(&script, body).expect("write mock cloudrig script");
        let mut perms = std::fs::metadata(&script).unwrap().permissions();
        perms.set_mode(0o755);
        std::fs::set_permissions(&script, perms).unwrap();
        script
    }

    #[cfg(unix)]
    #[test]
    fn check_backend_contract_accepts_matching_events_version() {
        let script = write_temp_contract_script(
            "match",
            &format!(
                "#!/bin/sh\necho '{{\"events_version\":{EXPECTED_EVENTS_VERSION},\"commands\":[]}}'\n"
            ),
        );
        let payload = check_backend_contract(&script).expect("matching contract should succeed");
        assert_eq!(payload.events_version, EXPECTED_EVENTS_VERSION);
        let _ = std::fs::remove_dir_all(script.parent().unwrap());
    }

    #[cfg(unix)]
    #[test]
    fn check_backend_contract_rejects_mismatched_events_version() {
        let script = write_temp_contract_script(
            "mismatch",
            "#!/bin/sh\necho '{\"events_version\":99,\"commands\":[]}'\n",
        );
        let err = check_backend_contract(&script).expect_err("mismatched version must fail");
        assert!(
            err.contains("events_version=99"),
            "error should report backend version, got: {err}"
        );
        assert!(
            err.contains(&format!("events_version={EXPECTED_EVENTS_VERSION}")),
            "error should report expected version, got: {err}"
        );
        let _ = std::fs::remove_dir_all(script.parent().unwrap());
    }

    #[cfg(unix)]
    #[test]
    fn check_backend_contract_rejects_invalid_json_and_nonzero_exit() {
        let invalid = write_temp_contract_script("invalid", "#!/bin/sh\necho 'not-json'\n");
        let err = check_backend_contract(&invalid).expect_err("invalid JSON must fail");
        assert!(
            err.contains("invalid `--contract` JSON"),
            "expected invalid JSON error, got: {err}"
        );
        let _ = std::fs::remove_dir_all(invalid.parent().unwrap());

        let failing = write_temp_contract_script(
            "failing",
            "#!/bin/sh\necho 'unknown flag --contract' >&2\nexit 1\n",
        );
        let err = check_backend_contract(&failing).expect_err("non-zero exit must fail");
        assert!(
            err.contains("`--contract` failed"),
            "expected contract failed error, got: {err}"
        );
        let _ = std::fs::remove_dir_all(failing.parent().unwrap());
    }

    #[test]
    fn bootstrap_cmd_args_passes_provider_and_target_flags() {
        assert_eq!(
            bootstrap_cmd_args(Provider::Aws, &[]),
            vec!["bootstrap-log", "--provider", "aws", "--json"]
        );
        assert_eq!(
            bootstrap_cmd_args(
                Provider::Aws,
                &["--instance-id".into(), "i-0123456789abcdef0".into()]
            ),
            vec![
                "bootstrap-log",
                "--provider",
                "aws",
                "--json",
                "--instance-id",
                "i-0123456789abcdef0"
            ]
        );
        assert_eq!(
            bootstrap_cmd_args(Provider::Gcp, &["--name".into(), "rig-1".into()]),
            vec![
                "bootstrap-log",
                "--provider",
                "gcp",
                "--json",
                "--name",
                "rig-1"
            ]
        );
    }

    #[test]
    fn classify_winget_exit_code_maps_hresult_and_msi_codes() {
        assert_eq!(
            classify_winget_exit_code(Some(0)),
            WingetExitOutcome::Installed
        );
        assert_eq!(
            classify_winget_exit_code(Some(0x8A15_002B_u32 as i32)),
            WingetExitOutcome::AlreadyInstalled
        );
        assert_eq!(
            classify_winget_exit_code(Some(0x8A15_0011_u32 as i32)),
            WingetExitOutcome::AlreadyInstalled
        );
        assert_eq!(
            classify_winget_exit_code(Some(3010)),
            WingetExitOutcome::RebootRequired
        );
        assert_eq!(
            classify_winget_exit_code(Some(1641)),
            WingetExitOutcome::RebootRequired
        );
        assert_eq!(
            classify_winget_exit_code(Some(0x8A15_0048_u32 as i32)),
            WingetExitOutcome::Cancelled
        );
        assert_eq!(
            classify_winget_exit_code(Some(1602)),
            WingetExitOutcome::Cancelled
        );
        assert_eq!(
            classify_winget_exit_code(Some(1223)),
            WingetExitOutcome::Cancelled
        );
        assert_eq!(
            classify_winget_exit_code(Some(0x8A15_0014_u32 as i32)),
            WingetExitOutcome::PackageNotFound
        );
        assert_eq!(
            classify_winget_exit_code(Some(0x8A15_0005_u32 as i32)),
            WingetExitOutcome::Failed {
                code: Some(0x8A15_0005)
            }
        );
        assert_eq!(
            classify_winget_exit_code(None),
            WingetExitOutcome::Failed { code: None }
        );
    }

    #[test]
    fn strip_ansi_codes_strips_csi_and_osc_sequences() {
        // CSI with alphabetic and non-alphabetic final bytes (@ through ~)
        assert_eq!(strip_ansi_codes("\x1b[32mHello\x1b[0m"), "Hello");
        assert_eq!(
            strip_ansi_codes("\x1b[1@Insert\x1b[2~Delete"),
            "InsertDelete"
        );
        // OSC terminated by BEL (\x07)
        assert_eq!(
            strip_ansi_codes("\x1b]9;4;1;68\x07Downloading\x1b]0;Window Title\x07"),
            "Downloading"
        );
        // OSC terminated by ST (\x1b\\)
        assert_eq!(strip_ansi_codes("\x1b]9;4;1;45\x1b\\Progress"), "Progress");
    }

    #[test]
    fn utf8_stream_decoder_preserves_split_multibyte_chars_and_flushes_eof() {
        let mut buf = Vec::new();
        let mut out = String::new();
        // '█' is 3 bytes: [0xE2, 0x96, 0x88]
        let full = "  ██ 68%".as_bytes();
        // Split right in the middle of the first '█'
        buf.extend_from_slice(&full[..4]);
        drain_utf8_bytes(&mut buf, &mut out);
        assert_eq!(out, "  ");
        assert_eq!(buf.len(), 2);

        buf.extend_from_slice(&full[4..]);
        drain_utf8_bytes(&mut buf, &mut out);
        assert_eq!(out, "  ██ 68%");
        assert!(buf.is_empty());

        // Truncated multi-byte sequence at EOF is flushed lossily without losing preceding text
        let mut eof_buf = vec![b'e', b'r', b'r', 0xE2, 0x96];
        let mut eof_out = String::new();
        drain_utf8_bytes(&mut eof_buf, &mut eof_out);
        assert_eq!(eof_out, "err");
        assert_eq!(eof_buf, vec![0xE2, 0x96]);
        flush_utf8_bytes(&mut eof_buf, &mut eof_out);
        assert_eq!(eof_out, format!("err{}", char::REPLACEMENT_CHARACTER));
        assert!(eof_buf.is_empty());
    }

    #[test]
    fn parse_size_bytes_and_progress_handle_locales_and_osc() {
        // Comma decimals and localized French unit aliases
        let done = parse_size_bytes("12,4", "Mo").expect("12,4 Mo should parse");
        let total = parse_size_bytes("31,2", "Mo").expect("31,2 Mo should parse");
        assert!((done - 12.4 * 1024.0 * 1024.0).abs() < 1.0);
        assert!((total - 31.2 * 1024.0 * 1024.0).abs() < 1.0);
        assert!(parse_size_bytes("512", "Ko").is_some());
        assert!(parse_size_bytes("1,5", "Go").is_some());
        assert!(parse_size_bytes("-1", "MB").is_none());

        // Spaced percentage (e.g. French/German locales)
        let (pct, stage) = parse_winget_progress("  ██████░░ 68 %", 5, "Git")
            .expect("spaced percentage should parse");
        assert_eq!(pct, 59);
        assert_eq!(stage, "Downloading Git... 68%");

        // Comma-decimal size ratio
        let (pct, stage) = parse_winget_progress("12,4 Mo / 24,8 Mo", 5, "Git")
            .expect("comma-decimal size ratio should parse");
        assert_eq!(pct, 47);
        assert_eq!(stage, "Downloading Git (12,4 Mo / 24,8 Mo)");

        // OSC 9;4 progress with BEL and ST terminators
        let (pct, stage) =
            parse_winget_progress("\x1b]9;4;1;60\x07", 5, "Git").expect("OSC 9;4 BEL should parse");
        assert_eq!(pct, 54);
        assert_eq!(stage, "Downloading Git... 60%");

        let (pct, stage) = parse_winget_progress("\x1b]9;4;1;80\x1b\\", 5, "Git")
            .expect("OSC 9;4 ST should parse");
        assert_eq!(pct, 67);
        assert_eq!(stage, "Downloading Git... 80%");

        // OSC 9;4 clear/indeterminate states should not emit fake 0% progress
        assert!(parse_winget_progress("\x1b]9;4;0;0\x07", 5, "Git").is_none());
        assert!(parse_winget_progress("\x1b]9;4;3;0\x07", 5, "Git").is_none());
    }

    #[test]
    fn winget_log_ring_buffer_retains_tail_beyond_30_lines() {
        let mut ring = VecDeque::with_capacity(WINGET_LOG_RING_CAP);
        for i in 1..=50 {
            assert!(push_winget_log_line(
                &mut ring,
                format!("line-{i}"),
                WINGET_LOG_RING_CAP
            ));
        }
        // Consecutive duplicate is suppressed
        assert!(!push_winget_log_line(
            &mut ring,
            "line-50".to_string(),
            WINGET_LOG_RING_CAP
        ));
        assert_eq!(ring.len(), WINGET_LOG_RING_CAP);
        assert_eq!(ring.front().map(String::as_str), Some("line-21"));
        assert_eq!(ring.back().map(String::as_str), Some("line-50"));
    }

    #[test]
    fn ndjson_event_deserializes_with_and_without_diagnostic_fields() {
        let legacy = r#"{"t":"error","text":"Instance not found","ts":"2026-01-01T00:00:00Z"}"#;
        let ev_legacy = parse_ndjson_line(legacy).expect("legacy NDJSON should parse");
        assert_eq!(ev_legacy.t, "error");
        assert_eq!(ev_legacy.text, "Instance not found");
        assert!(ev_legacy.code.is_empty());
        assert!(ev_legacy.hint.is_empty());
        assert!(ev_legacy.detail.is_empty());

        let typed = r#"{"t":"error","text":"AWS CLI is broken","code":"AWS_BROKEN_CLI","hint":"Install AWS CLI v2 from Config -> Tools & Updates.","detail":"ModuleNotFoundError: No module named 'awscli'","ts":"2026-01-01T00:00:00Z"}"#;
        let ev_typed = parse_ndjson_line(typed).expect("typed NDJSON should parse");
        assert_eq!(ev_typed.code, "AWS_BROKEN_CLI");
        assert_eq!(
            ev_typed.hint,
            "Install AWS CLI v2 from Config -> Tools & Updates."
        );
        assert!(ev_typed.detail.contains("ModuleNotFoundError"));
    }

    #[test]
    fn resolve_action_error_hint_prefers_structured_hint_and_keeps_legacy_fallback() {
        let (hint, recovery) = resolve_action_error_hint(
            "GCP_AUTH_EXPIRED",
            "Run `gcloud auth login` to refresh your session.",
            "GCP gcloud credentials have expired",
        );
        assert_eq!(
            hint.as_deref(),
            Some("Run `gcloud auth login` to refresh your session.")
        );
        assert_eq!(recovery, Some(ErrorRecovery::CloudPermissionDenied));

        let (stockout_hint, stockout_recovery) = resolve_action_error_hint(
            "GCP_ZONE_STOCKOUT",
            "Retry Spot or launch On-Demand.",
            "Exhausted zones: asia-southeast1-a, asia-southeast1-b",
        );
        assert_eq!(
            stockout_hint.as_deref(),
            Some("Retry Spot or launch On-Demand.")
        );
        assert!(matches!(
            stockout_recovery,
            Some(ErrorRecovery::SpotStockout { .. })
        ));

        let (legacy_hint, _) =
            resolve_action_error_hint("", "", "Quota 'GPUS_ALL_REGIONS' exceeded");
        assert!(legacy_hint
            .as_deref()
            .is_some_and(|h| h.contains("Check Live GPU Quotas")));
    }

    #[cfg(unix)]
    #[test]
    fn run_action_routes_structured_hint_to_banner_and_detail_to_logs() {
        let (tx, rx) = mpsc::channel();
        let mut cmd = Command::new("/bin/sh");
        cmd.args([
            "-c",
            r#"printf '%s\n' '{"t":"error","text":"GCP quota exceeded","code":"GCP_QUOTA_EXCEEDED","hint":"Open Safety -> Check Live GPU Quotas.","detail":"raw_detail_payload_only_for_logs","ts":"2026-01-01T00:00:00Z"}' >&2; exit 1"#,
        ]);
        let _handle = run_action_with_command(tx, 77, cmd, "Start VM", Duration::from_secs(5));

        let mut logs = Vec::new();
        let mut finished = None;
        for ev in rx.iter().take(20) {
            match ev {
                BackendEvent::LogLine(l) => logs.push(l),
                BackendEvent::ActionFinished {
                    ok, message, error, ..
                } => {
                    let error_hint = error.as_ref().and_then(|e| e.hint.clone());
                    finished = Some((ok, message, error_hint));
                    break;
                }
                _ => {}
            }
        }

        let (ok, message, error_hint) = finished.expect("ActionFinished must be emitted");
        assert!(!ok);
        assert_eq!(message, "Start VM failed: GCP quota exceeded");
        assert!(
            !message.contains("raw_detail_payload_only_for_logs"),
            "banner message must not contain raw detail: {message}"
        );
        assert_eq!(
            error_hint.as_deref(),
            Some("Open Safety -> Check Live GPU Quotas.")
        );
        assert!(
            logs.iter()
                .any(|l| l.contains("[DETAIL]") && l.contains("raw_detail_payload_only_for_logs")),
            "expected bounded detail in Logs tab, got: {logs:?}"
        );
    }

    #[test]
    fn hidden_command_forwards_resolved_cloudrig_env() {
        let cmd = hidden_command(Path::new("cloudrig"));
        let expected = crate::updater::env_file_path();
        assert!(expected.is_absolute());
        let forwarded = cmd
            .get_envs()
            .find(|(k, _)| *k == std::ffi::OsStr::new("CLOUDRIG_ENV"))
            .and_then(|(_, v)| v.map(PathBuf::from));
        assert_eq!(forwarded, Some(expected));
    }

    #[test]
    fn strip_ansi_codes_removes_csi_sequences_and_preserves_plain_text() {
        assert_eq!(strip_ansi_codes(""), "");
        assert_eq!(strip_ansi_codes("plain text 123"), "plain text 123");
        assert_eq!(
            strip_ansi_codes("\x1b[32mSuccessfully installed\x1b[0m"),
            "Successfully installed"
        );
        assert_eq!(
            strip_ansi_codes("\x1b[2K\x1b[1GDownloading \x1b[1;36mMoonlight\x1b[0m... 68%"),
            "Downloading Moonlight... 68%"
        );
        // Bare ESC not followed by '[' is stripped while keeping following text.
        assert_eq!(strip_ansi_codes("\x1babc"), "abc");
    }

    #[test]
    fn parse_size_bytes_supports_units_and_rejects_invalid() {
        assert_eq!(parse_size_bytes("512", "B"), Some(512.0));
        assert_eq!(parse_size_bytes("2", "KB"), Some(2048.0));
        assert_eq!(parse_size_bytes("2.5", "kib"), Some(2.5 * 1024.0));
        assert_eq!(
            parse_size_bytes(" 10 ", " MB "),
            Some(10.0 * 1024.0 * 1024.0)
        );
        assert_eq!(parse_size_bytes("1", "MiB"), Some(1024.0 * 1024.0));
        assert_eq!(
            parse_size_bytes("1.5", "GB"),
            Some(1.5 * 1024.0 * 1024.0 * 1024.0)
        );
        assert_eq!(
            parse_size_bytes("2", "GiB"),
            Some(2.0 * 1024.0 * 1024.0 * 1024.0)
        );
        assert_eq!(parse_size_bytes("abc", "MB"), None);
        assert_eq!(parse_size_bytes("10", "TB"), None);
        assert_eq!(parse_size_bytes("10", ""), None);
    }

    #[test]
    fn parse_winget_progress_handles_percent_ratios_stages_and_monotonicity() {
        // Explicit download percentage: 15 + (68 * 65 / 100) = 59
        assert_eq!(
            parse_winget_progress("  ██████░░ 68%", 5, "Moonlight"),
            Some((59, "Downloading Moonlight... 68%".to_string()))
        );
        // 0% maps to 15, 100% maps to 80
        assert_eq!(
            parse_winget_progress("0%", 5, "AWS CLI"),
            Some((15, "Downloading AWS CLI... 0%".to_string()))
        );
        assert_eq!(
            parse_winget_progress("100%", 5, "AWS CLI"),
            Some((80, "Downloading AWS CLI... 100%".to_string()))
        );
        // Out-of-range percentage ignored
        assert_eq!(parse_winget_progress("150%", 5, "AWS CLI"), None);

        // Byte ratio progress: 12.4 / 31.2 = 39.74% -> 39 * 65 / 100 = 25 -> 15 + 25 = 40
        assert_eq!(
            parse_winget_progress("  ███░░░ 12.4 MB / 31.2 MB", 5, "Tailscale"),
            Some((40, "Downloading Tailscale (12.4 MB / 31.2 MB)".to_string()))
        );
        // Mixed units: 512 KB / 1 MB = 50% -> 15 + 32 = 47
        assert_eq!(
            parse_winget_progress("512 KB / 1 MB", 5, "Tailscale"),
            Some((47, "Downloading Tailscale (512 KB / 1 MB)".to_string()))
        );
        // Zero total denominator ignored
        assert_eq!(parse_winget_progress("10 MB / 0 MB", 5, "Tailscale"), None);

        // Stage transitions
        assert_eq!(
            parse_winget_progress("Found Moonlight [Moonlight.Moonlight]", 5, "Moonlight"),
            Some((10, "Found Moonlight, preparing download...".to_string()))
        );
        assert_eq!(
            parse_winget_progress("Downloading https://example.com/setup.exe", 10, "Moonlight"),
            Some((15, "Downloading Moonlight...".to_string()))
        );
        assert_eq!(
            parse_winget_progress("Successfully verified installer hash", 80, "Moonlight"),
            Some((82, "Verified Moonlight installer hash...".to_string()))
        );
        assert_eq!(
            parse_winget_progress("Starting package install...", 82, "Moonlight"),
            Some((
                88,
                "Installing Moonlight... (approve UAC prompt if shown)".to_string()
            ))
        );
        assert_eq!(
            parse_winget_progress("Successfully installed", 88, "Moonlight"),
            Some((98, "Verifying Moonlight installation...".to_string()))
        );

        // Monotonic clamping: never regresses below current_pct
        assert_eq!(
            parse_winget_progress("Downloading https://example.com/setup.exe", 90, "Moonlight"),
            Some((90, "Downloading Moonlight...".to_string()))
        );
        assert_eq!(
            parse_winget_progress("10%", 75, "Moonlight"),
            Some((75, "Downloading Moonlight... 10%".to_string()))
        );

        // Unrecognized line returns None
        assert_eq!(
            parse_winget_progress("No available upgrade found.", 10, "Moonlight"),
            None
        );
    }

    #[test]
    fn backend_cache_only_stores_verified_paths_and_resets_on_retry() {
        // Seed a fake cached path, verify reset clears it.
        {
            let mut guard = BACKEND_RESOLUTION.lock().unwrap_or_else(|e| e.into_inner());
            *guard = Some((
                PathBuf::from("/nonexistent/cached-cloudrig"),
                BackendSource::PathLookup,
            ));
        }
        reset_backend_cache();
        assert!(
            BACKEND_RESOLUTION
                .lock()
                .unwrap_or_else(|e| e.into_inner())
                .is_none(),
            "reset_backend_cache must clear cached path"
        );

        // Failed probe must not poison BACKEND_RESOLUTION.
        let missing = PathBuf::from("/definitely/missing/cloudrig-binary");
        assert!(!probe_backend(&missing));
        assert!(BACKEND_RESOLUTION
            .lock()
            .unwrap_or_else(|e| e.into_inner())
            .is_none());
    }

    #[test]
    fn build_winget_install_args_toggles_force_flag() {
        let normal = build_winget_install_args("Amazon.AWSCLI", false);
        assert_eq!(
            normal,
            vec![
                "install",
                "-e",
                "--id",
                "Amazon.AWSCLI",
                "--accept-package-agreements",
                "--accept-source-agreements",
            ]
        );
        let forced = build_winget_install_args("Amazon.AWSCLI", true);
        assert_eq!(forced.last(), Some(&"--force"));
        assert_eq!(forced.len(), normal.len() + 1);
    }

    fn collect_winget_events(rx: &mpsc::Receiver<BackendEvent>) -> Vec<BackendEvent> {
        let mut events = Vec::new();
        let deadline = Instant::now() + Duration::from_secs(10);
        while Instant::now() < deadline {
            if let Ok(ev) = rx.recv_timeout(Duration::from_millis(250)) {
                let done = matches!(ev, BackendEvent::ActionFinished { .. });
                events.push(ev);
                if done {
                    return events;
                }
            }
        }
        panic!("timed out waiting for ActionFinished from run_winget_install");
    }

    fn mock_winget_command(unix_script: &str, windows_ps: &str) -> Command {
        #[cfg(unix)]
        {
            let _ = windows_ps;
            let mut cmd = Command::new("/bin/sh");
            cmd.args(["-c", unix_script]);
            cmd
        }
        #[cfg(windows)]
        {
            let _ = unix_script;
            let mut cmd = Command::new("powershell");
            cmd.args(["-NoProfile", "-NonInteractive", "-Command", windows_ps]);
            cmd.creation_flags(CREATE_NO_WINDOW);
            cmd
        }
    }

    #[test]
    fn run_winget_install_emits_progress_and_succeeds() {
        let cmd = mock_winget_command(
            r#"
            printf '\033[36mFound Moonlight [MoonlightGameStreamingProject.Moonlight]\033[0m\n'
            printf '-\r\\\r|\r/\r'
            printf 'Downloading https://example.invalid/MoonlightSetup.exe\n'
            printf '  ████░░ 50%%\r'
            printf '  12.5 MB / 25.0 MB\r'
            printf 'Successfully verified installer hash\n'
            printf 'Starting package install...\n'
            printf '\033[32mSuccessfully installed\033[0m\n'
            "#,
            r#"
            $esc = [char]27
            [Console]::Out.Write("${esc}[36mFound Moonlight [MoonlightGameStreamingProject.Moonlight]${esc}[0m`n")
            [Console]::Out.Write("-`r\`r|`r/`r")
            [Console]::Out.Write("Downloading https://example.invalid/MoonlightSetup.exe`n")
            [Console]::Out.Write("  50%`r")
            [Console]::Out.Write("  12.5 MB / 25.0 MB`r")
            [Console]::Out.Write("Successfully verified installer hash`n")
            [Console]::Out.Write("Starting package install...`n")
            [Console]::Out.Write("${esc}[32mSuccessfully installed${esc}[0m`n")
            exit 0
            "#,
        );

        let (tx, rx) = mpsc::channel();
        let _handle = run_winget_install_with_command(
            tx,
            201,
            cmd,
            WingetInstallSpec {
                winget_id: "MoonlightGameStreamingProject.Moonlight".to_string(),
                tool_name: "Moonlight".to_string(),
                force_reinstall: false,
            },
            Duration::from_secs(10),
        );

        let events = collect_winget_events(&rx);
        let pcts: Vec<u8> = events
            .iter()
            .filter_map(|e| match e {
                BackendEvent::DepInstallProgress { percent, .. } => Some(*percent),
                _ => None,
            })
            .collect();
        assert!(pcts.contains(&5), "expected initial 5% progress: {pcts:?}");
        assert!(pcts.contains(&10), "expected Found 10% progress: {pcts:?}");
        assert!(
            pcts.contains(&15),
            "expected Downloading 15% progress: {pcts:?}"
        );
        assert!(pcts.contains(&47), "expected 50% -> 47 progress: {pcts:?}");
        assert!(
            pcts.contains(&82),
            "expected verified 82% progress: {pcts:?}"
        );
        assert!(
            pcts.contains(&88),
            "expected installing 88% progress: {pcts:?}"
        );
        assert!(
            pcts.contains(&98),
            "expected verifying 98% progress: {pcts:?}"
        );
        assert_eq!(
            pcts.last(),
            Some(&100),
            "expected final 100% progress: {pcts:?}"
        );

        // Spinner characters should never be logged as raw log lines
        for ev in &events {
            if let BackendEvent::LogLine(line) = ev {
                assert!(
                    !matches!(line.as_str(), "-" | "\\" | "|" | "/"),
                    "spinner artifact leaked into logs: {line:?}"
                );
            }
        }

        match events.last() {
            Some(BackendEvent::ActionFinished {
                action_id,
                ok,
                cancelled,
                message,
                error,
                ..
            }) => {
                assert_eq!(*action_id, 201);
                assert!(*ok);
                assert!(!*cancelled);
                assert_eq!(message, "Installed Moonlight. Refreshing tool check...");
                assert!(error.is_none());
            }
            other => panic!("expected ActionFinished, got {other:?}"),
        }
    }

    #[test]
    fn run_winget_install_detects_already_installed() {
        let cmd = mock_winget_command(
            r#"
            printf 'Found an existing package already installed. Trying to upgrade the installed package...\n'
            printf 'No available upgrade found.\n'
            printf 'No newer package versions are available from the configured sources.\n'
            "#,
            r#"
            [Console]::Out.Write("Found an existing package already installed. Trying to upgrade the installed package...`n")
            [Console]::Out.Write("No available upgrade found.`n")
            [Console]::Out.Write("No newer package versions are available from the configured sources.`n")
            exit 0
            "#,
        );

        let (tx, rx) = mpsc::channel();
        let _handle = run_winget_install_with_command(
            tx,
            202,
            cmd,
            WingetInstallSpec {
                winget_id: "Tailscale.Tailscale".to_string(),
                tool_name: "Tailscale".to_string(),
                force_reinstall: false,
            },
            Duration::from_secs(10),
        );

        let events = collect_winget_events(&rx);
        let saw_100 = events.iter().any(|e| {
            matches!(
                e,
                BackendEvent::DepInstallProgress {
                    percent: 100,
                    stage,
                    ..
                } if stage == "Tailscale is already installed."
            )
        });
        assert!(
            saw_100,
            "already-installed path should emit 100% progress before ActionFinished: {events:?}"
        );

        match events.last() {
            Some(BackendEvent::ActionFinished {
                action_id,
                ok,
                message,
                ..
            }) => {
                assert_eq!(*action_id, 202);
                assert!(*ok);
                assert_eq!(
                    message,
                    "Tailscale is already installed via winget. Refreshing tool check..."
                );
            }
            other => panic!("expected ActionFinished, got {other:?}"),
        }
    }

    #[test]
    fn run_winget_install_reports_stderr_and_stdout_errors() {
        // 1. ANSI stderr error with force_reinstall=true
        let cmd_stderr = mock_winget_command(
            r#"printf '\033[31mInstaller failed with exit code 1603\033[0m\n' >&2; exit 1"#,
            r#"$esc = [char]27; [Console]::Error.WriteLine("${esc}[31mInstaller failed with exit code 1603${esc}[0m"); exit 1"#,
        );
        let (tx, rx) = mpsc::channel();
        let _handle = run_winget_install_with_command(
            tx,
            203,
            cmd_stderr,
            WingetInstallSpec {
                winget_id: "Amazon.AWSCLI".to_string(),
                tool_name: "AWS CLI".to_string(),
                force_reinstall: true,
            },
            Duration::from_secs(10),
        );
        let events = collect_winget_events(&rx);
        match events.last() {
            Some(BackendEvent::ActionFinished {
                action_id,
                ok,
                message,
                error,
                ..
            }) => {
                assert_eq!(*action_id, 203);
                assert!(!*ok);
                assert!(
                    message.contains("Installer failed with exit code 1603"),
                    "expected stripped stderr in message: {message}"
                );
                assert!(
                    !message.contains('\x1b'),
                    "ANSI escape leaked into error message: {message:?}"
                );
                let hint = error
                    .as_ref()
                    .and_then(|e| e.hint.as_deref())
                    .unwrap_or_default();
                assert!(
                    hint.contains("winget install -e --id Amazon.AWSCLI --force"),
                    "expected --force hint, got: {hint}"
                );
            }
            other => panic!("expected ActionFinished error, got {other:?}"),
        }

        // 2. Empty stderr falls back to last logged stdout line
        let cmd_stdout = mock_winget_command(
            r#"printf 'Installer hash does not match.\n'; exit 1"#,
            r#"[Console]::Out.Write("Installer hash does not match.`n"); exit 1"#,
        );
        let (tx2, rx2) = mpsc::channel();
        let _handle2 = run_winget_install_with_command(
            tx2,
            204,
            cmd_stdout,
            WingetInstallSpec {
                winget_id: "Unknown.Pkg".to_string(),
                tool_name: "Unknown".to_string(),
                force_reinstall: false,
            },
            Duration::from_secs(10),
        );
        let events2 = collect_winget_events(&rx2);
        match events2.last() {
            Some(BackendEvent::ActionFinished {
                action_id,
                ok,
                message,
                error,
                ..
            }) => {
                assert_eq!(*action_id, 204);
                assert!(!*ok);
                assert!(
                    message.contains("Installer hash does not match."),
                    "expected stdout fallback detail, got: {message}"
                );
                let hint = error
                    .as_ref()
                    .and_then(|e| e.hint.as_deref())
                    .unwrap_or_default();
                assert!(
                    !hint.contains("--force"),
                    "hint should not include --force when force_reinstall=false: {hint}"
                );
            }
            other => panic!("expected ActionFinished error, got {other:?}"),
        }
    }

    #[test]
    fn run_winget_install_reports_spawn_failure() {
        let cmd = Command::new("/nonexistent-cloudrig-winget-binary-xyz");
        let (tx, rx) = mpsc::channel();
        let _handle = run_winget_install_with_command(
            tx,
            205,
            cmd,
            WingetInstallSpec {
                winget_id: "Amazon.AWSCLI".to_string(),
                tool_name: "AWS CLI".to_string(),
                force_reinstall: false,
            },
            Duration::from_secs(10),
        );

        let events = collect_winget_events(&rx);
        match events.last() {
            Some(BackendEvent::ActionFinished {
                action_id,
                ok,
                message,
                error,
                ..
            }) => {
                assert_eq!(*action_id, 205);
                assert!(!*ok);
                assert!(
                    message.starts_with("Could not run winget:"),
                    "expected spawn error message, got: {message}"
                );
                assert!(error.as_ref().and_then(|e| e.hint.as_deref()).is_some());
            }
            other => panic!("expected ActionFinished spawn error, got {other:?}"),
        }
    }

    #[cfg(unix)]
    #[test]
    fn run_winget_install_terminates_stalled_subprocess_on_timeout() {
        let mut cmd = Command::new("sleep");
        cmd.arg("30");

        let (tx, rx) = mpsc::channel();
        let start = Instant::now();
        let _handle = run_winget_install_with_command(
            tx,
            201,
            cmd,
            WingetInstallSpec {
                winget_id: "MoonlightGameStreamingProject.Moonlight".to_string(),
                tool_name: "Moonlight".to_string(),
                force_reinstall: false,
            },
            Duration::from_millis(200),
        );

        let mut finished = None;
        while start.elapsed() < Duration::from_secs(5) {
            if let Ok(BackendEvent::ActionFinished {
                action_id,
                ok,
                cancelled,
                message,
                error,
                ..
            }) = rx.recv_timeout(Duration::from_millis(250))
            {
                let error_hint = error.as_ref().and_then(|e| e.hint.clone());
                finished = Some((action_id, ok, cancelled, message, error_hint));
                break;
            }
        }
        assert!(
            start.elapsed() < Duration::from_secs(5),
            "timed-out winget install took too long"
        );
        let (action_id, ok, cancelled, message, error_hint) =
            finished.expect("ActionFinished must be emitted on timeout");
        assert_eq!(action_id, 201);
        assert!(!ok, "timed-out winget install must report ok=false");
        assert!(
            !cancelled,
            "timed-out winget install must not report cancelled=true"
        );
        assert!(
            message.contains("timed out"),
            "expected timeout message, got: {message}"
        );
        assert!(
            error_hint.is_some(),
            "expected timeout hint for stalled winget install"
        );
    }

    #[cfg(unix)]
    #[test]
    fn run_winget_install_terminates_subprocess_on_cancel() {
        let mut cmd = Command::new("sleep");
        cmd.arg("30");

        let (tx, rx) = mpsc::channel();
        let start = Instant::now();
        let handle = run_winget_install_with_command(
            tx,
            202,
            cmd,
            WingetInstallSpec {
                winget_id: "Tailscale.Tailscale".to_string(),
                tool_name: "Tailscale".to_string(),
                force_reinstall: false,
            },
            Duration::from_secs(10),
        );

        thread::sleep(Duration::from_millis(100));
        handle.cancel();

        let mut finished = None;
        while start.elapsed() < Duration::from_secs(5) {
            if let Ok(BackendEvent::ActionFinished {
                action_id,
                ok,
                cancelled,
                message,
                ..
            }) = rx.recv_timeout(Duration::from_millis(250))
            {
                finished = Some((action_id, ok, cancelled, message));
                break;
            }
        }
        assert!(
            start.elapsed() < Duration::from_secs(5),
            "cancelled winget install took too long"
        );
        let (action_id, ok, cancelled, message) =
            finished.expect("ActionFinished must be emitted on cancel");
        assert_eq!(action_id, 202);
        assert!(!ok);
        assert!(cancelled);
        assert!(
            message.contains("Cancelled"),
            "expected cancelled message, got: {message}"
        );
    }

    #[cfg(unix)]
    #[test]
    fn run_winget_install_drains_large_stdout_and_stderr_concurrently() {
        let mut cmd = Command::new("/bin/sh");
        cmd.args([
            "-c",
            "echo 'Found Moonlight'; yes 'stderr-noise-0123456789abcdef0123456789abcdef' | head -n 4000 >&2; echo 'Downloading 50%'; yes 'stdout-noise-0123456789abcdef0123456789abcdef' | head -n 6000; echo 'Successfully installed'",
        ]);

        let (tx, rx) = mpsc::channel();
        let start = Instant::now();
        let _handle = run_winget_install_with_command(
            tx,
            203,
            cmd,
            WingetInstallSpec {
                winget_id: "MoonlightGameStreamingProject.Moonlight".to_string(),
                tool_name: "Moonlight".to_string(),
                force_reinstall: false,
            },
            Duration::from_secs(10),
        );

        let mut progress_percents = Vec::new();
        let mut finished = None;
        while start.elapsed() < Duration::from_secs(10) {
            if let Ok(ev) = rx.recv_timeout(Duration::from_millis(250)) {
                match ev {
                    BackendEvent::DepInstallProgress {
                        action_id, percent, ..
                    } => {
                        assert_eq!(action_id, 203);
                        progress_percents.push(percent);
                    }
                    BackendEvent::ActionFinished {
                        action_id,
                        ok,
                        cancelled,
                        message,
                        ..
                    } => {
                        finished = Some((action_id, ok, cancelled, message));
                        break;
                    }
                    _ => {}
                }
            }
        }
        assert!(
            start.elapsed() < Duration::from_secs(10),
            "should finish quickly without pipe deadlock"
        );
        assert!(
            progress_percents.contains(&100),
            "expected 100% progress event, got: {progress_percents:?}"
        );
        let (action_id, ok, cancelled, message) = finished.expect("ActionFinished must be emitted");
        assert_eq!(action_id, 203);
        assert!(ok, "expected ok=true, got: {message}");
        assert!(!cancelled);
        assert!(message.contains("Installed Moonlight"));
    }

    #[test]
    fn extract_session_target_parses_streaming_and_moonlight_lines() {
        assert_eq!(
            extract_session_target(
                "Moonlight streaming to 100.84.12.9 — VM will auto-stop when Moonlight closes"
            ),
            Some("100.84.12.9".to_string())
        );
        assert_eq!(
            extract_session_target(
                "Launching Moonlight -> 34.87.1.2 (VM will auto-stop when Moonlight closes)"
            ),
            Some("34.87.1.2".to_string())
        );
        assert_eq!(extract_session_target("Starting VM..."), None);
    }

    #[cfg(unix)]
    #[test]
    fn run_session_terminates_stalled_boot_before_streaming_phase() {
        let mut cmd = Command::new("sleep");
        cmd.arg("30");

        let (tx, rx) = mpsc::channel();
        let start = Instant::now();
        let _handle = run_session_with_command(
            tx,
            201,
            cmd,
            "Start & Play (test-vm)",
            Duration::from_millis(200),
        );

        let ev = rx
            .recv_timeout(Duration::from_secs(5))
            .expect("SessionFinished must be emitted on boot timeout");
        assert!(start.elapsed() < Duration::from_secs(5));
        match ev {
            BackendEvent::SessionFinished {
                session_id,
                ok,
                cancelled,
                message,
                error_hint,
                ..
            } => {
                assert_eq!(session_id, 201);
                assert!(!ok);
                assert!(!cancelled);
                assert!(
                    message.contains("timed out before Moonlight launched"),
                    "unexpected message: {message}"
                );
                assert!(
                    error_hint
                        .as_deref()
                        .is_some_and(|h| h.contains("Check Bootstrap")),
                    "expected actionable error hint, got: {error_hint:?}"
                );
            }
            other => panic!("expected SessionFinished on boot timeout, got {other:?}"),
        }
    }

    #[cfg(unix)]
    #[test]
    fn run_session_disarms_boot_timeout_once_streaming_phase_begins() {
        let mut cmd = Command::new("/bin/sh");
        cmd.args([
            "-c",
            r#"
            printf '{"t":"step","id":"session-live","state":"running","text":"Moonlight streaming to 100.84.12.9 — VM will auto-stop when Moonlight closes"}\n' >&2
            sleep 0.5
            printf '{"t":"step","id":"auto-stop","state":"running","text":"Moonlight closed — auto-stopping GCP VM..."}\n' >&2
            printf '{"t":"step","id":"auto-stop","state":"ok","text":"GCP VM stopped"}\n' >&2
            "#,
        ]);

        let (tx, rx) = mpsc::channel();
        let _handle = run_session_with_command(
            tx,
            202,
            cmd,
            "Start & Play (test-vm)",
            Duration::from_millis(150),
        );

        let mut saw_streaming = None;
        let mut saw_stopping = false;
        let mut finished = None;
        let deadline = Instant::now() + Duration::from_secs(5);
        while Instant::now() < deadline {
            if let Ok(ev) = rx.recv_timeout(Duration::from_millis(200)) {
                match ev {
                    BackendEvent::SessionPhaseChanged {
                        session_id,
                        phase: SessionPhase::Streaming,
                        target,
                        ..
                    } => {
                        assert_eq!(session_id, 202);
                        saw_streaming = Some(target);
                    }
                    BackendEvent::SessionPhaseChanged {
                        session_id,
                        phase: SessionPhase::Stopping,
                        ..
                    } => {
                        assert_eq!(session_id, 202);
                        saw_stopping = true;
                    }
                    BackendEvent::SessionFinished {
                        session_id,
                        ok,
                        cancelled,
                        message,
                        ..
                    } => {
                        assert_eq!(session_id, 202);
                        finished = Some((ok, cancelled, message));
                        break;
                    }
                    _ => {}
                }
            }
        }

        assert_eq!(
            saw_streaming,
            Some(Some("100.84.12.9".to_string())),
            "expected Streaming phase with extracted target IP"
        );
        assert!(saw_stopping, "expected Stopping phase during auto-stop");
        let (ok, cancelled, message) = finished.expect("SessionFinished must be emitted");
        assert!(
            ok,
            "session should complete cleanly without timeout: {message}"
        );
        assert!(!cancelled);
    }

    #[test]
    fn resolve_aws_cli_bin_prefers_program_files_with_spaces_and_falls_back() {
        let nanos = std::time::SystemTime::now()
            .duration_since(std::time::UNIX_EPOCH)
            .unwrap_or_default()
            .as_nanos();
        let root = std::env::temp_dir().join(format!(
            "cloudrig-aws-bin-test-{}-{nanos}",
            std::process::id()
        ));
        let pf = root.join("Program Files");
        let pf86 = root.join("Program Files (x86)");
        let aws64 = pf.join("Amazon").join("AWSCLIV2").join("aws.exe");
        let aws32 = pf86.join("Amazon").join("AWSCLIV2").join("aws.exe");

        // Fallback when neither exists.
        assert_eq!(
            resolve_aws_cli_bin_from(
                Some(pf.as_os_str().to_os_string()),
                Some(pf86.as_os_str().to_os_string()),
            ),
            PathBuf::from("aws")
        );

        // Falls back to Program Files (x86) when only x86 exists.
        std::fs::create_dir_all(aws32.parent().unwrap()).unwrap();
        std::fs::write(&aws32, b"stub").unwrap();
        assert_eq!(
            resolve_aws_cli_bin_from(
                Some(pf.as_os_str().to_os_string()),
                Some(pf86.as_os_str().to_os_string()),
            ),
            aws32
        );

        // Prefers Program Files over Program Files (x86).
        std::fs::create_dir_all(aws64.parent().unwrap()).unwrap();
        std::fs::write(&aws64, b"stub").unwrap();
        assert_eq!(
            resolve_aws_cli_bin_from(
                Some(pf.as_os_str().to_os_string()),
                Some(pf86.as_os_str().to_os_string()),
            ),
            aws64
        );

        let _ = std::fs::remove_dir_all(&root);
    }

    #[cfg(windows)]
    #[test]
    fn build_aws_configure_command_sets_cmd_env_and_raw_arg() {
        use std::ffi::OsStr;

        let cmd_path = PathBuf::from(r"C:\Windows\System32\cmd.exe");
        let aws_bin = PathBuf::from(r"C:\Program Files\Amazon\AWSCLIV2\aws.exe");
        let cmd = build_aws_configure_command(&cmd_path, &aws_bin);

        assert_eq!(cmd.get_program(), cmd_path.as_os_str());
        let args: Vec<&OsStr> = cmd.get_args().collect();
        assert_eq!(args, vec![OsStr::new(AWS_CONFIGURE_RAW_ARG)]);
        let env_val = cmd
            .get_envs()
            .find(|(k, _)| *k == OsStr::new("CLOUDRIG_AWS_BIN"))
            .and_then(|(_, v)| v);
        assert_eq!(env_val, Some(aws_bin.as_os_str()));
    }

    #[test]
    fn config_list_args_requests_revealed_secrets() {
        assert_eq!(
            config_list_args(),
            &["config", "list", "--json", "--reveal-secrets"]
        );
    }

    #[test]
    fn validate_remote_host_accepts_safe_hosts_and_rejects_injection() {
        assert_eq!(validate_remote_host("100.64.0.10").unwrap(), "100.64.0.10");
        assert_eq!(validate_remote_host(" 34.126.1.5 ").unwrap(), "34.126.1.5");
        assert_eq!(
            validate_remote_host("cloudrig-box.tail1234.ts.net").unwrap(),
            "cloudrig-box.tail1234.ts.net"
        );
        assert_eq!(
            validate_remote_host("[fd7a:115c:a1e0::1]").unwrap(),
            "fd7a:115c:a1e0::1"
        );

        for bad in [
            "",
            "   ",
            "-oProxyCommand=calc",
            "100.64.0.10; calc.exe",
            "100.64.0.10 && calc.exe",
            "100.64.0.10 | whoami",
            "100.64.0.10\ncalc",
            "100.64.0.10 /admin",
            "user@100.64.0.10",
            "100.64.0.10:3389",
            "bad..host",
            "12345",
        ] {
            assert!(
                validate_remote_host(bad).is_err(),
                "expected validate_remote_host to reject {bad:?}"
            );
        }
    }

    #[test]
    fn validate_private_or_tailscale_host_enforces_private_boundary() {
        for ok in [
            "100.64.0.10",
            "100.127.255.254",
            "10.0.0.5",
            "172.16.0.9",
            "192.168.1.50",
            "127.0.0.1",
            "fd7a:115c:a1e0::1",
            "[fd7a:115c:a1e0::1]",
            "cloudrig-box.tail1234.ts.net",
            "my-pc.local",
            "localhost",
        ] {
            assert!(
                validate_private_or_tailscale_host(ok).is_ok(),
                "expected private/Tailscale host {ok:?} to be accepted"
            );
        }

        for public_host in ["34.126.1.5", "8.8.8.8", "100.128.0.1", "example.com"] {
            let err = validate_private_or_tailscale_host(public_host).expect_err(&format!(
                "expected public host {public_host:?} to be blocked"
            ));
            assert!(
                err.contains("Tailscale") || err.contains("private"),
                "expected actionable Tailscale/private error for {public_host}, got: {err}"
            );
        }
    }

    #[test]
    fn remote_launcher_builders_produce_safe_targets_and_urls() {
        assert_eq!(
            build_rdp_args("100.64.0.10").unwrap(),
            vec!["/v:100.64.0.10"]
        );
        assert_eq!(
            build_rdp_args("fd7a:115c:a1e0::1").unwrap(),
            vec!["/v:[fd7a:115c:a1e0::1]"]
        );
        assert!(build_rdp_args("34.126.1.5").is_err());

        assert_eq!(
            build_ssh_target("100.64.0.10", true).unwrap(),
            "Administrator@100.64.0.10"
        );
        assert_eq!(
            build_ssh_target("100.64.0.10", false).unwrap(),
            "gamer@100.64.0.10"
        );
        assert!(build_ssh_target("100.64.0.10;whoami", true).is_err());

        let specs = build_windows_ssh_terminal_specs("Administrator@100.64.0.10");
        assert_eq!(specs[0].0, "wt.exe");
        assert!(specs[0]
            .1
            .contains(&"Administrator@100.64.0.10".to_string()));
        assert_eq!(specs[1].0, "cmd.exe");
        assert_eq!(specs[1].1[0], "/K");
        assert!(specs[1]
            .1
            .contains(&"Administrator@100.64.0.10".to_string()));

        assert_eq!(
            build_sunshine_web_ui_url("100.64.0.10").unwrap(),
            "https://100.64.0.10:47990"
        );
        assert_eq!(
            build_sunshine_web_ui_url("fd7a:115c:a1e0::1").unwrap(),
            "https://[fd7a:115c:a1e0::1]:47990"
        );
        assert!(build_sunshine_web_ui_url("34.126.1.5").is_err());
    }

    #[test]
    fn translate_error_hint_classifies_sunshine_pairing_errors_and_preserves_cloud_iam() {
        // Sunshine 401 -> Sunshine credentials hint (not cloud IAM)
        let hint_401 = translate_error_hint(
            "sunshine authentication failed (HTTP 401): check SUNSHINE_USER and SUNSHINE_PASS in Config",
        )
        .expect("Sunshine 401 should produce hint");
        assert!(hint_401.contains("SUNSHINE_USER"));
        assert!(hint_401.contains("SUNSHINE_PASS"));
        assert!(!hint_401.contains("IAM"));

        // Sunshine 403 -> Sunshine credentials hint (not cloud IAM)
        let hint_403 = translate_error_hint(
            "sunshine authentication failed (HTTP 403): check SUNSHINE_USER and SUNSHINE_PASS in Config",
        )
        .expect("Sunshine 403 should produce hint");
        assert!(hint_403.contains("SUNSHINE_USER"));
        assert!(!hint_403.contains("Compute Admin"));

        // Sunshine status=false -> rejected/expired PIN hint
        let hint_false = translate_error_hint(
            "sunshine pairing returned status=false (PIN rejected or expired; ensure Moonlight is waiting on the PIN screen)",
        )
        .expect("status=false should produce hint");
        assert!(hint_false.contains("PIN"));
        assert!(hint_false.contains("Moonlight"));

        // Port 47990 unreachable -> bootstrap / Tailscale hint
        let hint_port = translate_error_hint(
            "Sunshine is not listening on port 47990 at 100.64.0.10 yet. First-boot VM setup may still be finishing.",
        )
        .expect("port 47990 error should produce hint");
        assert!(hint_port.contains("47990"));
        assert!(hint_port.contains("Check Bootstrap"));

        // Pairing timeout -> Sunshine pairing timeout hint
        let hint_timeout = translate_error_hint(
            "connect to Sunshine at https://100.64.0.10:47990/api/pin: net/http: TLS handshake timeout",
        )
        .expect("pairing timeout should produce hint");
        assert!(hint_timeout.contains("47990"));
        assert!(hint_timeout.contains("Tailscale"));

        // Cloud IAM 403 still maps to GCP/AWS permissions hint
        let hint_iam = translate_error_hint(
            "googleapi: Error 403: Required 'compute.instances.create' permission",
        )
        .expect("cloud 403 should produce IAM hint");
        assert!(hint_iam.contains("Compute Admin"));
        assert!(hint_iam.contains("AWS IAM"));
    }
}
