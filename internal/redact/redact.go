// Package redact masks cloud credentials, OAuth/Bearer tokens, GitHub/Tailscale
// tokens, CLI secret flags, and secret environment variable assignments in logs.
package redact

import "regexp"

const (
	redactedPlaceholder = "[REDACTED]"
	shellValuePattern   = `(?:'[^']*'|"[^"]*"|\\.|[^\s'"])+`
)

var (
	reJSONPrivateKey = regexp.MustCompile(`(?i)("private_key"\s*:\s*")(?:[^"\\]|\\.)+"`)
	rePEMPrivateKey  = regexp.MustCompile(`(?s)-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----.*?-----END [A-Z0-9 ]*PRIVATE KEY-----`)
	reFlagSecret     = regexp.MustCompile(`(?i)(--(?:password|authkey|user-data)(?:=|[ \t]+))` + shellValuePattern)
	reCredsFlag      = regexp.MustCompile(`(?i)(--creds(?:=|[ \t]+))(` + shellValuePattern + `)(?:[ \t]+` + shellValuePattern + `)?`)
	reEnvSecret      = regexp.MustCompile(`(?i)\b((?:CLOUDRIG_TS_AUTH_KEY|CLOUDRIG_SUNSHINE_PASS|TAILSCALE_AUTH_KEY|SUNSHINE_PASS|WIN_PASSWORD|GITHUB_TOKEN|AWS_SECRET_ACCESS_KEY|AWS_SESSION_TOKEN|AWS_ACCESS_KEY_ID)=)` + shellValuePattern)
	reAuthBearer     = regexp.MustCompile(`(?i)\b(Authorization\s*:\s*(?:Bearer|Basic|token)\s+)[^\s'",;}\[\]()]+`)
	reAWSAccessKeyID = regexp.MustCompile(`\b(?:AKIA|ASIA)[A-Z0-9]{16}\b`)
	reGoogleOAuth2   = regexp.MustCompile(`\bya29\.[A-Za-z0-9._-]+`)
	reTokenPrefix    = regexp.MustCompile(`\b(?:ghp_|gho_|ghu_|ghs_|ghr_|github_pat_|tskey-)[A-Za-z0-9_-]+`)
)

// Secrets masks all known secret patterns in s, replacing sensitive values with
// [REDACTED]. It is idempotent when applied repeatedly to already-redacted text.
func Secrets(s string) string {
	if s == "" {
		return s
	}
	s = reJSONPrivateKey.ReplaceAllString(s, "${1}"+redactedPlaceholder+`"`)
	s = rePEMPrivateKey.ReplaceAllString(s, redactedPlaceholder)
	s = reFlagSecret.ReplaceAllString(s, "${1}"+redactedPlaceholder)
	s = reCredsFlag.ReplaceAllStringFunc(s, func(match string) string {
		subs := reCredsFlag.FindStringSubmatch(match)
		if len(subs) >= 3 && subs[2] == redactedPlaceholder {
			return match
		}
		if len(subs) >= 2 {
			return subs[1] + redactedPlaceholder
		}
		return redactedPlaceholder
	})
	s = reEnvSecret.ReplaceAllString(s, "${1}"+redactedPlaceholder)
	s = reAuthBearer.ReplaceAllString(s, "${1}"+redactedPlaceholder)
	s = reAWSAccessKeyID.ReplaceAllString(s, redactedPlaceholder)
	s = reGoogleOAuth2.ReplaceAllString(s, redactedPlaceholder)
	s = reTokenPrefix.ReplaceAllString(s, redactedPlaceholder)
	return s
}
