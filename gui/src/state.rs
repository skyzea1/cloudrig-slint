use serde::{Deserialize, Deserializer};
use std::collections::BTreeMap;
use std::path::PathBuf;

/// Deserializes JSON `null` as `T::default()` (Go encodes nil slices as `null`).
fn deserialize_null_default<'de, D, T>(deserializer: D) -> Result<T, D::Error>
where
    T: Default + Deserialize<'de>,
    D: Deserializer<'de>,
{
    Ok(Option::<T>::deserialize(deserializer)?.unwrap_or_default())
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum Provider {
    Gcp,
    Aws,
}

impl Provider {
    pub fn as_str(self) -> &'static str {
        match self {
            Provider::Gcp => "gcp",
            Provider::Aws => "aws",
        }
    }

    pub fn short_label(self) -> &'static str {
        match self {
            Provider::Gcp => "GCP",
            Provider::Aws => "AWS",
        }
    }

    pub fn from_index(index: i32) -> Self {
        if index == 1 {
            Provider::Aws
        } else {
            Provider::Gcp
        }
    }

    pub fn to_index(self) -> i32 {
        match self {
            Provider::Gcp => 0,
            Provider::Aws => 1,
        }
    }

    pub fn from_env(value: &str) -> Self {
        if value.trim().eq_ignore_ascii_case("aws") {
            Provider::Aws
        } else {
            Provider::Gcp
        }
    }
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum Currency {
    Myr,
    Usd,
}

impl Currency {
    pub fn from_index(index: i32) -> Self {
        if index == 1 {
            Currency::Usd
        } else {
            Currency::Myr
        }
    }
}

#[derive(Debug, Clone, Default, Deserialize)]
pub struct BoxStatus {
    #[serde(default)]
    pub exists: bool,
    #[serde(default)]
    pub name: String,
    #[serde(default)]
    pub instance_id: String,
    #[serde(default, alias = "status")]
    pub state: String,
    #[serde(default)]
    pub machine_type: String,
    #[serde(default)]
    pub zone: String,
    #[serde(default)]
    pub region: String,
    #[serde(default)]
    pub external_ip: String,
    #[serde(default)]
    pub tailscale_ip: String,
    #[serde(default)]
    pub sunshine_ready: bool,
    #[serde(default)]
    pub est_hourly_usd: f64,
    #[serde(default)]
    pub last_start_time: String,
}

#[derive(Debug, Clone, Default, Deserialize)]
#[allow(dead_code)]
pub struct OwnStatus {
    #[serde(default)]
    pub host: String,
    #[serde(default)]
    pub resolved_ip: String,
    #[serde(default)]
    pub via: String,
    #[serde(default)]
    pub transport: String,
    #[serde(default)]
    pub reachable: bool,
    #[serde(default)]
    pub sunshine_ready: bool,
    #[serde(default)]
    pub status: String,
    #[serde(default)]
    pub mac: String,
    #[serde(default)]
    pub mac_configured: bool,
}

#[derive(Debug, Clone, Default, Deserialize)]
pub struct DepStatus {
    #[serde(default)]
    pub name: String,
    #[serde(default)]
    pub installed: bool,
    #[serde(default)]
    pub broken: bool,
    #[serde(default)]
    pub error: String,
    #[serde(default)]
    pub path: String,
    #[serde(default)]
    pub required_for: String,
}

#[derive(Debug, Clone, Default, Deserialize)]
pub struct BootstrapStage {
    #[serde(default)]
    pub id: String,
    #[serde(default)]
    pub name: String,
    #[serde(default)]
    pub index: i32,
    #[serde(default)]
    pub total: i32,
    #[serde(default)]
    pub state: String,
    #[serde(default)]
    pub message: String,
}

#[derive(Debug, Clone, Default, Deserialize)]
pub struct BootstrapStatus {
    #[serde(default)]
    pub ready: bool,
    #[serde(default)]
    pub failed: bool,
    #[serde(default)]
    pub overall_state: String,
    #[serde(default)]
    pub source: String,
    #[serde(default, deserialize_with = "deserialize_null_default")]
    pub stages: Vec<BootstrapStage>,
    #[serde(default)]
    pub failed_stage: String,
    #[serde(default)]
    pub failure_reason: String,
    #[serde(default)]
    pub recovery_hint: String,
    #[serde(
        default,
        alias = "lines",
        deserialize_with = "deserialize_null_default"
    )]
    pub last_lines: Vec<String>,
}

#[derive(Debug, Clone, Default, Deserialize)]
pub struct PairingStatus {
    #[allow(dead_code)]
    #[serde(default)]
    pub host: String,
    #[serde(default)]
    pub status: String, // "paired" | "unpaired" | "unknown"
    #[serde(default)]
    pub paired: bool,
    #[serde(default)]
    pub client_count: usize,
    #[allow(dead_code)]
    #[serde(default)]
    pub error: String,
}

#[derive(Debug, Clone, Default, Deserialize)]
pub struct SnapshotInfo {
    #[serde(default)]
    pub name: String,
    #[serde(default)]
    pub status: String,
    #[serde(default)]
    pub disk_size_gb: String,
    #[serde(default)]
    pub storage_mb: i64,
    #[serde(default)]
    pub created_at: String,
    #[serde(default)]
    pub source_disk: String,
}

#[derive(Debug, Clone, Default, Deserialize)]
pub struct GcpPreset {
    #[serde(default)]
    pub machine_type: String,
    #[serde(default)]
    pub gpu_type: String,
    #[serde(default)]
    pub gpu_label: String,
    #[serde(default)]
    pub built_in_gpu: bool,
    #[serde(default)]
    pub gpu_count: f64,
    #[serde(default)]
    pub max_gpu_count: i32,
    #[serde(default)]
    pub gpu_spot_usd_per_hour: f64,
    #[serde(default)]
    pub est_spot_usd_per_hour: f64,
    #[serde(default)]
    pub est_ondemand_usd_per_hour: f64,
    #[serde(default)]
    pub live_price: bool,
}

pub fn is_built_in_gpu_machine_type(machine_type: &str) -> bool {
    let mt = machine_type.trim().to_ascii_lowercase();
    mt.starts_with("g2-")
        || mt.starts_with("g4-")
        || mt.starts_with("a2-")
        || mt.starts_with("a3-")
        || mt.starts_with("a4-")
}

impl GcpPreset {
    pub fn effective_built_in(&self) -> bool {
        self.built_in_gpu || is_built_in_gpu_machine_type(&self.machine_type)
    }

    pub fn effective_gpu_count(&self) -> f64 {
        if self.gpu_count > 0.0 {
            self.gpu_count
        } else {
            1.0
        }
    }

    pub fn effective_max_gpu_count(&self) -> i32 {
        if self.effective_built_in() {
            return self.effective_gpu_count().ceil().max(1.0) as i32;
        }
        self.max_gpu_count.max(1)
    }
}

#[derive(Debug, Clone, Default, Deserialize)]
pub struct CloudVmInfo {
    #[serde(default)]
    pub name: String,
    #[serde(default)]
    pub zone: String,
    #[serde(default)]
    pub instance_id: String,
    #[serde(default)]
    pub status: String,
    #[serde(default)]
    pub machine_type: String,
    #[serde(default)]
    pub gpu_type: String,
    #[serde(default)]
    pub gpu_count: u32,
    #[serde(default)]
    pub external_ip: String,
    #[serde(default)]
    pub spot: bool,
}

#[derive(Debug, Clone, Default, Deserialize)]
pub struct FirewallInfo {
    #[serde(default)]
    pub name: String,
    #[serde(default)]
    pub network: String,
    #[serde(default)]
    pub ports: String,
}

#[derive(Debug, Clone, Default, Deserialize)]
pub struct ScheduleInfo {
    #[serde(default)]
    pub name: String,
    #[serde(default)]
    pub region: String,
    #[serde(default)]
    pub schedule: String,
    #[serde(default)]
    pub time_zone: String,
}

#[derive(Debug, Clone, Default, Deserialize)]
pub struct GcpDiskInfo {
    #[serde(default)]
    pub name: String,
    #[serde(default)]
    pub zone: String,
    #[serde(default)]
    pub size_gb: String,
    #[serde(default)]
    pub r#type: String,
    #[serde(default)]
    pub status: String,
    #[serde(default)]
    pub in_use: bool,
    #[serde(default)]
    pub attached_to: String,
}

#[derive(Debug, Clone, Default, Deserialize)]
pub struct GcpDiscovery {
    #[serde(default)]
    pub sync_status: String,
    #[serde(default)]
    pub fatal_error: String,
    #[serde(default, deserialize_with = "deserialize_null_default")]
    pub zones: Vec<String>,
    #[serde(default, deserialize_with = "deserialize_null_default")]
    pub presets: Vec<GcpPreset>,
    #[serde(default, deserialize_with = "deserialize_null_default")]
    pub instances: Vec<CloudVmInfo>,
    #[serde(default, deserialize_with = "deserialize_null_default")]
    pub disks: Vec<GcpDiskInfo>,
    #[serde(default, deserialize_with = "deserialize_null_default")]
    pub snapshots: Vec<SnapshotInfo>,
    #[serde(default, deserialize_with = "deserialize_null_default")]
    pub firewalls: Vec<FirewallInfo>,
    #[serde(default, deserialize_with = "deserialize_null_default")]
    pub schedules: Vec<ScheduleInfo>,
    #[serde(default)]
    pub usd_to_myr: f64,
    #[serde(default)]
    pub fx_fallback: bool,
    #[serde(default, deserialize_with = "deserialize_null_default")]
    pub warnings: Vec<String>,
}

impl GcpDiscovery {
    pub fn effective_sync_status(&self) -> &'static str {
        normalize_discovery_sync_status(&self.sync_status, &self.fatal_error, &self.warnings)
    }
}

#[derive(Debug, Clone, Default, Deserialize)]
pub struct AwsPreset {
    #[serde(default)]
    pub machine_type: String,
    #[serde(default)]
    pub gpu_label: String,
    #[serde(default)]
    pub gpu_count: i32,
    #[serde(default)]
    pub est_spot_usd_per_hour: f64,
    #[serde(default)]
    pub est_ondemand_usd_per_hour: f64,
    #[serde(default)]
    pub live_price: bool,
}

#[derive(Debug, Clone, Default, Deserialize)]
pub struct AwsDiskInfo {
    #[serde(default)]
    pub name: String,
    #[serde(default)]
    pub zone: String,
    #[serde(default)]
    pub size_gb: String,
    #[serde(default)]
    pub r#type: String,
    #[serde(default)]
    pub status: String,
    #[serde(default)]
    pub attached_to: String,
}

#[derive(Debug, Clone, Default, Deserialize)]
pub struct AwsDiscovery {
    #[serde(default)]
    pub sync_status: String,
    #[serde(default)]
    pub fatal_error: String,
    #[serde(default, deserialize_with = "deserialize_null_default")]
    pub regions: Vec<String>,
    #[serde(default, deserialize_with = "deserialize_null_default")]
    pub presets: Vec<AwsPreset>,
    #[serde(default, deserialize_with = "deserialize_null_default")]
    pub instances: Vec<CloudVmInfo>,
    #[serde(default, deserialize_with = "deserialize_null_default")]
    pub disks: Vec<AwsDiskInfo>,
    #[serde(default, deserialize_with = "deserialize_null_default")]
    pub snapshots: Vec<SnapshotInfo>,
    #[serde(default)]
    pub usd_to_myr: f64,
    #[serde(default)]
    pub fx_fallback: bool,
    #[serde(default, deserialize_with = "deserialize_null_default")]
    pub warnings: Vec<String>,
}

impl AwsDiscovery {
    pub fn effective_sync_status(&self) -> &'static str {
        normalize_discovery_sync_status(&self.sync_status, &self.fatal_error, &self.warnings)
    }
}

fn normalize_discovery_sync_status(
    sync_status: &str,
    fatal_error: &str,
    warnings: &[String],
) -> &'static str {
    match sync_status.trim().to_ascii_lowercase().as_str() {
        "failed" | "error" => "failed",
        "partial" => "partial",
        "ok" => "ok",
        _ => {
            if !fatal_error.trim().is_empty() {
                "failed"
            } else if !warnings.is_empty() {
                "partial"
            } else {
                "ok"
            }
        }
    }
}

#[derive(Debug, Clone, Default, Deserialize)]
pub struct QuotaItem {
    #[serde(default)]
    pub metric: String,
    #[serde(default)]
    pub code: String,
    #[serde(default)]
    pub name: String,
    #[serde(default)]
    pub scope: String,
    #[serde(default)]
    pub unit: String,
    #[serde(default)]
    pub limit: f64,
    #[serde(default)]
    pub usage: f64,
    #[serde(default)]
    pub ok: bool,
    #[serde(default)]
    pub note: String,
}

#[derive(Debug, Clone, Default, Deserialize)]
pub struct QuotaReport {
    #[serde(default)]
    pub all_ok: bool,
    #[serde(default)]
    pub console_url: String,
    #[serde(default, deserialize_with = "deserialize_null_default")]
    pub warnings: Vec<String>,
    #[serde(default, deserialize_with = "deserialize_null_default")]
    pub quotas: Vec<QuotaItem>,
}

#[derive(Debug, Clone, Default, Deserialize)]
pub struct AwsSpendReport {
    #[serde(default)]
    pub period_start: String,
    #[serde(default)]
    pub period_end: String,
    #[serde(default)]
    pub total_usd: f64,
    #[serde(default)]
    pub total_myr: f64,
    #[serde(default)]
    pub fx_rate: f64,
    #[serde(default)]
    pub fx_fallback: bool,
    #[serde(default)]
    pub available: bool,
    #[serde(default)]
    pub note: String,
    #[serde(default)]
    pub console_url: String,
}

#[derive(Debug, Clone, Default, Deserialize)]
pub struct GcpSpendReport {
    #[serde(default)]
    pub period_start: String,
    #[serde(default)]
    pub period_end: String,
    #[serde(default)]
    pub total_usd: f64,
    #[serde(default)]
    pub total_myr: f64,
    #[serde(default)]
    pub compute_usd: f64,
    #[serde(default)]
    pub storage_usd: f64,
    #[serde(default)]
    pub monthly_storage_burn_usd: f64,
    #[serde(default)]
    pub fx_rate: f64,
    #[serde(default)]
    pub fx_fallback: bool,
    #[serde(default)]
    pub available: bool,
    #[allow(dead_code)]
    #[serde(default)]
    pub estimated: bool,
    #[serde(default)]
    pub session_count: i32,
    #[serde(default)]
    pub note: String,
    #[serde(default)]
    pub console_url: String,
}

#[derive(Debug, Clone, Default, Deserialize)]
pub struct RegionLatency {
    #[serde(default)]
    pub region: String,
    #[serde(default)]
    pub reachable: bool,
    #[serde(default)]
    pub median_ms: i32,
}

#[derive(Debug, Clone, Default, Deserialize)]
pub struct PreflightCheck {
    #[allow(dead_code)]
    #[serde(default)]
    pub id: String,
    #[serde(default)]
    pub label: String,
    #[serde(default)]
    pub ok: bool,
    #[serde(default)]
    pub detail: String,
    #[serde(default)]
    pub hint: String,
}

#[derive(Debug, Clone, Default, Deserialize)]
pub struct PreflightReport {
    #[allow(dead_code)]
    #[serde(default)]
    pub provider: String,
    #[serde(default)]
    pub ok: bool,
    #[serde(default, deserialize_with = "deserialize_null_default")]
    pub checks: Vec<PreflightCheck>,
}

#[derive(Debug, Clone, Default, Deserialize)]
pub struct LatencyReport {
    #[serde(default)]
    pub provider: String,
    #[serde(default)]
    pub recommended_region: String,
    #[serde(default)]
    pub recommended_ms: i32,
    #[serde(default)]
    pub duration_ms: i32,
    #[serde(default, deserialize_with = "deserialize_null_default")]
    pub regions: Vec<RegionLatency>,
}

#[derive(Debug, Clone, Default, PartialEq, Eq)]
pub enum UpdateCapability {
    #[default]
    UpToDate,
    VerifiedOneClickReady,
    ManualDownloadOnly {
        reason: String,
    },
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum UpdateErrorKind {
    AuthInvalid,
    AuthForbidden,
    RateLimited,
    Network,
    ReleaseInvalid,
    VerifyFailed,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct UpdateError {
    pub kind: UpdateErrorKind,
    pub message: String,
}

impl UpdateError {
    pub fn new(kind: UpdateErrorKind, message: impl Into<String>) -> Self {
        Self {
            kind,
            message: message.into(),
        }
    }
}

#[derive(Debug, Clone, Default)]
pub struct UpdateInfo {
    pub latest_version: String,
    pub update_available: bool,
    pub capability: UpdateCapability,
    pub release_url: String,
    pub release_notes: String,
    pub asset_name: String,
    pub asset_api_url: String,
    pub asset_size: u64,
    pub checksums_api_url: String,
    pub signature_api_url: String,
    pub private_hint: Option<String>,
    pub error: Option<UpdateError>,
}

/// Expected NDJSON stderr event stream version from `cloudrig --contract`.
pub const EXPECTED_EVENTS_VERSION: i32 = 7;

#[derive(Debug, Clone, Default, Deserialize)]
pub struct ContractFlag {
    #[allow(dead_code)]
    #[serde(default)]
    pub name: String,
    #[allow(dead_code)]
    #[serde(default, deserialize_with = "deserialize_null_default")]
    pub aliases: Vec<String>,
    #[allow(dead_code)]
    #[serde(default)]
    pub value_type: String,
    #[allow(dead_code)]
    #[serde(default)]
    pub description: String,
}

#[derive(Debug, Clone, Default, Deserialize)]
pub struct ContractArg {
    #[allow(dead_code)]
    #[serde(default)]
    pub name: String,
    #[allow(dead_code)]
    #[serde(default)]
    pub required: bool,
    #[allow(dead_code)]
    #[serde(default)]
    pub variadic: bool,
    #[allow(dead_code)]
    #[serde(default)]
    pub description: String,
}

#[derive(Debug, Clone, Default, Deserialize)]
pub struct ContractEventField {
    #[allow(dead_code)]
    #[serde(default)]
    pub name: String,
    #[allow(dead_code)]
    #[serde(default)]
    pub r#type: String,
    #[allow(dead_code)]
    #[serde(default)]
    pub required: bool,
    #[allow(dead_code)]
    #[serde(default)]
    pub description: String,
}

#[derive(Debug, Clone, Default, Deserialize)]
pub struct ContractEventSchema {
    #[allow(dead_code)]
    #[serde(default)]
    pub r#type: String,
    #[allow(dead_code)]
    #[serde(default)]
    pub description: String,
    #[allow(dead_code)]
    #[serde(default, deserialize_with = "deserialize_null_default")]
    pub fields: Vec<ContractEventField>,
}

#[derive(Debug, Clone, Default, Deserialize)]
pub struct ContractCommand {
    #[allow(dead_code)]
    #[serde(default, deserialize_with = "deserialize_null_default")]
    pub path: Vec<String>,
    #[allow(dead_code)]
    #[serde(default, deserialize_with = "deserialize_null_default")]
    pub aliases: Vec<String>,
    #[allow(dead_code)]
    #[serde(default)]
    pub summary: String,
    #[allow(dead_code)]
    #[serde(default)]
    pub json: bool,
    #[allow(dead_code)]
    #[serde(default)]
    pub output_type: String,
    #[allow(dead_code)]
    #[serde(default, deserialize_with = "deserialize_null_default")]
    pub flags: Vec<ContractFlag>,
    #[allow(dead_code)]
    #[serde(default, deserialize_with = "deserialize_null_default")]
    pub args: Vec<ContractArg>,
    #[allow(dead_code)]
    #[serde(default, deserialize_with = "deserialize_null_default")]
    pub subcommands: Vec<ContractCommand>,
}

#[derive(Debug, Clone, Default, Deserialize)]
pub struct ContractPayload {
    #[serde(default)]
    pub events_version: i32,
    #[allow(dead_code)]
    #[serde(default, deserialize_with = "deserialize_null_default")]
    pub global_flags: Vec<ContractFlag>,
    #[allow(dead_code)]
    #[serde(default, deserialize_with = "deserialize_null_default")]
    pub events: Vec<ContractEventSchema>,
    #[allow(dead_code)]
    #[serde(default, deserialize_with = "deserialize_null_default")]
    pub commands: Vec<ContractCommand>,
}

#[derive(Debug, Clone, Default, Deserialize)]
pub struct NdjsonEvent {
    #[serde(default)]
    pub t: String,
    #[serde(default)]
    pub id: String,
    #[serde(default)]
    pub state: String,
    #[serde(default)]
    pub text: String,
    #[serde(default)]
    pub code: String,
    #[serde(default)]
    pub category: String,
    #[serde(default)]
    pub hint: String,
    #[serde(default)]
    pub recovery: String,
    #[serde(default)]
    pub detail: String,
    #[allow(dead_code)]
    #[serde(default)]
    pub rc: Option<i32>,
    #[allow(dead_code)]
    #[serde(default)]
    pub ts: String,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum SessionPhase {
    Idle,
    Booting,
    Streaming,
    Stopping,
}

impl SessionPhase {
    pub fn as_str(self) -> &'static str {
        match self {
            SessionPhase::Idle => "",
            SessionPhase::Booting => "booting",
            SessionPhase::Streaming => "streaming",
            SessionPhase::Stopping => "stopping",
        }
    }
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub enum ErrorRecovery {
    SpotStockout {
        exhausted_zones: Vec<String>,
    },
    QuotaExceeded,
    TailscaleAuthKey,
    MoonlightMissing,
    BootTimeout,
    CloudPermissionDenied,
    WingetInstallFailed {
        winget_id: String,
        tool_name: String,
        force_reinstall: bool,
        winget_missing: bool,
    },
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum ClipboardCopyKind {
    FullLogs,
    SingleLine,
}

#[derive(Debug, Clone, Default, PartialEq, Eq)]
pub struct StructuredError {
    pub message: String,
    pub code: Option<String>,
    pub category: Option<String>,
    pub hint: Option<String>,
    pub recovery: Option<ErrorRecovery>,
}

impl StructuredError {
    pub fn from_message(message: impl Into<String>) -> Self {
        Self {
            message: message.into(),
            ..Self::default()
        }
    }

    pub fn with_hint(message: impl Into<String>, hint: impl Into<String>) -> Self {
        Self {
            message: message.into(),
            hint: Some(hint.into()),
            ..Self::default()
        }
    }
}

impl From<String> for StructuredError {
    fn from(message: String) -> Self {
        Self::from_message(message)
    }
}

impl From<&str> for StructuredError {
    fn from(message: &str) -> Self {
        Self::from_message(message)
    }
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum BackendSource {
    EnvOverride,
    Embedded,
    Sibling,
    PathLookup,
}

impl BackendSource {
    pub fn as_str(self) -> &'static str {
        match self {
            Self::EnvOverride => "env_override",
            Self::Embedded => "embedded",
            Self::Sibling => "sibling",
            Self::PathLookup => "path",
        }
    }
}
#[derive(Debug)]
pub enum BackendEvent {
    BackendChecked {
        available: bool,
        bin_path: String,
        source: BackendSource,
        extract_error: Option<String>,
        error: Option<String>,
    },
    ClipboardCopied {
        kind: ClipboardCopyKind,
        ok: bool,
        line_count: usize,
        error: Option<String>,
    },
    TextCopied {
        label: String,
        ok: bool,
        error: Option<String>,
    },
    ConfigLoaded(BTreeMap<String, String>),
    ConfigPathLoaded(String),
    SettingsSaved {
        section: String,
        ok: bool,
        message: String,
        detail: String,
        refresh_cloud: bool,
    },
    StatusLoaded {
        provider: Provider,
        generation: u64,
        target_generation: u64,
        status: BoxStatus,
    },
    StatusError {
        provider: Provider,
        generation: u64,
        target_generation: u64,
        error: StructuredError,
    },
    OwnStatusLoaded(OwnStatus),
    OwnStatusError(String),
    StageEvent {
        action_id: u64,
        id: String,
        state: String,
        text: String,
    },
    SessionStageEvent {
        session_id: u64,
        id: String,
        state: String,
        text: String,
    },
    SessionPhaseChanged {
        session_id: u64,
        phase: SessionPhase,
        target: Option<String>,
        text: String,
    },
    SessionFinished {
        session_id: u64,
        ok: bool,
        cancelled: bool,
        message: String,
        error_hint: Option<String>,
        error_recovery: Option<ErrorRecovery>,
    },
    DepsLoaded(Vec<DepStatus>),
    DepsError(String),
    AwsConfigureResult {
        ok: bool,
        message: String,
    },
    PairingStatusLoaded {
        generation: u64,
        status: PairingStatus,
    },
    BootstrapLoaded(BootstrapStatus),
    BootstrapError(StructuredError),
    GcpDiscovered {
        generation: u64,
        discovery: GcpDiscovery,
    },
    GcpDiscoverError {
        generation: u64,
        error: StructuredError,
    },
    AwsDiscovered {
        generation: u64,
        discovery: AwsDiscovery,
    },
    AwsDiscoverError {
        generation: u64,
        error: StructuredError,
    },
    QuotaLoaded {
        provider: Provider,
        generation: u64,
        report: QuotaReport,
    },
    QuotaError {
        provider: Provider,
        generation: u64,
        error: StructuredError,
    },
    AwsSpendLoaded(AwsSpendReport),
    AwsSpendError(StructuredError),
    GcpSpendLoaded(GcpSpendReport),
    GcpSpendError(String),
    LatencyLoaded(LatencyReport),
    LatencyError(StructuredError),
    CredentialsTested {
        provider: Provider,
        ok: bool,
        message: String,
    },
    PreflightCompleted {
        provider: Provider,
        result: Result<PreflightReport, String>,
    },
    UpdateChecked(UpdateInfo),
    UpdateProgress {
        percent: u8,
        downloaded_bytes: u64,
        total_bytes: u64,
        stage: String,
    },
    UpdateApplied {
        ok: bool,
        message: String,
        error_kind: Option<UpdateErrorKind>,
        restart_exe: Option<PathBuf>,
    },
    DepInstallProgress {
        action_id: u64,
        tool_name: String,
        percent: u8,
        stage: String,
    },
    LogLine(String),
    WatchdogLimitsSynced {
        provider: Provider,
        generation: u64,
        ok: bool,
        vm_name: String,
        vm_running: bool,
        message: String,
    },
    WarnEvent {
        action_id: u64,
        message: String,
    },
    ActionFinished {
        action_id: u64,
        ok: bool,
        cancelled: bool,
        message: String,
        error: Option<StructuredError>,
    },
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn own_status_deserializes_live_fields() {
        let json = r#"{
            "provider": "own",
            "host": "gaming-pc.ts.net",
            "resolved_ip": "100.88.12.34",
            "via": "tailscale",
            "transport": "Tailscale",
            "reachable": true,
            "sunshine_ready": true,
            "status": "ONLINE",
            "mac": "AA:BB:CC:DD:EE:FF",
            "mac_configured": true,
            "port": 47989
        }"#;
        let st: OwnStatus = serde_json::from_str(json).expect("valid OwnStatus JSON");
        assert_eq!(st.host, "gaming-pc.ts.net");
        assert_eq!(st.resolved_ip, "100.88.12.34");
        assert_eq!(st.transport, "Tailscale");
        assert!(st.reachable);
        assert!(st.sunshine_ready);
        assert_eq!(st.status, "ONLINE");
        assert!(st.mac_configured);
    }

    #[test]
    fn aws_preset_deserializes_ondemand_and_spot_rates() {
        let json = r#"{
            "machine_type": "g4dn.xlarge",
            "gpu_label": "NVIDIA T4 (16 GB VRAM, 4 vCPU / 16 GB)",
            "gpu_count": 1,
            "est_spot_usd_per_hour": 0.22,
            "est_ondemand_usd_per_hour": 0.74,
            "live_price": true
        }"#;
        let preset: AwsPreset = serde_json::from_str(json).expect("valid AwsPreset JSON");
        assert_eq!(preset.machine_type, "g4dn.xlarge");
        assert!((preset.est_spot_usd_per_hour - 0.22).abs() < 1e-6);
        assert!((preset.est_ondemand_usd_per_hour - 0.74).abs() < 1e-6);
        assert!(preset.live_price);
    }

    #[test]
    fn deserializes_shared_aws_discovery_fixture() {
        let raw = include_str!("../../testdata/fixtures/aws_discovery.json");
        let disc: AwsDiscovery =
            serde_json::from_str(raw).expect("aws_discovery.json should deserialize");

        assert_eq!(disc.regions, vec!["ap-southeast-1", "us-east-1"]);
        assert_eq!(disc.presets.len(), 1);
        assert_eq!(disc.presets[0].machine_type, "g4dn.xlarge");
        assert!((disc.presets[0].est_spot_usd_per_hour - 0.16).abs() < 1e-9);
        assert!(disc.presets[0].live_price);

        assert_eq!(disc.instances.len(), 2);
        assert_eq!(disc.instances[0].name, "cloudrig-spot");
        assert_eq!(disc.instances[0].instance_id, "i-0abc1234567890def");
        assert_eq!(disc.instances[0].status, "RUNNING");
        assert_eq!(disc.instances[0].machine_type, "g4dn.xlarge");
        assert_eq!(disc.instances[0].external_ip, "198.51.100.10");
        assert!(disc.instances[0].spot);

        assert_eq!(disc.instances[1].name, "i-0fed0987654321cba");
        assert_eq!(disc.instances[1].status, "STOPPED");
        assert!(!disc.instances[1].spot);

        assert_eq!(disc.disks.len(), 1);
        assert_eq!(disc.disks[0].size_gb, "100");
        assert!((disc.usd_to_myr - 4.45).abs() < 1e-9);
    }

    #[test]
    fn deserializes_shared_gcp_quota_report_fixture() {
        let raw = include_str!("../../testdata/fixtures/gcp_quota_report.json");
        let rep: QuotaReport =
            serde_json::from_str(raw).expect("gcp_quota_report.json should deserialize");

        assert!(rep.all_ok);
        assert_eq!(
            rep.console_url,
            "https://console.cloud.google.com/iam-admin/quotas?project=demo-proj"
        );
        assert_eq!(rep.quotas.len(), 2);
        assert_eq!(rep.quotas[0].metric, "GPUS_ALL_REGIONS");
        assert_eq!(rep.quotas[0].scope, "global");
        assert!((rep.quotas[0].limit - 2.0).abs() < 1e-9);
        assert!((rep.quotas[0].usage - 1.0).abs() < 1e-9);
        assert!(rep.quotas[0].ok);
        assert_eq!(rep.quotas[1].metric, "PREEMPTIBLE_NVIDIA_T4_GPUS");
        assert!(rep.quotas[1].ok);
    }

    #[test]
    fn deserializes_shared_aws_quota_report_fixture() {
        let raw = include_str!("../../testdata/fixtures/aws_quota_report.json");
        let rep: QuotaReport =
            serde_json::from_str(raw).expect("aws_quota_report.json should deserialize");

        assert!(rep.all_ok);
        assert_eq!(
            rep.console_url,
            "https://ap-southeast-1.console.aws.amazon.com/servicequotas/home/services/ec2/quotas/L-3819A6DF"
        );
        assert_eq!(rep.quotas.len(), 2);
        assert_eq!(rep.quotas[0].code, "L-3819A6DF");
        assert_eq!(rep.quotas[0].name, "All G and VT Spot Instance Requests");
        assert!(rep.quotas[0].scope.is_empty());
        assert!((rep.quotas[0].limit - 4.0).abs() < 1e-9);
        assert_eq!(rep.quotas[0].unit, "vCPU");
        assert!(rep.quotas[0].ok);

        assert_eq!(rep.quotas[1].code, "L-DB2E81BA");
        assert_eq!(rep.quotas[1].name, "Running On-Demand G and VT instances");
        assert!(rep.quotas[1].scope.is_empty());
        assert!((rep.quotas[1].limit - 0.0).abs() < 1e-9);
        assert_eq!(rep.quotas[1].unit, "vCPU");
        assert!(!rep.quotas[1].ok);
    }

    #[test]
    fn deserializes_shared_bootstrap_status_failed_fixture() {
        let raw = include_str!("../../testdata/fixtures/bootstrap_status_failed.json");
        let bs: BootstrapStatus =
            serde_json::from_str(raw).expect("bootstrap_status_failed.json should deserialize");

        assert!(!bs.ready);
        assert!(bs.failed);
        assert_eq!(bs.last_lines.len(), 2);
        assert!(bs.last_lines[1].contains("Bootstrap failed"));
    }

    #[test]
    fn bootstrap_status_defaults_failed_to_false_when_omitted() {
        let raw = r#"{"ready":true,"lines":["[cloudrig] Bootstrap complete"]}"#;
        let bs: BootstrapStatus =
            serde_json::from_str(raw).expect("legacy BootstrapStatus JSON should deserialize");
        assert!(bs.ready);
        assert!(!bs.failed);
        assert_eq!(bs.last_lines, vec!["[cloudrig] Bootstrap complete"]);
    }

    #[test]
    fn deserializes_shared_ndjson_events_fixture() {
        let raw = include_str!("../../testdata/fixtures/ndjson_events.jsonl");
        let events: Vec<NdjsonEvent> = raw
            .lines()
            .filter(|l| !l.trim().is_empty())
            .map(|l| serde_json::from_str(l).expect("ndjson event line should deserialize"))
            .collect();

        assert_eq!(events.len(), 5);
        assert_eq!(events[0].t, "step");
        assert_eq!(events[0].state, "running");
        assert_eq!(events[0].text, "Starting GCP VM...");
        assert_eq!(events[1].t, "step");
        assert_eq!(events[1].state, "ok");
        assert_eq!(events[2].t, "warn");
        assert_eq!(events[2].code, "GPU_QUOTA_EXCEEDED");
        assert_eq!(events[2].category, "quota");
        assert!(events[2].hint.contains("Check Live GPU Quotas"));
        assert_eq!(events[2].recovery, "check_quota");
        assert_eq!(events[3].t, "error");
        assert!(events[3].code.is_empty());
        assert!(events[3].hint.is_empty());
        assert_eq!(events[4].t, "end");
    }

    #[test]
    fn deserializes_null_slices_as_empty_vecs() {
        let raw =
            r#"{"regions":null,"presets":null,"instances":null,"disks":null,"warnings":null}"#;
        let disc: AwsDiscovery =
            serde_json::from_str(raw).expect("null slices should default to empty vecs");
        assert!(disc.regions.is_empty());
        assert!(disc.presets.is_empty());
        assert!(disc.instances.is_empty());
        assert!(disc.disks.is_empty());
        assert!(disc.warnings.is_empty());
    }

    #[test]
    fn gcp_preset_ignores_backend_gpu_count_label_and_zones() {
        let raw = r#"{
            "machine_type": "g2-standard-4",
            "gpu_type": "nvidia-l4",
            "gpu_label": "NVIDIA L4",
            "built_in_gpu": true,
            "gpu_count": 1.0,
            "gpu_count_label": "1",
            "max_gpu_count": 1,
            "gpu_spot_usd_per_hour": 0.25,
            "est_spot_usd_per_hour": 0.35,
            "est_ondemand_usd_per_hour": 0.85,
            "live_price": true,
            "zones": ["asia-southeast1-a", "asia-southeast1-b"]
        }"#;

        let preset: GcpPreset = serde_json::from_str(raw).expect("GcpPreset should deserialize");
        assert_eq!(preset.machine_type, "g2-standard-4");
        assert_eq!(preset.gpu_type, "nvidia-l4");
        assert_eq!(preset.gpu_label, "NVIDIA L4");
        assert!(preset.built_in_gpu);
        assert_eq!(preset.gpu_count, 1.0);
        assert_eq!(preset.max_gpu_count, 1);
        assert!(preset.live_price);
        assert!(preset.effective_built_in());
        assert_eq!(preset.effective_gpu_count(), 1.0);
        assert_eq!(preset.effective_max_gpu_count(), 1);
    }

    #[test]
    fn quota_report_ignores_backend_provider_field() {
        let raw = r#"{
            "provider": "gcp",
            "all_ok": true,
            "console_url": "https://console.cloud.google.com/iam-admin/quotas",
            "warnings": ["Heads up"],
            "quotas": [
                {
                    "metric": "NVIDIA_L4_GPUS",
                    "code": "L4",
                    "name": "NVIDIA L4 GPUs",
                    "scope": "asia-southeast1",
                    "unit": "GPUs",
                    "limit": 4.0,
                    "usage": 1.0,
                    "ok": true,
                    "note": ""
                }
            ]
        }"#;

        let report: QuotaReport =
            serde_json::from_str(raw).expect("QuotaReport should deserialize");
        assert!(report.all_ok);
        assert_eq!(
            report.console_url,
            "https://console.cloud.google.com/iam-admin/quotas"
        );
        assert_eq!(report.warnings, vec!["Heads up"]);
        assert_eq!(report.quotas.len(), 1);
        assert_eq!(report.quotas[0].metric, "NVIDIA_L4_GPUS");
        assert!(report.quotas[0].ok);
    }

    #[test]
    fn provider_from_env_parses_aws_case_insensitively_and_defaults_to_gcp() {
        assert_eq!(Provider::from_env("aws"), Provider::Aws);
        assert_eq!(Provider::from_env("AWS"), Provider::Aws);
        assert_eq!(Provider::from_env("  AwS  "), Provider::Aws);
        assert_eq!(Provider::from_env("gcp"), Provider::Gcp);
        assert_eq!(Provider::from_env("GCP"), Provider::Gcp);
        assert_eq!(Provider::from_env(""), Provider::Gcp);
        assert_eq!(Provider::from_env("azure"), Provider::Gcp);
    }

    #[test]
    fn discovery_sync_status_defaults_cleanly_for_legacy_and_typed_json() {
        let legacy_gcp: GcpDiscovery =
            serde_json::from_str(r#"{"zones":["asia-southeast1-a"],"warnings":[]}"#)
                .expect("legacy GCP JSON without sync_status should deserialize");
        assert_eq!(legacy_gcp.effective_sync_status(), "ok");

        let legacy_warn_gcp: GcpDiscovery =
            serde_json::from_str(r#"{"warnings":["live pricing: 403"]}"#)
                .expect("legacy GCP JSON with warnings should deserialize");
        assert_eq!(legacy_warn_gcp.effective_sync_status(), "partial");

        let failed_gcp: GcpDiscovery = serde_json::from_str(
            r#"{"sync_status":"failed","fatal_error":"oauth2: token expired"}"#,
        )
        .expect("typed failed GCP JSON should deserialize");
        assert_eq!(failed_gcp.effective_sync_status(), "failed");
        assert_eq!(failed_gcp.fatal_error, "oauth2: token expired");

        let partial_aws: AwsDiscovery = serde_json::from_str(
            r#"{"sync_status":"partial","warnings":["instances: AccessDenied"]}"#,
        )
        .expect("typed partial AWS JSON should deserialize");
        assert_eq!(partial_aws.effective_sync_status(), "partial");
    }

    #[test]
    fn provider_and_currency_conversions() {
        assert_eq!(Provider::Gcp.as_str(), "gcp");
        assert_eq!(Provider::Aws.as_str(), "aws");
        assert_eq!(Provider::Gcp.short_label(), "GCP");
        assert_eq!(Provider::Aws.short_label(), "AWS");
        assert_eq!(Provider::Gcp.to_index(), 0);
        assert_eq!(Provider::Aws.to_index(), 1);

        assert_eq!(Provider::from_index(0), Provider::Gcp);
        assert_eq!(Provider::from_index(1), Provider::Aws);
        assert_eq!(Provider::from_index(-1), Provider::Gcp);
        assert_eq!(Provider::from_index(2), Provider::Gcp);

        assert_eq!(Currency::from_index(0), Currency::Myr);
        assert_eq!(Currency::from_index(1), Currency::Usd);
        assert_eq!(Currency::from_index(-1), Currency::Myr);
        assert_eq!(Currency::from_index(99), Currency::Myr);
    }

    #[test]
    fn gcp_preset_gpu_helpers_cover_builtin_and_fallback_branches() {
        let explicit_builtin = GcpPreset {
            machine_type: "n1-standard-4".to_string(),
            built_in_gpu: true,
            gpu_count: 2.0,
            max_gpu_count: 8,
            ..Default::default()
        };
        assert!(explicit_builtin.effective_built_in());
        assert_eq!(explicit_builtin.effective_gpu_count(), 2.0);
        assert_eq!(explicit_builtin.effective_max_gpu_count(), 2);

        for mt in [
            "g2-standard-4",
            "G2-standard-8",
            "g4-standard-4",
            "a2-highgpu-1g",
            "a3-highgpu-8g",
            "a4-highgpu-8g",
        ] {
            let inferred = GcpPreset {
                machine_type: mt.to_string(),
                built_in_gpu: false,
                gpu_count: 1.5,
                max_gpu_count: 16,
                ..Default::default()
            };
            assert!(
                inferred.effective_built_in(),
                "expected {mt} to be inferred as built-in GPU"
            );
            assert_eq!(inferred.effective_gpu_count(), 1.5);
            assert_eq!(inferred.effective_max_gpu_count(), 2);
        }

        let builtin_zero_gpu = GcpPreset {
            machine_type: "g2-standard-4".to_string(),
            built_in_gpu: false,
            gpu_count: 0.0,
            max_gpu_count: 0,
            ..Default::default()
        };
        assert_eq!(builtin_zero_gpu.effective_gpu_count(), 1.0);
        assert_eq!(builtin_zero_gpu.effective_max_gpu_count(), 1);

        let attachable = GcpPreset {
            machine_type: "n1-standard-4".to_string(),
            built_in_gpu: false,
            gpu_count: -1.0,
            max_gpu_count: 4,
            ..Default::default()
        };
        assert!(!attachable.effective_built_in());
        assert_eq!(attachable.effective_gpu_count(), 1.0);
        assert_eq!(attachable.effective_max_gpu_count(), 4);

        let attachable_zero_max = GcpPreset {
            machine_type: "n1-standard-4".to_string(),
            built_in_gpu: false,
            gpu_count: 0.0,
            max_gpu_count: 0,
            ..Default::default()
        };
        assert_eq!(attachable_zero_max.effective_max_gpu_count(), 1);

        let empty: GcpPreset = serde_json::from_str("{}").expect("empty GcpPreset");
        assert!(empty.machine_type.is_empty());
        assert!(!empty.built_in_gpu);
        assert_eq!(empty.gpu_count, 0.0);
        assert_eq!(empty.max_gpu_count, 0);
        assert!(!empty.live_price);
    }

    #[test]
    fn box_status_deserializes_full_alias_defaults_and_extra_fields() {
        let full = r#"{
            "exists": true,
            "name": "cloudrig-vm",
            "instance_id": "i-0123456789abcdef0",
            "state": "RUNNING",
            "machine_type": "g2-standard-4",
            "zone": "asia-southeast1-b",
            "region": "asia-southeast1",
            "external_ip": "203.0.113.10",
            "tailscale_ip": "100.64.0.1",
            "sunshine_ready": true,
            "est_hourly_usd": 0.42,
            "last_start_time": "2026-01-01T00:00:00Z",
            "unknown_extra": "ignored"
        }"#;
        let status: BoxStatus = serde_json::from_str(full).expect("full BoxStatus");
        assert!(status.exists);
        assert_eq!(status.name, "cloudrig-vm");
        assert_eq!(status.instance_id, "i-0123456789abcdef0");
        assert_eq!(status.state, "RUNNING");
        assert_eq!(status.machine_type, "g2-standard-4");
        assert_eq!(status.zone, "asia-southeast1-b");
        assert_eq!(status.region, "asia-southeast1");
        assert_eq!(status.external_ip, "203.0.113.10");
        assert_eq!(status.tailscale_ip, "100.64.0.1");
        assert!(status.sunshine_ready);
        assert!((status.est_hourly_usd - 0.42).abs() < 1e-9);
        assert_eq!(status.last_start_time, "2026-01-01T00:00:00Z");

        let aliased: BoxStatus = serde_json::from_str(r#"{"status":"TERMINATED","name":"rig-1"}"#)
            .expect("aliased BoxStatus");
        assert_eq!(aliased.state, "TERMINATED");
        assert_eq!(aliased.name, "rig-1");

        let empty: BoxStatus = serde_json::from_str("{}").expect("empty BoxStatus");
        assert!(!empty.exists);
        assert!(empty.name.is_empty());
        assert!(empty.instance_id.is_empty());
        assert!(empty.state.is_empty());
        assert!(!empty.sunshine_ready);
        assert_eq!(empty.est_hourly_usd, 0.0);
    }

    #[test]
    fn bootstrap_status_deserializes_alias_null_and_defaults() {
        let full: BootstrapStatus =
            serde_json::from_str(r#"{"ready":true,"last_lines":["line 1","line 2"],"extra":123}"#)
                .expect("full BootstrapStatus");
        assert!(full.ready);
        assert_eq!(full.last_lines, vec!["line 1", "line 2"]);

        let aliased: BootstrapStatus =
            serde_json::from_str(r#"{"ready":false,"lines":["booting"]}"#)
                .expect("aliased BootstrapStatus");
        assert!(!aliased.ready);
        assert_eq!(aliased.last_lines, vec!["booting"]);

        let null_last_lines: BootstrapStatus =
            serde_json::from_str(r#"{"ready":true,"last_lines":null}"#).expect("null last_lines");
        assert!(null_last_lines.last_lines.is_empty());

        let null_alias: BootstrapStatus =
            serde_json::from_str(r#"{"ready":false,"lines":null}"#).expect("null lines alias");
        assert!(null_alias.last_lines.is_empty());

        let empty: BootstrapStatus = serde_json::from_str("{}").expect("empty BootstrapStatus");
        assert!(!empty.ready);
        assert!(empty.last_lines.is_empty());
    }

    #[test]
    fn dep_snapshot_vm_firewall_schedule_and_disk_structs_deserialize() {
        let dep: DepStatus = serde_json::from_str(
            r#"{
                "name": "gcloud",
                "installed": true,
                "broken": false,
                "error": "",
                "path": "/usr/bin/gcloud",
                "required_for": "gcp",
                "extra": true
            }"#,
        )
        .expect("full DepStatus");
        assert_eq!(dep.name, "gcloud");
        assert!(dep.installed);
        assert!(!dep.broken);
        assert_eq!(dep.path, "/usr/bin/gcloud");
        assert_eq!(dep.required_for, "gcp");
        let dep_empty: DepStatus = serde_json::from_str("{}").expect("empty DepStatus");
        assert!(dep_empty.name.is_empty());
        assert!(!dep_empty.installed);

        let snap: SnapshotInfo = serde_json::from_str(
            r#"{
                "name": "snap-1",
                "status": "READY",
                "disk_size_gb": "150",
                "created_at": "2026-01-02T03:04:05Z",
                "extra": 1
            }"#,
        )
        .expect("full SnapshotInfo");
        assert_eq!(snap.name, "snap-1");
        assert_eq!(snap.status, "READY");
        assert_eq!(snap.disk_size_gb, "150");
        assert_eq!(snap.created_at, "2026-01-02T03:04:05Z");
        let snap_empty: SnapshotInfo = serde_json::from_str("{}").expect("empty SnapshotInfo");
        assert!(snap_empty.name.is_empty());

        let vm: CloudVmInfo = serde_json::from_str(
            r#"{
                "name": "rig-a",
                "zone": "asia-southeast1-b",
                "instance_id": "12345",
                "status": "RUNNING",
                "machine_type": "g2-standard-4",
                "gpu_type": "nvidia-l4",
                "external_ip": "198.51.100.2",
                "spot": true,
                "extra": "ignored"
            }"#,
        )
        .expect("full CloudVmInfo");
        assert_eq!(vm.name, "rig-a");
        assert_eq!(vm.zone, "asia-southeast1-b");
        assert_eq!(vm.instance_id, "12345");
        assert_eq!(vm.status, "RUNNING");
        assert_eq!(vm.machine_type, "g2-standard-4");
        assert_eq!(vm.gpu_type, "nvidia-l4");
        assert_eq!(vm.external_ip, "198.51.100.2");
        assert!(vm.spot);
        let vm_empty: CloudVmInfo = serde_json::from_str("{}").expect("empty CloudVmInfo");
        assert!(vm_empty.name.is_empty());
        assert!(!vm_empty.spot);

        let fw: FirewallInfo = serde_json::from_str(
            r#"{"name":"allow-sunshine","network":"default","ports":"udp:47998-48000","extra":0}"#,
        )
        .expect("full FirewallInfo");
        assert_eq!(fw.name, "allow-sunshine");
        assert_eq!(fw.network, "default");
        assert_eq!(fw.ports, "udp:47998-48000");
        let fw_empty: FirewallInfo = serde_json::from_str("{}").expect("empty FirewallInfo");
        assert!(fw_empty.name.is_empty());

        let sched: ScheduleInfo = serde_json::from_str(
            r#"{
                "name": "rig-daily-stop",
                "region": "asia-southeast1",
                "schedule": "0 3 * * *",
                "time_zone": "Asia/Kuala_Lumpur",
                "extra": []
            }"#,
        )
        .expect("full ScheduleInfo");
        assert_eq!(sched.name, "rig-daily-stop");
        assert_eq!(sched.region, "asia-southeast1");
        assert_eq!(sched.schedule, "0 3 * * *");
        assert_eq!(sched.time_zone, "Asia/Kuala_Lumpur");
        let sched_empty: ScheduleInfo = serde_json::from_str("{}").expect("empty ScheduleInfo");
        assert!(sched_empty.name.is_empty());

        let gcp_disk: GcpDiskInfo = serde_json::from_str(
            r#"{
                "name": "boot-disk",
                "zone": "asia-southeast1-b",
                "size_gb": "200",
                "type": "pd-ssd",
                "status": "READY",
                "in_use": true,
                "extra": "x"
            }"#,
        )
        .expect("full GcpDiskInfo");
        assert_eq!(gcp_disk.name, "boot-disk");
        assert_eq!(gcp_disk.zone, "asia-southeast1-b");
        assert_eq!(gcp_disk.size_gb, "200");
        assert_eq!(gcp_disk.r#type, "pd-ssd");
        assert_eq!(gcp_disk.status, "READY");
        assert!(gcp_disk.in_use);
        let gcp_disk_empty: GcpDiskInfo = serde_json::from_str("{}").expect("empty GcpDiskInfo");
        assert!(gcp_disk_empty.r#type.is_empty());
        assert!(!gcp_disk_empty.in_use);

        let aws_disk: AwsDiskInfo = serde_json::from_str(
            r#"{
                "name": "vol-1234",
                "size_gb": "100",
                "type": "gp3",
                "status": "in-use",
                "extra": "y"
            }"#,
        )
        .expect("full AwsDiskInfo");
        assert_eq!(aws_disk.name, "vol-1234");
        assert_eq!(aws_disk.size_gb, "100");
        assert_eq!(aws_disk.r#type, "gp3");
        assert_eq!(aws_disk.status, "in-use");
        let aws_disk_empty: AwsDiskInfo = serde_json::from_str("{}").expect("empty AwsDiskInfo");
        assert!(aws_disk_empty.r#type.is_empty());
    }

    #[test]
    fn gcp_discovery_deserializes_full_null_slices_and_defaults() {
        let full = r#"{
            "zones": ["asia-southeast1-b"],
            "presets": [{"machine_type": "g2-standard-4", "gpu_type": "nvidia-l4"}],
            "instances": [{"name": "vm-1", "zone": "asia-southeast1-b"}],
            "disks": [{"name": "disk-1", "type": "pd-balanced"}],
            "snapshots": [{"name": "snap-1"}],
            "firewalls": [{"name": "fw-1"}],
            "schedules": [{"name": "sched-1"}],
            "usd_to_myr": 4.5,
            "warnings": ["quota low"],
            "extra_field": "ignored"
        }"#;
        let disc: GcpDiscovery = serde_json::from_str(full).expect("full GcpDiscovery");
        assert_eq!(disc.zones, vec!["asia-southeast1-b"]);
        assert_eq!(disc.presets.len(), 1);
        assert_eq!(disc.instances.len(), 1);
        assert_eq!(disc.disks.len(), 1);
        assert_eq!(disc.disks[0].r#type, "pd-balanced");
        assert_eq!(disc.snapshots.len(), 1);
        assert_eq!(disc.firewalls.len(), 1);
        assert_eq!(disc.schedules.len(), 1);
        assert!((disc.usd_to_myr - 4.5).abs() < 1e-9);
        assert_eq!(disc.warnings, vec!["quota low"]);

        let nulls = r#"{
            "zones": null,
            "presets": null,
            "instances": null,
            "disks": null,
            "snapshots": null,
            "firewalls": null,
            "schedules": null,
            "warnings": null
        }"#;
        let null_disc: GcpDiscovery =
            serde_json::from_str(nulls).expect("null slices in GcpDiscovery");
        assert!(null_disc.zones.is_empty());
        assert!(null_disc.presets.is_empty());
        assert!(null_disc.instances.is_empty());
        assert!(null_disc.disks.is_empty());
        assert!(null_disc.snapshots.is_empty());
        assert!(null_disc.firewalls.is_empty());
        assert!(null_disc.schedules.is_empty());
        assert!(null_disc.warnings.is_empty());

        let empty: GcpDiscovery = serde_json::from_str("{}").expect("empty GcpDiscovery");
        assert!(empty.zones.is_empty());
        assert_eq!(empty.usd_to_myr, 0.0);
    }

    #[test]
    fn aws_discovery_preset_quota_spend_latency_and_ndjson_deserialization() {
        let aws_preset_empty: AwsPreset = serde_json::from_str("{}").expect("empty AwsPreset");
        assert!(aws_preset_empty.machine_type.is_empty());
        assert_eq!(aws_preset_empty.gpu_count, 0);
        assert!(!aws_preset_empty.live_price);

        let aws_disc_empty: AwsDiscovery =
            serde_json::from_str(r#"{"extra":true}"#).expect("empty AwsDiscovery");
        assert!(aws_disc_empty.regions.is_empty());
        assert!(aws_disc_empty.presets.is_empty());
        assert!(aws_disc_empty.instances.is_empty());
        assert!(aws_disc_empty.disks.is_empty());
        assert!(aws_disc_empty.warnings.is_empty());

        let quota_item: QuotaItem = serde_json::from_str(
            r#"{
                "metric": "NVIDIA_L4_GPUS",
                "code": "L4",
                "name": "L4 GPUs",
                "scope": "asia-southeast1",
                "unit": "GPUs",
                "limit": 4.0,
                "usage": 1.0,
                "ok": true,
                "note": "sufficient",
                "extra": 1
            }"#,
        )
        .expect("full QuotaItem");
        assert_eq!(quota_item.code, "L4");
        assert_eq!(quota_item.name, "L4 GPUs");
        assert_eq!(quota_item.unit, "GPUs");
        assert_eq!(quota_item.note, "sufficient");
        let quota_item_empty: QuotaItem = serde_json::from_str("{}").expect("empty QuotaItem");
        assert!(quota_item_empty.metric.is_empty());
        assert!(!quota_item_empty.ok);

        let quota_nulls: QuotaReport =
            serde_json::from_str(r#"{"warnings":null,"quotas":null}"#).expect("null QuotaReport");
        assert!(quota_nulls.warnings.is_empty());
        assert!(quota_nulls.quotas.is_empty());
        let quota_empty: QuotaReport = serde_json::from_str("{}").expect("empty QuotaReport");
        assert!(!quota_empty.all_ok);
        assert!(quota_empty.console_url.is_empty());

        let spend: AwsSpendReport = serde_json::from_str(
            r#"{
                "period_start": "2026-01-01",
                "period_end": "2026-01-31",
                "total_usd": 12.34,
                "total_myr": 54.91,
                "fx_rate": 4.45,
                "available": true,
                "note": "estimated",
                "console_url": "https://console.aws.amazon.com/billing",
                "extra": "ignored"
            }"#,
        )
        .expect("full AwsSpendReport");
        assert_eq!(spend.period_start, "2026-01-01");
        assert_eq!(spend.period_end, "2026-01-31");
        assert!((spend.total_usd - 12.34).abs() < 1e-9);
        assert!((spend.total_myr - 54.91).abs() < 1e-9);
        assert!((spend.fx_rate - 4.45).abs() < 1e-9);
        assert!(spend.available);
        assert_eq!(spend.note, "estimated");
        assert_eq!(spend.console_url, "https://console.aws.amazon.com/billing");
        let spend_empty: AwsSpendReport = serde_json::from_str("{}").expect("empty AwsSpendReport");
        assert!(!spend_empty.available);
        assert_eq!(spend_empty.total_usd, 0.0);

        let rl: RegionLatency = serde_json::from_str(
            r#"{
                "region": "asia-southeast1",
                "endpoint": "https://asia-southeast1.example",
                "reachable": true,
                "median_ms": 19,
                "error": "",
                "extra": 42
            }"#,
        )
        .expect("full RegionLatency");
        assert_eq!(rl.region, "asia-southeast1");
        assert!(rl.reachable);
        assert_eq!(rl.median_ms, 19);
        let rl_empty: RegionLatency = serde_json::from_str("{}").expect("empty RegionLatency");
        assert!(rl_empty.region.is_empty());
        assert!(!rl_empty.reachable);
        assert_eq!(rl_empty.median_ms, 0);

        let latency: LatencyReport = serde_json::from_str(
            r#"{
                "provider": "gcp",
                "recommended_region": "asia-southeast1",
                "recommended_ms": 19,
                "duration_ms": 420,
                "regions": [{"region": "asia-southeast1", "reachable": true, "median_ms": 19}],
                "extra": "ignored"
            }"#,
        )
        .expect("full LatencyReport");
        assert_eq!(latency.provider, "gcp");
        assert_eq!(latency.recommended_region, "asia-southeast1");
        assert_eq!(latency.recommended_ms, 19);
        assert_eq!(latency.duration_ms, 420);
        assert_eq!(latency.regions.len(), 1);
        assert_eq!(latency.regions[0].region, "asia-southeast1");

        let latency_null: LatencyReport =
            serde_json::from_str(r#"{"regions":null}"#).expect("null regions LatencyReport");
        assert!(latency_null.regions.is_empty());
        let latency_empty: LatencyReport = serde_json::from_str("{}").expect("empty LatencyReport");
        assert!(latency_empty.provider.is_empty());
        assert!(latency_empty.regions.is_empty());

        let ndjson_empty: NdjsonEvent =
            serde_json::from_str(r#"{"extra":"ignored"}"#).expect("empty NdjsonEvent");
        assert!(ndjson_empty.t.is_empty());
        assert!(ndjson_empty.id.is_empty());
        assert!(ndjson_empty.state.is_empty());
        assert!(ndjson_empty.text.is_empty());
    }

    #[test]
    fn built_in_gpu_machine_type_matches_prefixes_case_and_whitespace() {
        for mt in [
            "g2-standard-4",
            "g4-standard-48",
            "a2-highgpu-1g",
            "a3-highgpu-8g",
            "a4-highgpu-8g",
            "G2-STANDARD-8",
            "  a3-megagpu-8g\t",
            "\nA4-HighGpu-8g ",
        ] {
            assert!(
                is_built_in_gpu_machine_type(mt),
                "expected match for {mt:?}"
            );
        }
        for mt in [
            "",
            "   ",
            "n1-standard-4",
            "n2-standard-8",
            "g2standard-4",
            "g4dn.xlarge",
        ] {
            assert!(
                !is_built_in_gpu_machine_type(mt),
                "unexpected match for {mt:?}"
            );
        }
        let preset_by_prefix = GcpPreset {
            machine_type: "  G2-standard-4 ".into(),
            built_in_gpu: false,
            ..Default::default()
        };
        assert!(preset_by_prefix.effective_built_in());
        let preset_by_flag = GcpPreset {
            machine_type: "n1-standard-4".into(),
            built_in_gpu: true,
            ..Default::default()
        };
        assert!(preset_by_flag.effective_built_in());
    }

    #[test]
    fn bootstrap_status_deserializes_failed_flag_and_defaults_false() {
        let failed_raw = r#"{
            "ready": false,
            "failed": true,
            "last_lines": ["Installing NVIDIA driver...", "ERROR: driver install failed"]
        }"#;
        let failed_status: BootstrapStatus =
            serde_json::from_str(failed_raw).expect("failed BootstrapStatus should deserialize");
        assert!(!failed_status.ready);
        assert!(failed_status.failed);
        assert_eq!(
            failed_status.last_lines,
            vec![
                "Installing NVIDIA driver...",
                "ERROR: driver install failed"
            ]
        );

        let omitted_raw = r#"{"ready": true, "last_lines": ["__READY__"]}"#;
        let ready_status: BootstrapStatus =
            serde_json::from_str(omitted_raw).expect("ready BootstrapStatus should deserialize");
        assert!(ready_status.ready);
        assert!(!ready_status.failed);
        assert_eq!(ready_status.last_lines, vec!["__READY__"]);
    }

    #[test]
    fn bootstrap_status_deserializes_legacy_and_structured_json() {
        let legacy = r#"{"host":"100.64.0.1","ready":true,"lines":["line 1","line 2"]}"#;
        let parsed_legacy: BootstrapStatus =
            serde_json::from_str(legacy).expect("legacy BootstrapStatus should deserialize");
        assert!(parsed_legacy.ready);
        assert!(!parsed_legacy.failed);
        assert!(parsed_legacy.stages.is_empty());
        assert_eq!(parsed_legacy.last_lines, vec!["line 1", "line 2"]);

        let structured = r#"{
            "host": "34.1.2.3",
            "ready": false,
            "failed": true,
            "overall_state": "failed",
            "source": "GCP Serial",
            "failed_stage": "Stage 6 of 8 failed: Sunshine Streaming Server",
            "failure_reason": "Download failed for sunshine (HTTP 503).",
            "recovery_hint": "Check network connectivity.",
            "stages": [
                {"id": "tailscale", "name": "Tailscale VPN", "index": 1, "total": 8, "state": "ok", "message": "Connected"},
                {"id": "sunshine", "name": "Sunshine Streaming Server", "index": 6, "total": 8, "state": "failed", "message": "HTTP 503"}
            ],
            "lines": ["[cloudrig] Bootstrap failed"]
        }"#;
        let parsed: BootstrapStatus = serde_json::from_str(structured)
            .expect("structured BootstrapStatus should deserialize");
        assert!(!parsed.ready);
        assert!(parsed.failed);
        assert_eq!(parsed.overall_state, "failed");
        assert_eq!(parsed.source, "GCP Serial");
        assert_eq!(
            parsed.failed_stage,
            "Stage 6 of 8 failed: Sunshine Streaming Server"
        );
        assert_eq!(parsed.stages.len(), 2);
        assert_eq!(parsed.stages[1].state, "failed");
        assert_eq!(parsed.last_lines, vec!["[cloudrig] Bootstrap failed"]);
    }
}
