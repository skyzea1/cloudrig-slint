package stream

import "regexp"

const shellValuePattern = `(?:'[^']*'|"[^"]*"|\\.|[^\s'"])+`

var (
	reFlagSecret = regexp.MustCompile(`(?i)(--(?:password|authkey)(?:=|\s+))` + shellValuePattern)
	reCredsFlag  = regexp.MustCompile(`(?i)(--creds(?:=|\s+))` + shellValuePattern + `(?:\s+` + shellValuePattern + `)?`)
	reEnvSecret  = regexp.MustCompile(`(?i)\b((?:CLOUDRIG_TS_AUTH_KEY|CLOUDRIG_SUNSHINE_PASS|TAILSCALE_AUTH_KEY|SUNSHINE_PASS|WIN_PASSWORD)=)` + shellValuePattern)
	reTSAuthKey  = regexp.MustCompile(`tskey-auth-[A-Za-z0-9_-]+`)
)

// RedactSecrets masks credential flag values, secret environment assignments,
// and Tailscale auth key tokens in log output.
func RedactSecrets(s string) string {
	s = reFlagSecret.ReplaceAllString(s, "${1}[REDACTED]")
	s = reCredsFlag.ReplaceAllString(s, "${1}[REDACTED]")
	s = reEnvSecret.ReplaceAllString(s, "${1}[REDACTED]")
	s = reTSAuthKey.ReplaceAllString(s, "[REDACTED]")
	return s
}
