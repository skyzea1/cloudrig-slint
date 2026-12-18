// Package diag defines the shared typed diagnostic error taxonomy, secret
// redaction, and bounded detail sanitization used across CloudRig's cloud,
// streaming, and CLI output layers.
package diag

import (
	"errors"
	"regexp"
	"strings"
	"unicode/utf8"
)

// MaxDetailBytes is the strict byte limit enforced on DiagnosticError.Detail.
const MaxDetailBytes = 512

// Canonical diagnostic error codes emitted over NDJSON and inspected by the GUI.
const (
	// GCP Compute & Auth
	CodeGCPQuotaExceeded     = "GCP_QUOTA_EXCEEDED"
	CodeGCPZoneStockout      = "GCP_ZONE_STOCKOUT"
	CodeGCPPermissionDenied  = "GCP_PERMISSION_DENIED"
	CodeGCPUnauthenticated   = "GCP_UNAUTHENTICATED"
	CodeGCPAuthExpired       = "GCP_AUTH_EXPIRED"
	CodeGCPAuthInvalidClient = "GCP_AUTH_INVALID_CLIENT"
	CodeGCPAuthMissing       = "GCP_AUTH_MISSING"
	CodeGCPAPIError          = "GCP_API_ERROR"
	CodeGCPOpError           = "GCP_OP_ERROR"

	// AWS CLI & EC2 / Quota / Spend
	CodeAWSBrokenCLI     = "AWS_BROKEN_CLI"
	CodeAWSAuthExpired   = "AWS_AUTH_EXPIRED"
	CodeAWSAuthInvalid   = "AWS_AUTH_INVALID"
	CodeAWSAccessDenied  = "AWS_ACCESS_DENIED"
	CodeAWSQuotaExceeded = "AWS_QUOTA_EXCEEDED"
	CodeAWSOptInRequired = "AWS_OPT_IN_REQUIRED"
	CodeAWSSpotStockout  = "AWS_SPOT_STOCKOUT"
	CodeAWSCLIError      = "AWS_CLI_ERROR"

	// SSH & Bootstrap
	CodeSSHTailscaleOffline = "SSH_TAILSCALE_OFFLINE"
	CodeSSHTimeout          = "SSH_TIMEOUT"
	CodeSSHHostKeyMismatch  = "SSH_HOST_KEY_MISMATCH"
	CodeSSHAuthFailed       = "SSH_AUTH_FAILED"
	CodeSSHBootstrapFailed  = "SSH_BOOTSTRAP_FAILED"

	// Sunshine Pairing
	CodeSunshineUnreachable     = "SUNSHINE_UNREACHABLE"
	CodeSunshineTimeout         = "SUNSHINE_TIMEOUT"
	CodeSunshineRedirectBlocked = "SUNSHINE_REDIRECT_BLOCKED"
	CodeSunshineUnauthorized    = "SUNSHINE_UNAUTHORIZED"
	CodeSunshineServerError     = "SUNSHINE_SERVER_ERROR"
	CodeSunshineHTTPError       = "SUNSHINE_HTTP_ERROR"

	// Moonlight
	CodeMoonlightNotFound     = "MOONLIGHT_NOT_FOUND"
	CodeMoonlightLaunchFailed = "MOONLIGHT_LAUNCH_FAILED"
)

// DiagnosticError carries a classified, user-safe error summary, an actionable
// recovery hint, and bounded sanitized technical detail while preserving the
// underlying Cause for errors.As / errors.Is unwrapping.
type DiagnosticError struct {
	Code    string
	Summary string
	Hint    string
	Detail  string
	Cause   error
}

// New constructs a DiagnosticError with secrets redacted from Summary, Hint,
// and Detail, and Detail stripped of control characters and capped at
// MaxDetailBytes.
func New(code, summary, hint, detail string, cause error) *DiagnosticError {
	return &DiagnosticError{
		Code:    strings.TrimSpace(code),
		Summary: sanitizeSingleLine(summary),
		Hint:    sanitizeSingleLine(hint),
		Detail:  SanitizeDetail(detail, MaxDetailBytes),
		Cause:   cause,
	}
}

// Error returns the concise user-safe summary (falling back to Cause if empty).
func (e *DiagnosticError) Error() string {
	if e == nil {
		return ""
	}
	if e.Summary != "" {
		return e.Summary
	}
	if e.Cause != nil {
		return RedactSecrets(e.Cause.Error())
	}
	return e.Code
}

// Unwrap returns the underlying cause error for errors.As / errors.Is chains.
func (e *DiagnosticError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// As extracts the first *DiagnosticError in err's unwrap chain.
func As(err error) (*DiagnosticError, bool) {
	if err == nil {
		return nil, false
	}
	var d *DiagnosticError
	if errors.As(err, &d) && d != nil {
		return d, true
	}
	return nil, false
}

// FormatReportLine formats an error concisely for quota warnings or spend notes,
// combining Summary and Hint without raw tracebacks or multi-line stderr.
func FormatReportLine(err error) string {
	if err == nil {
		return ""
	}
	if d, ok := As(err); ok {
		if d.Hint != "" {
			return d.Summary + " — " + d.Hint
		}
		return d.Summary
	}
	return SanitizeDetail(err.Error(), MaxDetailBytes)
}

const shellValuePattern = `(?:'[^']*'|"[^"]*"|\\.|[^\s'"])+`

var (
	rePEMPrivateKeyFull   = regexp.MustCompile(`(?s)-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----.*?-----END [A-Z0-9 ]*PRIVATE KEY-----`)
	rePEMPrivateKeyPrefix = regexp.MustCompile(`-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----[^\r\n]*`)
	reAuthHeader          = regexp.MustCompile(`(?i)(Authorization:\s*(?:Bearer|Basic|token)\s+)\S+`)
	reBearerToken         = regexp.MustCompile(`(?i)\b(Bearer\s+)[A-Za-z0-9._~+/=-]{8,}`)
	reJSONSecretField     = regexp.MustCompile(`(?i)("(?:private_key|access_token|refresh_token|id_token|client_secret|assertion|password|token)"\s*:\s*")([^"\\]|\\.)*"`)
	reGitHubPAT           = regexp.MustCompile(`\b(?:(?:ghp|gho|ghu|ghs|ghr)_[A-Za-z0-9_]{20,}|github_pat_[A-Za-z0-9_]{20,})\b`)
	reTSAuthKey           = regexp.MustCompile(`tskey-auth-[A-Za-z0-9_-]+`)
	reFlagSecret          = regexp.MustCompile(`(?i)(--(?:password|authkey)(?:=|\s+))` + shellValuePattern)
	reCredsFlag           = regexp.MustCompile(`(?i)(--creds(?:=|\s+))` + shellValuePattern + `(?:\s+` + shellValuePattern + `)?`)
	reEnvSecret           = regexp.MustCompile(`(?i)\b((?:CLOUDRIG_TS_AUTH_KEY|CLOUDRIG_SUNSHINE_PASS|TAILSCALE_AUTH_KEY|SUNSHINE_PASS|WIN_PASSWORD|GITHUB_TOKEN|AWS_SECRET_ACCESS_KEY|AWS_SESSION_TOKEN)=)` + shellValuePattern)
)

// RedactSecrets masks bearer tokens, PEM private keys, Tailscale auth keys,
// GitHub PATs, JSON secret fields, and credential flags/env assignments.
func RedactSecrets(s string) string {
	if s == "" {
		return ""
	}
	s = rePEMPrivateKeyFull.ReplaceAllString(s, "[REDACTED PRIVATE KEY]")
	s = rePEMPrivateKeyPrefix.ReplaceAllString(s, "[REDACTED PRIVATE KEY]")
	s = reAuthHeader.ReplaceAllString(s, "${1}[REDACTED]")
	s = reBearerToken.ReplaceAllString(s, "${1}[REDACTED]")
	s = reJSONSecretField.ReplaceAllString(s, `${1}[REDACTED]"`)
	s = reGitHubPAT.ReplaceAllString(s, "[REDACTED]")
	s = reTSAuthKey.ReplaceAllString(s, "[REDACTED]")
	s = reFlagSecret.ReplaceAllString(s, "${1}[REDACTED]")
	s = reCredsFlag.ReplaceAllString(s, "${1}[REDACTED]")
	s = reEnvSecret.ReplaceAllString(s, "${1}[REDACTED]")
	return s
}

func sanitizeSingleLine(s string) string {
	s = RedactSecrets(s)
	return stripControlAndCollapse(s)
}

func stripControlAndCollapse(s string) string {
	if s == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(s))
	lastSpace := true
	for _, r := range s {
		switch {
		case r == '\n' || r == '\r' || r == '\t' || r == ' ':
			if !lastSpace {
				b.WriteByte(' ')
				lastSpace = true
			}
		case r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f):
			// Strip ASCII and C1 control characters.
			continue
		default:
			b.WriteRune(r)
			lastSpace = false
		}
	}
	return strings.TrimSpace(b.String())
}

// SanitizeDetail redacts secrets, strips control characters, collapses
// whitespace, and truncates to at most maxBytes bytes on a valid UTF-8
// boundary.
func SanitizeDetail(s string, maxBytes int) string {
	if maxBytes <= 0 {
		maxBytes = MaxDetailBytes
	}
	cleaned := stripControlAndCollapse(RedactSecrets(s))
	if len(cleaned) <= maxBytes {
		return cleaned
	}
	const ellipsis = "..."
	if maxBytes <= len(ellipsis) {
		return truncateUTF8(cleaned, maxBytes)
	}
	return strings.TrimSpace(truncateUTF8(cleaned, maxBytes-len(ellipsis))) + ellipsis
}

func truncateUTF8(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	n := 0
	for i := range s {
		if i > maxBytes {
			break
		}
		n = i
	}
	if n == 0 && maxBytes > 0 {
		_, size := utf8.DecodeRuneInString(s)
		if size <= maxBytes {
			return s[:size]
		}
		return ""
	}
	return s[:n]
}
