use std::ffi::OsStr;
use std::path::{Path, PathBuf};

/// Validates that `name` is a plain executable file name without any path separators,
/// drive prefixes, relative segments, or NUL bytes.
fn validate_binary_name(name: &str) -> Result<&str, String> {
    let trimmed = name.trim();
    if trimmed.is_empty()
        || trimmed == "."
        || trimmed == ".."
        || trimmed.contains('/')
        || trimmed.contains('\\')
        || trimmed.contains(':')
        || trimmed.contains('\0')
    {
        return Err(format!("invalid system binary name: {name:?}"));
    }
    Ok(trimmed)
}

#[cfg(windows)]
fn windows_system32_dir_from_api() -> Option<PathBuf> {
    use std::ffi::OsString;
    use std::os::windows::ffi::OsStringExt;

    #[link(name = "kernel32")]
    extern "system" {
        fn GetSystemDirectoryW(lpBuffer: *mut u16, uSize: u32) -> u32;
    }

    let mut buf = vec![0u16; 260];
    for _ in 0..3 {
        // SAFETY: `buf` is a valid writable UTF-16 buffer of length `buf.len()`.
        let len = unsafe { GetSystemDirectoryW(buf.as_mut_ptr(), buf.len() as u32) };
        if len == 0 {
            return None;
        }
        let len_usize = len as usize;
        if len_usize < buf.len() {
            let path = PathBuf::from(OsString::from_wide(&buf[..len_usize]));
            return path.is_absolute().then_some(path);
        }
        // Buffer too small: `len` includes the terminating NUL character.
        buf.resize(len_usize + 1, 0);
    }
    None
}

#[cfg(any(windows, test))]
fn resolve_windows_system32_dir_with(
    api_dir: Option<PathBuf>,
    system_root: Option<PathBuf>,
) -> Result<PathBuf, String> {
    if let Some(dir) = api_dir {
        if dir.is_absolute() {
            return Ok(dir);
        }
        return Err(format!(
            "rejected non-absolute Windows system directory: {}",
            dir.display()
        ));
    }

    if let Some(root) = system_root {
        if !root.is_absolute() {
            return Err(format!(
                "rejected non-absolute SystemRoot path: {}",
                root.display()
            ));
        }
        return Ok(root.join("System32"));
    }

    Err(
        "could not determine Windows System32 directory (GetSystemDirectoryW failed and SystemRoot is unset)"
            .to_string(),
    )
}

#[cfg(windows)]
fn trusted_system_dirs() -> Result<Vec<PathBuf>, String> {
    let api_dir = windows_system32_dir_from_api();
    let system_root = std::env::var_os("SystemRoot")
        .filter(|v| !v.is_empty())
        .map(PathBuf::from);
    let system32 = resolve_windows_system32_dir_with(api_dir, system_root)?;
    Ok(vec![system32])
}

#[cfg(not(windows))]
fn trusted_system_dirs() -> Result<Vec<PathBuf>, String> {
    Ok(vec![PathBuf::from("/usr/bin"), PathBuf::from("/bin")])
}

fn resolve_in_trusted_dirs(binary_name: &str, trusted_dirs: &[PathBuf]) -> Result<PathBuf, String> {
    let name = validate_binary_name(binary_name)?;
    let expected_file_name = OsStr::new(name);
    let mut searched = Vec::new();

    for dir in trusted_dirs {
        if !dir.is_absolute() {
            return Err(format!(
                "rejected non-absolute trusted system directory: {}",
                dir.display()
            ));
        }
        searched.push(dir.display().to_string());
        let candidate = dir.join(name);
        if !candidate.is_absolute() || candidate.file_name() != Some(expected_file_name) {
            continue;
        }
        if is_regular_file(&candidate) {
            return Ok(candidate);
        }
    }

    Err(format!(
        "trusted system binary '{name}' not found in [{}]",
        searched.join(", ")
    ))
}

fn is_regular_file(path: &Path) -> bool {
    std::fs::metadata(path)
        .map(|meta| meta.is_file())
        .unwrap_or(false)
}

/// Resolves a trusted OS system utility to an absolute path inside the platform's
/// trusted system directory (`GetSystemDirectoryW` / `%SystemRoot%\System32` on Windows,
/// `/usr/bin` or `/bin` on Unix). Never falls back to `PATH`, the current working
/// directory, or the current executable directory.
pub fn resolve_system_binary(binary_name: &str) -> Result<PathBuf, String> {
    let dirs = trusted_system_dirs()?;
    resolve_in_trusted_dirs(binary_name, &dirs)
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::fs;
    use std::sync::atomic::{AtomicU64, Ordering};
    use std::sync::Mutex;

    static TEST_COUNTER: AtomicU64 = AtomicU64::new(0);
    static PATH_ENV_LOCK: Mutex<()> = Mutex::new(());

    fn make_temp_dir(label: &str) -> PathBuf {
        let seq = TEST_COUNTER.fetch_add(1, Ordering::Relaxed);
        let dir = std::env::temp_dir().join(format!(
            "cloudrig-sysbin-test-{label}-{}-{seq}",
            std::process::id()
        ));
        fs::create_dir_all(&dir).expect("create temp dir");
        dir
    }

    struct PathRestoreGuard {
        original: Option<std::ffi::OsString>,
    }

    impl Drop for PathRestoreGuard {
        fn drop(&mut self) {
            match &self.original {
                Some(val) => std::env::set_var("PATH", val),
                None => std::env::remove_var("PATH"),
            }
        }
    }

    #[test]
    fn rejects_relative_and_invalid_binary_names() {
        let trusted = make_temp_dir("invalid-names");
        for bad in [
            "",
            "   ",
            ".",
            "..",
            "./curl",
            "../curl",
            "sub/curl",
            r"sub\curl.exe",
            r"C:\Windows\System32\curl.exe",
            "curl\0exe",
        ] {
            let err = resolve_in_trusted_dirs(bad, std::slice::from_ref(&trusted))
                .expect_err("expected invalid binary name to be rejected");
            assert!(
                err.contains("invalid system binary name"),
                "unexpected error for {bad:?}: {err}"
            );
        }
        let _ = fs::remove_dir_all(&trusted);
    }

    #[test]
    fn rejects_relative_trusted_directories() {
        let err = resolve_in_trusted_dirs("curl", &[PathBuf::from("relative/bin")])
            .expect_err("expected relative trusted dir to be rejected");
        assert!(err.contains("non-absolute"), "unexpected error: {err}");
    }

    #[test]
    fn windows_system32_resolution_prefers_api_and_falls_back_to_system_root() {
        let base = make_temp_dir("win-sys32");
        let api_dir = base.join("System32FromApi");
        let sys_root = base.join("WindowsRoot");

        // Prefers GetSystemDirectoryW result when absolute
        let resolved_api =
            resolve_windows_system32_dir_with(Some(api_dir.clone()), Some(sys_root.clone()))
                .expect("should prefer api_dir");
        assert_eq!(resolved_api, api_dir);
        assert!(resolved_api.is_absolute());

        // Falls back to %SystemRoot%\System32 when API returns None
        let resolved_fallback = resolve_windows_system32_dir_with(None, Some(sys_root.clone()))
            .expect("should fall back to SystemRoot\\System32");
        assert_eq!(resolved_fallback, sys_root.join("System32"));
        assert!(resolved_fallback.is_absolute());

        // Rejects relative API directory
        let err_api =
            resolve_windows_system32_dir_with(Some(PathBuf::from("System32")), Some(sys_root))
                .expect_err("relative API dir must be rejected");
        assert!(
            err_api.contains("non-absolute"),
            "unexpected error: {err_api}"
        );

        // Rejects relative SystemRoot
        let err_root = resolve_windows_system32_dir_with(None, Some(PathBuf::from("Windows")))
            .expect_err("relative SystemRoot must be rejected");
        assert!(
            err_root.contains("non-absolute"),
            "unexpected error: {err_root}"
        );

        // Fails cleanly when both are absent
        let err_none = resolve_windows_system32_dir_with(None, None)
            .expect_err("missing both API dir and SystemRoot must error");
        assert!(
            err_none.contains("System32"),
            "unexpected error: {err_none}"
        );

        let _ = fs::remove_dir_all(&base);
    }

    #[test]
    fn resolves_only_from_trusted_dirs_and_returns_clear_error_when_missing() {
        let trusted = make_temp_dir("trusted");
        let untrusted = make_temp_dir("untrusted");

        let trusted_bin = trusted.join("tool.exe");
        let untrusted_bin = untrusted.join("tool.exe");
        fs::write(&trusted_bin, b"trusted").expect("write trusted binary");
        fs::write(&untrusted_bin, b"evil").expect("write untrusted binary");

        let resolved = resolve_in_trusted_dirs("tool.exe", std::slice::from_ref(&trusted))
            .expect("should resolve trusted binary");
        assert_eq!(resolved, trusted_bin);
        assert!(resolved.is_absolute());
        assert_ne!(resolved, untrusted_bin);

        let missing = resolve_in_trusted_dirs("nonexistent-tool", std::slice::from_ref(&trusted))
            .expect_err("missing binary must return Err");
        assert!(
            missing.contains("nonexistent-tool"),
            "error should name missing binary: {missing}"
        );

        let _ = fs::remove_dir_all(&trusted);
        let _ = fs::remove_dir_all(&untrusted);
    }

    #[test]
    fn host_system_binary_ignores_prepended_path_and_exe_dir() {
        let _guard = PATH_ENV_LOCK.lock().expect("lock PATH env");
        let untrusted = make_temp_dir("shadow-path");

        let binary_name = if cfg!(windows) { "curl.exe" } else { "curl" };
        let shadow_bin = untrusted.join(binary_name);
        fs::write(&shadow_bin, b"#!/bin/sh\necho hijacked\n").expect("write shadow binary");

        let original_path = std::env::var_os("PATH");
        let _restore = PathRestoreGuard {
            original: original_path.clone(),
        };

        let mut paths = vec![untrusted.clone()];
        if let Some(ref orig) = original_path {
            paths.extend(std::env::split_paths(orig));
        }
        let joined = std::env::join_paths(paths).expect("join PATH");
        std::env::set_var("PATH", joined);

        let resolved = resolve_system_binary(binary_name)
            .expect("expected host system curl to resolve from trusted system directory");
        assert!(
            resolved.is_absolute(),
            "resolved path must be absolute: {}",
            resolved.display()
        );
        assert_ne!(
            resolved, shadow_bin,
            "must never resolve shadowed binary from prepended PATH"
        );
        assert!(
            !resolved.starts_with(&untrusted),
            "must never resolve from untrusted dir: {}",
            resolved.display()
        );

        if let Ok(exe) = std::env::current_exe() {
            if let Some(exe_dir) = exe.parent() {
                assert!(
                    !resolved.starts_with(exe_dir),
                    "must never resolve from current executable directory: {}",
                    resolved.display()
                );
            }
        }

        #[cfg(windows)]
        {
            let expected_dirs = trusted_system_dirs().expect("trusted system dirs");
            assert!(
                expected_dirs.iter().any(|d| resolved.starts_with(d)),
                "Windows binary must reside in System32: {}",
                resolved.display()
            );
            for util in ["taskkill.exe", "clip.exe", "cmd.exe"] {
                let p = resolve_system_binary(util)
                    .unwrap_or_else(|e| panic!("expected {util} in System32: {e}"));
                assert!(p.is_absolute());
                assert!(expected_dirs.iter().any(|d| p.starts_with(d)));
            }
        }

        #[cfg(not(windows))]
        {
            assert!(
                resolved.starts_with("/usr/bin") || resolved.starts_with("/bin"),
                "Unix curl must reside in /usr/bin or /bin: {}",
                resolved.display()
            );
            let kill_path = resolve_system_binary("kill")
                .expect("expected Unix kill to resolve from /usr/bin or /bin");
            assert!(kill_path.is_absolute());
            assert!(
                kill_path.starts_with("/usr/bin") || kill_path.starts_with("/bin"),
                "Unix kill must reside in /usr/bin or /bin: {}",
                kill_path.display()
            );
        }

        let _ = fs::remove_dir_all(&untrusted);
    }
}
