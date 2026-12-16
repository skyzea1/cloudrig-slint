// Package cloudutil provides pure, standard-library-only helpers shared across
// cloud providers (GCP and AWS) and the CLI.
package cloudutil

import (
	"strings"
	"time"
)

// NormalizeRFC3339 trims raw, parses RFC3339/RFC3339Nano timestamps and formats
// them as UTC RFC3339. Blank input returns "", and unparseable non-blank input
// is returned trimmed as-is.
func NormalizeRFC3339(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t.UTC().Format(time.RFC3339)
	}
	return s
}

// FormatList formats a slice of strings as an English list using an Oxford
// comma for three or more items.
func FormatList(items []string) string {
	switch len(items) {
	case 0:
		return ""
	case 1:
		return items[0]
	case 2:
		return items[0] + " and " + items[1]
	default:
		return strings.Join(items[:len(items)-1], ", ") + ", and " + items[len(items)-1]
	}
}

// GamesStorageName returns the canonical persistent games disk or volume name
// for an instance.
func GamesStorageName(instanceName string) string {
	return instanceName + "-games"
}
