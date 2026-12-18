use crate::state::Provider;
use std::collections::BTreeMap;

struct DiskTypeOption {
    env_value: &'static str,
    display_label: &'static str,
    rate_usd: f64,
}

const GCP_DISK_TYPES: &[DiskTypeOption] = &[
    DiskTypeOption {
        env_value: "pd-balanced",
        display_label: "Balanced SSD",
        rate_usd: 0.10,
    },
    DiskTypeOption {
        env_value: "pd-ssd",
        display_label: "Fast Performance SSD",
        rate_usd: 0.17,
    },
    DiskTypeOption {
        env_value: "pd-standard",
        display_label: "Budget HDD",
        rate_usd: 0.04,
    },
];

const AWS_DISK_TYPES: &[DiskTypeOption] = &[
    DiskTypeOption {
        env_value: "gp3",
        display_label: "General Purpose SSD",
        rate_usd: 0.08,
    },
    DiskTypeOption {
        env_value: "gp2",
        display_label: "Standard SSD",
        rate_usd: 0.10,
    },
    DiskTypeOption {
        env_value: "io2",
        display_label: "High-Speed IOPS SSD",
        rate_usd: 0.125,
    },
];

const VM_OS_MODES: &[&str] = &["linux", "windows"];
const GCP_NETWORK_TIERS: &[&str] = &["STANDARD", "PREMIUM"];
const GAME_DISPLAY_MODES: &[&str] = &["fullscreen", "borderless", "windowed"];

struct CodecOption {
    env_value: &'static str,
    aliases: &'static [&'static str],
}

const GAME_VIDEO_CODECS: &[CodecOption] = &[
    CodecOption {
        env_value: "auto",
        aliases: &[],
    },
    CodecOption {
        env_value: "H.264",
        aliases: &["H264"],
    },
    CodecOption {
        env_value: "HEVC",
        aliases: &["H.265", "H265"],
    },
    CodecOption {
        env_value: "AV1",
        aliases: &[],
    },
];

fn disk_option(options: &'static [DiskTypeOption], index: i32) -> &'static DiskTypeOption {
    usize::try_from(index)
        .ok()
        .and_then(|i| options.get(i))
        .unwrap_or(&options[0])
}

fn disk_index_from_env(options: &[DiskTypeOption], value: &str) -> i32 {
    let trimmed = value.trim();
    options
        .iter()
        .position(|opt| opt.env_value.eq_ignore_ascii_case(trimmed))
        .unwrap_or(0) as i32
}

fn str_option(options: &'static [&'static str], index: i32) -> &'static str {
    usize::try_from(index)
        .ok()
        .and_then(|i| options.get(i))
        .copied()
        .unwrap_or(options[0])
}

fn str_index_from_env(options: &[&str], value: &str) -> i32 {
    let trimmed = value.trim();
    options
        .iter()
        .position(|opt| opt.eq_ignore_ascii_case(trimmed))
        .unwrap_or(0) as i32
}

pub fn gcp_disk_type_to_env(index: i32) -> &'static str {
    disk_option(GCP_DISK_TYPES, index).env_value
}

pub fn gcp_disk_type_from_env(value: &str) -> i32 {
    disk_index_from_env(GCP_DISK_TYPES, value)
}

pub fn aws_disk_type_to_env(index: i32) -> &'static str {
    disk_option(AWS_DISK_TYPES, index).env_value
}

pub fn aws_disk_type_from_env(value: &str) -> i32 {
    disk_index_from_env(AWS_DISK_TYPES, value)
}

pub fn disk_type_key(provider: Provider) -> &'static str {
    match provider {
        Provider::Gcp => "GCP_DISK_TYPE",
        Provider::Aws => "AWS_DISK_TYPE",
    }
}

pub fn disk_type_to_env(provider: Provider, index: i32) -> &'static str {
    match provider {
        Provider::Gcp => gcp_disk_type_to_env(index),
        Provider::Aws => aws_disk_type_to_env(index),
    }
}

pub const GCP_SNAPSHOT_USD_PER_GB_MO: f64 = 0.026;

pub fn disk_rate_and_label(provider: Provider, index: i32) -> (f64, &'static str) {
    let opt = match provider {
        Provider::Gcp => disk_option(GCP_DISK_TYPES, index),
        Provider::Aws => disk_option(AWS_DISK_TYPES, index),
    };
    (opt.rate_usd, opt.env_value)
}

pub fn disk_rate_usd_for_type(provider: Provider, disk_type: &str) -> f64 {
    let trimmed = disk_type.trim();
    let options = match provider {
        Provider::Gcp => GCP_DISK_TYPES,
        Provider::Aws => AWS_DISK_TYPES,
    };
    options
        .iter()
        .find(|opt| opt.env_value.eq_ignore_ascii_case(trimmed))
        .unwrap_or(&options[0])
        .rate_usd
}

pub fn disk_display_label(provider: Provider, index: i32) -> &'static str {
    let opt = match provider {
        Provider::Gcp => disk_option(GCP_DISK_TYPES, index),
        Provider::Aws => disk_option(AWS_DISK_TYPES, index),
    };
    opt.display_label
}

pub fn disk_rate_and_display_for_type(provider: Provider, raw_type: &str) -> (f64, String) {
    let trimmed = raw_type.trim();
    let options = match provider {
        Provider::Gcp => GCP_DISK_TYPES,
        Provider::Aws => AWS_DISK_TYPES,
    };
    if let Some(opt) = options
        .iter()
        .find(|opt| opt.env_value.eq_ignore_ascii_case(trimmed))
    {
        return (opt.rate_usd, opt.display_label.to_string());
    }
    match (provider, trimmed.to_ascii_lowercase().as_str()) {
        (Provider::Gcp, "pd-extreme") => (0.125, "Extreme SSD".to_string()),
        (Provider::Gcp, "hyperdisk-balanced") => (0.08, "Hyperdisk Balanced".to_string()),
        (Provider::Aws, "io1") => (0.125, "High-Speed IOPS SSD".to_string()),
        (Provider::Aws, "st1") => (0.045, "Throughput HDD".to_string()),
        (Provider::Aws, "sc1") => (0.015, "Cold HDD".to_string()),
        _ => {
            let fallback = &options[0];
            let label = if trimmed.is_empty() {
                fallback.display_label.to_string()
            } else {
                trimmed.to_string()
            };
            (fallback.rate_usd, label)
        }
    }
}

pub fn vm_os_mode_to_env(index: i32) -> &'static str {
    str_option(VM_OS_MODES, index)
}

pub fn vm_os_mode_from_env(value: &str) -> i32 {
    str_index_from_env(VM_OS_MODES, value)
}

pub fn gcp_network_tier_to_env(index: i32) -> &'static str {
    str_option(GCP_NETWORK_TIERS, index)
}

pub fn gcp_network_tier_from_env(value: &str) -> i32 {
    str_index_from_env(GCP_NETWORK_TIERS, value)
}

pub fn game_display_mode_to_env(index: i32) -> &'static str {
    str_option(GAME_DISPLAY_MODES, index)
}

pub fn game_display_mode_from_env(value: &str) -> i32 {
    str_index_from_env(GAME_DISPLAY_MODES, value)
}

pub fn game_video_codec_to_env(index: i32) -> &'static str {
    usize::try_from(index)
        .ok()
        .and_then(|i| GAME_VIDEO_CODECS.get(i))
        .unwrap_or(&GAME_VIDEO_CODECS[0])
        .env_value
}

pub fn game_video_codec_from_env(value: &str) -> i32 {
    let trimmed = value.trim();
    GAME_VIDEO_CODECS
        .iter()
        .position(|opt| {
            opt.env_value.eq_ignore_ascii_case(trimmed)
                || opt
                    .aliases
                    .iter()
                    .any(|alias| alias.eq_ignore_ascii_case(trimmed))
        })
        .unwrap_or(0) as i32
}

pub fn spot_key(provider: Provider) -> &'static str {
    match provider {
        Provider::Gcp => "GCP_SPOT",
        Provider::Aws => "AWS_SPOT",
    }
}

pub const TEXT_SCALE_STEPS: &[f32] = &[1.0, 1.25, 1.5, 1.75, 2.0];

pub fn normalize_text_scale(scale: f32) -> f32 {
    if !scale.is_finite() {
        return 1.0;
    }
    let clamped = scale.clamp(1.0, 2.0);
    let step_idx = ((clamped - 1.0) / 0.25).round() as usize;
    TEXT_SCALE_STEPS
        .get(step_idx)
        .copied()
        .unwrap_or(TEXT_SCALE_STEPS[0])
}

pub fn text_scale_index_from_scale(scale: f32) -> i32 {
    let normalized = normalize_text_scale(scale);
    TEXT_SCALE_STEPS
        .iter()
        .position(|&s| (s - normalized).abs() < 0.01)
        .unwrap_or(0) as i32
}

pub fn parse_text_scale(raw: &str) -> f32 {
    raw.trim()
        .parse::<f32>()
        .map(normalize_text_scale)
        .unwrap_or(1.0)
}

pub fn format_text_scale(scale: f32) -> String {
    let normalized = normalize_text_scale(scale);
    if (normalized - 1.0).abs() < 0.01 {
        "1.0".into()
    } else if (normalized - 1.25).abs() < 0.01 {
        "1.25".into()
    } else if (normalized - 1.5).abs() < 0.01 {
        "1.5".into()
    } else if (normalized - 1.75).abs() < 0.01 {
        "1.75".into()
    } else {
        "2.0".into()
    }
}

pub fn bool_to_env(value: bool) -> &'static str {
    if value {
        "1"
    } else {
        "0"
    }
}

pub fn is_spot_enabled(provider: Provider, config: &BTreeMap<String, String>) -> bool {
    let key = spot_key(provider);
    !matches!(
        config.get(key).map(|s| s.trim()).unwrap_or("1"),
        "0" | "false" | "FALSE" | "no"
    )
}

#[derive(Debug, Clone)]
pub struct GcpSettings {
    pub credentials_file: String,
    pub project: String,
    pub instance_name: String,
    pub network_tier_index: i32,
    pub custom_image: String,
    pub vws_gpu: bool,
    pub disk_gb: String,
    pub games_disk_gb: String,
    pub disk_type_index: i32,
}

#[derive(Debug, Clone)]
pub struct AwsSettings {
    pub instance_name: String,
    pub custom_ami: String,
    pub disk_gb: String,
    pub games_disk_gb: String,
    pub disk_type_index: i32,
}

#[derive(Debug, Clone)]
pub struct WindowsSettings {
    pub dd_image_url: String,
    pub password: String,
}

#[derive(Debug, Clone)]
pub struct OwnPcSettings {
    pub host: String,
    pub mac: String,
}

#[derive(Debug, Clone)]
pub struct StreamingSettings {
    pub tailscale_auth_key: String,
    pub tailscale_hostname: String,
    pub sunshine_user: String,
    pub sunshine_pass: String,
    pub game_res: String,
    pub game_fps: String,
    pub game_bitrate_kbps: String,
    pub display_mode_index: i32,
    pub video_codec_index: i32,
    pub perf_overlay: bool,
}

#[derive(Debug, Clone)]
pub struct SafetySettings {
    pub auto_stop_on_exit: bool,
    pub idle_min: String,
    pub max_session_hours: String,
    pub monthly_budget_usd: String,
    pub session_budget_usd: String,
    pub budget_alert_pct: String,
    pub gcp_daily_stop_cron: String,
    pub gcp_timezone: String,
    pub aws_daily_stop_cron: String,
    pub aws_timezone: String,
}

#[derive(Debug, Clone)]
pub struct MachineSettings {
    pub provider: Provider,
    pub vm_os_mode_index: i32,
    pub win_dd_image_url: String,
    pub use_spot: bool,
    pub gcp_disk_gb: String,
    pub gcp_games_disk_gb: String,
    pub gcp_disk_type_index: i32,
    pub gcp_network_tier_index: i32,
    pub gcp_gpu_count: String,
    pub aws_disk_gb: String,
    pub aws_games_disk_gb: String,
    pub aws_disk_type_index: i32,
}

#[derive(Debug, Clone)]
pub struct AllSettings {
    pub provider: Provider,
    pub gcp: GcpSettings,
    pub gcp_gpu_count: String,
    pub aws: AwsSettings,
    pub use_spot: bool,
    pub vm_os_mode_index: i32,
    pub windows: WindowsSettings,
    pub own_pc: OwnPcSettings,
    pub streaming: StreamingSettings,
    pub safety: SafetySettings,
    pub github_token: String,
    pub ui_toast_timeout_sec: String,
    pub ui_text_scale: String,
}

pub fn serialize_gcp_settings(s: &GcpSettings) -> Vec<(String, String)> {
    vec![
        (
            "GCP_CREDENTIALS_FILE".into(),
            s.credentials_file.trim().into(),
        ),
        ("GCP_PROJECT".into(), s.project.trim().into()),
        ("GCP_INSTANCE_NAME".into(), s.instance_name.trim().into()),
        (
            "GCP_NETWORK_TIER".into(),
            gcp_network_tier_to_env(s.network_tier_index).into(),
        ),
        ("GCP_CUSTOM_IMAGE".into(), s.custom_image.trim().into()),
        ("GCP_VWS_GPU".into(), bool_to_env(s.vws_gpu).into()),
        ("GCP_DISK_GB".into(), s.disk_gb.trim().into()),
        ("GCP_GAMES_DISK_GB".into(), s.games_disk_gb.trim().into()),
        (
            "GCP_DISK_TYPE".into(),
            gcp_disk_type_to_env(s.disk_type_index).into(),
        ),
    ]
}

pub fn serialize_aws_settings(s: &AwsSettings) -> Vec<(String, String)> {
    vec![
        ("AWS_INSTANCE_NAME".into(), s.instance_name.trim().into()),
        ("AWS_CUSTOM_AMI".into(), s.custom_ami.trim().into()),
        ("AWS_DISK_GB".into(), s.disk_gb.trim().into()),
        ("AWS_GAMES_DISK_GB".into(), s.games_disk_gb.trim().into()),
        (
            "AWS_DISK_TYPE".into(),
            aws_disk_type_to_env(s.disk_type_index).into(),
        ),
    ]
}

pub fn serialize_windows_settings(s: &WindowsSettings) -> Vec<(String, String)> {
    vec![
        ("WIN_DD_IMAGE_URL".into(), s.dd_image_url.trim().into()),
        ("WIN_PASSWORD".into(), s.password.trim().into()),
    ]
}

pub fn serialize_own_pc_settings(s: &OwnPcSettings) -> Vec<(String, String)> {
    vec![
        ("OWN_HOST".into(), s.host.trim().into()),
        ("OWN_MAC".into(), s.mac.trim().into()),
    ]
}

pub fn serialize_streaming_settings(s: &StreamingSettings) -> Vec<(String, String)> {
    vec![
        (
            "TAILSCALE_AUTH_KEY".into(),
            s.tailscale_auth_key.trim().into(),
        ),
        (
            "TAILSCALE_HOSTNAME".into(),
            s.tailscale_hostname.trim().into(),
        ),
        ("SUNSHINE_USER".into(), s.sunshine_user.trim().into()),
        ("SUNSHINE_PASS".into(), s.sunshine_pass.trim().into()),
        ("GAME_RES".into(), s.game_res.trim().into()),
        ("GAME_FPS".into(), s.game_fps.trim().into()),
        (
            "GAME_BITRATE_KBPS".into(),
            s.game_bitrate_kbps.trim().into(),
        ),
        (
            "GAME_DISPLAY_MODE".into(),
            game_display_mode_to_env(s.display_mode_index).into(),
        ),
        (
            "GAME_VIDEO_CODEC".into(),
            game_video_codec_to_env(s.video_codec_index).into(),
        ),
        (
            "GAME_PERF_OVERLAY".into(),
            bool_to_env(s.perf_overlay).into(),
        ),
    ]
}

pub fn serialize_safety_settings(
    s: &SafetySettings,
    include_gcp_schedule: bool,
    include_aws_schedule: bool,
) -> Vec<(String, String)> {
    let mut entries: Vec<(String, String)> = vec![
        (
            "GAME_AUTO_STOP_ON_EXIT".into(),
            bool_to_env(s.auto_stop_on_exit).into(),
        ),
        ("GAME_IDLE_MIN".into(), s.idle_min.trim().into()),
        (
            "GAME_MAX_SESSION_HOURS".into(),
            s.max_session_hours.trim().into(),
        ),
        (
            "MONTHLY_BUDGET_USD".into(),
            s.monthly_budget_usd.trim().into(),
        ),
        (
            "SESSION_BUDGET_USD".into(),
            s.session_budget_usd.trim().into(),
        ),
        ("BUDGET_ALERT_PCT".into(), s.budget_alert_pct.trim().into()),
    ];
    if include_gcp_schedule {
        entries.push((
            "GCP_DAILY_STOP_CRON".into(),
            s.gcp_daily_stop_cron.trim().into(),
        ));
        entries.push(("GCP_TIMEZONE".into(), s.gcp_timezone.trim().into()));
    }
    if include_aws_schedule {
        entries.push((
            "AWS_DAILY_STOP_CRON".into(),
            s.aws_daily_stop_cron.trim().into(),
        ));
        entries.push(("AWS_TIMEZONE".into(), s.aws_timezone.trim().into()));
    }
    entries
}

pub fn serialize_machine_settings(s: &MachineSettings) -> Vec<(String, String)> {
    let mut entries = vec![
        (
            "VM_OS_MODE".into(),
            vm_os_mode_to_env(s.vm_os_mode_index).into(),
        ),
        ("WIN_DD_IMAGE_URL".into(), s.win_dd_image_url.trim().into()),
        (spot_key(s.provider).into(), bool_to_env(s.use_spot).into()),
    ];
    match s.provider {
        Provider::Gcp => {
            entries.push(("GCP_DISK_GB".into(), s.gcp_disk_gb.trim().into()));
            entries.push((
                "GCP_GAMES_DISK_GB".into(),
                s.gcp_games_disk_gb.trim().into(),
            ));
            entries.push((
                "GCP_DISK_TYPE".into(),
                gcp_disk_type_to_env(s.gcp_disk_type_index).into(),
            ));
            entries.push((
                "GCP_NETWORK_TIER".into(),
                gcp_network_tier_to_env(s.gcp_network_tier_index).into(),
            ));
            entries.push(("GCP_GPU_COUNT".into(), s.gcp_gpu_count.trim().into()));
        }
        Provider::Aws => {
            entries.push(("AWS_DISK_GB".into(), s.aws_disk_gb.trim().into()));
            entries.push((
                "AWS_GAMES_DISK_GB".into(),
                s.aws_games_disk_gb.trim().into(),
            ));
            entries.push((
                "AWS_DISK_TYPE".into(),
                aws_disk_type_to_env(s.aws_disk_type_index).into(),
            ));
        }
    }
    entries
}

pub fn serialize_all_settings(s: &AllSettings) -> Vec<(String, String)> {
    let mut entries = Vec::with_capacity(42);
    entries.push(("CLOUD_PROVIDER".into(), s.provider.as_str().into()));
    entries.extend(serialize_gcp_settings(&s.gcp));
    if s.provider == Provider::Gcp {
        entries.push(("GCP_GPU_COUNT".into(), s.gcp_gpu_count.trim().into()));
    }
    entries.extend(serialize_aws_settings(&s.aws));
    entries.push((spot_key(s.provider).into(), bool_to_env(s.use_spot).into()));
    entries.push((
        "VM_OS_MODE".into(),
        vm_os_mode_to_env(s.vm_os_mode_index).into(),
    ));
    entries.extend(serialize_windows_settings(&s.windows));
    entries.extend(serialize_own_pc_settings(&s.own_pc));
    entries.extend(serialize_streaming_settings(&s.streaming));
    entries.extend(serialize_safety_settings(&s.safety, true, true));
    entries.push(("GITHUB_TOKEN".into(), s.github_token.clone()));
    entries.push((
        "UI_TOAST_TIMEOUT_SEC".into(),
        s.ui_toast_timeout_sec.clone(),
    ));
    entries.push(("UI_TEXT_SCALE".into(), s.ui_text_scale.clone()));
    entries
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn round_trip_gcp_disk_types() {
        for idx in 0..GCP_DISK_TYPES.len() as i32 {
            let env = gcp_disk_type_to_env(idx);
            assert_eq!(gcp_disk_type_from_env(env), idx);
            assert_eq!(gcp_disk_type_from_env(&env.to_ascii_uppercase()), idx);
        }
        assert_eq!(gcp_disk_type_to_env(-1), "pd-balanced");
        assert_eq!(gcp_disk_type_to_env(99), "pd-balanced");
        assert_eq!(gcp_disk_type_from_env("unknown"), 0);
    }

    #[test]
    fn round_trip_aws_disk_types() {
        for idx in 0..AWS_DISK_TYPES.len() as i32 {
            let env = aws_disk_type_to_env(idx);
            assert_eq!(aws_disk_type_from_env(env), idx);
            assert_eq!(aws_disk_type_from_env(&env.to_ascii_uppercase()), idx);
        }
        assert_eq!(aws_disk_type_to_env(-1), "gp3");
        assert_eq!(aws_disk_type_to_env(99), "gp3");
        assert_eq!(aws_disk_type_from_env("unknown"), 0);
    }

    #[test]
    fn disk_rates_and_provider_keys() {
        assert_eq!(disk_type_key(Provider::Gcp), "GCP_DISK_TYPE");
        assert_eq!(disk_type_key(Provider::Aws), "AWS_DISK_TYPE");

        assert_eq!(disk_rate_and_label(Provider::Gcp, 0), (0.10, "pd-balanced"));
        assert_eq!(disk_rate_and_label(Provider::Gcp, 1), (0.17, "pd-ssd"));
        assert_eq!(disk_rate_and_label(Provider::Gcp, 2), (0.04, "pd-standard"));
        assert_eq!(
            disk_rate_and_label(Provider::Gcp, 42),
            (0.10, "pd-balanced")
        );

        assert_eq!(disk_rate_and_label(Provider::Aws, 0), (0.08, "gp3"));
        assert_eq!(disk_rate_and_label(Provider::Aws, 1), (0.10, "gp2"));
        assert_eq!(disk_rate_and_label(Provider::Aws, 2), (0.125, "io2"));
        assert_eq!(disk_rate_and_label(Provider::Aws, -5), (0.08, "gp3"));
    }

    #[test]
    fn round_trip_vm_os_mode() {
        for idx in 0..VM_OS_MODES.len() as i32 {
            let env = vm_os_mode_to_env(idx);
            assert_eq!(vm_os_mode_from_env(env), idx);
            assert_eq!(vm_os_mode_from_env(&env.to_ascii_uppercase()), idx);
        }
        assert_eq!(vm_os_mode_to_env(9), "linux");
        assert_eq!(vm_os_mode_from_env("macos"), 0);
    }

    #[test]
    fn round_trip_gcp_network_tier() {
        for idx in 0..GCP_NETWORK_TIERS.len() as i32 {
            let env = gcp_network_tier_to_env(idx);
            assert_eq!(gcp_network_tier_from_env(env), idx);
            assert_eq!(gcp_network_tier_from_env(&env.to_ascii_lowercase()), idx);
        }
        assert_eq!(gcp_network_tier_to_env(9), "STANDARD");
        assert_eq!(gcp_network_tier_from_env("other"), 0);
    }

    #[test]
    fn round_trip_game_display_mode() {
        for idx in 0..GAME_DISPLAY_MODES.len() as i32 {
            let env = game_display_mode_to_env(idx);
            assert_eq!(game_display_mode_from_env(env), idx);
            assert_eq!(game_display_mode_from_env(&env.to_ascii_uppercase()), idx);
        }
        assert_eq!(game_display_mode_to_env(99), "fullscreen");
        assert_eq!(game_display_mode_from_env("exclusive"), 0);
    }

    #[test]
    fn round_trip_and_legacy_aliases_for_video_codec() {
        for idx in 0..GAME_VIDEO_CODECS.len() as i32 {
            let env = game_video_codec_to_env(idx);
            assert_eq!(game_video_codec_from_env(env), idx);
        }
        assert_eq!(game_video_codec_from_env("h.264"), 1);
        assert_eq!(game_video_codec_from_env("H.264"), 1);
        assert_eq!(game_video_codec_from_env("H264"), 1);
        assert_eq!(game_video_codec_from_env("h264"), 1);
        assert_eq!(game_video_codec_from_env("HEVC"), 2);
        assert_eq!(game_video_codec_from_env("hevc"), 2);
        assert_eq!(game_video_codec_from_env("H.265"), 2);
        assert_eq!(game_video_codec_from_env("h.265"), 2);
        assert_eq!(game_video_codec_from_env("H265"), 2);
        assert_eq!(game_video_codec_from_env("h265"), 2);
        assert_eq!(game_video_codec_from_env("AV1"), 3);
        assert_eq!(game_video_codec_from_env("av1"), 3);
        assert_eq!(game_video_codec_from_env("AUTO"), 0);
        assert_eq!(game_video_codec_from_env("vp9"), 0);
        assert_eq!(game_video_codec_to_env(99), "auto");
    }

    #[test]
    fn spot_keys_and_enabled_parsing() {
        assert_eq!(spot_key(Provider::Gcp), "GCP_SPOT");
        assert_eq!(spot_key(Provider::Aws), "AWS_SPOT");
        assert_eq!(bool_to_env(true), "1");
        assert_eq!(bool_to_env(false), "0");

        let mut cfg = BTreeMap::new();
        assert!(is_spot_enabled(Provider::Gcp, &cfg));
        assert!(is_spot_enabled(Provider::Aws, &cfg));

        for falsy in ["0", "false", "FALSE", "no", "  0  "] {
            cfg.insert("GCP_SPOT".into(), falsy.into());
            assert!(!is_spot_enabled(Provider::Gcp, &cfg));
            assert!(is_spot_enabled(Provider::Aws, &cfg));
        }

        cfg.insert("GCP_SPOT".into(), "1".into());
        cfg.insert("AWS_SPOT".into(), "false".into());
        assert!(is_spot_enabled(Provider::Gcp, &cfg));
        assert!(!is_spot_enabled(Provider::Aws, &cfg));
    }

    #[test]
    fn serialize_individual_sections() {
        let gcp = serialize_gcp_settings(&GcpSettings {
            credentials_file: " /path/key.json ".into(),
            project: " my-proj ".into(),
            instance_name: " rig-1 ".into(),
            network_tier_index: 1,
            custom_image: " img-1 ".into(),
            vws_gpu: true,
            disk_gb: " 80 ".into(),
            games_disk_gb: " 200 ".into(),
            disk_type_index: 1,
        });
        assert_eq!(
            gcp,
            vec![
                ("GCP_CREDENTIALS_FILE".into(), "/path/key.json".into()),
                ("GCP_PROJECT".into(), "my-proj".into()),
                ("GCP_INSTANCE_NAME".into(), "rig-1".into()),
                ("GCP_NETWORK_TIER".into(), "PREMIUM".into()),
                ("GCP_CUSTOM_IMAGE".into(), "img-1".into()),
                ("GCP_VWS_GPU".into(), "1".into()),
                ("GCP_DISK_GB".into(), "80".into()),
                ("GCP_GAMES_DISK_GB".into(), "200".into()),
                ("GCP_DISK_TYPE".into(), "pd-ssd".into()),
            ]
        );

        let aws = serialize_aws_settings(&AwsSettings {
            instance_name: " aws-rig ".into(),
            custom_ami: " ami-123 ".into(),
            disk_gb: " 120 ".into(),
            games_disk_gb: " 100 ".into(),
            disk_type_index: 2,
        });
        assert_eq!(
            aws,
            vec![
                ("AWS_INSTANCE_NAME".into(), "aws-rig".into()),
                ("AWS_CUSTOM_AMI".into(), "ami-123".into()),
                ("AWS_DISK_GB".into(), "120".into()),
                ("AWS_GAMES_DISK_GB".into(), "100".into()),
                ("AWS_DISK_TYPE".into(), "io2".into()),
            ]
        );

        let win = serialize_windows_settings(&WindowsSettings {
            dd_image_url: " https://example.com/win.img ".into(),
            password: " secret ".into(),
        });
        assert_eq!(
            win,
            vec![
                (
                    "WIN_DD_IMAGE_URL".into(),
                    "https://example.com/win.img".into()
                ),
                ("WIN_PASSWORD".into(), "secret".into()),
            ]
        );

        let own = serialize_own_pc_settings(&OwnPcSettings {
            host: " 192.168.1.50 ".into(),
            mac: " AA:BB:CC:DD:EE:FF ".into(),
        });
        assert_eq!(
            own,
            vec![
                ("OWN_HOST".into(), "192.168.1.50".into()),
                ("OWN_MAC".into(), "AA:BB:CC:DD:EE:FF".into()),
            ]
        );

        let streaming = serialize_streaming_settings(&StreamingSettings {
            tailscale_auth_key: " tskey-1 ".into(),
            tailscale_hostname: " rig-ts ".into(),
            sunshine_user: " cloudrig ".into(),
            sunshine_pass: " SunPass!23 ".into(),
            game_res: " 2560x1440 ".into(),
            game_fps: " 120 ".into(),
            game_bitrate_kbps: " 40000 ".into(),
            display_mode_index: 1,
            video_codec_index: 2,
            perf_overlay: true,
        });
        assert_eq!(
            streaming,
            vec![
                ("TAILSCALE_AUTH_KEY".into(), "tskey-1".into()),
                ("TAILSCALE_HOSTNAME".into(), "rig-ts".into()),
                ("SUNSHINE_USER".into(), "cloudrig".into()),
                ("SUNSHINE_PASS".into(), "SunPass!23".into()),
                ("GAME_RES".into(), "2560x1440".into()),
                ("GAME_FPS".into(), "120".into()),
                ("GAME_BITRATE_KBPS".into(), "40000".into()),
                ("GAME_DISPLAY_MODE".into(), "borderless".into()),
                ("GAME_VIDEO_CODEC".into(), "HEVC".into()),
                ("GAME_PERF_OVERLAY".into(), "1".into()),
            ]
        );

        let safety_input = SafetySettings {
            auto_stop_on_exit: false,
            idle_min: " 20 ".into(),
            max_session_hours: " 4 ".into(),
            monthly_budget_usd: " 30 ".into(),
            session_budget_usd: " 5.50 ".into(),
            budget_alert_pct: " 80 ".into(),
            gcp_daily_stop_cron: " 0 3 * * * ".into(),
            gcp_timezone: " UTC ".into(),
            aws_daily_stop_cron: " 30 5 * * * ".into(),
            aws_timezone: " America/New_York ".into(),
        };
        assert_eq!(
            serialize_safety_settings(&safety_input, false, false),
            vec![
                ("GAME_AUTO_STOP_ON_EXIT".into(), "0".into()),
                ("GAME_IDLE_MIN".into(), "20".into()),
                ("GAME_MAX_SESSION_HOURS".into(), "4".into()),
                ("MONTHLY_BUDGET_USD".into(), "30".into()),
                ("SESSION_BUDGET_USD".into(), "5.50".into()),
                ("BUDGET_ALERT_PCT".into(), "80".into()),
            ]
        );
        assert_eq!(
            serialize_safety_settings(&safety_input, true, false),
            vec![
                ("GAME_AUTO_STOP_ON_EXIT".into(), "0".into()),
                ("GAME_IDLE_MIN".into(), "20".into()),
                ("GAME_MAX_SESSION_HOURS".into(), "4".into()),
                ("MONTHLY_BUDGET_USD".into(), "30".into()),
                ("SESSION_BUDGET_USD".into(), "5.50".into()),
                ("BUDGET_ALERT_PCT".into(), "80".into()),
                ("GCP_DAILY_STOP_CRON".into(), "0 3 * * *".into()),
                ("GCP_TIMEZONE".into(), "UTC".into()),
            ]
        );
        assert_eq!(
            serialize_safety_settings(&safety_input, false, true),
            vec![
                ("GAME_AUTO_STOP_ON_EXIT".into(), "0".into()),
                ("GAME_IDLE_MIN".into(), "20".into()),
                ("GAME_MAX_SESSION_HOURS".into(), "4".into()),
                ("MONTHLY_BUDGET_USD".into(), "30".into()),
                ("SESSION_BUDGET_USD".into(), "5.50".into()),
                ("BUDGET_ALERT_PCT".into(), "80".into()),
                ("AWS_DAILY_STOP_CRON".into(), "30 5 * * *".into()),
                ("AWS_TIMEZONE".into(), "America/New_York".into()),
            ]
        );
    }

    #[test]
    fn serialize_all_composes_sections_machine_and_token_entries() {
        let mut all = AllSettings {
            provider: Provider::Aws,
            gcp: GcpSettings {
                credentials_file: " key.json ".into(),
                project: " proj ".into(),
                instance_name: " gcp-box ".into(),
                network_tier_index: 0,
                custom_image: "".into(),
                vws_gpu: false,
                disk_gb: " 60 ".into(),
                games_disk_gb: " 100 ".into(),
                disk_type_index: 1,
            },
            gcp_gpu_count: "1".into(),
            aws: AwsSettings {
                instance_name: " aws-box ".into(),
                custom_ami: " ami-abc ".into(),
                disk_gb: " 80 ".into(),
                games_disk_gb: " 100 ".into(),
                disk_type_index: 2,
            },
            use_spot: true,
            vm_os_mode_index: 1,
            windows: WindowsSettings {
                dd_image_url: " https://img ".into(),
                password: " pw ".into(),
            },
            own_pc: OwnPcSettings {
                host: " pc.local ".into(),
                mac: " 00:11:22:33:44:55 ".into(),
            },
            streaming: StreamingSettings {
                tailscale_auth_key: " ts ".into(),
                tailscale_hostname: " host ".into(),
                sunshine_user: " cloudrig ".into(),
                sunshine_pass: " spw ".into(),
                game_res: " 1920x1080 ".into(),
                game_fps: " 60 ".into(),
                game_bitrate_kbps: " 20000 ".into(),
                display_mode_index: 2,
                video_codec_index: 3,
                perf_overlay: false,
            },
            safety: SafetySettings {
                auto_stop_on_exit: true,
                idle_min: " 15 ".into(),
                max_session_hours: " 6 ".into(),
                monthly_budget_usd: " 0 ".into(),
                session_budget_usd: " 0 ".into(),
                budget_alert_pct: " 80 ".into(),
                gcp_daily_stop_cron: " 0 4 * * * ".into(),
                gcp_timezone: " Asia/Kuala_Lumpur ".into(),
                aws_daily_stop_cron: " 0 5 * * * ".into(),
                aws_timezone: " UTC ".into(),
            },
            github_token: "ghp_clean".into(),
            ui_toast_timeout_sec: "10".into(),
            ui_text_scale: "1.5".into(),
        };

        let entries = serialize_all_settings(&all);
        assert_eq!(
            entries,
            vec![
                ("CLOUD_PROVIDER".into(), "aws".into()),
                ("GCP_CREDENTIALS_FILE".into(), "key.json".into()),
                ("GCP_PROJECT".into(), "proj".into()),
                ("GCP_INSTANCE_NAME".into(), "gcp-box".into()),
                ("GCP_NETWORK_TIER".into(), "STANDARD".into()),
                ("GCP_CUSTOM_IMAGE".into(), "".into()),
                ("GCP_VWS_GPU".into(), "0".into()),
                ("GCP_DISK_GB".into(), "60".into()),
                ("GCP_GAMES_DISK_GB".into(), "100".into()),
                ("GCP_DISK_TYPE".into(), "pd-ssd".into()),
                ("AWS_INSTANCE_NAME".into(), "aws-box".into()),
                ("AWS_CUSTOM_AMI".into(), "ami-abc".into()),
                ("AWS_DISK_GB".into(), "80".into()),
                ("AWS_GAMES_DISK_GB".into(), "100".into()),
                ("AWS_DISK_TYPE".into(), "io2".into()),
                ("AWS_SPOT".into(), "1".into()),
                ("VM_OS_MODE".into(), "windows".into()),
                ("WIN_DD_IMAGE_URL".into(), "https://img".into()),
                ("WIN_PASSWORD".into(), "pw".into()),
                ("OWN_HOST".into(), "pc.local".into()),
                ("OWN_MAC".into(), "00:11:22:33:44:55".into()),
                ("TAILSCALE_AUTH_KEY".into(), "ts".into()),
                ("TAILSCALE_HOSTNAME".into(), "host".into()),
                ("SUNSHINE_USER".into(), "cloudrig".into()),
                ("SUNSHINE_PASS".into(), "spw".into()),
                ("GAME_RES".into(), "1920x1080".into()),
                ("GAME_FPS".into(), "60".into()),
                ("GAME_BITRATE_KBPS".into(), "20000".into()),
                ("GAME_DISPLAY_MODE".into(), "windowed".into()),
                ("GAME_VIDEO_CODEC".into(), "AV1".into()),
                ("GAME_PERF_OVERLAY".into(), "0".into()),
                ("GAME_AUTO_STOP_ON_EXIT".into(), "1".into()),
                ("GAME_IDLE_MIN".into(), "15".into()),
                ("GAME_MAX_SESSION_HOURS".into(), "6".into()),
                ("MONTHLY_BUDGET_USD".into(), "0".into()),
                ("SESSION_BUDGET_USD".into(), "0".into()),
                ("BUDGET_ALERT_PCT".into(), "80".into()),
                ("GCP_DAILY_STOP_CRON".into(), "0 4 * * *".into()),
                ("GCP_TIMEZONE".into(), "Asia/Kuala_Lumpur".into()),
                ("AWS_DAILY_STOP_CRON".into(), "0 5 * * *".into()),
                ("AWS_TIMEZONE".into(), "UTC".into()),
                ("GITHUB_TOKEN".into(), "ghp_clean".into()),
                ("UI_TOAST_TIMEOUT_SEC".into(), "10".into()),
                ("UI_TEXT_SCALE".into(), "1.5".into()),
            ]
        );

        all.provider = Provider::Gcp;
        all.gcp_gpu_count = " 2 ".into();
        let gcp_entries = serialize_all_settings(&all);
        assert!(gcp_entries.contains(&("CLOUD_PROVIDER".into(), "gcp".into())));
        assert!(gcp_entries.contains(&("GCP_GPU_COUNT".into(), "2".into())));
        assert!(gcp_entries.contains(&("GCP_SPOT".into(), "1".into())));
    }

    #[test]
    fn serialize_machine_settings_emits_only_local_keys() {
        let mut machine = MachineSettings {
            provider: Provider::Gcp,
            vm_os_mode_index: 1,
            win_dd_image_url: " https://example.com/win.vhd.gz ".into(),
            use_spot: false,
            gcp_disk_gb: " 90 ".into(),
            gcp_games_disk_gb: " 250 ".into(),
            gcp_disk_type_index: 1,
            gcp_network_tier_index: 1,
            gcp_gpu_count: " 2 ".into(),
            aws_disk_gb: " 120 ".into(),
            aws_games_disk_gb: " 300 ".into(),
            aws_disk_type_index: 2,
        };

        let gcp_entries = serialize_machine_settings(&machine);
        assert_eq!(
            gcp_entries,
            vec![
                ("VM_OS_MODE".into(), "windows".into()),
                (
                    "WIN_DD_IMAGE_URL".into(),
                    "https://example.com/win.vhd.gz".into()
                ),
                ("GCP_SPOT".into(), "0".into()),
                ("GCP_DISK_GB".into(), "90".into()),
                ("GCP_GAMES_DISK_GB".into(), "250".into()),
                ("GCP_DISK_TYPE".into(), "pd-ssd".into()),
                ("GCP_NETWORK_TIER".into(), "PREMIUM".into()),
                ("GCP_GPU_COUNT".into(), "2".into()),
            ]
        );
        assert!(
            !gcp_entries
                .iter()
                .any(|(k, _)| k == "GCP_PROJECT" || k == "WIN_PASSWORD" || k.starts_with("AWS_")),
            "GCP machine serialization must not include non-machine or AWS keys"
        );

        machine.provider = Provider::Aws;
        machine.vm_os_mode_index = 0;
        machine.use_spot = true;
        let aws_entries = serialize_machine_settings(&machine);
        assert_eq!(
            aws_entries,
            vec![
                ("VM_OS_MODE".into(), "linux".into()),
                (
                    "WIN_DD_IMAGE_URL".into(),
                    "https://example.com/win.vhd.gz".into()
                ),
                ("AWS_SPOT".into(), "1".into()),
                ("AWS_DISK_GB".into(), "120".into()),
                ("AWS_GAMES_DISK_GB".into(), "300".into()),
                ("AWS_DISK_TYPE".into(), "io2".into()),
            ]
        );
        assert!(
            !aws_entries.iter().any(|(k, _)| k == "AWS_INSTANCE_NAME"
                || k == "WIN_PASSWORD"
                || k.starts_with("GCP_")),
            "AWS machine serialization must not include non-machine or GCP keys"
        );
    }

    #[test]
    fn text_scale_normalization_parsing_and_formatting() {
        for (idx, &step) in TEXT_SCALE_STEPS.iter().enumerate() {
            assert_eq!(normalize_text_scale(step), step);
            assert_eq!(text_scale_index_from_scale(step), idx as i32);
            let formatted = format_text_scale(step);
            assert_eq!(parse_text_scale(&formatted), step);
        }
        assert_eq!(normalize_text_scale(0.5), 1.0);
        assert_eq!(normalize_text_scale(2.75), 2.0);
        assert_eq!(normalize_text_scale(1.3), 1.25);
        assert_eq!(normalize_text_scale(1.4), 1.5);
        assert_eq!(normalize_text_scale(f32::NAN), 1.0);
        assert_eq!(parse_text_scale("invalid"), 1.0);
        assert_eq!(parse_text_scale(" 2.0 "), 2.0);
    }
}
