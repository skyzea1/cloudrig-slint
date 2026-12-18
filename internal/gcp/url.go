package gcp

import (
	"fmt"
	"net/url"
	"regexp"
	"strings"
)

var (
	// Standard GCP project IDs: 6-30 chars, lowercase letters, digits, hyphens;
	// must start with a letter and cannot end with a hyphen.
	gcpProjectIDRe = regexp.MustCompile(`^[a-z][a-z0-9-]{4,28}[a-z0-9]$`)

	// Legacy domain-scoped GCP project IDs (e.g. example.com:my-project).
	gcpDomainProjectIDRe = regexp.MustCompile(`^[a-z0-9]([a-z0-9.-]*[a-z0-9])?:[a-z][a-z0-9-]{4,28}[a-z0-9]$`)

	// RFC-1035 Compute Engine resource names (zones, regions, instances, disks,
	// snapshots, images, resource policies): 1-63 chars.
	gcpResourceNameRe = regexp.MustCompile(`^[a-z]([-a-z0-9]{0,61}[a-z0-9])?$`)

	// Compute Engine operation names returned by the API (may contain uppercase,
	// underscores, dots, hyphens, and digits).
	gcpOperationNameRe = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)
)

// knownComputeLiterals lists allowed static path segments in Compute Engine REST URLs.
var knownComputeLiterals = map[string]bool{
	"projects":               true,
	"zones":                  true,
	"regions":                true,
	"global":                 true,
	"aggregated":             true,
	"instances":              true,
	"disks":                  true,
	"snapshots":              true,
	"operations":             true,
	"images":                 true,
	"firewalls":              true,
	"resourcePolicies":       true,
	"acceleratorTypes":       true,
	"machineTypes":           true,
	"start":                  true,
	"stop":                   true,
	"serialPort":             true,
	"attachDisk":             true,
	"resize":                 true,
	"createSnapshot":         true,
	"addResourcePolicies":    true,
	"removeResourcePolicies": true,
	"setMetadata":            true,
}

func validateProjectID(project string) error {
	if project == "" {
		return fmt.Errorf("GCP project ID must not be empty")
	}
	if strings.Contains(project, "..") || strings.ContainsAny(project, "/\\?# \t\r\n") {
		return fmt.Errorf("invalid GCP project ID %q: contains forbidden characters", project)
	}
	if len(project) > 100 {
		return fmt.Errorf("invalid GCP project ID %q: exceeds maximum length", project)
	}
	if gcpProjectIDRe.MatchString(project) || gcpDomainProjectIDRe.MatchString(project) {
		return nil
	}
	return fmt.Errorf("invalid GCP project ID %q", project)
}

func validateGCPName(kind, value string) error {
	if value == "" {
		return fmt.Errorf("GCP %s name must not be empty", kind)
	}
	if !gcpResourceNameRe.MatchString(value) {
		return fmt.Errorf("invalid GCP %s name %q", kind, value)
	}
	return nil
}

func validateOperationName(opName string) error {
	if opName == "" {
		return fmt.Errorf("GCP operation name must not be empty")
	}
	if opName == "." || opName == ".." || strings.Contains(opName, "..") || strings.ContainsAny(opName, "/\\?#") {
		return fmt.Errorf("invalid GCP operation name %q", opName)
	}
	if !gcpOperationNameRe.MatchString(opName) {
		return fmt.Errorf("invalid GCP operation name %q", opName)
	}
	return nil
}

// computeURL validates dynamic Compute Engine path segments, escapes every
// segment with url.PathEscape, and joins them onto c.baseURL().
func (c *Client) computeURL(segments ...string) (string, error) {
	return computeURLWithBase(c.baseURL(), nil, segments...)
}

// computeURLWithQuery behaves like computeURL and appends encoded query
// parameters when query is non-empty.
func (c *Client) computeURLWithQuery(query url.Values, segments ...string) (string, error) {
	return computeURLWithBase(c.baseURL(), query, segments...)
}

// computeURLWithBase validates dynamic Compute Engine path segments, escapes
// every segment with url.PathEscape, and joins them onto baseURL.
func computeURLWithBase(baseURL string, query url.Values, segments ...string) (string, error) {
	if len(segments) == 0 {
		return "", fmt.Errorf("compute URL requires at least one path segment")
	}
	var b strings.Builder
	b.WriteString(baseURL)

	expectKind := ""
	prevLiteral := ""
	for _, seg := range segments {
		if expectKind != "" {
			var err error
			switch expectKind {
			case "project":
				err = validateProjectID(seg)
			case "operation":
				err = validateOperationName(seg)
			default:
				err = validateGCPName(expectKind, seg)
			}
			if err != nil {
				return "", err
			}
			expectKind = ""
			prevLiteral = ""
		} else {
			if !knownComputeLiterals[seg] {
				return "", fmt.Errorf("unexpected Compute Engine path segment %q", seg)
			}
			switch seg {
			case "projects":
				expectKind = "project"
			case "zones":
				expectKind = "zone"
			case "regions":
				expectKind = "region"
			case "instances":
				if prevLiteral != "aggregated" {
					expectKind = "instance"
				}
			case "disks":
				if prevLiteral != "aggregated" {
					expectKind = "disk"
				}
			case "snapshots":
				expectKind = "snapshot"
			case "images":
				expectKind = "image"
			case "resourcePolicies":
				expectKind = "resource policy"
			case "acceleratorTypes":
				if prevLiteral != "aggregated" {
					expectKind = "accelerator type"
				}
			case "operations":
				expectKind = "operation"
			case "machineTypes":
				if prevLiteral != "aggregated" {
					expectKind = "machine type"
				}
			}
			prevLiteral = seg
		}
		b.WriteByte('/')
		b.WriteString(url.PathEscape(seg))
	}

	if len(query) > 0 {
		b.WriteByte('?')
		b.WriteString(query.Encode())
	}
	return b.String(), nil
}

// validateComputeRequestURL is a defense-in-depth check executed by Client.doJSON
// before acquiring credentials or sending any HTTP request.
//
// When baseOverride is empty (normal production use), the URL must use https
// and target https://compute.googleapis.com/compute/v1/. When baseOverride is
// explicitly set (e.g. httptest.NewServer in tests), the URL must match the
// override's scheme, host, and path prefix while still forbidding userinfo,
// fragments, backslashes, and dot-segment path traversal.
func validateComputeRequestURL(rawURL, baseOverride string) error {
	if strings.Contains(rawURL, "\\") {
		return fmt.Errorf("invalid GCP request URL: contains backslash")
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return fmt.Errorf("invalid GCP request URL: %w", err)
	}
	if u.User != nil {
		return fmt.Errorf("invalid GCP request URL: userinfo not allowed")
	}
	if u.Fragment != "" {
		return fmt.Errorf("invalid GCP request URL: fragment not allowed")
	}

	if base := strings.TrimRight(strings.TrimSpace(baseOverride), "/"); base != "" {
		bu, err := url.Parse(base)
		if err != nil || bu.Scheme == "" || bu.Host == "" {
			return fmt.Errorf("invalid GCP BaseURL override %q", baseOverride)
		}
		if u.Scheme != bu.Scheme {
			return fmt.Errorf("invalid GCP request URL scheme %q: must match BaseURL scheme %q", u.Scheme, bu.Scheme)
		}
		if !strings.EqualFold(u.Host, bu.Host) {
			return fmt.Errorf("invalid GCP request URL host %q: must match BaseURL host %q", u.Host, bu.Host)
		}
		wantPrefix := strings.TrimRight(bu.Path, "/") + "/"
		if !strings.HasPrefix(u.Path, wantPrefix) {
			return fmt.Errorf("invalid GCP request URL path %q", u.Path)
		}
	} else {
		if u.Scheme != "https" {
			return fmt.Errorf("invalid GCP request URL scheme %q: must be https", u.Scheme)
		}
		if !strings.EqualFold(u.Host, "compute.googleapis.com") {
			return fmt.Errorf("invalid GCP request URL host %q: must be compute.googleapis.com", u.Host)
		}
		if !strings.HasPrefix(u.Path, "/compute/v1/") {
			return fmt.Errorf("invalid GCP request URL path %q", u.Path)
		}
	}

	for _, seg := range strings.Split(u.Path, "/") {
		if seg == "." || seg == ".." {
			return fmt.Errorf("invalid GCP request URL: path traversal segment %q", seg)
		}
	}
	if u.RawPath != "" {
		for _, seg := range strings.Split(u.RawPath, "/") {
			if seg == "." || seg == ".." {
				return fmt.Errorf("invalid GCP request URL: raw path traversal segment %q", seg)
			}
			decoded, err := url.PathUnescape(seg)
			if err != nil || decoded == "." || decoded == ".." || strings.ContainsAny(decoded, "/\\") {
				return fmt.Errorf("invalid GCP request URL: unsafe encoded path segment %q", seg)
			}
		}
	}
	return nil
}
