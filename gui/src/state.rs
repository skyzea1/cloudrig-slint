use serde::{Deserialize, Deserializer};
use std::collections::BTreeMap;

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
    pub est_hourly_usd: f64,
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
pub struct BootstrapStatus {
    #[serde(default)]
    pub ready: bool,
    #[serde(default, alias = "lines", deserialize_with = "deserialize_null_default")]
    pub last_lines: Vec<String>,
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
    pub created_at: String,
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
    pub gpu_count: i32,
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

impl GcpPreset {
    pub fn effective_built_in(&self) -> bool {
        if self.built_in_gpu {
            return true;
        }
        let mt = self.machine_type.to_ascii_lowercase();
        mt.starts_with("g2-") || mt.starts_with("a2-") || mt.starts_with("a3-")
    }

    pub fn effective_gpu_count(&self) -> i32 {
        if self.gpu_count > 0 {
            return self.gpu_count;
        }
        let mt = self.machine_type.to_ascii_lowercase();
        if mt.starts_with("g2-standard-96") || mt.ends_with("-8g") {
            8
        } else if mt.starts_with("g2-standard-48") || mt.ends_with("-4g") {
            4
        } else if mt.starts_with("g2-standard-24") || mt.ends_with("-2g") {
            2
        } else {
            1
        }
    }

    pub fn effective_max_gpu_count(&self) -> i32 {
        if self.effective_built_in() {
            return self.effective_gpu_count();
        }
        if self.max_gpu_count > 0 {
            return self.max_gpu_count;
        }
        match self.gpu_type.to_ascii_lowercase().as_str() {
            "nvidia-tesla-t4" | "nvidia-tesla-p4" | "nvidia-tesla-p100" => 4,
            "nvidia-l4" | "nvidia-tesla-v100" | "nvidia-tesla-a100" | "nvidia-a100-80gb" | "nvidia-h100-80gb" => 8,
            _ => 4,
        }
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
}

#[derive(Debug, Clone, Default, Deserialize)]
pub struct GcpDiscovery {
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
    #[serde(default, deserialize_with = "deserialize_null_default")]
    pub warnings: Vec<String>,
}

#[derive(Debug, Clone, Default, Deserialize)]
pub struct AwsPreset {
    #[serde(default)]
    pub machine_type: String,
    #[serde(default)]
    pub gpu_label: String,
    #[serde(default)]
    pub est_spot_usd_per_hour: f64,
    #[serde(default)]
    pub live_price: bool,
}

#[derive(Debug, Clone, Default, Deserialize)]
pub struct AwsDiskInfo {
    #[serde(default)]
    pub name: String,
    #[serde(default)]
    pub size_gb: String,
    #[serde(default)]
    pub r#type: String,
    #[serde(default)]
    pub status: String,
}

#[derive(Debug, Clone, Default, Deserialize)]
pub struct AwsDiscovery {
    #[serde(default, deserialize_with = "deserialize_null_default")]
    pub regions: Vec<String>,
    #[serde(default, deserialize_with = "deserialize_null_default")]
    pub presets: Vec<AwsPreset>,
    #[serde(default, deserialize_with = "deserialize_null_default")]
    pub instances: Vec<CloudVmInfo>,
    #[serde(default, deserialize_with = "deserialize_null_default")]
    pub disks: Vec<AwsDiskInfo>,
    #[serde(default)]
    pub usd_to_myr: f64,
    #[serde(default, deserialize_with = "deserialize_null_default")]
    pub warnings: Vec<String>,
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
    pub provider: String,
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
    pub available: bool,
    #[serde(default)]
    pub note: String,
    #[serde(default)]
    pub console_url: String,
}

#[derive(Debug, Clone, Default)]
pub struct UpdateInfo {
    pub latest_version: String,
    pub update_available: bool,
    pub release_url: String,
    pub release_notes: String,
    pub asset_api_url: String,
    pub asset_size: u64,
    pub private_hint: Option<String>,
    pub error: Option<String>,
}

#[derive(Debug, Clone, Default, Deserialize)]
pub struct NdjsonEvent {
    #[serde(default)]
    pub t: String,
    #[serde(default)]
    pub state: String,
    #[serde(default)]
    pub text: String,
}

#[derive(Debug)]
pub enum BackendEvent {
    ConfigLoaded(BTreeMap<String, String>),
    ConfigPathLoaded(String),
    SettingsSaved {
        section: String,
        ok: bool,
        message: String,
        detail: String,
        refresh_cloud: bool,
    },
    StatusLoaded(BoxStatus),
    DepsLoaded(Vec<DepStatus>),
    BootstrapLoaded(BootstrapStatus),
    BootstrapError(String),
    SnapshotsLoaded(Vec<SnapshotInfo>),
    GcpDiscovered(GcpDiscovery),
    AwsDiscovered(AwsDiscovery),
    QuotaLoaded(QuotaReport),
    AwsSpendLoaded(AwsSpendReport),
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
        restart_exe: Option<String>,
    },
    DepInstallProgress {
        tool_name: String,
        percent: u8,
        stage: String,
    },
    LogLine(String),
    ActionFinished {
        ok: bool,
        message: String,
        error_hint: Option<String>,
    },
}
