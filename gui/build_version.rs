/// Parsed Windows PE version metadata.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct PeVersion {
    /// 64-bit packed version for `VS_FIXEDFILEINFO`:
    /// `(major << 48) | (minor << 32) | (patch << 16) | build`.
    pub numeric: u64,
    /// Normalized dotted version string without a leading `v` (e.g. `"0.9.2"`).
    pub display: String,
}

/// Resolution result for build-time PE version metadata.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct ResolvedPeVersion {
    pub version: PeVersion,
    pub warning: Option<String>,
}

/// Standard Windows application manifest declaring `asInvoker` execution level,
/// Windows 10/11 compatibility, and `longPathAware` support.
pub const WINDOWS_MANIFEST: &str = r#"<?xml version="1.0" encoding="UTF-8" standalone="yes"?>
<assembly xmlns="urn:schemas-microsoft-com:asm.v1" manifestVersion="1.0">
  <trustInfo xmlns="urn:schemas-microsoft-com:asm.v3">
    <security>
      <requestedPrivileges>
        <requestedExecutionLevel level="asInvoker" uiAccess="false"/>
      </requestedPrivileges>
    </security>
  </trustInfo>
  <compatibility xmlns="urn:schemas-microsoft-com:compatibility.v1">
    <application>
      <!-- Windows 10 and Windows 11 -->
      <supportedOS Id="{8e0f7a12-bfb3-4fe8-b9a5-48fd50a15a9a}"/>
    </application>
  </compatibility>
  <application xmlns="urn:schemas-microsoft-com:asm.v3">
    <windowsSettings>
      <longPathAware xmlns="http://schemas.microsoft.com/SMI/2016/WindowsSettings">true</longPathAware>
    </windowsSettings>
  </application>
</assembly>
"#;

/// Parses a `MAJOR.MINOR.PATCH` or `MAJOR.MINOR.PATCH.BUILD` version string
/// (with optional leading `v`) into a 64-bit Windows PE version value and
/// normalized display string.
pub fn parse_pe_version(raw: &str) -> Option<PeVersion> {
    let trimmed = raw.trim();
    let normalized = trimmed.strip_prefix('v').unwrap_or(trimmed);
    if normalized.is_empty() {
        return None;
    }

    let parts: Vec<&str> = normalized.split('.').collect();
    if parts.len() != 3 && parts.len() != 4 {
        return None;
    }

    let mut nums = [0u16; 4];
    for (idx, part) in parts.iter().enumerate() {
        if part.is_empty() || !part.bytes().all(|b| b.is_ascii_digit()) {
            return None;
        }
        nums[idx] = part.parse::<u16>().ok()?;
    }

    let numeric = (u64::from(nums[0]) << 48)
        | (u64::from(nums[1]) << 32)
        | (u64::from(nums[2]) << 16)
        | u64::from(nums[3]);

    Some(PeVersion {
        numeric,
        display: normalized.to_string(),
    })
}

/// Resolves the PE version from `CLOUDRIG_VERSION` (falling back to
/// `CARGO_PKG_VERSION`).
///
/// In release builds (`is_release == true`), a malformed `CLOUDRIG_VERSION`
/// returns `Err` so release builds fail fast rather than shipping stale or
/// incomplete metadata. Non-release builds fall back cleanly to
/// `CARGO_PKG_VERSION` with a warning message.
pub fn resolve_pe_version(
    cloudrig_version: Option<&str>,
    cargo_pkg_version: &str,
    is_release: bool,
) -> Result<ResolvedPeVersion, String> {
    let env_raw = cloudrig_version.map(str::trim).filter(|s| !s.is_empty());

    if let Some(raw) = env_raw {
        if let Some(version) = parse_pe_version(raw) {
            return Ok(ResolvedPeVersion {
                version,
                warning: None,
            });
        }
        let msg = format!(
            "Invalid CLOUDRIG_VERSION '{raw}': expected MAJOR.MINOR.PATCH or MAJOR.MINOR.PATCH.BUILD"
        );
        if is_release {
            return Err(msg);
        }
        let fallback = parse_pe_version(cargo_pkg_version).unwrap_or_else(|| PeVersion {
            numeric: 0,
            display: cargo_pkg_version.trim().to_string(),
        });
        return Ok(ResolvedPeVersion {
            version: fallback,
            warning: Some(format!(
                "{msg}; falling back to CARGO_PKG_VERSION '{cargo_pkg_version}'"
            )),
        });
    }

    if let Some(version) = parse_pe_version(cargo_pkg_version) {
        return Ok(ResolvedPeVersion {
            version,
            warning: None,
        });
    }

    let msg = format!(
        "Invalid CARGO_PKG_VERSION '{cargo_pkg_version}': expected MAJOR.MINOR.PATCH or MAJOR.MINOR.PATCH.BUILD"
    );
    if is_release {
        return Err(msg);
    }
    Ok(ResolvedPeVersion {
        version: PeVersion {
            numeric: 0,
            display: cargo_pkg_version.trim().to_string(),
        },
        warning: Some(msg),
    })
}
