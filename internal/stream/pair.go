package stream

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"strings"
	"time"
)

const maxPairResponseBytes = 1 << 20 // 1 MiB

var (
	tailscaleCGNAT = netip.MustParsePrefix("100.64.0.0/10")
	tailscaleIPv6  = netip.MustParsePrefix("fd7a:115c:a1e0::/48")
)

// isPrivateOrTailscaleHost reports whether host is a loopback, private LAN, or
// Tailscale address/name where Sunshine's self-signed cert is expected.
func isPrivateOrTailscaleHost(host string) bool {
	h := strings.TrimSpace(strings.Trim(host, "[]"))
	if h == "" {
		return false
	}
	if addr, err := netip.ParseAddr(h); err == nil {
		return addr.IsLoopback() ||
			addr.IsPrivate() ||
			addr.IsLinkLocalUnicast() ||
			tailscaleCGNAT.Contains(addr) ||
			tailscaleIPv6.Contains(addr)
	}
	lower := strings.ToLower(h)
	return lower == "localhost" ||
		strings.HasSuffix(lower, ".ts.net") ||
		strings.HasSuffix(lower, ".local") ||
		strings.HasSuffix(lower, ".lan") ||
		!strings.Contains(lower, ".")
}

// PairSunshine submits a 4-digit Moonlight pairing PIN directly to Sunshine's
// HTTPS API over Tailscale or private LAN (port 47990) using Basic Auth.
func PairSunshine(ctx context.Context, host, user, pass, pin string) error {
	pin = strings.TrimSpace(pin)
	if len(pin) != 4 {
		return fmt.Errorf("moonlight PIN must be 4 digits (got %q)", pin)
	}
	host = strings.TrimSpace(host)
	if host == "" {
		return fmt.Errorf("target host IP is empty — ensure the VM is running and Tailscale is connected")
	}
	if !isPrivateOrTailscaleHost(host) {
		return fmt.Errorf("refusing to send Sunshine credentials over unverified TLS to public host %q; connect via Tailscale or private LAN", host)
	}

	endpoint := fmt.Sprintf("https://%s:47990/api/pin", host)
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
		Transport: &http.Transport{
			// Sunshine uses a self-signed cert; host is restricted to private/Tailscale above.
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
