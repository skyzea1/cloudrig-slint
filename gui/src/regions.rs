/// Extract the GCP region name from a zone (e.g. "asia-southeast1-b" -> "asia-southeast1").
pub fn gcp_region_from_zone(zone: &str) -> String {
    match zone.rsplit_once('-') {
        Some((region, suffix))
            if !region.is_empty() && !suffix.is_empty() && region.contains('-') =>
        {
            region.to_string()
        }
        _ => zone.to_string(),
    }
}

/// Human-friendly place name for a GCP region.
fn gcp_region_place(region: &str) -> &'static str {
    match region {
        "asia-southeast1" => "Singapore",
        "asia-southeast2" => "Jakarta, Indonesia",
        "asia-east1" => "Taiwan",
        "asia-east2" => "Hong Kong",
        "asia-northeast1" => "Tokyo",
        "asia-northeast2" => "Osaka",
        "asia-northeast3" => "Seoul",
        "asia-south1" => "Mumbai",
        "asia-south2" => "Delhi",
        "australia-southeast1" => "Sydney",
        "australia-southeast2" => "Melbourne",
        "us-west1" => "Oregon",
        "us-west2" => "Los Angeles",
        "us-west3" => "Salt Lake City",
        "us-west4" => "Las Vegas",
        "us-central1" => "Iowa",
        "us-east1" => "South Carolina",
        "us-east4" => "Northern Virginia",
        "us-east5" => "Columbus",
        "us-south1" => "Dallas",
        "northamerica-northeast1" => "Montreal",
        "northamerica-northeast2" => "Toronto",
        "southamerica-east1" => "Sao Paulo",
        "europe-west1" => "Belgium",
        "europe-west2" => "London",
        "europe-west3" => "Frankfurt",
        "europe-west4" => "Netherlands",
        "europe-west6" => "Zurich",
        "europe-west8" => "Milan",
        "europe-west9" => "Paris",
        "europe-north1" => "Finland",
        "europe-central2" => "Warsaw",
        "me-west1" => "Tel Aviv",
        "me-central1" => "Doha",
        "me-central2" => "Dammam",
        "africa-south1" => "Johannesburg",
        _ => "",
    }
}

/// Human-friendly label for a GCP region (mirrors GCP dashboard: "asia-southeast1 (Singapore)").
pub fn gcp_region_label(region: &str) -> String {
    let place = gcp_region_place(region);
    if place.is_empty() {
        region.to_string()
    } else {
        format!("{region} ({place})")
    }
}

/// Human-friendly labels for GCP compute zones.
pub fn gcp_zone_label(zone: &str) -> String {
    let region = gcp_region_from_zone(zone);
    let place = gcp_region_place(&region);
    if place.is_empty() {
        zone.to_string()
    } else {
        format!("{zone} — {place}")
    }
}

/// Human-friendly labels for AWS regions.
pub fn aws_region_label(region: &str) -> String {
    let place = match region {
        "ap-southeast-1" => "Singapore",
        "ap-southeast-2" => "Sydney, Australia",
        "ap-southeast-3" => "Jakarta, Indonesia",
        "ap-southeast-4" => "Melbourne, Australia",
        "ap-southeast-5" => "Kuala Lumpur, Malaysia",
        "ap-east-1" => "Hong Kong",
        "ap-northeast-1" => "Tokyo, Japan",
        "ap-northeast-2" => "Seoul, South Korea",
        "ap-northeast-3" => "Osaka, Japan",
        "ap-south-1" => "Mumbai, India",
        "ap-south-2" => "Hyderabad, India",
        "us-east-1" => "N. Virginia, USA",
        "us-east-2" => "Ohio, USA",
        "us-west-1" => "N. California, USA",
        "us-west-2" => "Oregon, USA",
        "ca-central-1" => "Montreal, Canada",
        "ca-west-1" => "Calgary, Canada",
        "sa-east-1" => "Sao Paulo, Brazil",
        "eu-west-1" => "Ireland",
        "eu-west-2" => "London, UK",
        "eu-west-3" => "Paris, France",
        "eu-central-1" => "Frankfurt, Germany",
        "eu-central-2" => "Zurich, Switzerland",
        "eu-north-1" => "Stockholm, Sweden",
        "eu-south-1" => "Milan, Italy",
        "eu-south-2" => "Spain",
        "me-south-1" => "Bahrain",
        "me-central-1" => "UAE",
        "il-central-1" => "Tel Aviv, Israel",
        "af-south-1" => "Cape Town, South Africa",
        _ => "",
    };
    if place.is_empty() {
        region.to_string()
    } else {
        format!("{region} — {place}")
    }
}

/// Latency status tier for color-coded UI pills:
/// green ("good") under 50 ms, amber ("warn") 50..=100 ms, red ("error") above 100 ms or unreachable.
pub fn latency_tier(reachable: bool, median_ms: i32) -> (&'static str, &'static str) {
    if !reachable {
        ("error", "Timeout")
    } else if median_ms < 50 {
        ("good", "Good")
    } else if median_ms <= 100 {
        ("warn", "Moderate")
    } else {
        ("error", "High")
    }
}

/// Format a region dropdown label with optional measured RTT in milliseconds,
/// a `Best` tag for the fastest reachable region, or `Timeout` when unreachable.
pub fn format_region_label_with_latency(
    is_gcp: bool,
    region: &str,
    latency: Option<(bool, i32)>,
    is_best: bool,
) -> String {
    let base = if is_gcp {
        gcp_region_label(region)
    } else {
        aws_region_label(region)
    };
    match latency {
        Some((true, ms)) if is_best => format!("{base} — {ms} ms (Best)"),
        Some((true, ms)) => format!("{base} — {ms} ms"),
        Some((false, _)) => format!("{base} — Timeout"),
        None => base,
    }
}

/// Sort region codes by lowest measured median RTT first, followed by unmeasured
/// or timed-out regions in alphabetical order.
pub fn sort_regions_by_latency(
    regions: &mut [String],
    latency_map: &std::collections::HashMap<String, (bool, i32)>,
) {
    regions.sort_by(|a, b| {
        let la = latency_map.get(a).copied();
        let lb = latency_map.get(b).copied();
        let key_a = match la {
            Some((true, ms)) => (0u8, ms),
            _ => (1u8, i32::MAX),
        };
        let key_b = match lb {
            Some((true, ms)) => (0u8, ms),
            _ => (1u8, i32::MAX),
        };
        key_a.cmp(&key_b).then_with(|| a.cmp(b))
    });
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::collections::HashMap;

    #[test]
    fn test_latency_tier_boundaries() {
        assert_eq!(latency_tier(true, 18), ("good", "Good"));
        assert_eq!(latency_tier(true, 49), ("good", "Good"));
        assert_eq!(latency_tier(true, 50), ("warn", "Moderate"));
        assert_eq!(latency_tier(true, 100), ("warn", "Moderate"));
        assert_eq!(latency_tier(true, 101), ("error", "High"));
        assert_eq!(latency_tier(false, 0), ("error", "Timeout"));
    }

    #[test]
    fn test_format_region_label_with_latency() {
        assert_eq!(
            format_region_label_with_latency(true, "asia-southeast1", Some((true, 18)), true),
            "asia-southeast1 (Singapore) — 18 ms (Best)"
        );
        assert_eq!(
            format_region_label_with_latency(true, "asia-east1", Some((true, 46)), false),
            "asia-east1 (Taiwan) — 46 ms"
        );
        assert_eq!(
            format_region_label_with_latency(true, "us-west1", Some((false, 0)), false),
            "us-west1 (Oregon) — Timeout"
        );
        assert_eq!(
            format_region_label_with_latency(false, "ap-southeast-1", Some((true, 22)), true),
            "ap-southeast-1 — Singapore — 22 ms (Best)"
        );
        assert_eq!(
            format_region_label_with_latency(true, "us-central1", None, false),
            "us-central1 (Iowa)"
        );
    }

    #[test]
    fn test_sort_regions_by_latency() {
        let mut regions = vec![
            "us-west1".to_string(),
            "me-central1".to_string(),
            "asia-east1".to_string(),
            "africa-south1".to_string(),
            "asia-southeast1".to_string(),
            "europe-west1".to_string(),
        ];
        let mut map = HashMap::new();
        map.insert("us-west1".to_string(), (true, 142));
        map.insert("asia-east1".to_string(), (true, 46));
        map.insert("asia-southeast1".to_string(), (true, 18));
        map.insert("me-central1".to_string(), (false, 0));
        // africa-south1 and europe-west1 are unmeasured

        sort_regions_by_latency(&mut regions, &map);
        assert_eq!(
            regions,
            vec![
                "asia-southeast1",
                "asia-east1",
                "us-west1",
                "africa-south1",
                "europe-west1",
                "me-central1",
            ]
        );
    }

    #[test]
    fn test_gcp_region_from_zone_standard_zones() {
        assert_eq!(gcp_region_from_zone("asia-southeast1-b"), "asia-southeast1");
        assert_eq!(gcp_region_from_zone("us-central1-a"), "us-central1");
        assert_eq!(
            gcp_region_from_zone("northamerica-northeast2-c"),
            "northamerica-northeast2"
        );
        assert_eq!(gcp_region_from_zone("me-west1-a"), "me-west1");
    }

    #[test]
    fn test_gcp_region_from_zone_preserves_bare_regions_and_edge_cases() {
        // Bare regions (only one hyphen) must stay intact
        assert_eq!(gcp_region_from_zone("asia-southeast1"), "asia-southeast1");
        assert_eq!(gcp_region_from_zone("us-west1"), "us-west1");
        // Leading hyphens must return unchanged (matching Go RegionFromZone)
        assert_eq!(gcp_region_from_zone("-b"), "-b");
        assert_eq!(gcp_region_from_zone("-"), "-");
        // Trailing hyphens must return unchanged
        assert_eq!(gcp_region_from_zone("asia-southeast1-"), "asia-southeast1-");
        assert_eq!(gcp_region_from_zone("us-"), "us-");
        // Single-token and empty inputs must return unchanged
        assert_eq!(gcp_region_from_zone("singapore"), "singapore");
        assert_eq!(gcp_region_from_zone(""), "");
    }

    #[test]
    fn test_gcp_region_label() {
        assert_eq!(
            gcp_region_label("asia-southeast1"),
            "asia-southeast1 (Singapore)"
        );
        assert_eq!(gcp_region_label("us-east4"), "us-east4 (Northern Virginia)");
        assert_eq!(gcp_region_label("europe-west1"), "europe-west1 (Belgium)");
        assert_eq!(
            gcp_region_label("africa-south1"),
            "africa-south1 (Johannesburg)"
        );
        // Unknown and empty inputs return unchanged
        assert_eq!(gcp_region_label("mars-west1"), "mars-west1");
        assert_eq!(gcp_region_label(""), "");
    }

    #[test]
    fn test_gcp_zone_label() {
        assert_eq!(
            gcp_zone_label("asia-southeast1-b"),
            "asia-southeast1-b — Singapore"
        );
        assert_eq!(gcp_zone_label("us-west1-a"), "us-west1-a — Oregon");
        assert_eq!(
            gcp_zone_label("europe-west3-c"),
            "europe-west3-c — Frankfurt"
        );
        // Bare known region should still resolve its place name
        assert_eq!(
            gcp_zone_label("asia-southeast1"),
            "asia-southeast1 — Singapore"
        );
        // Unknown, leading/trailing hyphen, and empty inputs return unchanged
        assert_eq!(gcp_zone_label("mars-west1-a"), "mars-west1-a");
        assert_eq!(gcp_zone_label("-b"), "-b");
        assert_eq!(gcp_zone_label("asia-southeast1-"), "asia-southeast1-");
        assert_eq!(gcp_zone_label(""), "");
    }

    #[test]
    fn test_aws_region_label() {
        assert_eq!(
            aws_region_label("ap-southeast-1"),
            "ap-southeast-1 — Singapore"
        );
        assert_eq!(
            aws_region_label("us-east-1"),
            "us-east-1 — N. Virginia, USA"
        );
        assert_eq!(
            aws_region_label("eu-central-1"),
            "eu-central-1 — Frankfurt, Germany"
        );
        assert_eq!(
            aws_region_label("af-south-1"),
            "af-south-1 — Cape Town, South Africa"
        );
        // Unknown and empty inputs return unchanged
        assert_eq!(aws_region_label("ap-mars-1"), "ap-mars-1");
        assert_eq!(aws_region_label(""), "");
    }
}
