#[path = "../build_version.rs"]
mod build_version;

use build_version::{parse_pe_version, resolve_pe_version, PeVersion, WINDOWS_MANIFEST};

#[test]
fn parses_v_prefixed_three_part_version() {
    let parsed = parse_pe_version("v0.9.2").expect("v0.9.2 should parse");
    assert_eq!(
        parsed,
        PeVersion {
            numeric: (9u64 << 32) | (2u64 << 16),
            display: "0.9.2".to_string(),
        }
    );
}

#[test]
fn parses_plain_three_part_version() {
    let parsed = parse_pe_version("0.9.2").expect("0.9.2 should parse");
    assert_eq!(
        parsed,
        PeVersion {
            numeric: (9u64 << 32) | (2u64 << 16),
            display: "0.9.2".to_string(),
        }
    );
}

#[test]
fn parses_four_part_versions() {
    let plain = parse_pe_version("1.2.3.4").expect("1.2.3.4 should parse");
    assert_eq!(
        plain,
        PeVersion {
            numeric: (1u64 << 48) | (2u64 << 32) | (3u64 << 16) | 4u64,
            display: "1.2.3.4".to_string(),
        }
    );

    let prefixed = parse_pe_version("v2.10.0.42").expect("v2.10.0.42 should parse");
    assert_eq!(
        prefixed,
        PeVersion {
            numeric: (2u64 << 48) | (10u64 << 32) | 42u64,
            display: "2.10.0.42".to_string(),
        }
    );
}

#[test]
fn rejects_invalid_versions() {
    for invalid in [
        "",
        "   ",
        "v",
        "not-a-version",
        "v1.2",
        "1.2.3.4.5",
        "v70000.0.0",
        "v1.2.3-rc1",
        "v+1.2.3",
        "1..3",
    ] {
        assert_eq!(
            parse_pe_version(invalid),
            None,
            "expected '{invalid}' to be rejected"
        );
    }
}

#[test]
fn non_release_falls_back_to_cargo_pkg_version_on_missing_or_invalid_input() {
    let from_missing =
        resolve_pe_version(None, "0.5.0", false).expect("missing env should fall back");
    assert_eq!(
        from_missing.version,
        PeVersion {
            numeric: 5u64 << 32,
            display: "0.5.0".to_string(),
        }
    );
    assert!(from_missing.warning.is_none());

    let from_invalid = resolve_pe_version(Some("not-a-version"), "0.5.0", false)
        .expect("invalid env in non-release should fall back");
    assert_eq!(
        from_invalid.version,
        PeVersion {
            numeric: 5u64 << 32,
            display: "0.5.0".to_string(),
        }
    );
    assert!(from_invalid.warning.is_some());
}

#[test]
fn release_fails_fast_on_malformed_cloudrig_version() {
    let err = resolve_pe_version(Some("not-a-version"), "0.5.0", true)
        .expect_err("release build must reject malformed CLOUDRIG_VERSION");
    assert!(err.contains("Invalid CLOUDRIG_VERSION"));

    let unset = resolve_pe_version(None, "0.5.0", true)
        .expect("release build without CLOUDRIG_VERSION should fall back to CARGO_PKG_VERSION");
    assert_eq!(unset.version.display, "0.5.0");
    assert!(unset.warning.is_none());
}

#[test]
fn windows_manifest_declares_required_properties() {
    assert!(WINDOWS_MANIFEST.contains(r#"level="asInvoker""#));
    assert!(WINDOWS_MANIFEST.contains("{8e0f7a12-bfb3-4fe8-b9a5-48fd50a15a9a}"));
    assert!(WINDOWS_MANIFEST.contains("<longPathAware"));
    assert!(WINDOWS_MANIFEST.contains(">true</longPathAware>"));
}
