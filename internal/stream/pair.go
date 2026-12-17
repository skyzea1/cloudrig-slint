package stream

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"time"
	"unicode"
)

const (
	maxPairResponseBytes = 1 << 20 // 1 MiB
	sunshinePairPort     = "47990"
)

var (
	tailscaleCGNAT        = netip.MustParsePrefix("100.64.0.0/10")
	tailscaleIPv6         = netip.MustParsePrefix("fd7a:115c:a1e0::/48")
	errRedirectNotAllowed = errors.New("redirects are not allowed for Sunshine pairing")
)

func isAllowedIP(addr netip.Addr) bool {
	addr = addr.Unmap()
	return addr.IsLoopback() ||
		addr.IsPrivate() ||
		addr.IsLinkLocalUnicast() ||
		tailscaleCGNAT.Contains(addr) ||
		tailscaleIPv6.Contains(addr)
}

func dialAllowedSunshine(ctx context.Context, network, addr string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, fmt.Errorf("invalid Sunshine dial address %q: %w", addr, err)
	}

	dialer := &net.Dialer{
		Timeout:   15 * time.Second,
		KeepAlive: 30 * time.Second,
	}

	if ip, err := netip.ParseAddr(host); err == nil {
		ip = ip.Unmap()
		if !isAllowedIP(ip) {
			return nil, fmt.Errorf("refusing to connect to Sunshine host %q: disallowed IP %s", host, ip)
		}
		return dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
	}

	ipNetwork := "ip"
	switch network {
	case "tcp4":
		ipNetwork = "ip4"
	case "tcp6":
		ipNetwork = "ip6"
	}

	ips, err := net.DefaultResolver.LookupNetIP(ctx, ipNetwork, host)
	if err != nil {
		return nil, fmt.Errorf("resolve Sunshine host %q: %w", host, err)
	}
	if len(ips) == 0 {
		return nil, fmt.Errorf("resolve Sunshine host %q: no IP addresses returned", host)
	}

	allowed := make([]netip.Addr, 0, len(ips))
	for _, ip := range ips {
		ip = ip.Unmap()
		if !isAllowedIP(ip) {
			return nil, fmt.Errorf("refusing to connect to Sunshine host %q: resolved disallowed IP %s", host, ip)
		}
		allowed = append(allowed, ip)
	}

	var lastErr error
	for _, ip := range allowed {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		conn, dialErr := dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
		if dialErr == nil {
			return conn, nil
		}
		lastErr = dialErr
	}
	return nil, lastErr
}

func isValidDNSLabel(label string) bool {
	if len(label) == 0 || len(label) > 63 {
		return false
	}
	if label[0] == '-' || label[len(label)-1] == '-' {
		return false
	}
	for i := 0; i < len(label); i++ {
		c := label[i]
		if !((c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-') {
			return false
		}
	}
	return true
}

func isNumericOrHexLabel(label string) bool {
	if len(label) == 0 {
		return false
	}
	allDigits := true
	for i := 0; i < len(label); i++ {
		if label[i] < '0' || label[i] > '9' {
			allDigits = false
			break
		}
	}
	if allDigits {
		return true
	}
	if strings.HasPrefix(label, "0x") && len(label) > 2 {
		for i := 2; i < len(label); i++ {
			c := label[i]
			if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
				return false
			}
		}
		return true
	}
	return false
}

// parsePrivateOrTailscaleHost validates host syntax and reports whether it is a
// loopback, private LAN, or Tailscale address/name where Sunshine's self-signed
// cert is expected. It returns a normalized host suitable for net.JoinHostPort.
func parsePrivateOrTailscaleHost(host string) (string, bool) {
	if host == "" {
		return "", false
	}
	for _, r := range host {
		if r <= 0x20 || r == 0x7f || unicode.IsSpace(r) || unicode.IsControl(r) {
			return "", false
		}
	}
	if strings.ContainsAny(host, "/?#@\\%") {
		return "", false
	}

	if strings.HasPrefix(host, "[") || strings.HasSuffix(host, "]") {
		if !strings.HasPrefix(host, "[") || !strings.HasSuffix(host, "]") {
			return "", false
		}
		inner := host[1 : len(host)-1]
		if inner == "" || strings.ContainsAny(inner, "[]") {
			return "", false
		}
		addr, err := netip.ParseAddr(inner)
		if err != nil || !addr.Is6() {
			return "", false
		}
		if !isAllowedIP(addr) {
			return "", false
		}
		return addr.String(), true
	}

	if strings.ContainsAny(host, "[]") {
		return "", false
	}

	if addr, err := netip.ParseAddr(host); err == nil {
		if !isAllowedIP(addr) {
			return "", false
		}
		return addr.String(), true
	}

	// Non-IP hosts must not contain colons (no embedded ports or malformed IPv6)
	// or leading/trailing dots.
	if strings.Contains(host, ":") || strings.HasPrefix(host, ".") || strings.HasSuffix(host, ".") {
		return "", false
	}

	lower := strings.ToLower(host)
	if len(lower) > 253 {
		return "", false
	}
	labels := strings.Split(lower, ".")
	for _, label := range labels {
		if !isValidDNSLabel(label) {
			return "", false
		}
	}
	if len(labels) == 1 && isNumericOrHexLabel(labels[0]) {
		return "", false
	}

	if lower == "localhost" ||
		strings.HasSuffix(lower, ".ts.net") ||
		strings.HasSuffix(lower, ".local") ||
		strings.HasSuffix(lower, ".lan") ||
		len(labels) == 1 {
		return lower, true
	}
	return "", false
}

// isPrivateOrTailscaleHost reports whether host is a loopback, private LAN, or
// Tailscale address/name where Sunshine's self-signed cert is expected.
func isPrivateOrTailscaleHost(host string) bool {
	_, ok := parsePrivateOrTailscaleHost(host)
	return ok
}

// PairSunshine submits a 4-digit Moonlight pairing PIN directly to Sunshine's
// HTTPS API over Tailscale or private LAN (port 47990) using Basic Auth.
func PairSunshine(ctx context.Context, host, user, pass, pin string) error {
	return pairSunshine(ctx, host, sunshinePairPort, user, pass, pin)
}

func pairSunshine(ctx context.Context, host, port, user, pass, pin string) error {
	pin = strings.TrimSpace(pin)
	if len(pin) != 4 {
		return fmt.Errorf("moonlight PIN must be 4 digits (got %q)", pin)
	}
	host = strings.TrimSpace(host)
	if host == "" {
		return fmt.Errorf("target host IP is empty — ensure your cloud VM or Own PC is online and reachable via Tailscale or LAN")
	}
	cleanHost, ok := parsePrivateOrTailscaleHost(host)
	if !ok {
		return fmt.Errorf("refusing to send Sunshine credentials over unverified TLS to public host %q; connect via Tailscale or private LAN", host)
	}

	endpointURL := url.URL{
		Scheme: "https",
		Host:   net.JoinHostPort(cleanHost, port),
		Path:   "/api/pin",
	}
	endpoint := endpointURL.String()
	body, err := json.Marshal(map[string]string{"pin": pin})
	if err != nil {
		return fmt.Errorf("encode Sunshine PIN payload: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.SetBasicAuth(user, pass)
	req.Header.Set("Content-Type", "application/json")

	client := &http.Client{
		Timeout: 15 * time.Second,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return errRedirectNotAllowed
		},
		Transport: &http.Transport{
			// Validate every resolved IP before dialing and connect to the validated IP
			// literal directly so DNS rebinding cannot bypass isAllowedIP.
			DialContext: dialAllowedSunshine,
			// Sunshine uses a self-signed cert; host and resolved IPs are restricted to
			// loopback, private LAN, or Tailscale addresses above.
			TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
		},
	}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("connect to Sunshine at %s: %w", endpoint, err)
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxPairResponseBytes))
	if err != nil {
		return fmt.Errorf("read Sunshine response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("sunshine rejected PIN (%d): %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	var parsed struct {
		Status bool `json:"status"`
	}
	if err := json.Unmarshal(raw, &parsed); err == nil && !parsed.Status {
		return fmt.Errorf("sunshine pairing returned status=false (ensure Moonlight is waiting on the PIN screen)")
	}
	return nil
}
