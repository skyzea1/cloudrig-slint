use crate::state::{
    AwsDiscovery, AwsSpendReport, BootstrapStatus, BoxStatus, ContractCommand, ContractFlag,
    ContractPayload, DepStatus, GcpDiscovery, LatencyReport, NdjsonEvent, QuotaReport,
    SnapshotInfo, EXPECTED_EVENTS_VERSION,
};
use std::collections::BTreeMap;

fn resolve_command<'a>(cmds: &'a [ContractCommand], path: &[&str]) -> Option<&'a ContractCommand> {
    let (&head, tail) = path.split_first()?;
    for cmd in cmds {
        let leaf = cmd.path.last().map(String::as_str).unwrap_or("");
        if leaf == head || cmd.aliases.iter().any(|a| a == head) {
            if tail.is_empty() {
                return Some(cmd);
            }
            return resolve_command(&cmd.subcommands, tail);
        }
    }
    None
}

fn has_flag(flags: &[ContractFlag], name: &str) -> bool {
    flags
        .iter()
        .any(|f| f.name == name || f.aliases.iter().any(|a| a == name))
}

#[test]
fn golden_contract_manifest_covers_all_gui_commands_and_flags() {
    let raw = include_str!("../../testdata/contract/contract.json");
    let contract: ContractPayload =
        serde_json::from_str(raw).expect("testdata/contract/contract.json must deserialize");

    assert_eq!(contract.events_version, EXPECTED_EVENTS_VERSION);
    assert_eq!(contract.commands.len(), 16);
    assert!(
        has_flag(&contract.global_flags, "--json"),
        "global_flags must include --json"
    );
    assert!(
        has_flag(&contract.global_flags, "--contract"),
        "global_flags must include --contract"
    );
    assert!(
        has_flag(&contract.global_flags, "--version"),
        "global_flags must include --version"
    );

    let event_types: Vec<&str> = contract.events.iter().map(|e| e.r#type.as_str()).collect();
    assert_eq!(event_types, vec!["step", "info", "warn", "error", "end"]);

    // Every CLI command, subcommand, alias, and flag invoked by gui/src/backend.rs
    // and gui/src/controller.rs must be declared in the contract manifest.
    let gui_invocations: &[(&[&str], &[&str], bool)] = &[
        // gui/src/backend.rs
        (&["gcp", "status"], &["--name", "--zone"], true),
        (&["aws", "status"], &["--instance-id"], true),
        (&["gcp", "discover"], &[], true),
        (&["aws", "discover"], &[], true),
        (&["gcp", "quota"], &[], true),
        (&["gcp", "spend"], &[], true),
        (&["aws", "quota"], &[], true),
        (&["aws", "spend"], &[], true),
        (
            &["bootstrap-log"],
            &["--provider", "--name", "--zone", "--instance-id"],
            true,
        ),
        (&["preflight"], &["--provider"], true),
        (&["latency"], &["--provider", "--regions"], true),
        (&["deps"], &[], true),
        (&["moonlight"], &[], true),
        (&["config", "path"], &[], false),
        (&["config", "list"], &["--reveal-secrets"], true),
        (&["config", "set"], &["--stdin"], true),
        // gui/src/controller.rs
        (&["gcp", "create"], &["--on-demand"], true),
        (&["aws", "create"], &["--on-demand"], true),
        (
            &["gcp", "start"],
            &["--name", "--zone", "--override-budget"],
            true,
        ),
        (
            &["aws", "start"],
            &["--instance-id", "--override-budget"],
            true,
        ),
        (
            &["gcp", "open"],
            &["--name", "--zone", "--override-budget"],
            true,
        ),
        (
            &["aws", "open"],
            &["--instance-id", "--override-budget"],
            true,
        ),
        (&["gcp", "stop"], &["--name", "--zone"], true),
        (&["aws", "stop"], &["--instance-id"], true),
        (
            &["gcp", "destroy"],
            &["--include-disks", "--include-snapshots", "--name", "--zone"],
            true,
        ),
        (
            &["aws", "destroy"],
            &["--include-disks", "--instance-id"],
            true,
        ),
        (
            &["gcp", "image", "create"],
            &["--name", "--zone", "--image-name"],
            true,
        ),
        (
            &["gcp", "disk", "resize"],
            &["--games", "--boot", "--name", "--zone"],
            true,
        ),
        (
            &["gcp", "disk", "restore"],
            &["--size", "--name", "--zone"],
            true,
        ),
        (&["gcp", "disk", "delete"], &["--zone"], true),
        (
            &["gcp", "snapshot", "create"],
            &["--name", "--zone", "--disk"],
            true,
        ),
        (&["gcp", "snapshot", "delete"], &[], true),
        (&["aws", "disk", "resize"], &[], true),
        (&["aws", "disk", "delete"], &[], true),
        (&["aws", "snapshot", "create"], &["--description"], true),
        (&["aws", "snapshot", "delete"], &[], true),
        (
            &["gcp", "watchdog"],
            &["--name", "--zone", "--sync-limits"],
            true,
        ),
        (
            &["aws", "watchdog"],
            &["--instance-id", "--sync-limits"],
            true,
        ),
        (&["own", "status"], &[], true),
        (&["own", "wake"], &[], true),
        (&["own", "open"], &[], true),
        (&["own", "pair"], &[], true),
        (
            &["pair"],
            &["--provider", "--name", "--zone", "--instance-id"],
            true,
        ),
        (
            &["pair", "status"],
            &["--provider", "--name", "--zone", "--instance-id"],
            true,
        ),
    ];

    for (path, flags, expect_json) in gui_invocations {
        let cmd = resolve_command(&contract.commands, path)
            .unwrap_or_else(|| panic!("GUI command {path:?} missing from contract.json"));
        assert_eq!(
            cmd.json, *expect_json,
            "unexpected json flag for command {path:?}"
        );
        for fl in *flags {
            assert!(
                has_flag(&cmd.flags, fl),
                "GUI flag {fl} missing from contract command {path:?}"
            );
        }
    }
}

#[test]
fn golden_gcp_and_aws_status_round_trip() {
    let gcp_raw = include_str!("../../testdata/contract/gcp_status.json");
    let gcp: BoxStatus =
        serde_json::from_str(gcp_raw).expect("gcp_status.json must deserialize into BoxStatus");
    assert!(gcp.exists);
    assert_eq!(gcp.name, "cloudrig-gcp-l4");
    assert_eq!(gcp.state, "RUNNING");
    assert_eq!(gcp.machine_type, "g2-standard-4");
    assert_eq!(gcp.zone, "asia-southeast1-b");
    assert_eq!(gcp.external_ip, "203.0.113.42");
    assert_eq!(gcp.tailscale_ip, "100.64.0.10");
    assert!(gcp.sunshine_ready);
    assert!((gcp.est_hourly_usd - 0.34).abs() < 1e-9);
    assert_eq!(gcp.last_start_time, "2026-01-01T00:00:00Z");

    let aws_raw = include_str!("../../testdata/contract/aws_status.json");
    let aws: BoxStatus =
        serde_json::from_str(aws_raw).expect("aws_status.json must deserialize into BoxStatus");
    assert!(aws.exists);
    assert_eq!(aws.name, "cloudrig-aws-t4");
    assert_eq!(aws.instance_id, "i-0abc1234567890def");
    assert_eq!(aws.state, "RUNNING");
    assert_eq!(aws.machine_type, "g4dn.xlarge");
    assert_eq!(aws.region, "ap-southeast-1");
    assert_eq!(aws.external_ip, "198.51.100.24");
    assert_eq!(aws.tailscale_ip, "100.64.0.20");
    assert!(aws.sunshine_ready);
    assert!((aws.est_hourly_usd - 0.19).abs() < 1e-9);
    assert_eq!(aws.last_start_time, "2026-01-01T00:00:00Z");
}

#[test]
fn golden_gcp_and_aws_discover_round_trip() {
    let gcp_raw = include_str!("../../testdata/contract/gcp_discover.json");
    let gcp: GcpDiscovery =
        serde_json::from_str(gcp_raw).expect("gcp_discover.json must deserialize");
    assert_eq!(gcp.zones, vec!["asia-southeast1-a", "asia-southeast1-b"]);
    assert_eq!(gcp.presets.len(), 1);
    assert_eq!(gcp.presets[0].machine_type, "g2-standard-4");
    assert_eq!(gcp.presets[0].gpu_type, "nvidia-l4");
    assert_eq!(gcp.presets[0].gpu_label, "NVIDIA L4 (24 GB VRAM)");
    assert!(gcp.presets[0].built_in_gpu);
    assert!((gcp.presets[0].gpu_count - 1.0).abs() < 1e-9);
    assert_eq!(gcp.presets[0].max_gpu_count, 1);
    assert!((gcp.presets[0].gpu_spot_usd_per_hour - 0.22).abs() < 1e-9);
    assert!((gcp.presets[0].est_spot_usd_per_hour - 0.34).abs() < 1e-9);
    assert!((gcp.presets[0].est_ondemand_usd_per_hour - 0.84).abs() < 1e-9);
    assert!(gcp.presets[0].live_price);
    assert_eq!(gcp.instances.len(), 1);
    assert_eq!(gcp.instances[0].name, "cloudrig-gcp-l4");
    assert_eq!(gcp.instances[0].zone, "asia-southeast1-b");
    assert_eq!(gcp.instances[0].status, "RUNNING");
    assert!(gcp.instances[0].spot);
    assert_eq!(gcp.disks.len(), 1);
    assert_eq!(gcp.disks[0].name, "cloudrig-gcp-l4-games");
    assert_eq!(gcp.disks[0].size_gb, "200");
    assert_eq!(gcp.disks[0].r#type, "pd-balanced");
    assert!(gcp.disks[0].in_use);
    assert_eq!(gcp.snapshots.len(), 1);
    assert_eq!(gcp.snapshots[0].name, "cloudrig-gcp-l4-games-20260101");
    assert_eq!(gcp.firewalls.len(), 1);
    assert_eq!(gcp.firewalls[0].name, "cloudrig-sunshine");
    assert_eq!(gcp.schedules.len(), 1);
    assert_eq!(gcp.schedules[0].schedule, "0 3 * * *");
    assert!((gcp.usd_to_myr - 4.45).abs() < 1e-9);
    assert_eq!(gcp.warnings.len(), 1);

    let aws_raw = include_str!("../../testdata/contract/aws_discover.json");
    let aws: AwsDiscovery =
        serde_json::from_str(aws_raw).expect("aws_discover.json must deserialize");
    assert_eq!(aws.regions, vec!["ap-southeast-1", "us-east-1"]);
    assert_eq!(aws.presets.len(), 1);
    assert_eq!(aws.presets[0].machine_type, "g4dn.xlarge");
    assert_eq!(aws.presets[0].gpu_count, 1);
    assert!((aws.presets[0].est_spot_usd_per_hour - 0.19).abs() < 1e-9);
    assert!((aws.presets[0].est_ondemand_usd_per_hour - 0.74).abs() < 1e-9);
    assert!(aws.presets[0].live_price);
    assert_eq!(aws.instances.len(), 1);
    assert_eq!(aws.instances[0].instance_id, "i-0abc1234567890def");
    assert_eq!(aws.disks.len(), 1);
    assert_eq!(aws.disks[0].size_gb, "150");
    assert!((aws.usd_to_myr - 4.45).abs() < 1e-9);
    assert_eq!(aws.warnings.len(), 1);
}

#[test]
fn golden_quota_spend_latency_deps_bootstrap_config_and_snapshots_round_trip() {
    let gcp_q: QuotaReport =
        serde_json::from_str(include_str!("../../testdata/contract/gcp_quota.json"))
            .expect("gcp_quota.json must deserialize");
    assert!(gcp_q.all_ok);
    assert!(!gcp_q.console_url.is_empty());
    assert_eq!(gcp_q.quotas.len(), 2);
    assert_eq!(gcp_q.quotas[0].metric, "GPUS_ALL_REGIONS");
    assert!((gcp_q.quotas[0].limit - 2.0).abs() < 1e-9);
    assert_eq!(gcp_q.warnings.len(), 1);

    let aws_q: QuotaReport =
        serde_json::from_str(include_str!("../../testdata/contract/aws_quota.json"))
            .expect("aws_quota.json must deserialize");
    assert!(aws_q.all_ok);
    assert_eq!(aws_q.quotas.len(), 1);
    assert_eq!(aws_q.quotas[0].code, "L-3819A6DF");
    assert_eq!(aws_q.quotas[0].unit, "vCPUs");
    assert!((aws_q.quotas[0].limit - 8.0).abs() < 1e-9);

    let spend: AwsSpendReport =
        serde_json::from_str(include_str!("../../testdata/contract/aws_spend.json"))
            .expect("aws_spend.json must deserialize");
    assert!(spend.available);
    assert_eq!(spend.period_start, "2026-01-01");
    assert_eq!(spend.period_end, "2026-01-15");
    assert!((spend.total_usd - 12.34).abs() < 1e-9);
    assert!((spend.total_myr - 54.91).abs() < 1e-9);
    assert!((spend.fx_rate - 4.45).abs() < 1e-9);
    assert!(!spend.console_url.is_empty());

    let lat: LatencyReport =
        serde_json::from_str(include_str!("../../testdata/contract/latency.json"))
            .expect("latency.json must deserialize");
    assert_eq!(lat.provider, "gcp");
    assert_eq!(lat.recommended_region, "asia-southeast1");
    assert_eq!(lat.recommended_ms, 18);
    assert_eq!(lat.duration_ms, 420);
    assert_eq!(lat.regions.len(), 2);
    assert_eq!(lat.regions[0].region, "asia-southeast1");
    assert!(lat.regions[0].reachable);
    assert_eq!(lat.regions[0].median_ms, 18);
    assert_eq!(lat.regions[1].region, "asia-east1");
    assert!(!lat.regions[1].reachable);
    assert_eq!(lat.regions[1].median_ms, 0);

    let deps: Vec<DepStatus> =
        serde_json::from_str(include_str!("../../testdata/contract/deps.json"))
            .expect("deps.json must deserialize");
    assert_eq!(deps.len(), 2);
    assert_eq!(deps[0].name, "moonlight");
    assert!(deps[0].installed);
    assert!(!deps[0].path.is_empty());
    assert_eq!(deps[1].name, "aws");
    assert!(deps[1].broken);
    assert!(!deps[1].error.is_empty());

    let bs: BootstrapStatus = serde_json::from_str(include_str!(
        "../../testdata/contract/bootstrap_status.json"
    ))
    .expect("bootstrap_status.json must deserialize");
    assert!(bs.ready);
    assert_eq!(bs.last_lines.len(), 2);
    assert!(bs.last_lines[1].contains("Bootstrap complete"));

    let cfg: BTreeMap<String, String> =
        serde_json::from_str(include_str!("../../testdata/contract/config_list.json"))
            .expect("config_list.json must deserialize");
    assert_eq!(cfg.get("CLOUD_PROVIDER").map(String::as_str), Some("gcp"));
    assert_eq!(cfg.get("GAME_RES").map(String::as_str), Some("auto"));
    assert_eq!(
        cfg.get("GCP_PROJECT").map(String::as_str),
        Some("demo-proj")
    );

    let snaps: Vec<SnapshotInfo> =
        serde_json::from_str(include_str!("../../testdata/contract/gcp_snapshots.json"))
            .expect("gcp_snapshots.json must deserialize");
    assert_eq!(snaps.len(), 1);
    assert_eq!(snaps[0].name, "cloudrig-gcp-l4-games-20260101");
    assert_eq!(snaps[0].status, "READY");
    assert_eq!(snaps[0].disk_size_gb, "200");
    assert_eq!(snaps[0].created_at, "2026-01-01T00:00:00Z");
}

#[test]
fn golden_ndjson_events_decode_all_fields_strictly() {
    let raw = include_str!("../../testdata/contract/ndjson_events.jsonl");
    let events: Vec<NdjsonEvent> = raw
        .lines()
        .filter(|l| !l.trim().is_empty())
        .map(|l| serde_json::from_str(l).expect("ndjson event line must deserialize"))
        .collect();

    assert_eq!(events.len(), 7);
    for (idx, ev) in events.iter().enumerate() {
        assert!(!ev.t.is_empty(), "event {idx} missing t");
        assert_eq!(
            ev.ts, "2026-01-01T00:00:00Z",
            "event {idx} missing deterministic ts"
        );
    }

    assert_eq!(events[0].t, "step");
    assert_eq!(events[0].id, "vm-start");
    assert_eq!(events[0].state, "running");
    assert_eq!(events[0].text, "Starting GCP VM...");
    assert_eq!(events[0].rc, None);

    assert_eq!(events[1].t, "step");
    assert_eq!(events[1].id, "vm-start");
    assert_eq!(events[1].state, "ok");
    assert_eq!(events[1].text, "GCP VM is running");

    assert_eq!(events[2].t, "info");
    assert_eq!(events[2].text, "Checking Tailscale peer connectivity");

    assert_eq!(events[3].t, "warn");
    assert_eq!(events[3].text, "Quota nearly exhausted");

    assert_eq!(events[4].t, "error");
    assert_eq!(events[4].text, "transient SSH error");

    assert_eq!(events[5].t, "error");
    assert_eq!(events[5].text, "Instance not found");

    assert_eq!(events[6].t, "end");
    assert_eq!(events[6].rc, Some(0));
}
