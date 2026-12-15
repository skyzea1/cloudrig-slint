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
    #[serde(
        default,
        alias = "lines",
        deserialize_with = "deserialize_null_default"
    )]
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
    pub gpu_count: f64,
    #[allow(dead_code)]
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
        mt.starts_with("g2-")
            || mt.starts_with("g4-")
            || mt.starts_with("a2-")
            || mt.starts_with("a3-")
            || mt.starts_with("a4-")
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
    #[allow(dead_code)]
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

#[derive(Debug, Clone, Default, Deserialize)]
pub struct RegionLatency {
    #[serde(default)]
    pub region: String,
    #[allow(dead_code)]
    #[serde(default)]
    pub endpoint: String,
    #[serde(default)]
    pub reachable: bool,
    #[serde(default)]
    pub median_ms: i32,
    #[allow(dead_code)]
    #[serde(default)]
    pub error: String,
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

#[derive(Debug, Clone, Default)]
pub struct UpdateInfo {
    pub latest_version: String,
    pub update_available: bool,
    pub release_url: String,
    pub release_notes: String,
    pub asset_name: String,
    pub asset_api_url: String,
    pub asset_size: u64,
    pub checksums_api_url: String,
    pub signature_api_url: String,
    pub private_hint: Option<String>,
    pub error: Option<String>,
}

/// Expected NDJSON stderr event stream version from `cloudrig --contract`.
pub const EXPECTED_EVENTS_VERSION: i32 = 6;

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
    #[allow(dead_code)]
    #[serde(default)]
    pub rc: Option<i32>,
    #[allow(dead_code)]
    #[serde(default)]
    pub ts: String,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub enum ErrorRecovery {
    SpotStockout { exhausted_zones: Vec<String> },
}

#[derive(Debug)]
pub enum BackendEvent {
    BackendChecked {
        available: bool,
        bin_path: String,
        error: Option<String>,
    },
    ClipboardCopied {
        ok: bool,
        line_count: usize,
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
        status: BoxStatus,
    },
    StatusError {
        provider: Provider,
        generation: u64,
        error: String,
    },
    StageEvent {
        action_id: u64,
        id: String,
        state: String,
        text: String,
    },
    DepsLoaded(Vec<DepStatus>),
    BootstrapLoaded(BootstrapStatus),
    BootstrapError(String),
    GcpDiscovered {
        generation: u64,
        discovery: GcpDiscovery,
    },
    GcpDiscoverError {
        generation: u64,
        error: String,
    },
    AwsDiscovered {
        generation: u64,
        discovery: AwsDiscovery,
    },
    AwsDiscoverError {
        generation: u64,
        error: String,
    },
    QuotaLoaded {
        provider: Provider,
        generation: u64,
        report: QuotaReport,
    },
    QuotaError {
        provider: Provider,
        generation: u64,
        error: String,
    },
    AwsSpendLoaded(AwsSpendReport),
    AwsSpendError(String),
    LatencyLoaded(LatencyReport),
    LatencyError(String),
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
        action_id: u64,
        ok: bool,
        cancelled: bool,
        message: String,
        error_hint: Option<String>,
        error_recovery: Option<ErrorRecovery>,
    },
}

#[cfg(test)]
mod tests {
    use super::*;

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
        assert_eq!(events[3].t, "error");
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
}
