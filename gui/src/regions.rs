/// Extract the GCP region name from a zone (e.g. "asia-southeast1-b" -> "asia-southeast1").
pub fn gcp_region_from_zone(zone: &str) -> String {
    zone.rsplit_once('-')
        .map(|(r, _)| r.to_string())
        .unwrap_or_else(|| zone.to_string())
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

pub fn default_gcp_zones() -> Vec<String> {
    vec![
        "asia-southeast1-a".into(),
        "asia-southeast1-b".into(),
        "asia-southeast1-c".into(),
        "asia-east1-a".into(),
        "asia-east1-b".into(),
        "asia-east1-c".into(),
        "asia-east2-a".into(),
        "asia-east2-b".into(),
        "asia-northeast1-a".into(),
        "asia-northeast1-b".into(),
        "asia-northeast1-c".into(),
        "asia-northeast2-a".into(),
        "asia-northeast3-a".into(),
        "us-central1-a".into(),
        "us-central1-b".into(),
        "us-central1-c".into(),
        "us-west1-a".into(),
        "us-west1-b".into(),
        "us-east1-b".into(),
        "us-east1-c".into(),
        "europe-west2-a".into(),
        "europe-west2-b".into(),
        "europe-west4-a".into(),
        "europe-west4-b".into(),
        "me-central2-a".into(),
        "me-west1-a".into(),
    ]
}

pub fn default_aws_regions() -> Vec<String> {
    vec![
        "ap-southeast-1".into(),
        "ap-southeast-5".into(),
        "ap-northeast-1".into(),
        "ap-south-1".into(),
        "us-east-1".into(),
        "us-west-2".into(),
        "eu-central-1".into(),
    ]
}
