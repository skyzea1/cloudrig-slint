package output

import (
	"fmt"
	"strings"
)

// ErrorMetadata holds structured classification fields for an NDJSON v7 error or warning event.
type ErrorMetadata struct {
	Code     string
	Category string
	Hint     string
	Recovery string
}

// extractExhaustedZones extracts zone/region identifiers listed after "across " or "exhausted in ".
func extractExhaustedZones(raw string) []string {
	lower := strings.ToLower(raw)
	segment := ""
	if idx := strings.Index(lower, "across "); idx >= 0 {
		segment = raw[idx+len("across "):]
	} else if idx := strings.Index(lower, "exhausted in "); idx >= 0 {
		segment = raw[idx+len("exhausted in "):]
	}
	if segment == "" {
		return nil
	}
	if idx := strings.IndexAny(segment, ".;\n("); idx >= 0 {
		segment = segment[:idx]
	}
	var zones []string
	for _, part := range strings.Split(segment, ",") {
		z := strings.Trim(strings.TrimSpace(part), ".")
		if z != "" && strings.Contains(z, "-") {
			zones = append(zones, z)
		}
	}
	return zones
}

// ClassifyError maps a raw (already secret-redacted) error or warning string
// to structured NDJSON v7 code, category, hint, and recovery metadata.
func ClassifyError(raw string) ErrorMetadata {
	lower := strings.ToLower(raw)

	// 1. Spot capacity stockout (GCP / AWS / generic)
	isGCPStockout := strings.Contains(lower, "zone_resource_pool_exhausted") ||
		strings.Contains(lower, "resource_exhausted") ||
		strings.Contains(lower, "stockout")
	isAWSStockout := strings.Contains(lower, "insufficientinstancecapacity") ||
		strings.Contains(lower, "insufficient instance capacity") ||
		strings.Contains(lower, "insufficientcapacity") ||
		strings.Contains(lower, "spotmaxpricetoolow")
	isGenericStockout := strings.Contains(lower, "spot capacity exhausted")

	if isGCPStockout || isAWSStockout || isGenericStockout {
		zones := extractExhaustedZones(raw)
		var hint string
		switch {
		case strings.Contains(lower, "existing games disk"):
			hint = strings.TrimSpace(raw)
		case len(zones) > 0:
			hint = fmt.Sprintf("Spot capacity exhausted across %s. Retry Spot or launch On-Demand.", strings.Join(zones, ", "))
		case isAWSStockout:
			hint = "AWS Spot GPU capacity is temporarily exhausted in this region. Retry Spot or launch On-Demand."
		default:
			hint = "GCP Spot GPU capacity is temporarily exhausted in this region. Retry Spot or launch On-Demand."
		}
		return ErrorMetadata{
			Code:     "SPOT_STOCKOUT",
			Category: "capacity",
			Hint:     hint,
			Recovery: "spot_stockout",
		}
	}

	// 2. GPU quota limits
	if strings.Contains(lower, "quota") || strings.Contains(lower, "vcpu limit") {
		return ErrorMetadata{
			Code:     "GPU_QUOTA_EXCEEDED",
			Category: "quota",
			Hint:     "Your cloud GPU quota is 0 or full. Open the Safety tab -> Check Live GPU Quotas to see which quota needs a limit increase.",
			Recovery: "check_quota",
		}
	}

	// 3. Broken aws.cmd / Python awscli shim
	if strings.Contains(lower, "modulenotfounderror: no module named 'awscli'") ||
		strings.Contains(lower, "broken python awscli shim") ||
		strings.Contains(lower, "aws cli is broken") ||
		(strings.Contains(lower, "aws.cmd") && (strings.Contains(lower, "error") || strings.Contains(lower, "failed") || strings.Contains(lower, "broken") || strings.Contains(lower, "not found"))) {
		return ErrorMetadata{
			Code:     "AWS_CLI_BROKEN",
			Category: "tool",
			Hint:     "Your AWS CLI shim is broken (missing Python awscli module). Reinstall AWS CLI v2 in Config -> Tools & Updates.",
			Recovery: "reinstall_aws_cli",
		}
	}

	// 4. Expired or missing GCP credentials
	if strings.Contains(lower, "gcp auth failed") ||
		strings.Contains(lower, "gcloud auth login") ||
		strings.Contains(lower, "empty access token") ||
		strings.Contains(lower, "read gcp credentials file") ||
		strings.Contains(lower, "parse gcp service account json") ||
		strings.Contains(lower, "missing client_email or private_key") ||
		strings.Contains(lower, "gcp oauth2 error") ||
		strings.Contains(lower, "invalid_grant") ||
		strings.Contains(lower, "token has been expired or revoked") ||
		strings.Contains(lower, "invalid pem private_key") ||
		strings.Contains(lower, "gcp private_key") ||
		strings.Contains(lower, "reauthentication failed") {
		return ErrorMetadata{
			Code:     "GCP_AUTH_EXPIRED",
			Category: "auth",
			Hint:     "Your GCP credentials expired or are missing. Set a service account JSON key in Config or run gcloud auth login.",
			Recovery: "refresh_gcp_auth",
		}
	}

	// 5. Tailscale auth keys
	if strings.Contains(lower, "tailscale") && (strings.Contains(lower, "auth") || strings.Contains(lower, "key")) {
		return ErrorMetadata{
			Code:     "TAILSCALE_AUTH_EXPIRED",
			Category: "auth",
			Hint:     "Your Tailscale Auth Key is missing or expired. Generate a reusable key at login.tailscale.com/admin/settings/keys and paste it in Config.",
			Recovery: "refresh_tailscale_key",
		}
	}

	// 6. Missing Moonlight client
	if strings.Contains(lower, "moonlight") && strings.Contains(lower, "not found") {
		return ErrorMetadata{
			Code:     "MOONLIGHT_NOT_FOUND",
			Category: "tool",
			Hint:     "Moonlight PC client was not found. Install it with 1 click in Config -> Tools & Updates.",
			Recovery: "install_moonlight",
		}
	}

	// 7. Sunshine pairing errors (before generic IAM/403 so Sunshine HTTP 401/403 stays pairing)
	if strings.Contains(lower, "sunshine rejected pin") ||
		strings.Contains(lower, "sunshine pairing returned status=false") ||
		strings.Contains(lower, "connect to sunshine at") ||
		strings.Contains(lower, "moonlight pin must be 4 digits") ||
		strings.Contains(lower, "refusing to send sunshine credentials") ||
		strings.Contains(lower, "read sunshine response") ||
		(strings.Contains(lower, "target host ip is empty") && strings.Contains(lower, "tailscale")) {
		return ErrorMetadata{
			Code:     "SUNSHINE_PAIR_FAILED",
			Category: "pairing",
			Hint:     "Sunshine pairing failed. Ensure the VM is running, Tailscale is connected, and Moonlight is waiting on the 4-digit PIN screen before submitting.",
			Recovery: "retry_pair",
		}
	}

	// 8. SSH connection / bootstrap fetch failures (before IAM/403 so SSH permission denied stays SSH)
	if (strings.Contains(lower, "ssh to ") && strings.Contains(lower, "failed")) ||
		strings.Contains(lower, "no tailscale/external host ip") ||
		(strings.Contains(lower, "ssh") && (strings.Contains(lower, "connection refused") ||
			strings.Contains(lower, "connection timed out") ||
			strings.Contains(lower, "permission denied") ||
			strings.Contains(lower, "could not resolve") ||
			strings.Contains(lower, "no route to host"))) {
		return ErrorMetadata{
			Code:     "SSH_CONNECT_FAILED",
			Category: "network",
			Hint:     "Could not connect to the VM over SSH. The VM may still be booting or Tailscale is not connected yet — click Check Bootstrap to retry or Stop VM.",
			Recovery: "check_bootstrap",
		}
	}

	// 9. First-boot / Sunshine not online yet
	if strings.Contains(lower, "not listening on port 47989") || strings.Contains(lower, "not online yet") {
		return ErrorMetadata{
			Code:     "SUNSHINE_NOT_READY",
			Category: "bootstrap",
			Hint:     "First-boot VM setup (NVIDIA driver + reboot + Tailscale + Sunshine) takes ~4-6 min. Click 'Check Bootstrap' to watch progress; your VM was left running.",
			Recovery: "check_bootstrap",
		}
	}

	// 10. Action timeout / stage stall
	if strings.Contains(lower, "timed out after") || strings.Contains(lower, "last completed stage") {
		return ErrorMetadata{
			Code:     "ACTION_TIMEOUT",
			Category: "timeout",
			Hint:     strings.TrimSpace(raw),
			Recovery: "retry",
		}
	}

	// 11. Cloud IAM / 403 / AccessDenied
	if strings.Contains(lower, "accessdenied") || strings.Contains(lower, "unauthorized") || strings.Contains(lower, "403") {
		return ErrorMetadata{
			Code:     "CLOUD_IAM_DENIED",
			Category: "auth",
			Hint:     "Cloud credentials lack permission. Verify your GCP Service Account has Compute Admin, or check your AWS IAM permissions.",
			Recovery: "check_iam",
		}
	}

	return ErrorMetadata{}
}
