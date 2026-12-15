package stream

import "regexp"

const shellValuePattern = `(?:'[^']*'|"[^"]*"|\\.|[^\s'"])+`

var (
	reFlagSecret  = regexp.MustCompile(`(?i)(--(?:password|authkey)(?:=|\s+))` + shellValuePattern)
	reCredsFlag   = regexp.MustCompile(`(?i)(--creds(?:=|\s+))` + shellValuePattern + `(?:\s+` + shellValuePattern + `)?`)
	reEnvSecret   = regexp.MustCompile(`(?i)\b((?:CLOUDRIG_TS_AUTH_KEY|CLOUDRIG_SUNSHINE_PASS|TAILSCALE_AUTH_KEY|SUNSHINE_PASS|WIN_PASSWORD|AWS_SECRET_ACCESS_KEY|AWS_SESSION_TOKEN|GITHUB_TOKEN)=)` + shellValuePattern)
	reTSAuthKey   = regexp.MustCompile(`tskey-auth-[A-Za-z0-9_-]+`)
	rePEMPrivKey  = regexp.MustCompile(`(?s)-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----.*?-----END [A-Z0-9 ]*PRIVATE KEY-----`)
	reBearerToken = regexp.MustCompile(`(?i)\b(Bearer\s+)[A-Za-z0-9._~+/-]+=*`)
)

// RedactSecrets masks credential flag values, secret environment assignments,
// PEM private keys, bearer tokens, and Tailscale auth key tokens in log output.
func RedactSecrets(s string) string {
	s = rePEMPrivKey.ReplaceAllString(s, "[REDACTED_PRIVATE_KEY]")
	s = reFlagSecret.ReplaceAllString(s, "${1}[REDACTED]")
	s = reCredsFlag.ReplaceAllString(s, "${1}[REDACTED]")
	s = reEnvSecret.ReplaceAllString(s, "${1}[REDACTED]")
	s = reTSAuthKey.ReplaceAllString(s, "[REDACTED]")
	s = reBearerToken.ReplaceAllString(s, "${1}[REDACTED]")
	return s
}
