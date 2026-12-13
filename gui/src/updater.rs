use crate::state::{BackendEvent, UpdateInfo};
use serde::Deserialize;
use std::collections::BTreeMap;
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

fn is_checksums_asset(name: &str) -> bool {
    name.trim().eq_ignore_ascii_case("SHA256SUMS.txt")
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

/// Formats a curl `--config -` payload so the Authorization header is never exposed on the command line.
pub(crate) fn format_curl_auth_config(token: &str) -> Option<String> {
    let clean = sanitize_token(token);
    if clean.is_empty() {
        return None;
    }
    let escaped = clean.replace('\\', "\\\\").replace('"', "\\\"");
    Some(format!("header = \"Authorization: Bearer {escaped}\"\n"))
}

/// Minimal, zero-dependency FIPS 180-4 SHA-256 implementation to keep the GUI binary minimal.
pub(crate) struct Sha256 {
    state: [u32; 8],
    block: [u8; 64],
    block_len: usize,
    total_len: u64,
}

impl Sha256 {
    const INIT: [u32; 8] = [
        0x6a09_e667,
        0xbb67_ae85,
        0x3c6e_f372,
        0xa54f_f53a,
        0x510e_527f,
        0x9b05_688c,
        0x1f83_d9ab,
        0x5be0_cd19,
    ];

    const K: [u32; 64] = [
        0x428a_2f98, 0x7137_4491, 0xb5c0_fbcf, 0xe9b5_dba5, 0x3956_c25b, 0x59f1_11f1, 0x923f_82a4, 0xab1c_5ed5,
        0xd807_aa98, 0x1283_5b01, 0x2431_85be, 0x550c_7dc3, 0x72be_5d74, 0x80de_b1fe, 0x9bdc_06a7, 0xc19b_f174,
        0xe49b_69c1, 0xefbe_4786, 0x0fc1_9dc6, 0x240c_a1cc, 0x2de9_2c6f, 0x4a74_84aa, 0x5cb0_a9dc, 0x76f9_88da,
        0x983e_5152, 0xa831_c66d, 0xb003_27c8, 0xbf59_7fc7, 0xc6e0_0bf3, 0xd5a7_9147, 0x06ca_6351, 0x1429_2967,
        0x27b7_0a85, 0x2e1b_2138, 0x4d2c_6dfc, 0x5338_0d13, 0x650a_7354, 0x766a_0abb, 0x81c2_c92e, 0x9272_2c85,
        0xa2bf_e8a1, 0xa81a_664b, 0xc24b_8b70, 0xc76c_51a3, 0xd192_e819, 0xd699_0624, 0xf40e_3585, 0x106a_a070,
        0x19a4_c116, 0x1e37_6c08, 0x2748_774c, 0x34b0_bcb5, 0x391c_0cb3, 0x4ed8_aa4a, 0x5b9c_ca4f, 0x682e_6ff3,
        0x748f_82ee, 0x78a5_636f, 0x84c8_7814, 0x8cc7_0208, 0x90be_fffa, 0xa450_6ceb, 0xbef9_a3f7, 0xc671_78f2,
    ];

    pub fn new() -> Self {
        Self {
            state: Self::INIT,
            block: [0u8; 64],
            block_len: 0,
            total_len: 0,
        }
    }

    pub fn update(&mut self, mut data: &[u8]) {
        self.total_len = self.total_len.wrapping_add(data.len() as u64);

        if self.block_len > 0 {
            let need = 64 - self.block_len;
            let take = need.min(data.len());
            self.block[self.block_len..self.block_len + take].copy_from_slice(&data[..take]);
            self.block_len += take;
            data = &data[take..];
            if self.block_len == 64 {
                let blk = self.block;
                self.compress(&blk);
                self.block_len = 0;
            }
        }

        while data.len() >= 64 {
            let blk: [u8; 64] = data[..64].try_into().unwrap();
            self.compress(&blk);
            data = &data[64..];
        }

        if !data.is_empty() {
            self.block[..data.len()].copy_from_slice(data);
            self.block_len = data.len();
        }
    }

    fn compress(&mut self, block: &[u8; 64]) {
        let mut w = [0u32; 64];
        for i in 0..16 {
            w[i] = u32::from_be_bytes([
                block[i * 4],
                block[i * 4 + 1],
                block[i * 4 + 2],
                block[i * 4 + 3],
            ]);
        }
        for i in 16..64 {
            let s0 = w[i - 15].rotate_right(7) ^ w[i - 15].rotate_right(18) ^ (w[i - 15] >> 3);
            let s1 = w[i - 2].rotate_right(17) ^ w[i - 2].rotate_right(19) ^ (w[i - 2] >> 10);
            w[i] = w[i - 16]
                .wrapping_add(s0)
                .wrapping_add(w[i - 7])
                .wrapping_add(s1);
        }

        let [mut a, mut b, mut c, mut d, mut e, mut f, mut g, mut h] = self.state;
        for (&k, &wi) in Self::K.iter().zip(w.iter()) {
            let s1 = e.rotate_right(6) ^ e.rotate_right(11) ^ e.rotate_right(25);
            let ch = (e & f) ^ ((!e) & g);
            let temp1 = h
                .wrapping_add(s1)
                .wrapping_add(ch)
                .wrapping_add(k)
                .wrapping_add(wi);
            let s0 = a.rotate_right(2) ^ a.rotate_right(13) ^ a.rotate_right(22);
            let maj = (a & b) ^ (a & c) ^ (b & c);
            let temp2 = s0.wrapping_add(maj);

            h = g;
            g = f;
            f = e;
            e = d.wrapping_add(temp1);
            d = c;
            c = b;
            b = a;
            a = temp1.wrapping_add(temp2);
        }

        self.state[0] = self.state[0].wrapping_add(a);
        self.state[1] = self.state[1].wrapping_add(b);
        self.state[2] = self.state[2].wrapping_add(c);
        self.state[3] = self.state[3].wrapping_add(d);
        self.state[4] = self.state[4].wrapping_add(e);
        self.state[5] = self.state[5].wrapping_add(f);
        self.state[6] = self.state[6].wrapping_add(g);
        self.state[7] = self.state[7].wrapping_add(h);
    }

    pub fn finalize(mut self) -> [u8; 32] {
        let bit_len = self.total_len.wrapping_mul(8);
        self.block[self.block_len] = 0x80;
        self.block_len += 1;

        if self.block_len > 56 {
            self.block[self.block_len..64].fill(0);
            let blk = self.block;
            self.compress(&blk);
            self.block.fill(0);
            self.block_len = 0;
        } else {
            self.block[self.block_len..56].fill(0);
        }

        self.block[56..64].copy_from_slice(&bit_len.to_be_bytes());
        let blk = self.block;
        self.compress(&blk);

        let mut out = [0u8; 32];
        for (i, word) in self.state.iter().enumerate() {
            out[i * 4..i * 4 + 4].copy_from_slice(&word.to_be_bytes());
        }
        out
    }

    pub fn finalize_hex(self) -> String {
        let digest = self.finalize();
        let mut s = String::with_capacity(64);
        for b in digest {
            use std::fmt::Write as _;
            let _ = write!(&mut s, "{b:02x}");
        }
        s
    }
}

pub(crate) fn sha256_file(path: &Path) -> Result<String, String> {
    let mut file = fs::File::open(path).map_err(|e| format!("open downloaded file: {e}"))?;
    let mut hasher = Sha256::new();
    let mut buf = [0u8; 64 * 1024];
    loop {
        let n = file
            .read(&mut buf)
            .map_err(|e| format!("read downloaded file: {e}"))?;
        if n == 0 {
            break;
        }
        hasher.update(&buf[..n]);
    }
    Ok(hasher.finalize_hex())
}

/// Parses a `SHA256SUMS.txt` file into a map of lowercase filename -> lowercase 64-char hex digest.
pub(crate) fn parse_sha256sums(content: &str) -> BTreeMap<String, String> {
    let mut map = BTreeMap::new();
    let clean = content.strip_prefix('\u{feff}').unwrap_or(content);
    for raw_line in clean.lines() {
        let line = raw_line.trim();
        if line.is_empty() || line.starts_with('#') {
            continue;
        }
        let mut parts = line.splitn(2, |c: char| c.is_ascii_whitespace());
        let Some(hash_raw) = parts.next() else {
            continue;
        };
        let Some(rest_raw) = parts.next() else {
            continue;
        };
        let hash = hash_raw.trim().to_ascii_lowercase();
        if hash.len() != 64 || !hash.bytes().all(|b| b.is_ascii_hexdigit()) {
            continue;
        }
        let filename_raw = rest_raw.trim().trim_start_matches('*').trim();
        if filename_raw.is_empty() {
            continue;
        }
        let normalized = filename_raw
            .rsplit(['/', '\\'])
            .next()
            .unwrap_or(filename_raw)
            .trim()
            .to_ascii_lowercase();
        if !normalized.is_empty() {
            map.insert(normalized, hash);
        }
    }
    map
}

pub(crate) fn lookup_expected_sha256(content: &str, asset_name: &str) -> Option<String> {
    let key = asset_name
        .trim()
        .rsplit(['/', '\\'])
        .next()
        .unwrap_or(asset_name)
        .to_ascii_lowercase();
    parse_sha256sums(content).get(&key).cloned()
}

/// Verifies file size, PE header, and SHA-256 digest of a downloaded update before replacing the active binary.
pub(crate) fn verify_downloaded_update(
    new_path: &Path,
    expected_size: u64,
    expected_sha256: &str,
) -> Result<(), String> {
    let expected_hash = expected_sha256.trim().to_ascii_lowercase();
    if expected_hash.len() != 64 || !expected_hash.bytes().all(|b| b.is_ascii_hexdigit()) {
        return Err("Invalid expected SHA-256 digest in SHA256SUMS.txt.".to_string());
    }

    let meta = fs::metadata(new_path)
        .map_err(|e| format!("Cannot inspect downloaded update file: {e}"))?;
    let actual_size = meta.len();
    if actual_size == 0 {
        return Err("Downloaded update file is empty.".to_string());
    }
    if expected_size > 0 && actual_size != expected_size {
        return Err(format!(
            "Downloaded update size mismatch: expected {expected_size} bytes, got {actual_size} bytes."
        ));
    }

    let mut header = [0u8; 2];
    let mut f = fs::File::open(new_path)
        .map_err(|e| format!("Cannot open downloaded update file: {e}"))?;
    f.read_exact(&mut header)
        .map_err(|_| "Downloaded update is truncated (missing PE header).".to_string())?;
    drop(f);
    if &header != b"MZ" {
        return Err(
            "Downloaded file is not a valid Windows executable (missing MZ header).".to_string(),
        );
    }

    let actual_hash = sha256_file(new_path)?;
    if actual_hash != expected_hash {
        return Err(format!(
            "SHA-256 checksum mismatch: expected {expected_hash}, got {actual_hash}."
        ));
    }
    Ok(())
}

/// Atomically replaces `dst` with `src`.
/// On Windows, uses `MoveFileExW(MOVEFILE_REPLACE_EXISTING | MOVEFILE_WRITE_THROUGH)`
/// so replacement succeeds even when `dst` already exists, without non-atomic fallback writes.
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

fn build_check_release_args(url: &str, has_auth: bool) -> Vec<String> {
    let mut args = vec![
        "-sS".to_string(),
        "-L".to_string(),
        "--connect-timeout".to_string(),
        "10".to_string(),
        "--max-time".to_string(),
        "20".to_string(),
        "-w".to_string(),
        "\n%{http_code}".to_string(),
        "-H".to_string(),
        "Accept: application/vnd.github+json".to_string(),
        "-H".to_string(),
        "X-GitHub-Api-Version: 2022-11-28".to_string(),
        "-H".to_string(),
        "User-Agent: CloudRig-Updater".to_string(),
    ];
    if has_auth {
        args.push("--config".to_string());
        args.push("-".to_string());
    }
    args.push(url.to_string());
    args
}

fn build_download_asset_args(url: &str, out_path: Option<&Path>, has_auth: bool) -> Vec<String> {
    let mut args = vec![
        "-fsSL".to_string(),
        "--connect-timeout".to_string(),
        "15".to_string(),
        "--max-time".to_string(),
        if out_path.is_some() { "300" } else { "30" }.to_string(),
        "-H".to_string(),
        "Accept: application/octet-stream".to_string(),
        "-H".to_string(),
        "X-GitHub-Api-Version: 2022-11-28".to_string(),
        "-H".to_string(),
        "User-Agent: CloudRig-Updater".to_string(),
    ];
    if has_auth {
        args.push("--config".to_string());
        args.push("-".to_string());
    }
    if let Some(p) = out_path {
        args.push("-o".to_string());
        args.push(p.display().to_string());
    }
    args.push(url.to_string());
    args
}

fn run_curl_output(args: &[String], auth_config: Option<&str>) -> std::io::Result<std::process::Output> {
    let mut cmd = hidden_cmd(curl_bin());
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
    if let Err(e) = replace_file_atomic(&tmp, &path) {
        let _ = fs::remove_file(&tmp);
        return Err(format!("atomically replace .env: {e}"));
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
        let auth_cfg = format_curl_auth_config(&token);
        let url = format!("https://api.github.com/repos/{GITHUB_REPO}/releases/latest");
        let args = build_check_release_args(&url, auth_cfg.is_some());

        let mut info = UpdateInfo {
            release_url: RELEASES_PAGE_URL.to_string(),
            ..Default::default()
        };

        match run_curl_output(&args, auth_cfg.as_deref()) {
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
                            if let Some(checksums) = rel
                                .assets
                                .iter()
                                .find(|a| is_checksums_asset(&a.name))
                            {
                                info.checksums_api_url = checksums.url.clone();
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

fn download_checksums_manifest(
    checksums_api_url: &str,
    auth_cfg: Option<&str>,
) -> Result<String, String> {
    let args = build_download_asset_args(checksums_api_url, None, auth_cfg.is_some());
    let out = run_curl_output(&args, auth_cfg)
        .map_err(|e| format!("Failed to invoke curl for SHA256SUMS.txt: {e}"))?;
    if !out.status.success() {
        let err = String::from_utf8_lossy(&out.stderr).trim().to_string();
        return Err(if err.is_empty() {
            format!("Failed to download SHA256SUMS.txt ({})", out.status)
        } else {
            format!("Failed to download SHA256SUMS.txt: {err}")
        });
    }
    Ok(String::from_utf8_lossy(&out.stdout).into_owned())
}

#[allow(clippy::too_many_arguments)]
pub fn apply_update(
    tx: Sender<BackendEvent>,
    asset_name: String,
    asset_api_url: String,
    checksums_api_url: String,
    release_url: String,
    new_version: String,
    expected_size: u64,
    token_override: String,
) {
    thread::spawn(move || {
        let manual_url = if release_url.trim().is_empty() {
            RELEASES_PAGE_URL
        } else {
            release_url.trim()
        };

        if checksums_api_url.trim().is_empty() || asset_name.trim().is_empty() {
            let _ = tx.send(BackendEvent::UpdateApplied {
                ok: false,
                message: format!(
                    "Release {new_version} is missing SHA256SUMS.txt — automatic update refused. Download manually from {manual_url}"
                ),
                restart_exe: None,
            });
            return;
        }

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
        let auth_cfg = format_curl_auth_config(&token);

        let _ = tx.send(BackendEvent::UpdateProgress {
            percent: 0,
            downloaded_bytes: 0,
            total_bytes: expected_size,
            stage: format!("Fetching SHA256SUMS.txt for CloudRig {new_version}..."),
        });

        let checksums_text = match download_checksums_manifest(&checksums_api_url, auth_cfg.as_deref())
        {
            Ok(text) => text,
            Err(e) => {
                let _ = tx.send(BackendEvent::UpdateApplied {
                    ok: false,
                    message: format!(
                        "{e}. Automatic update refused; download manually from {manual_url}"
                    ),
                    restart_exe: None,
                });
                return;
            }
        };

        let Some(expected_sha256) = lookup_expected_sha256(&checksums_text, &asset_name) else {
            let _ = tx.send(BackendEvent::UpdateApplied {
                ok: false,
                message: format!(
                    "SHA256SUMS.txt does not contain an entry for {asset_name} — automatic update refused. Download manually from {manual_url}"
                ),
                restart_exe: None,
            });
            return;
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

        let args = build_download_asset_args(&asset_api_url, Some(&new_path), auth_cfg.is_some());
        let mut cmd = hidden_cmd(curl_bin());
        cmd.args(&args);
        cmd.stdout(Stdio::null());
        cmd.stderr(Stdio::piped());
        if auth_cfg.is_some() {
            cmd.stdin(Stdio::piped());
        } else {
            cmd.stdin(Stdio::null());
        }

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

        // Pass Authorization header via stdin and close immediately so curl receives EOF.
        if let Some(cfg) = auth_cfg.as_deref() {
            if let Some(mut stdin) = child.stdin.take() {
                if let Err(e) = stdin.write_all(cfg.as_bytes()) {
                    let _ = child.kill();
                    let _ = child.wait();
                    let _ = fs::remove_file(&new_path);
                    let _ = tx.send(BackendEvent::UpdateApplied {
                        ok: false,
                        message: format!("Failed to pass curl config over stdin: {e}"),
                        restart_exe: None,
                    });
                    return;
                }
            }
        }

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
                    let _ = child.wait();
                    if let Some(h) = stderr_handle {
                        let _ = h.join();
                    }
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

        let err_buf = stderr_handle
            .and_then(|h| h.join().ok())
            .unwrap_or_default();

        if !status.success() {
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
            stage: format!("Verifying SHA-256 & installing CloudRig {new_version}..."),
        });

        if let Err(reason) = verify_downloaded_update(&new_path, expected_size, &expected_sha256) {
            let _ = fs::remove_file(&new_path);
            let _ = tx.send(BackendEvent::UpdateApplied {
                ok: false,
                message: format!("Update integrity check failed: {reason}"),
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
            let _ = replace_file_atomic(&old_path, &exe_path);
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

    #[test]
    fn sha256_matches_nist_vectors() {
        let empty = Sha256::new().finalize_hex();
        assert_eq!(
            empty,
            "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
        );

        let mut h = Sha256::new();
        h.update(b"abc");
        assert_eq!(
            h.finalize_hex(),
            "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad"
        );

        let mut h2 = Sha256::new();
        h2.update(b"abcdbcdecdefdefgefghfghighijhijk");
        h2.update(b"ijkljklmklmnlmnomnopnopq");
        assert_eq!(
            h2.finalize_hex(),
            "248d6a61d20638b8e5c026930c3e6039a33ce45964ff2167f6ecedd419db06c1"
        );
    }

    #[test]
    fn parses_sha256sums_manifest_formats() {
        let content = "\u{feff}# CloudRig release checksums\r\n\
            aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa  cloudrig-slint-gui-v0.6.0.exe\r\n\
            BBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBB *release/cloudrig-setup-v0.6.0.exe\n\
            invalid-line-without-hash  foo.exe\n\
            cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc  ./cloudrig-slint-cli-v0.6.0.exe\n";

        assert_eq!(
            lookup_expected_sha256(content, "cloudrig-slint-gui-v0.6.0.exe").as_deref(),
            Some("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
        );
        assert_eq!(
            lookup_expected_sha256(content, "CLOUDRIG-SETUP-V0.6.0.EXE").as_deref(),
            Some("bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb")
        );
        assert_eq!(
            lookup_expected_sha256(content, "cloudrig-slint-cli-v0.6.0.exe").as_deref(),
            Some("cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc")
        );
        assert_eq!(lookup_expected_sha256(content, "missing.exe"), None);
    }

    #[test]
    fn verify_downloaded_update_rejects_truncated_and_corrupted_files() {
        let dir = make_test_dir("verify");
        let active_exe = dir.join("cloudrig-gui.exe");
        let new_exe = dir.join("cloudrig-gui.exe.new");
        fs::write(&active_exe, b"MZ-active-version").unwrap();

        let valid_payload = b"MZ-new-valid-release-binary-payload";
        let mut h = Sha256::new();
        h.update(valid_payload);
        let valid_hash = h.finalize_hex();

        // 1. Valid payload passes
        fs::write(&new_exe, valid_payload).unwrap();
        assert!(verify_downloaded_update(&new_exe, valid_payload.len() as u64, &valid_hash).is_ok());

        // 2. Truncated payload fails size check
        fs::write(&new_exe, &valid_payload[..10]).unwrap();
        let err = verify_downloaded_update(&new_exe, valid_payload.len() as u64, &valid_hash)
            .unwrap_err();
        assert!(err.contains("size mismatch"), "unexpected error: {err}");

        // 3. Same size but corrupted byte fails SHA-256 check
        let mut altered = valid_payload.to_vec();
        *altered.last_mut().unwrap() ^= 0xFF;
        fs::write(&new_exe, &altered).unwrap();
        let err = verify_downloaded_update(&new_exe, valid_payload.len() as u64, &valid_hash)
            .unwrap_err();
        assert!(err.contains("checksum mismatch"), "unexpected error: {err}");

        // Active binary remained completely untouched
        assert_eq!(fs::read(&active_exe).unwrap(), b"MZ-active-version");

        let _ = fs::remove_dir_all(&dir);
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
    fn save_github_token_tightens_loose_permissions() {
        use std::os::unix::fs::PermissionsExt;

        let _lock = ENV_LOCK.lock().unwrap();
        let dir = make_test_dir("tighten");
        let env_path = dir.join(".env");
        fs::write(&env_path, "OLD=1\n").expect("seed loose .env");
        fs::set_permissions(&env_path, fs::Permissions::from_mode(0o644)).expect("chmod 0644");

        let _guard = EnvGuard::set(&env_path);
        save_github_token("TIGHT_TOK").expect("save_github_token failed");

        let mode = fs::metadata(&env_path)
            .expect("stat .env")
            .permissions()
            .mode()
            & 0o777;
        assert_eq!(mode, 0o600, "expected mode 0600 after atomic save, got {:o}", mode);
        let content = fs::read_to_string(&env_path).expect("read .env");
        assert!(content.contains("OLD=1"));
        assert!(content.contains("GITHUB_TOKEN=TIGHT_TOK"));

        let _ = fs::remove_dir_all(&dir);
    }

    #[test]
    fn curl_args_never_contain_plaintext_token() {
        let secret = "ghp_super_secret_token_value_12345";
        let cfg = format_curl_auth_config(secret).expect("auth config");
        assert!(cfg.contains("Authorization: Bearer ghp_super_secret_token_value_12345"));

        let check_args = build_check_release_args("https://api.github.com/repos/a/b/releases/latest", true);
        assert!(check_args.windows(2).any(|w| w == ["--config", "-"]));
        assert!(!check_args.iter().any(|a| a.contains(secret) || a.contains("Authorization")));

        let dl_args = build_download_asset_args(
            "https://api.github.com/repos/a/b/releases/assets/1",
            Some(Path::new("/tmp/test.new")),
            true,
        );
        assert!(dl_args.windows(2).any(|w| w == ["--config", "-"]));
        assert!(!dl_args.iter().any(|a| a.contains(secret) || a.contains("Authorization")));
    }

    #[test]
    fn apply_update_refuses_when_checksums_url_missing() {
        let (tx, rx) = std::sync::mpsc::channel();
        apply_update(
            tx,
            "cloudrig-slint-gui-v0.9.0.exe".to_string(),
            "https://example.invalid/asset".to_string(),
            String::new(),
            "https://github.com/skyzea1/cloudrig-slint/releases/tag/v0.9.0".to_string(),
            "v0.9.0".to_string(),
            1024,
            String::new(),
        );
        let ev = rx.recv_timeout(Duration::from_secs(5)).expect("UpdateApplied event");
        match ev {
            BackendEvent::UpdateApplied {
                ok,
                message,
                restart_exe,
            } => {
                assert!(!ok);
                assert!(restart_exe.is_none());
                assert!(message.contains("SHA256SUMS.txt"));
                assert!(message.contains("releases/tag/v0.9.0"));
            }
            other => panic!("unexpected event: {other:?}"),
        }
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
