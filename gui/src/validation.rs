//! Strict pure-Rust validation for Safety and Config fields matching Go internal/config/config.go.

use std::net::{IpAddr, Ipv6Addr};
use std::path::Path;

const MIN_RES_WIDTH: i32 = 640;
const MAX_RES_WIDTH: i32 = 7680;
const MIN_RES_HEIGHT: i32 = 480;
const MAX_RES_HEIGHT: i32 = 4320;
const MIN_GAME_FPS: i32 = 24;
const MAX_GAME_FPS: i32 = 240;
const MIN_GAME_BITRATE_KBPS: i32 = 500;
const MAX_GAME_BITRATE_KBPS: i32 = 150_000;

fn check_newlines_and_controls(val: &str) -> Option<String> {
    if val.contains(['\r', '\n']) {
        return Some("must not contain newlines".to_string());
    }
    if val.chars().any(|c| (c as u32) < 0x20 || c as u32 == 0x7f) {
        return Some("must not contain control characters".to_string());
    }
    None
}

fn is_ascii_unsigned_int(s: &str) -> bool {
    let bytes = s.as_bytes();
    if bytes.is_empty() || bytes[0] == b'0' {
        return false;
    }
    bytes.iter().all(|b| b.is_ascii_digit())
}

fn is_valid_hostname_label(label: &str) -> bool {
    let bytes = label.as_bytes();
    if bytes.is_empty() || bytes.len() > 63 {
        return false;
    }
    if !bytes[0].is_ascii_alphanumeric() || !bytes[bytes.len() - 1].is_ascii_alphanumeric() {
        return false;
    }
    bytes
        .iter()
        .all(|b| b.is_ascii_alphanumeric() || *b == b'-')
}

fn is_valid_host_or_ip(host: &str) -> bool {
    if host.is_empty() || host.starts_with('-') || check_newlines_and_controls(host).is_some() {
        return false;
    }
    if let Some(inner) = host.strip_prefix('[').and_then(|s| s.strip_suffix(']')) {
        return inner.parse::<Ipv6Addr>().is_ok();
    }
    if host.parse::<IpAddr>().is_ok() {
        return true;
    }
    host.len() <= 253 && host.split('.').all(is_valid_hostname_label)
}

fn validate_gcp_identifier(val: &str) -> Option<String> {
    if let Some(err) = check_newlines_and_controls(val) {
        return Some(err);
    }
    let trimmed = val.trim();
    if trimmed.is_empty() {
        return None;
    }
    if trimmed.starts_with('-') {
        return Some("must not start with '-'".to_string());
    }
    if trimmed.contains(['/', '\\', '?', '#']) || trimmed.contains("..") {
        return Some("must not contain '/', '\\', '..', '?', or '#'".to_string());
    }
    None
}

pub fn validate_gcp_project(val: &str) -> Option<String> {
    validate_gcp_identifier(val)
}

pub fn validate_gcp_instance_name(val: &str) -> Option<String> {
    validate_gcp_identifier(val)
}

pub fn validate_gcp_custom_image(val: &str) -> Option<String> {
    if let Some(err) = check_newlines_and_controls(val) {
        return Some(err);
    }
    let trimmed = val.trim();
    if trimmed.is_empty() {
        return None;
    }
    if trimmed.starts_with('-') {
        return Some("must not start with '-'".to_string());
    }
    None
}

pub fn validate_aws_instance_name(val: &str) -> Option<String> {
    if let Some(err) = check_newlines_and_controls(val) {
        return Some(err);
    }
    let trimmed = val.trim();
    if trimmed.is_empty() {
        return None;
    }
    if trimmed.starts_with('-') {
        return Some("must not start with '-'".to_string());
    }
    if trimmed.len() > 255 {
        return Some("must be at most 255 characters".to_string());
    }
    None
}

pub fn validate_aws_custom_ami(val: &str) -> Option<String> {
    if let Some(err) = check_newlines_and_controls(val) {
        return Some(err);
    }
    let trimmed = val.trim();
    if trimmed.is_empty() {
        return None;
    }
    let valid = trimmed.strip_prefix("ami-").is_some_and(|hex| {
        (8..=17).contains(&hex.len()) && hex.bytes().all(|b| matches!(b, b'0'..=b'9' | b'a'..=b'f'))
    });
    if !valid {
        return Some("must be a valid AWS AMI ID (e.g. ami-0123456789abcdef0)".to_string());
    }
    None
}

fn validate_host_field(val: &str) -> Option<String> {
    if let Some(err) = check_newlines_and_controls(val) {
        return Some(err);
    }
    let trimmed = val.trim();
    if trimmed.is_empty() {
        return None;
    }
    if trimmed.starts_with('-') {
        return Some("must not start with '-'".to_string());
    }
    if !is_valid_host_or_ip(trimmed) {
        return Some("must be a valid hostname or IP address".to_string());
    }
    None
}

pub fn validate_own_host(val: &str) -> Option<String> {
    validate_host_field(val)
}

pub fn validate_tailscale_hostname(val: &str) -> Option<String> {
    validate_host_field(val)
}

pub fn validate_game_res(val: &str) -> Option<String> {
    if let Some(err) = check_newlines_and_controls(val) {
        return Some(err);
    }
    let trimmed = val.trim();
    if trimmed.eq_ignore_ascii_case("auto") {
        return None;
    }
    let lower = trimmed.to_ascii_lowercase();
    let valid = lower.split_once('x').is_some_and(|(w_str, h_str)| {
        is_ascii_unsigned_int(w_str)
            && is_ascii_unsigned_int(h_str)
            && w_str
                .parse::<i32>()
                .ok()
                .is_some_and(|w| (MIN_RES_WIDTH..=MAX_RES_WIDTH).contains(&w))
            && h_str
                .parse::<i32>()
                .ok()
                .is_some_and(|h| (MIN_RES_HEIGHT..=MAX_RES_HEIGHT).contains(&h))
    });
    if valid {
        None
    } else {
        Some(format!(
            "must be 'auto' or <width>x<height> between {MIN_RES_WIDTH}x{MIN_RES_HEIGHT} and {MAX_RES_WIDTH}x{MAX_RES_HEIGHT}"
        ))
    }
}

pub fn validate_game_fps(val: &str) -> Option<String> {
    if let Some(err) = check_newlines_and_controls(val) {
        return Some(err);
    }
    let trimmed = val.trim();
    if trimmed.eq_ignore_ascii_case("auto") {
        return None;
    }
    if !trimmed.is_empty() && trimmed.bytes().all(|b| b.is_ascii_digit()) {
        if let Ok(n) = trimmed.parse::<i32>() {
            if (MIN_GAME_FPS..=MAX_GAME_FPS).contains(&n) {
                return None;
            }
        }
    }
    Some(format!(
        "must be 'auto' or a whole number between {MIN_GAME_FPS} and {MAX_GAME_FPS}"
    ))
}

pub fn validate_game_bitrate_kbps(val: &str) -> Option<String> {
    if let Some(err) = check_newlines_and_controls(val) {
        return Some(err);
    }
    let trimmed = val.trim();
    match trimmed.parse::<i32>() {
        Ok(n) if (MIN_GAME_BITRATE_KBPS..=MAX_GAME_BITRATE_KBPS).contains(&n) => None,
        Ok(_) => Some(format!(
            "must be between {MIN_GAME_BITRATE_KBPS} and {MAX_GAME_BITRATE_KBPS}"
        )),
        Err(_) => Some("must be a whole number".to_string()),
    }
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct ValidatedGcpCredentials {
    pub project_id: String,
}

/// Validates a GCP service account JSON document without ever echoing secret values.
pub fn validate_gcp_credentials_json(raw: &str) -> Result<ValidatedGcpCredentials, String> {
    let parsed: serde_json::Value = serde_json::from_str(raw)
        .map_err(|_| "Invalid GCP service account JSON: malformed JSON syntax.".to_string())?;
    let Some(obj) = parsed.as_object() else {
        return Err("Invalid GCP service account JSON: expected a JSON object.".to_string());
    };
    let cred_type = obj
        .get("type")
        .and_then(|v| v.as_str())
        .unwrap_or("")
        .trim();
    if cred_type != "service_account" {
        return Err(
            "Invalid GCP service account JSON: 'type' must be \"service_account\".".to_string(),
        );
    }
    let project_id = obj
        .get("project_id")
        .and_then(|v| v.as_str())
        .map(str::trim)
        .unwrap_or("");
    let client_email = obj
        .get("client_email")
        .and_then(|v| v.as_str())
        .map(str::trim)
        .unwrap_or("");
    let private_key = obj
        .get("private_key")
        .and_then(|v| v.as_str())
        .map(str::trim)
        .unwrap_or("");

    let mut missing = Vec::new();
    if project_id.is_empty() {
        missing.push("project_id");
    }
    if client_email.is_empty() {
        missing.push("client_email");
    }
    if private_key.is_empty() {
        missing.push("private_key");
    }
    if !missing.is_empty() {
        return Err(format!(
            "Invalid GCP service account JSON: missing required {} field(s).",
            missing.join(", ")
        ));
    }
    Ok(ValidatedGcpCredentials {
        project_id: project_id.to_string(),
    })
}

pub fn validate_gcp_credentials_file(path: &Path) -> Result<ValidatedGcpCredentials, String> {
    let raw = std::fs::read_to_string(path)
        .map_err(|e| format!("Could not read GCP service account JSON file: {e}"))?;
    validate_gcp_credentials_json(&raw)
}

pub fn validate_idle_min(val: &str) -> Option<String> {
    let trimmed = val.trim();
    match trimmed.parse::<i32>() {
        Ok(n) if n >= 5 => None,
        Ok(_) => Some("Idle auto-stop must be at least 5 minutes".to_string()),
        Err(_) => Some("Idle auto-stop must be a whole number (min 5)".to_string()),
    }
}

pub fn validate_max_session_hours(val: &str) -> Option<String> {
    let trimmed = val.trim();
    match trimmed.parse::<i32>() {
        Ok(n) if n >= 0 => None,
        Ok(_) => Some("Max session cap must be 0 or greater".to_string()),
        Err(_) => Some("Max session cap must be a whole number (0 = off)".to_string()),
    }
}

pub fn validate_budget_usd(val: &str, label: &str) -> Option<String> {
    let trimmed = val.trim();
    if trimmed.is_empty() {
        return Some(format!("{label} must be a non-negative number (0 = off)"));
    }
    match trimmed.parse::<f64>() {
        Ok(v) if v.is_finite() && v >= 0.0 => None,
        Ok(v) if v.is_finite() => Some(format!("{label} must be 0 or greater")),
        _ => Some(format!("{label} must be a valid USD amount (0 = off)")),
    }
}

pub fn validate_budget_alert_pct(val: &str) -> Option<String> {
    let trimmed = val.trim();
    match trimmed.parse::<i32>() {
        Ok(n) if (0..=100).contains(&n) => None,
        Ok(_) => Some("Budget alert threshold must be between 0 and 100%".to_string()),
        Err(_) => Some("Budget alert threshold must be a whole number (0-100)".to_string()),
    }
}

pub fn validate_cron(expr: &str, is_aws: bool) -> Option<String> {
    if expr.chars().any(|c| c < ' ' || c == '\x7f') {
        return Some("Must not contain control characters or newlines".to_string());
    }
    let trimmed = expr.trim();
    let fields: Vec<&str> = trimmed.split_whitespace().collect();
    if fields.len() != 5 {
        return Some("Must be a 5-field cron expression (e.g. 0 4 * * *)".to_string());
    }
    let specs: [(&str, i32, i32); 5] = [
        ("minute", 0, 59),
        ("hour", 0, 23),
        ("day-of-month", 1, 31),
        ("month", 1, 12),
        ("day-of-week", 0, 7),
    ];
    for (field, (name, min_val, max_val)) in fields.iter().zip(specs.iter()) {
        if let Some(msg) = validate_cron_field(field, *min_val, *max_val) {
            return Some(format!("Invalid {name} field '{field}': {msg}"));
        }
    }
    if is_aws && fields[2] != "*" && fields[4] != "*" {
        return Some("AWS EventBridge requires day-of-month or day-of-week to be '*'".to_string());
    }
    None
}

fn validate_cron_field(field: &str, min_val: i32, max_val: i32) -> Option<String> {
    for part in field.split(',') {
        if part.is_empty() {
            return Some("empty list item".to_string());
        }
        let base = if let Some(idx) = part.find('/') {
            if part.matches('/').count() > 1 {
                return Some("multiple step operators".to_string());
            }
            let step_str = &part[idx + 1..];
            match step_str.parse::<i32>() {
                Ok(s) if s >= 1 => &part[..idx],
                _ => return Some("step must be a positive integer".to_string()),
            }
        } else {
            part
        };
        if base == "*" {
            continue;
        }
        if let Some((lo_str, hi_str)) = base.split_once('-') {
            if hi_str.contains('-') {
                return Some("invalid range".to_string());
            }
            let (Ok(lo), Ok(hi)) = (lo_str.parse::<i32>(), hi_str.parse::<i32>()) else {
                return Some(format!(
                    "range bounds must be integers ({min_val}-{max_val})"
                ));
            };
            if lo < min_val || hi > max_val || lo > hi {
                return Some(format!(
                    "range must be within {min_val}-{max_val} with start <= end"
                ));
            }
            continue;
        }
        match base.parse::<i32>() {
            Ok(n) if n >= min_val && n <= max_val => {}
            Ok(_) => return Some(format!("must be between {min_val} and {max_val}")),
            Err(_) => return Some(format!("must be *, range, or integer {min_val}-{max_val}")),
        }
    }
    None
}

pub fn validate_timezone(tz: &str) -> Option<String> {
    if tz.chars().any(|c| c < ' ' || c == '\x7f') {
        return Some("Must not contain control characters or newlines".to_string());
    }
    let trimmed = tz.trim();
    if trimmed.is_empty() {
        return Some("Timezone is required (e.g. UTC, Asia/Kuala_Lumpur)".to_string());
    }
    if trimmed.eq_ignore_ascii_case("Local") {
        return Some("Use an explicit IANA timezone instead of Local".to_string());
    }
    if IANA_TIMEZONES.binary_search(&trimmed).is_ok() {
        None
    } else {
        Some(format!(
            "Unknown IANA timezone '{trimmed}' (e.g. UTC, Asia/Kuala_Lumpur)"
        ))
    }
}

/// Validates an optional 6-byte Ethernet MAC address matching Go's `config.ValidateMAC`.
/// Accepts empty values, colon-separated (`AA:BB:CC:DD:EE:FF`), hyphen-separated
/// (`AA-BB-CC-DD-EE-FF`), and dot-separated (`AABB.CCDD.EEFF`) 6-byte hex MACs.
pub fn validate_mac(val: &str) -> Option<String> {
    let trimmed = val.trim();
    if trimmed.is_empty() {
        return None;
    }
    let valid_6_octets = |sep: char| -> bool {
        let parts: Vec<&str> = trimmed.split(sep).collect();
        parts.len() == 6
            && parts
                .iter()
                .all(|p| p.len() == 2 && p.bytes().all(|b| b.is_ascii_hexdigit()))
    };
    let valid_3_groups = || -> bool {
        let parts: Vec<&str> = trimmed.split('.').collect();
        parts.len() == 3
            && parts
                .iter()
                .all(|p| p.len() == 4 && p.bytes().all(|b| b.is_ascii_hexdigit()))
    };
    if valid_6_octets(':') || valid_6_octets('-') || valid_3_groups() {
        None
    } else {
        Some(
            "Must be a valid 6-byte Ethernet MAC address (e.g. AA:BB:CC:DD:EE:FF or AA-BB-CC-DD-EE-FF)"
                .to_string(),
        )
    }
}

const IANA_TIMEZONES: &[&str] = &[
    "Africa/Abidjan",
    "Africa/Accra",
    "Africa/Addis_Ababa",
    "Africa/Algiers",
    "Africa/Asmara",
    "Africa/Asmera",
    "Africa/Bamako",
    "Africa/Bangui",
    "Africa/Banjul",
    "Africa/Bissau",
    "Africa/Blantyre",
    "Africa/Brazzaville",
    "Africa/Bujumbura",
    "Africa/Cairo",
    "Africa/Casablanca",
    "Africa/Ceuta",
    "Africa/Conakry",
    "Africa/Dakar",
    "Africa/Dar_es_Salaam",
    "Africa/Djibouti",
    "Africa/Douala",
    "Africa/El_Aaiun",
    "Africa/Freetown",
    "Africa/Gaborone",
    "Africa/Harare",
    "Africa/Johannesburg",
    "Africa/Juba",
    "Africa/Kampala",
    "Africa/Khartoum",
    "Africa/Kigali",
    "Africa/Kinshasa",
    "Africa/Lagos",
    "Africa/Libreville",
    "Africa/Lome",
    "Africa/Luanda",
    "Africa/Lubumbashi",
    "Africa/Lusaka",
    "Africa/Malabo",
    "Africa/Maputo",
    "Africa/Maseru",
    "Africa/Mbabane",
    "Africa/Mogadishu",
    "Africa/Monrovia",
    "Africa/Nairobi",
    "Africa/Ndjamena",
    "Africa/Niamey",
    "Africa/Nouakchott",
    "Africa/Ouagadougou",
    "Africa/Porto-Novo",
    "Africa/Sao_Tome",
    "Africa/Timbuktu",
    "Africa/Tripoli",
    "Africa/Tunis",
    "Africa/Windhoek",
    "America/Adak",
    "America/Anchorage",
    "America/Anguilla",
    "America/Antigua",
    "America/Araguaina",
    "America/Argentina/Buenos_Aires",
    "America/Argentina/Catamarca",
    "America/Argentina/ComodRivadavia",
    "America/Argentina/Cordoba",
    "America/Argentina/Jujuy",
    "America/Argentina/La_Rioja",
    "America/Argentina/Mendoza",
    "America/Argentina/Rio_Gallegos",
    "America/Argentina/Salta",
    "America/Argentina/San_Juan",
    "America/Argentina/San_Luis",
    "America/Argentina/Tucuman",
    "America/Argentina/Ushuaia",
    "America/Aruba",
    "America/Asuncion",
    "America/Atikokan",
    "America/Atka",
    "America/Bahia",
    "America/Bahia_Banderas",
    "America/Barbados",
    "America/Belem",
    "America/Belize",
    "America/Blanc-Sablon",
    "America/Boa_Vista",
    "America/Bogota",
    "America/Boise",
    "America/Buenos_Aires",
    "America/Cambridge_Bay",
    "America/Campo_Grande",
    "America/Cancun",
    "America/Caracas",
    "America/Catamarca",
    "America/Cayenne",
    "America/Cayman",
    "America/Chicago",
    "America/Chihuahua",
    "America/Ciudad_Juarez",
    "America/Coral_Harbour",
    "America/Cordoba",
    "America/Costa_Rica",
    "America/Coyhaique",
    "America/Creston",
    "America/Cuiaba",
    "America/Curacao",
    "America/Danmarkshavn",
    "America/Dawson",
    "America/Dawson_Creek",
    "America/Denver",
    "America/Detroit",
    "America/Dominica",
    "America/Edmonton",
    "America/Eirunepe",
    "America/El_Salvador",
    "America/Ensenada",
    "America/Fort_Nelson",
    "America/Fort_Wayne",
    "America/Fortaleza",
    "America/Glace_Bay",
    "America/Godthab",
    "America/Goose_Bay",
    "America/Grand_Turk",
    "America/Grenada",
    "America/Guadeloupe",
    "America/Guatemala",
    "America/Guayaquil",
    "America/Guyana",
    "America/Halifax",
    "America/Havana",
    "America/Hermosillo",
    "America/Indiana/Indianapolis",
    "America/Indiana/Knox",
    "America/Indiana/Marengo",
    "America/Indiana/Petersburg",
    "America/Indiana/Tell_City",
    "America/Indiana/Vevay",
    "America/Indiana/Vincennes",
    "America/Indiana/Winamac",
    "America/Indianapolis",
    "America/Inuvik",
    "America/Iqaluit",
    "America/Jamaica",
    "America/Jujuy",
    "America/Juneau",
    "America/Kentucky/Louisville",
    "America/Kentucky/Monticello",
    "America/Knox_IN",
    "America/Kralendijk",
    "America/La_Paz",
    "America/Lima",
    "America/Los_Angeles",
    "America/Louisville",
    "America/Lower_Princes",
    "America/Maceio",
    "America/Managua",
    "America/Manaus",
    "America/Marigot",
    "America/Martinique",
    "America/Matamoros",
    "America/Mazatlan",
    "America/Mendoza",
    "America/Menominee",
    "America/Merida",
    "America/Metlakatla",
    "America/Mexico_City",
    "America/Miquelon",
    "America/Moncton",
    "America/Monterrey",
    "America/Montevideo",
    "America/Montreal",
    "America/Montserrat",
    "America/Nassau",
    "America/New_York",
    "America/Nipigon",
    "America/Nome",
    "America/Noronha",
    "America/North_Dakota/Beulah",
    "America/North_Dakota/Center",
    "America/North_Dakota/New_Salem",
    "America/Nuuk",
    "America/Ojinaga",
    "America/Panama",
    "America/Pangnirtung",
    "America/Paramaribo",
    "America/Phoenix",
    "America/Port-au-Prince",
    "America/Port_of_Spain",
    "America/Porto_Acre",
    "America/Porto_Velho",
    "America/Puerto_Rico",
    "America/Punta_Arenas",
    "America/Rainy_River",
    "America/Rankin_Inlet",
    "America/Recife",
    "America/Regina",
    "America/Resolute",
    "America/Rio_Branco",
    "America/Rosario",
    "America/Santa_Isabel",
    "America/Santarem",
    "America/Santiago",
    "America/Santo_Domingo",
    "America/Sao_Paulo",
    "America/Scoresbysund",
    "America/Shiprock",
    "America/Sitka",
    "America/St_Barthelemy",
    "America/St_Johns",
    "America/St_Kitts",
    "America/St_Lucia",
    "America/St_Thomas",
    "America/St_Vincent",
    "America/Swift_Current",
    "America/Tegucigalpa",
    "America/Thule",
    "America/Thunder_Bay",
    "America/Tijuana",
    "America/Toronto",
    "America/Tortola",
    "America/Vancouver",
    "America/Virgin",
    "America/Whitehorse",
    "America/Winnipeg",
    "America/Yakutat",
    "America/Yellowknife",
    "Antarctica/Casey",
    "Antarctica/Davis",
    "Antarctica/DumontDUrville",
    "Antarctica/Macquarie",
    "Antarctica/Mawson",
    "Antarctica/McMurdo",
    "Antarctica/Palmer",
    "Antarctica/Rothera",
    "Antarctica/South_Pole",
    "Antarctica/Syowa",
    "Antarctica/Troll",
    "Antarctica/Vostok",
    "Arctic/Longyearbyen",
    "Asia/Aden",
    "Asia/Almaty",
    "Asia/Amman",
    "Asia/Anadyr",
    "Asia/Aqtau",
    "Asia/Aqtobe",
    "Asia/Ashgabat",
    "Asia/Ashkhabad",
    "Asia/Atyrau",
    "Asia/Baghdad",
    "Asia/Bahrain",
    "Asia/Baku",
    "Asia/Bangkok",
    "Asia/Barnaul",
    "Asia/Beirut",
    "Asia/Bishkek",
    "Asia/Brunei",
    "Asia/Calcutta",
    "Asia/Chita",
    "Asia/Choibalsan",
    "Asia/Chongqing",
    "Asia/Chungking",
    "Asia/Colombo",
    "Asia/Dacca",
    "Asia/Damascus",
    "Asia/Dhaka",
    "Asia/Dili",
    "Asia/Dubai",
    "Asia/Dushanbe",
    "Asia/Famagusta",
    "Asia/Gaza",
    "Asia/Harbin",
    "Asia/Hebron",
    "Asia/Ho_Chi_Minh",
    "Asia/Hong_Kong",
    "Asia/Hovd",
    "Asia/Irkutsk",
    "Asia/Istanbul",
    "Asia/Jakarta",
    "Asia/Jayapura",
    "Asia/Jerusalem",
    "Asia/Kabul",
    "Asia/Kamchatka",
    "Asia/Karachi",
    "Asia/Kashgar",
    "Asia/Kathmandu",
    "Asia/Katmandu",
    "Asia/Khandyga",
    "Asia/Kolkata",
    "Asia/Krasnoyarsk",
    "Asia/Kuala_Lumpur",
    "Asia/Kuching",
    "Asia/Kuwait",
    "Asia/Macao",
    "Asia/Macau",
    "Asia/Magadan",
    "Asia/Makassar",
    "Asia/Manila",
    "Asia/Muscat",
    "Asia/Nicosia",
    "Asia/Novokuznetsk",
    "Asia/Novosibirsk",
    "Asia/Omsk",
    "Asia/Oral",
    "Asia/Phnom_Penh",
    "Asia/Pontianak",
    "Asia/Pyongyang",
    "Asia/Qatar",
    "Asia/Qostanay",
    "Asia/Qyzylorda",
    "Asia/Rangoon",
    "Asia/Riyadh",
    "Asia/Saigon",
    "Asia/Sakhalin",
    "Asia/Samarkand",
    "Asia/Seoul",
    "Asia/Shanghai",
    "Asia/Singapore",
    "Asia/Srednekolymsk",
    "Asia/Taipei",
    "Asia/Tashkent",
    "Asia/Tbilisi",
    "Asia/Tehran",
    "Asia/Tel_Aviv",
    "Asia/Thimbu",
    "Asia/Thimphu",
    "Asia/Tokyo",
    "Asia/Tomsk",
    "Asia/Ujung_Pandang",
    "Asia/Ulaanbaatar",
    "Asia/Ulan_Bator",
    "Asia/Urumqi",
    "Asia/Ust-Nera",
    "Asia/Vientiane",
    "Asia/Vladivostok",
    "Asia/Yakutsk",
    "Asia/Yangon",
    "Asia/Yekaterinburg",
    "Asia/Yerevan",
    "Atlantic/Azores",
    "Atlantic/Bermuda",
    "Atlantic/Canary",
    "Atlantic/Cape_Verde",
    "Atlantic/Faeroe",
    "Atlantic/Faroe",
    "Atlantic/Jan_Mayen",
    "Atlantic/Madeira",
    "Atlantic/Reykjavik",
    "Atlantic/South_Georgia",
    "Atlantic/St_Helena",
    "Atlantic/Stanley",
    "Australia/ACT",
    "Australia/Adelaide",
    "Australia/Brisbane",
    "Australia/Broken_Hill",
    "Australia/Canberra",
    "Australia/Currie",
    "Australia/Darwin",
    "Australia/Eucla",
    "Australia/Hobart",
    "Australia/LHI",
    "Australia/Lindeman",
    "Australia/Lord_Howe",
    "Australia/Melbourne",
    "Australia/NSW",
    "Australia/North",
    "Australia/Perth",
    "Australia/Queensland",
    "Australia/South",
    "Australia/Sydney",
    "Australia/Tasmania",
    "Australia/Victoria",
    "Australia/West",
    "Australia/Yancowinna",
    "Brazil/Acre",
    "Brazil/DeNoronha",
    "Brazil/East",
    "Brazil/West",
    "CET",
    "CST6CDT",
    "Canada/Atlantic",
    "Canada/Central",
    "Canada/Eastern",
    "Canada/Mountain",
    "Canada/Newfoundland",
    "Canada/Pacific",
    "Canada/Saskatchewan",
    "Canada/Yukon",
    "Chile/Continental",
    "Chile/EasterIsland",
    "Cuba",
    "EET",
    "EST",
    "EST5EDT",
    "Egypt",
    "Eire",
    "Etc/GMT",
    "Etc/GMT+0",
    "Etc/GMT+1",
    "Etc/GMT+10",
    "Etc/GMT+11",
    "Etc/GMT+12",
    "Etc/GMT+2",
    "Etc/GMT+3",
    "Etc/GMT+4",
    "Etc/GMT+5",
    "Etc/GMT+6",
    "Etc/GMT+7",
    "Etc/GMT+8",
    "Etc/GMT+9",
    "Etc/GMT-0",
    "Etc/GMT-1",
    "Etc/GMT-10",
    "Etc/GMT-11",
    "Etc/GMT-12",
    "Etc/GMT-13",
    "Etc/GMT-14",
    "Etc/GMT-2",
    "Etc/GMT-3",
    "Etc/GMT-4",
    "Etc/GMT-5",
    "Etc/GMT-6",
    "Etc/GMT-7",
    "Etc/GMT-8",
    "Etc/GMT-9",
    "Etc/GMT0",
    "Etc/Greenwich",
    "Etc/UCT",
    "Etc/UTC",
    "Etc/Universal",
    "Etc/Zulu",
    "Europe/Amsterdam",
    "Europe/Andorra",
    "Europe/Astrakhan",
    "Europe/Athens",
    "Europe/Belfast",
    "Europe/Belgrade",
    "Europe/Berlin",
    "Europe/Bratislava",
    "Europe/Brussels",
    "Europe/Bucharest",
    "Europe/Budapest",
    "Europe/Busingen",
    "Europe/Chisinau",
    "Europe/Copenhagen",
    "Europe/Dublin",
    "Europe/Gibraltar",
    "Europe/Guernsey",
    "Europe/Helsinki",
    "Europe/Isle_of_Man",
    "Europe/Istanbul",
    "Europe/Jersey",
    "Europe/Kaliningrad",
    "Europe/Kiev",
    "Europe/Kirov",
    "Europe/Kyiv",
    "Europe/Lisbon",
    "Europe/Ljubljana",
    "Europe/London",
    "Europe/Luxembourg",
    "Europe/Madrid",
    "Europe/Malta",
    "Europe/Mariehamn",
    "Europe/Minsk",
    "Europe/Monaco",
    "Europe/Moscow",
    "Europe/Nicosia",
    "Europe/Oslo",
    "Europe/Paris",
    "Europe/Podgorica",
    "Europe/Prague",
    "Europe/Riga",
    "Europe/Rome",
    "Europe/Samara",
    "Europe/San_Marino",
    "Europe/Sarajevo",
    "Europe/Saratov",
    "Europe/Simferopol",
    "Europe/Skopje",
    "Europe/Sofia",
    "Europe/Stockholm",
    "Europe/Tallinn",
    "Europe/Tirane",
    "Europe/Tiraspol",
    "Europe/Ulyanovsk",
    "Europe/Uzhgorod",
    "Europe/Vaduz",
    "Europe/Vatican",
    "Europe/Vienna",
    "Europe/Vilnius",
    "Europe/Volgograd",
    "Europe/Warsaw",
    "Europe/Zagreb",
    "Europe/Zaporozhye",
    "Europe/Zurich",
    "Factory",
    "GB",
    "GB-Eire",
    "GMT",
    "GMT+0",
    "GMT-0",
    "GMT0",
    "Greenwich",
    "HST",
    "Hongkong",
    "Iceland",
    "Indian/Antananarivo",
    "Indian/Chagos",
    "Indian/Christmas",
    "Indian/Cocos",
    "Indian/Comoro",
    "Indian/Kerguelen",
    "Indian/Mahe",
    "Indian/Maldives",
    "Indian/Mauritius",
    "Indian/Mayotte",
    "Indian/Reunion",
    "Iran",
    "Israel",
    "Jamaica",
    "Japan",
    "Kwajalein",
    "Libya",
    "MET",
    "MST",
    "MST7MDT",
    "Mexico/BajaNorte",
    "Mexico/BajaSur",
    "Mexico/General",
    "NZ",
    "NZ-CHAT",
    "Navajo",
    "PRC",
    "PST8PDT",
    "Pacific/Apia",
    "Pacific/Auckland",
    "Pacific/Bougainville",
    "Pacific/Chatham",
    "Pacific/Chuuk",
    "Pacific/Easter",
    "Pacific/Efate",
    "Pacific/Enderbury",
    "Pacific/Fakaofo",
    "Pacific/Fiji",
    "Pacific/Funafuti",
    "Pacific/Galapagos",
    "Pacific/Gambier",
    "Pacific/Guadalcanal",
    "Pacific/Guam",
    "Pacific/Honolulu",
    "Pacific/Johnston",
    "Pacific/Kanton",
    "Pacific/Kiritimati",
    "Pacific/Kosrae",
    "Pacific/Kwajalein",
    "Pacific/Majuro",
    "Pacific/Marquesas",
    "Pacific/Midway",
    "Pacific/Nauru",
    "Pacific/Niue",
    "Pacific/Norfolk",
    "Pacific/Noumea",
    "Pacific/Pago_Pago",
    "Pacific/Palau",
    "Pacific/Pitcairn",
    "Pacific/Pohnpei",
    "Pacific/Ponape",
    "Pacific/Port_Moresby",
    "Pacific/Rarotonga",
    "Pacific/Saipan",
    "Pacific/Samoa",
    "Pacific/Tahiti",
    "Pacific/Tarawa",
    "Pacific/Tongatapu",
    "Pacific/Truk",
    "Pacific/Wake",
    "Pacific/Wallis",
    "Pacific/Yap",
    "Poland",
    "Portugal",
    "ROC",
    "ROK",
    "Singapore",
    "Turkey",
    "UCT",
    "US/Alaska",
    "US/Aleutian",
    "US/Arizona",
    "US/Central",
    "US/East-Indiana",
    "US/Eastern",
    "US/Hawaii",
    "US/Indiana-Starke",
    "US/Michigan",
    "US/Mountain",
    "US/Pacific",
    "US/Samoa",
    "UTC",
    "Universal",
    "W-SU",
    "WET",
    "Zulu",
];

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn test_idle_and_max_session_validation() {
        assert!(validate_idle_min("15").is_none());
        assert!(validate_idle_min("5").is_none());
        assert!(validate_idle_min("4").is_some());
        assert!(validate_idle_min("abc").is_some());

        assert!(validate_max_session_hours("0").is_none());
        assert!(validate_max_session_hours("6").is_none());
        assert!(validate_max_session_hours("-1").is_some());
        assert!(validate_max_session_hours("x").is_some());
    }

    #[test]
    fn test_cron_validation() {
        for valid in [
            "0 4 * * *",
            "30 23 * * 0-5",
            "*/15 2-4 1,15 * *",
            "0 0 * * 7",
        ] {
            assert!(
                validate_cron(valid, false).is_none(),
                "expected valid GCP cron: {valid}"
            );
            assert!(
                validate_cron(valid, true).is_none(),
                "expected valid AWS cron: {valid}"
            );
        }
        assert!(validate_cron("0 4 15 * 1", false).is_none());
        assert!(validate_cron("0 4 15 * 1", true).is_some());

        for invalid in [
            "",
            "0 4 * *",
            "0 4 * * * *",
            "60 4 * * *",
            "0 24 * * *",
            "0 4 0 * *",
            "0 4 * 13 *",
            "0 4 * * 8",
            "*/0 4 * * *",
            "0 10-5 * * *",
            "@daily",
        ] {
            assert!(
                validate_cron(invalid, false).is_some(),
                "expected invalid cron: {invalid}"
            );
        }
    }

    #[test]
    fn test_timezone_validation() {
        for valid in [
            "UTC",
            "Asia/Kuala_Lumpur",
            "America/New_York",
            "Europe/London",
            "Etc/UTC",
            "US/Eastern",
            "US/Pacific",
            "Singapore",
            "Asia/Calcutta",
            "Asia/Saigon",
            "Europe/Kiev",
        ] {
            assert!(
                validate_timezone(valid).is_none(),
                "expected valid tz: {valid}"
            );
        }
        for invalid in ["", "   ", "Local", "local", "Mars/Olympus_Mons", "GMT+8"] {
            assert!(
                validate_timezone(invalid).is_some(),
                "expected invalid tz: {invalid}"
            );
        }
    }

    #[test]
    fn test_gcp_and_aws_config_validators_mirror_go_rules() {
        // GCP_PROJECT & GCP_INSTANCE_NAME
        for valid in ["", "my-gcp-project-123", "cloudrig-box"] {
            assert!(validate_gcp_project(valid).is_none());
            assert!(validate_gcp_instance_name(valid).is_none());
        }
        for invalid in [
            "-leading-dash",
            "proj/evil",
            "proj\\evil",
            "proj..evil",
            "proj?x=1",
            "proj#frag",
            "proj\nnewline",
            "proj\x07bell",
        ] {
            assert!(
                validate_gcp_project(invalid).is_some(),
                "expected invalid GCP_PROJECT: {invalid:?}"
            );
            assert!(
                validate_gcp_instance_name(invalid).is_some(),
                "expected invalid GCP_INSTANCE_NAME: {invalid:?}"
            );
        }

        // GCP_CUSTOM_IMAGE
        assert!(validate_gcp_custom_image("").is_none());
        assert!(validate_gcp_custom_image("projects/my-proj/global/images/win11").is_none());
        assert!(validate_gcp_custom_image("-flag").is_some());
        assert!(validate_gcp_custom_image("img\nnext").is_some());

        // AWS_INSTANCE_NAME
        assert!(validate_aws_instance_name("").is_none());
        assert!(validate_aws_instance_name("cloudrig-box").is_none());
        assert!(validate_aws_instance_name("-flag").is_some());
        assert!(validate_aws_instance_name(&"a".repeat(256)).is_some());
        assert!(validate_aws_instance_name(&"a".repeat(255)).is_none());

        // AWS_CUSTOM_AMI
        for valid in ["", "ami-01234567", "ami-0123456789abcdef0"] {
            assert!(
                validate_aws_custom_ami(valid).is_none(),
                "expected valid AMI: {valid}"
            );
        }
        for invalid in [
            "-ami-01234567",
            "ami-1234567",
            "ami-0123456789abcdef01",
            "ami-ABCDEF01",
            "not-an-ami",
            "ami-01234567\n",
        ] {
            assert!(
                validate_aws_custom_ami(invalid).is_some(),
                "expected invalid AMI: {invalid:?}"
            );
        }
    }

    #[test]
    fn test_host_and_streaming_validators_mirror_go_rules() {
        // OWN_HOST & TAILSCALE_HOSTNAME
        for valid in [
            "",
            "cloudrig-box",
            "my-pc.tailnet.ts.net",
            "192.168.1.50",
            "100.64.0.1",
            "[::1]",
            "[fd7a:115c:a1e0::1]",
            "fd7a:115c:a1e0::1",
        ] {
            assert!(
                validate_own_host(valid).is_none(),
                "expected valid host: {valid}"
            );
            assert!(
                validate_tailscale_hostname(valid).is_none(),
                "expected valid hostname: {valid}"
            );
        }
        for invalid in [
            "-badhost",
            "bad_underscore",
            "cloudrig_invalid host!",
            "bad..host",
            "bad-.host",
            "[192.168.1.1]",
            "host\nline",
        ] {
            assert!(
                validate_own_host(invalid).is_some(),
                "expected invalid host: {invalid:?}"
            );
            assert!(
                validate_tailscale_hostname(invalid).is_some(),
                "expected invalid hostname: {invalid:?}"
            );
        }

        // GAME_RES
        for valid in [
            "auto",
            "AUTO",
            "640x480",
            "1920x1080",
            "3440X1440",
            "7680x4320",
        ] {
            assert!(
                validate_game_res(valid).is_none(),
                "expected valid GAME_RES: {valid}"
            );
        }
        for invalid in [
            "",
            "639x480",
            "640x479",
            "7681x4320",
            "7680x4321",
            "01920x1080",
            "1920x01080",
            "1080p",
            "1920x1080\n",
        ] {
            assert!(
                validate_game_res(invalid).is_some(),
                "expected invalid GAME_RES: {invalid:?}"
            );
        }

        // GAME_FPS
        for valid in ["auto", "AUTO", "24", "60", "144", "240"] {
            assert!(validate_game_fps(valid).is_none());
        }
        for invalid in ["", "23", "241", "abc", "60\n"] {
            assert!(validate_game_fps(invalid).is_some());
        }

        // GAME_BITRATE_KBPS
        for valid in ["500", "20000", "150000"] {
            assert!(validate_game_bitrate_kbps(valid).is_none());
        }
        for invalid in ["", "499", "150001", "0", "-100", "fast", "20000\n"] {
            assert!(validate_game_bitrate_kbps(invalid).is_some());
        }
    }

    #[test]
    fn test_gcp_credentials_json_validation_never_echoes_private_key() {
        let secret_marker = "SUPER_SECRET_PRIVATE_KEY_DO_NOT_LEAK";
        let valid_json = format!(
            r#"{{
                "type": "service_account",
                "project_id": "my-gcp-project",
                "client_email": "cloudrig@my-gcp-project.iam.gserviceaccount.com",
                "private_key": "-----BEGIN PRIVATE KEY-----\n{secret_marker}\n-----END PRIVATE KEY-----\n"
            }}"#
        );
        let validated =
            validate_gcp_credentials_json(&valid_json).expect("valid service account JSON");
        assert_eq!(validated.project_id, "my-gcp-project");

        // Malformed JSON containing secret text must not echo secret
        let malformed = format!("{{ \"private_key\": \"{secret_marker}\"");
        let err = validate_gcp_credentials_json(&malformed).unwrap_err();
        assert!(!err.contains(secret_marker));

        // Non-service-account JSON
        let wrong_type = format!(
            r#"{{"type": "authorized_user", "project_id": "p", "client_email": "a@b", "private_key": "{secret_marker}"}}"#
        );
        let err = validate_gcp_credentials_json(&wrong_type).unwrap_err();
        assert!(err.contains("service_account"));
        assert!(!err.contains(secret_marker));

        // Missing required keys
        let missing_keys = r#"{"type": "service_account", "project_id": "p"}"#;
        let err = validate_gcp_credentials_json(missing_keys).unwrap_err();
        assert!(err.contains("client_email"));
        assert!(err.contains("private_key"));

        // Unreadable / nonexistent file
        let err =
            validate_gcp_credentials_file(Path::new("/nonexistent/path/to/service-account.json"))
                .unwrap_err();
        assert!(err.contains("Could not read GCP service account JSON file"));
    }

    #[test]
    fn test_mac_validation() {
        for valid in [
            "",
            "AA:BB:CC:DD:EE:FF",
            "aa:bb:cc:dd:ee:ff",
            "00-11-22-33-44-55",
            "aabb.ccdd.eeff",
        ] {
            assert!(validate_mac(valid).is_none(), "expected valid MAC: {valid}");
        }
        for invalid in [
            "not-a-mac",
            "AA:BB:CC:DD:EE",
            "AA:BB:CC:DD:EE:FF:00",
            "AA:BB:CC:DD:EE:FF:00:11",
            "GG:BB:CC:DD:EE:FF",
            "AA:BB-CC:DD:EE:FF",
            "192.168.1.50",
        ] {
            let err = validate_mac(invalid);
            assert!(err.is_some(), "expected invalid MAC: {invalid}");
            assert!(
                err.unwrap().contains("AA:BB:CC:DD:EE:FF"),
                "expected format example for {invalid}"
            );
        }
    }

    #[test]
    fn test_iana_timezones_sorted_and_unique() {
        assert!(
            IANA_TIMEZONES.windows(2).all(|w| w[0] < w[1]),
            "IANA_TIMEZONES must be strictly sorted for binary_search"
        );
    }

    #[test]
    fn test_validation_golden_fixtures() {
        #[derive(serde::Deserialize)]
        struct GoldenCase {
            name: String,
            key: String,
            value: String,
            valid: bool,
        }
        #[derive(serde::Deserialize)]
        struct GoldenFile {
            cases: Vec<GoldenCase>,
        }

        let raw = include_str!("../../testdata/fixtures/validation_golden.json");
        let fixture: GoldenFile =
            serde_json::from_str(raw).expect("valid validation_golden.json fixture");
        assert!(
            !fixture.cases.is_empty(),
            "golden fixture must contain test cases"
        );

        let mut seen_keys = std::collections::BTreeSet::new();
        for tc in &fixture.cases {
            seen_keys.insert(tc.key.as_str());
            let err = match tc.key.as_str() {
                "GCP_DAILY_STOP_CRON" => validate_cron(&tc.value, false),
                "AWS_DAILY_STOP_CRON" => validate_cron(&tc.value, true),
                "GCP_TIMEZONE" | "AWS_TIMEZONE" => validate_timezone(&tc.value),
                "GAME_IDLE_MIN" => validate_idle_min(&tc.value),
                "GAME_MAX_SESSION_HOURS" => validate_max_session_hours(&tc.value),
                other => panic!("unhandled golden fixture key: {other}"),
            };
            let got_valid = err.is_none();
            assert_eq!(
                got_valid, tc.valid,
                "golden case '{}' ({}={:?}): got valid={got_valid} (err={err:?}), want valid={}",
                tc.name, tc.key, tc.value, tc.valid
            );
        }

        for required in [
            "GCP_DAILY_STOP_CRON",
            "AWS_DAILY_STOP_CRON",
            "GCP_TIMEZONE",
            "AWS_TIMEZONE",
            "GAME_IDLE_MIN",
            "GAME_MAX_SESSION_HOURS",
        ] {
            assert!(
                seen_keys.contains(required),
                "golden fixture missing required key {required}"
            );
        }
    }
}
