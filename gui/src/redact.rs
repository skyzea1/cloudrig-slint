use std::borrow::Cow;
use std::collections::BTreeMap;

const REDACTED: &str = "[REDACTED]";

const ENV_KEYS: &[&str] = &[
    "CLOUDRIG_TS_AUTH_KEY=",
    "CLOUDRIG_SUNSHINE_PASS=",
    "TAILSCALE_AUTH_KEY=",
    "SUNSHINE_PASS=",
    "WIN_PASSWORD=",
    "GITHUB_TOKEN=",
    "AWS_SECRET_ACCESS_KEY=",
    "AWS_SESSION_TOKEN=",
    "AWS_ACCESS_KEY_ID=",
];

const TOKEN_PREFIXES: &[&str] = &[
    "github_pat_",
    "tskey-",
    "ghp_",
    "gho_",
    "ghu_",
    "ghs_",
    "ghr_",
];

fn consume_value_token(bytes: &[u8], start: usize) -> usize {
    let mut i = start;
    let len = bytes.len();
    while i < len {
        match bytes[i] {
            b'\'' => {
                if let Some(rel_end) = bytes[i + 1..].iter().position(|&b| b == b'\'') {
                    i += rel_end + 2;
                } else {
                    break;
                }
            }
            b'"' => {
                if let Some(rel_end) = bytes[i + 1..].iter().position(|&b| b == b'"') {
                    i += rel_end + 2;
                } else {
                    break;
                }
            }
            b'\\' if i + 1 < len => {
                i += 2;
            }
            b if b.is_ascii_whitespace() => break,
            _ => {
                i += 1;
            }
        }
    }
    i
}

fn is_ident_byte(b: u8) -> bool {
    b.is_ascii_alphanumeric() || b == b'_'
}

fn contains_ascii_ignore_case(haystack: &[u8], needle: &[u8]) -> bool {
    if needle.is_empty() {
        return true;
    }
    haystack
        .windows(needle.len())
        .any(|window| window.eq_ignore_ascii_case(needle))
}

fn is_secret_config_key(key: &str) -> bool {
    let bytes = key.as_bytes();
    contains_ascii_ignore_case(bytes, b"TOKEN")
        || contains_ascii_ignore_case(bytes, b"PASS")
        || contains_ascii_ignore_case(bytes, b"SECRET")
        || contains_ascii_ignore_case(bytes, b"AUTH_KEY")
        || contains_ascii_ignore_case(bytes, b"API_KEY")
}

pub fn collect_secret_values(config: &BTreeMap<String, String>) -> Vec<String> {
    let mut secret_vals: Vec<&str> = config
        .iter()
        .filter(|(k, v)| is_secret_config_key(k) && !v.trim().is_empty())
        .map(|(_, v)| v.as_str())
        .collect();
    secret_vals.sort_by(|a, b| b.len().cmp(&a.len()).then_with(|| a.cmp(b)));
    secret_vals.dedup();
    secret_vals.into_iter().map(str::to_string).collect()
}

fn is_pem_label_byte(b: u8) -> bool {
    b.is_ascii_uppercase() || b.is_ascii_digit() || b == b' '
}

fn is_bearer_token_byte(b: u8) -> bool {
    !b.is_ascii_whitespace()
        && !matches!(
            b,
            b'\'' | b'"' | b',' | b';' | b'}' | b']' | b'[' | b'(' | b')'
        )
}

/// Attempts to match a JSON `"private_key": "..."` field starting at `start`.
/// Returns `Some((val_start, close_quote_end))` where `val_start` is immediately
/// after the opening `"` of the string value and `close_quote_end` is immediately
/// after the closing `"`.
fn match_json_private_key(bytes: &[u8], start: usize) -> Option<(usize, usize)> {
    const KEY: &[u8] = b"\"private_key\"";
    let len = bytes.len();
    if start + KEY.len() >= len || !bytes[start..start + KEY.len()].eq_ignore_ascii_case(KEY) {
        return None;
    }
    let mut i = start + KEY.len();
    while i < len && bytes[i].is_ascii_whitespace() {
        i += 1;
    }
    if i >= len || bytes[i] != b':' {
        return None;
    }
    i += 1;
    while i < len && bytes[i].is_ascii_whitespace() {
        i += 1;
    }
    if i >= len || bytes[i] != b'"' {
        return None;
    }
    let val_start = i + 1;
    i = val_start;
    while i < len {
        match bytes[i] {
            b'\\' if i + 1 < len => {
                i += 2;
            }
            b'"' => {
                if i > val_start {
                    return Some((val_start, i + 1));
                }
                return None;
            }
            _ => {
                i += 1;
            }
        }
    }
    None
}

/// Attempts to match a PEM private key block (`-----BEGIN ... PRIVATE KEY-----`
/// through `-----END ... PRIVATE KEY-----`) starting at `start`.
/// Returns `Some(end)` immediately after the closing `-----END ... PRIVATE KEY-----`.
fn match_pem_private_key(bytes: &[u8], start: usize) -> Option<usize> {
    const BEGIN_PREFIX: &[u8] = b"-----BEGIN ";
    const END_PREFIX: &[u8] = b"-----END ";
    const KEY_SUFFIX: &[u8] = b"PRIVATE KEY-----";

    let len = bytes.len();
    if !bytes[start..].starts_with(BEGIN_PREFIX) {
        return None;
    }
    let mut j = start + BEGIN_PREFIX.len();
    let header_end = loop {
        if j + KEY_SUFFIX.len() > len {
            return None;
        }
        if bytes[j..].starts_with(KEY_SUFFIX) {
            break j + KEY_SUFFIX.len();
        }
        if !is_pem_label_byte(bytes[j]) {
            return None;
        }
        j += 1;
    };

    let mut search = header_end;
    while search + END_PREFIX.len() + KEY_SUFFIX.len() <= len {
        if bytes[search..].starts_with(END_PREFIX) {
            let mut k = search + END_PREFIX.len();
            let mut valid = true;
            while k + KEY_SUFFIX.len() <= len {
                if bytes[k..].starts_with(KEY_SUFFIX) {
                    return Some(k + KEY_SUFFIX.len());
                }
                if !is_pem_label_byte(bytes[k]) {
                    valid = false;
                    break;
                }
                k += 1;
            }
            if !valid {
                search += 1;
                continue;
            }
        }
        search += 1;
    }
    None
}

/// Attempts to match `Authorization: Bearer <token>` (case-insensitive) at `start`.
/// Returns `Some((val_start, val_end))`.
fn match_auth_bearer(bytes: &[u8], start: usize) -> Option<(usize, usize)> {
    const AUTH: &[u8] = b"authorization";
    const BEARER: &[u8] = b"bearer";
    let len = bytes.len();
    if start + AUTH.len() >= len || !bytes[start..start + AUTH.len()].eq_ignore_ascii_case(AUTH) {
        return None;
    }
    let mut i = start + AUTH.len();
    while i < len && bytes[i].is_ascii_whitespace() {
        i += 1;
    }
    if i >= len || bytes[i] != b':' {
        return None;
    }
    i += 1;
    while i < len && bytes[i].is_ascii_whitespace() {
        i += 1;
    }
    if i + BEARER.len() >= len || !bytes[i..i + BEARER.len()].eq_ignore_ascii_case(BEARER) {
        return None;
    }
    i += BEARER.len();
    let ws_start = i;
    while i < len && bytes[i].is_ascii_whitespace() {
        i += 1;
    }
    if i == ws_start || i >= len {
        return None;
    }
    let val_start = i;
    while i < len && is_bearer_token_byte(bytes[i]) {
        i += 1;
    }
    if i > val_start {
        Some((val_start, i))
    } else {
        None
    }
}

/// Attempts to match an AWS access key ID (`AKIA` or `ASIA` + 16 uppercase alnum)
/// with trailing word boundary at `start`.
fn match_aws_access_key_id(bytes: &[u8], start: usize) -> Option<usize> {
    let len = bytes.len();
    if start + 20 > len {
        return None;
    }
    if !bytes[start..].starts_with(b"AKIA") && !bytes[start..].starts_with(b"ASIA") {
        return None;
    }
    if !bytes[start + 4..start + 20]
        .iter()
        .all(|b| b.is_ascii_uppercase() || b.is_ascii_digit())
    {
        return None;
    }
    let end = start + 20;
    if end < len && is_ident_byte(bytes[end]) {
        return None;
    }
    Some(end)
}

/// Masks active secret configuration values (longest-first) and all known secret
/// patterns (GCP PEM keys, `"private_key"` JSON fields, AWS credentials, Bearer
/// and `ya29.` OAuth2 tokens, GitHub/Tailscale token prefixes, CLI secret flags,
/// and secret environment assignments).
#[cfg(test)]
pub fn redact_secrets(input: &str, config: &BTreeMap<String, String>) -> String {
    let secret_values = collect_secret_values(config);
    redact_secrets_with_values(input, &secret_values)
}

/// Masks precomputed active secret values (expected longest-first) and all known
/// secret patterns without rescanning the full config map or cloning inputs that
/// contain no active secret match.
pub fn redact_secrets_with_values(input: &str, secret_values: &[String]) -> String {
    // 0. Scrub active secret values from configuration (longest-first).
    let mut scrubbed = Cow::Borrowed(input);
    for secret in secret_values {
        if !secret.is_empty() && scrubbed.contains(secret.as_str()) {
            scrubbed = Cow::Owned(scrubbed.replace(secret.as_str(), REDACTED));
        }
    }

    let input = scrubbed.as_ref();
    let bytes = input.as_bytes();
    let len = bytes.len();
    let mut out = String::with_capacity(len);
    let mut i = 0;

    while i < len {
        // 1. JSON "private_key": "..." string values
        if bytes[i] == b'"' {
            if let Some((val_start, close_end)) = match_json_private_key(bytes, i) {
                out.push_str(&input[i..val_start]);
                out.push_str(REDACTED);
                out.push('"');
                i = close_end;
                continue;
            }
        }

        // 2. PEM private key blocks (multiline and JSON-escaped single-line)
        if bytes[i] == b'-' {
            if let Some(pem_end) = match_pem_private_key(bytes, i) {
                out.push_str(REDACTED);
                i = pem_end;
                continue;
            }
        }

        // 3. --password / --authkey / --user-data / --creds flags (case-insensitive)
        let mut matched = false;
        if bytes[i] == b'-' && i + 1 < len && bytes[i + 1] == b'-' {
            for &(flag, max_args) in &[
                ("--password", 1usize),
                ("--authkey", 1usize),
                ("--user-data", 1usize),
                ("--creds", 2usize),
            ] {
                let flen = flag.len();
                if i + flen < len && bytes[i..i + flen].eq_ignore_ascii_case(flag.as_bytes()) {
                    let sep_start = i + flen;
                    let mut sep_end = sep_start;
                    if bytes[sep_start] == b'=' {
                        sep_end += 1;
                    } else if matches!(bytes[sep_start], b' ' | b'\t') {
                        while sep_end < len && matches!(bytes[sep_end], b' ' | b'\t') {
                            sep_end += 1;
                        }
                    } else {
                        continue;
                    }
                    let val_end = consume_value_token(bytes, sep_end);
                    if val_end > sep_end {
                        let mut end = val_end;
                        if max_args == 2 && &bytes[sep_end..val_end] != REDACTED.as_bytes() {
                            let mut ws = val_end;
                            while ws < len && matches!(bytes[ws], b' ' | b'\t') {
                                ws += 1;
                            }
                            if ws > val_end && ws < len {
                                let second_end = consume_value_token(bytes, ws);
                                if second_end > ws {
                                    end = second_end;
                                }
                            }
                        }
                        out.push_str(&input[i..sep_end]);
                        out.push_str(REDACTED);
                        i = end;
                        matched = true;
                        break;
                    }
                }
            }
        }
        if matched {
            continue;
        }

        let at_word_boundary = i == 0 || !is_ident_byte(bytes[i - 1]);

        // 4. Secret environment variable assignments (case-insensitive, word boundary)
        if at_word_boundary {
            for &key in ENV_KEYS {
                let klen = key.len();
                if i + klen < len && bytes[i..i + klen].eq_ignore_ascii_case(key.as_bytes()) {
                    let val_start = i + klen;
                    let val_end = consume_value_token(bytes, val_start);
                    if val_end > val_start {
                        out.push_str(&input[i..val_start]);
                        out.push_str(REDACTED);
                        i = val_end;
                        matched = true;
                        break;
                    }
                }
            }
        }
        if matched {
            continue;
        }

        // 5. Authorization: Bearer <token> header values (case-insensitive, word boundary)
        if at_word_boundary && matches!(bytes[i], b'A' | b'a') {
            if let Some((val_start, val_end)) = match_auth_bearer(bytes, i) {
                out.push_str(&input[i..val_start]);
                out.push_str(REDACTED);
                i = val_end;
                continue;
            }
        }

        // 6. AWS access key IDs (AKIA / ASIA + 16 uppercase alphanumeric)
        if at_word_boundary && bytes[i] == b'A' {
            if let Some(aws_end) = match_aws_access_key_id(bytes, i) {
                out.push_str(REDACTED);
                i = aws_end;
                continue;
            }
        }

        // 7. Google OAuth2 ya29.<token>
        if at_word_boundary && bytes[i..].starts_with(b"ya29.") {
            let mut end = i + 5;
            while end < len
                && (bytes[end].is_ascii_alphanumeric() || matches!(bytes[end], b'.' | b'_' | b'-'))
            {
                end += 1;
            }
            if end > i + 5 {
                out.push_str(REDACTED);
                i = end;
                continue;
            }
        }

        // 8. Raw token prefixes: github_pat_, tskey-, ghp_, gho_, ghu_, ghs_, ghr_
        if at_word_boundary {
            for &prefix in TOKEN_PREFIXES {
                if i + prefix.len() < len && bytes[i..].starts_with(prefix.as_bytes()) {
                    let mut end = i + prefix.len();
                    while end < len
                        && (bytes[end].is_ascii_alphanumeric()
                            || bytes[end] == b'-'
                            || bytes[end] == b'_')
                    {
                        end += 1;
                    }
                    if end > i + prefix.len() {
                        out.push_str(REDACTED);
                        i = end;
                        matched = true;
                        break;
                    }
                }
            }
        }
        if matched {
            continue;
        }

        // Copy next UTF-8 character verbatim
        if let Some(ch) = input[i..].chars().next() {
            out.push(ch);
            i += ch.len_utf8();
        } else {
            break;
        }
    }
    out
}

#[cfg(test)]
mod tests {
    use super::*;
    use serde::Deserialize;

    #[derive(Deserialize)]
    struct FixtureCase {
        name: String,
        input: String,
        expected: String,
        forbidden: Vec<String>,
    }

    #[test]
    fn redact_secrets_matches_shared_fixtures() {
        let raw = include_str!("../../testdata/fixtures/secret_redaction_cases.json");
        let cases: Vec<FixtureCase> =
            serde_json::from_str(raw).expect("secret_redaction_cases.json should deserialize");
        assert!(!cases.is_empty(), "shared fixture should not be empty");

        let empty_cfg = BTreeMap::new();
        for tc in cases {
            let got = redact_secrets(&tc.input, &empty_cfg);
            assert_eq!(
                got, tc.expected,
                "fixture case '{}' mismatch\ninput: {:?}",
                tc.name, tc.input
            );
            for forbidden in &tc.forbidden {
                assert!(
                    !got.contains(forbidden),
                    "fixture case '{}' leaked forbidden substring {:?} in {:?}",
                    tc.name,
                    forbidden,
                    got
                );
            }
            let second = redact_secrets(&got, &empty_cfg);
            assert_eq!(second, got, "fixture case '{}' is not idempotent", tc.name);
        }
    }

    #[test]
    fn redact_secrets_scrubs_active_config_values_longest_first() {
        let mut config = BTreeMap::new();
        config.insert("SUNSHINE_PASS".into(), "ActiveSunPass".into());
        config.insert("WIN_PASSWORD".into(), "ActiveSunPassExtended!".into());
        config.insert(
            "GITHUB_TOKEN".into(),
            "github_pat_11ACTIVESECRET_XYZ".into(),
        );
        config.insert("GCP_PROJECT".into(), "my-safe-project".into());

        let input = "active creds ActiveSunPassExtended! and ActiveSunPass and github_pat_11ACTIVESECRET_XYZ in my-safe-project";
        let got = redact_secrets(input, &config);
        assert_eq!(
            got,
            "active creds [REDACTED] and [REDACTED] and [REDACTED] in my-safe-project"
        );
    }

    #[test]
    fn redact_secrets_handles_multibyte_utf8_near_prefixes() {
        let empty_cfg = BTreeMap::new();
        let input = "status — --—notflag and ghp_Tok123 — ok";
        let got = redact_secrets(input, &empty_cfg);
        assert_eq!(got, "status — --—notflag and [REDACTED] — ok");
    }

    #[test]
    fn is_secret_config_key_matches_case_insensitively() {
        for key in [
            "SUNSHINE_PASS",
            "sunshine_pass",
            "Win_Password",
            "TAILSCALE_AUTH_KEY",
            "tailscale_auth_key",
            "GITHUB_TOKEN",
            "github_token",
            "CUSTOM_SECRET_VAL",
            "my_api_key_v2",
            "pass",
            "Token",
        ] {
            assert!(
                is_secret_config_key(key),
                "expected {key} to be recognized as a secret key"
            );
        }

        for key in [
            "",
            "GCP_PROJECT",
            "AWS_REGION",
            "VM_NAME",
            "UI_TOAST_TIMEOUT_SEC",
            "TOK",
            "KEY",
            "AUTH",
        ] {
            assert!(
                !is_secret_config_key(key),
                "expected {key} not to be recognized as a secret key"
            );
        }
    }

    #[test]
    fn collect_secret_values_sorts_longest_first_and_deduplicates() {
        let mut config = BTreeMap::new();
        config.insert("SUNSHINE_PASS".into(), "short1".into());
        config.insert("WIN_PASSWORD".into(), "short1_extended".into());
        config.insert("CUSTOM_PASS_A".into(), "dupVal".into());
        config.insert("CUSTOM_PASS_B".into(), "other6".into());
        config.insert("CUSTOM_PASS_C".into(), "dupVal".into());
        config.insert("EMPTY_TOKEN".into(), "   ".into());
        config.insert("GCP_PROJECT".into(), "not-a-secret".into());

        let values = collect_secret_values(&config);
        assert_eq!(
            values,
            vec!["short1_extended", "dupVal", "other6", "short1"]
        );
    }
}
