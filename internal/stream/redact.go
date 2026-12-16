package stream

import "github.com/skyzea1/cloudrig-slint/internal/redact"

// RedactSecrets masks credential flag values, secret environment assignments,
// cloud keys, bearer/OAuth tokens, and GitHub/Tailscale tokens in log output.
func RedactSecrets(s string) string {
	return redact.Secrets(s)
}
