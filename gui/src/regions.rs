/// Human-friendly labels for GCP compute zones.
pub fn gcp_zone_label(zone: &str) -> String {
    let region = zone.rsplit_once('-').map(|(r, _)| r).unwrap_or(zone);
    let place = match region {
        "asia-southeast1" => "Singapore",
        "asia-southeast2" => "Jakarta, Indonesia",
        "asia-east1" => "Taiwan (Changhua)",
        "asia-east2" => "Hong Kong",
        "asia-northeast1" => "Tokyo, Japan",
        "asia-northeast2" => "Osaka, Japan",
        "asia-northeast3" => "Seoul, South Korea",
        "asia-south1" => "Mumbai, India",
        "asia-south2" => "Delhi, India",
        "australia-southeast1" => "Sydney, Australia",
        "australia-southeast2" => "Melbourne, Australia",
        "us-west1" => "Oregon, USA",
        "us-west2" => "Los Angeles, USA",
        "us-west3" => "Salt Lake City, USA",
        "us-west4" => "Las Vegas, USA",
        "us-central1" => "Iowa, USA",
        "us-east1" => "South Carolina, USA",
        "us-east4" => "Northern Virginia, USA",
        "us-east5" => "Columbus, USA",
        "us-south1" => "Dallas, USA",
        "northamerica-northeast1" => "Montreal, Canada",
        "northamerica-northeast2" => "Toronto, Canada",
        "southamerica-east1" => "Sao Paulo, Brazil",
        "europe-west1" => "Belgium",
        "europe-west2" => "London, UK",
        "europe-west3" => "Frankfurt, Germany",
        "europe-west4" => "Netherlands",
        "europe-west6" => "Zurich, Switzerland",
        "europe-west8" => "Milan, Italy",
        "europe-west9" => "Paris, France",
        "europe-north1" => "Finland",
        "europe-central2" => "Warsaw, Poland",
        "me-west1" => "Tel Aviv, Israel",
        "me-central1" => "Doha, Qatar",
        "me-central2" => "Dammam, Saudi Arabia",
        "africa-south1" => "Johannesburg, South Africa",
        _ => "",
    };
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
        "asia-southeast1-b".into(),
        "asia-southeast1-a".into(),
        "asia-southeast1-c".into(),
        "asia-east1-a".into(),
        "asia-east1-c".into(),
        "asia-northeast1-a".into(),
        "asia-northeast1-c".into(),
        "us-central1-a".into(),
        "us-west1-b".into(),
        "europe-west4-a".into(),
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
