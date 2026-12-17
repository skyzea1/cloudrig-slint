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

	"github.com/skyzea1/cloudrig-slint/internal/diag"
)

const (
	maxPairResponseBytes        = 1 << 20 // 1 MiB
	sunshinePairPort            = "47990"
	defaultPairDialTimeout      = 3 * time.Second
	defaultPairTLSHandshakeWait = 4 * time.Second
	defaultPairAttemptTimeout   = 8 * time.Second
	defaultPairTotalTimeout     = 25 * time.Second
	defaultPairMaxAttempts      = 3
	sunshineStatusCheckWait     = 5 * time.Second
)

// PairingStatus reports whether Sunshine has at least one paired Moonlight client.
type PairingStatus struct {
	Host        string `json:"host,omitempty"`
	Status      string `json:"status"` // "paired" | "unpaired" | "unknown"
	Paired      bool   `json:"paired"`
	ClientCount int    `json:"client_count"`
	Error       string `json:"error,omitempty"`
}

func newSunshineHTTPClient(timeout time.Duration) *http.Client {
	return &http.Client{
		Timeout: timeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return errRedirectNotAllowed
		},
		Transport: &http.Transport{
			// Validate every resolved IP before dialing and connect to the validated IP
			// literal directly so DNS rebinding cannot bypass isAllowedIP.
			DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
				return dialAllowedSunshine(ctx, &net.Dialer{Timeout: defaultPairDialTimeout}, network, addr)
			},
			// Sunshine uses a self-signed cert; host and resolved IPs are restricted to
			// loopback, private LAN, or Tailscale addresses above.
			TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
		},
	}
}

var (
	tailscaleCGNAT        = netip.MustParsePrefix("100.64.0.0/10")
	tailscaleIPv6         = netip.MustParsePrefix("fd7a:115c:a1e0::/48")
	errRedirectNotAllowed = errors.New("redirects are not allowed for Sunshine pairing")
	defaultPairBackoffs   = []time.Duration{500 * time.Millisecond, 1 * time.Second}
)

// ValidatePairPIN trims surrounding whitespace and verifies that pin consists
// of exactly 4 ASCII digits.
func ValidatePairPIN(pin string) (string, error) {
	trimmed := strings.TrimSpace(pin)
	if len(trimmed) != 4 {
		return "", fmt.Errorf("moonlight PIN must be 4 digits (got %q)", trimmed)
	}
	for i := 0; i < len(trimmed); i++ {
		if trimmed[i] < '0' || trimmed[i] > '9' {
			return "", fmt.Errorf("moonlight PIN must be 4 digits (got %q)", trimmed)
		}
	}
	return trimmed, nil
}

func isAllowedIP(addr netip.Addr) bool {
	addr = addr.Unmap()
	return addr.IsLoopback() ||
		addr.IsPrivate() ||
		addr.IsLinkLocalUnicast() ||
		tailscaleCGNAT.Contains(addr) ||
		tailscaleIPv6.Contains(addr)
}

func newAllowedSunshineDialer(timeout time.Duration) func(ctx context.Context, network, addr string) (net.Conn, error) {
	dialer := &net.Dialer{
		Timeout:   timeout,
		KeepAlive: 30 * time.Second,
	}
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		return dialAllowedSunshine(ctx, dialer, network, addr)
	}
}

func dialAllowedSunshine(ctx context.Context, dialer *net.Dialer, network, addr string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, fmt.Errorf("invalid Sunshine dial address %q: %w", addr, err)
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

type pairOptions struct {
	dialTimeout         time.Duration
	tlsHandshakeTimeout time.Duration
	attemptTimeout      time.Duration
	totalTimeout        time.Duration
	maxAttempts         int
	backoffs            []time.Duration
	dialContext         func(ctx context.Context, network, addr string) (net.Conn, error)
}

func defaultPairOptions() pairOptions {
	return pairOptions{
		dialTimeout:         defaultPairDialTimeout,
		tlsHandshakeTimeout: defaultPairTLSHandshakeWait,
		attemptTimeout:      defaultPairAttemptTimeout,
		totalTimeout:        defaultPairTotalTimeout,
		maxAttempts:         defaultPairMaxAttempts,
		backoffs:            defaultPairBackoffs,
	}
}

func (o pairOptions) withDefaults() pairOptions {
	d := defaultPairOptions()
	if o.dialTimeout <= 0 {
		o.dialTimeout = d.dialTimeout
	}
	if o.tlsHandshakeTimeout <= 0 {
		o.tlsHandshakeTimeout = d.tlsHandshakeTimeout
	}
	if o.attemptTimeout <= 0 {
		o.attemptTimeout = d.attemptTimeout
	}
	if o.totalTimeout <= 0 {
		o.totalTimeout = d.totalTimeout
	}
	if o.maxAttempts <= 0 {
		o.maxAttempts = d.maxAttempts
	}
	if o.backoffs == nil {
		o.backoffs = d.backoffs
	}
	return o
}

func isTransientPairError(ctx context.Context, err error) bool {
	if err == nil || ctx.Err() != nil || errors.Is(err, errRedirectNotAllowed) {
		return false
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return true
	}
	lower := strings.ToLower(err.Error())
	return strings.Contains(lower, "connection reset") ||
		strings.Contains(lower, "forcibly closed") ||
		strings.Contains(lower, "broken pipe") ||
		strings.Contains(lower, "tls handshake timeout") ||
		strings.Contains(lower, "unexpected eof") ||
		strings.Contains(lower, "i/o timeout")
}

func sleepPairBackoff(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// PairSunshine submits a 4-digit Moonlight pairing PIN directly to Sunshine's
// HTTPS API over Tailscale or private LAN (port 47990) using Basic Auth.
func PairSunshine(ctx context.Context, host, user, pass, pin string) error {
	return pairSunshineWithOptions(ctx, host, sunshinePairPort, user, pass, pin, defaultPairOptions())
}

func pairSunshine(ctx context.Context, host, port, user, pass, pin string) error {
	return pairSunshineWithOptions(ctx, host, port, user, pass, pin, defaultPairOptions())
}

func pairSunshineWithOptions(ctx context.Context, host, port, user, pass, pin string, rawOpts pairOptions) error {
	pin, err := ValidatePairPIN(pin)
	if err != nil {
		return err
	}
	host = strings.TrimSpace(host)
	if host == "" {
		return fmt.Errorf("target host IP is empty — ensure your cloud VM or Own PC is online and reachable via Tailscale or LAN")
	}
	cleanHost, ok := parsePrivateOrTailscaleHost(host)
	if !ok {
		return fmt.Errorf("refusing to send Sunshine credentials over unverified TLS to public host %q; connect via Tailscale or private LAN", host)
	}

	opts := rawOpts.withDefaults()
	pairCtx, cancel := context.WithTimeout(ctx, opts.totalTimeout)
	defer cancel()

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

	dialFn := opts.dialContext
	if dialFn == nil {
		dialFn = newAllowedSunshineDialer(opts.dialTimeout)
	}
	transport := &http.Transport{
		// Validate every resolved IP before dialing and connect to the validated IP
		// literal directly so DNS rebinding cannot bypass isAllowedIP.
		DialContext:         dialFn,
		TLSHandshakeTimeout: opts.tlsHandshakeTimeout,
		// Sunshine uses a self-signed cert; host and resolved IPs are restricted to
		// loopback, private LAN, or Tailscale addresses above.
		TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
	}
	defer transport.CloseIdleConnections()

	client := &http.Client{
		Timeout: opts.attemptTimeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return errRedirectNotAllowed
		},
		Transport: transport,
	}

	var lastErr error
	for attempt := 0; attempt < opts.maxAttempts; attempt++ {
		if pairCtx.Err() != nil {
			if lastErr != nil {
				return classifySunshineTransportError(endpoint, lastErr)
			}
			return classifySunshineTransportError(endpoint, pairCtx.Err())
		}

		req, err := http.NewRequestWithContext(pairCtx, http.MethodPost, endpoint, bytes.NewReader(body))
		if err != nil {
			return err
		}
		req.SetBasicAuth(user, pass)
		req.Header.Set("Content-Type", "application/json")

		resp, err := client.Do(req)
		if err != nil {
			lastErr = err
			if attempt+1 < opts.maxAttempts && isTransientPairError(pairCtx, err) {
				backoff := time.Duration(0)
				if attempt < len(opts.backoffs) {
					backoff = opts.backoffs[attempt]
				} else if len(opts.backoffs) > 0 {
					backoff = opts.backoffs[len(opts.backoffs)-1]
				}
				if sleepErr := sleepPairBackoff(pairCtx, backoff); sleepErr != nil {
					return classifySunshineTransportError(endpoint, sleepErr)
				}
				continue
			}
			return classifySunshineTransportError(endpoint, err)
		}

		raw, readErr := io.ReadAll(io.LimitReader(resp.Body, maxPairResponseBytes))
		_ = resp.Body.Close()
		if readErr != nil {
			lastErr = readErr
			if attempt+1 < opts.maxAttempts && isTransientPairError(pairCtx, readErr) {
				backoff := time.Duration(0)
				if attempt < len(opts.backoffs) {
					backoff = opts.backoffs[attempt]
				} else if len(opts.backoffs) > 0 {
					backoff = opts.backoffs[len(opts.backoffs)-1]
				}
				if sleepErr := sleepPairBackoff(pairCtx, backoff); sleepErr != nil {
					return diag.New(
						diag.CodeSunshineHTTPError,
						"Failed to read response from Sunshine",
						"Check that the VM is running and Tailscale is connected, then retry pairing.",
						sleepErr.Error(),
						sleepErr,
					)
				}
				continue
			}
			return diag.New(
				diag.CodeSunshineHTTPError,
				"Failed to read response from Sunshine",
				"Check that the VM is running and Tailscale is connected, then retry pairing.",
				readErr.Error(),
				readErr,
			)
		}

		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return classifySunshineHTTPError(resp.StatusCode, raw)
		}

		var parsed struct {
			Status *bool `json:"status"`
		}
		if err := json.Unmarshal(raw, &parsed); err != nil {
			return diag.New(
				diag.CodeSunshineHTTPError,
				"Failed to parse Sunshine pairing response JSON",
				"Check that Sunshine is running and reachable on port 47990, then retry pairing.",
				err.Error(),
				err,
			)
		}
		if parsed.Status == nil {
			return diag.New(
				diag.CodeSunshineHTTPError,
				"Failed to parse Sunshine pairing response JSON: missing status field",
				"Check that Sunshine is running and reachable on port 47990, then retry pairing.",
				string(raw),
				nil,
			)
		}
		if !*parsed.Status {
			return diag.New(
				diag.CodeSunshineHTTPError,
				"Sunshine rejected the PIN (status=false)",
				"Ensure Moonlight is open on the 4-digit PIN screen and enter the fresh PIN.",
				string(raw),
				nil,
			)
		}
		return nil
	}

	return classifySunshineTransportError(endpoint, lastErr)
}

// CheckSunshinePairing queries Sunshine's HTTPS API over Tailscale or private LAN
// (GET https://<host>:47990/api/clients/list) using Basic Auth to check whether
// at least one Moonlight client is paired.
func CheckSunshinePairing(ctx context.Context, host, user, pass string) (PairingStatus, error) {
	return checkSunshinePairing(ctx, host, sunshinePairPort, user, pass)
}

func parseSunshineStatusFlag(raw json.RawMessage) (val bool, present bool) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return false, false
	}
	var b bool
	if err := json.Unmarshal(raw, &b); err == nil {
		return b, true
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		switch strings.ToLower(strings.TrimSpace(s)) {
		case "true", "1":
			return true, true
		case "false", "0":
			return false, true
		}
	}
	return false, false
}

func checkSunshinePairing(ctx context.Context, host, port, user, pass string) (PairingStatus, error) {
	st := PairingStatus{Status: "unknown"}
	host = strings.TrimSpace(host)
	if host == "" {
		err := fmt.Errorf("target host IP is empty — ensure the VM is running and Tailscale is connected")
		st.Error = err.Error()
		return st, err
	}
	cleanHost, ok := parsePrivateOrTailscaleHost(host)
	if !ok {
		err := fmt.Errorf("refusing to send Sunshine credentials over unverified TLS to public host %q; connect via Tailscale or private LAN", host)
		st.Error = err.Error()
		return st, err
	}
	st.Host = cleanHost

	endpointURL := url.URL{
		Scheme: "https",
		Host:   net.JoinHostPort(cleanHost, port),
		Path:   "/api/clients/list",
	}
	endpoint := endpointURL.String()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		st.Error = err.Error()
		return st, err
	}
	req.SetBasicAuth(user, pass)

	client := newSunshineHTTPClient(sunshineStatusCheckWait)
	resp, err := client.Do(req)
	if err != nil {
		err = fmt.Errorf("connect to Sunshine at %s: %w", endpoint, err)
		st.Error = err.Error()
		return st, err
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxPairResponseBytes))
	if err != nil {
		err = fmt.Errorf("read Sunshine clients list: %w", err)
		st.Error = err.Error()
		return st, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		err = fmt.Errorf("sunshine clients list failed (%d): %s", resp.StatusCode, strings.TrimSpace(string(raw)))
		st.Error = err.Error()
		return st, err
	}

	var parsed struct {
		Status     json.RawMessage    `json:"status"`
		NamedCerts *[]json.RawMessage `json:"named_certs"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		err = fmt.Errorf("parse Sunshine clients list: %w", err)
		st.Error = err.Error()
		return st, err
	}
	statusOK, hasStatus := parseSunshineStatusFlag(parsed.Status)
	if hasStatus && !statusOK {
		err := fmt.Errorf("sunshine clients list returned status=false")
		st.Error = err.Error()
		return st, err
	}
	if parsed.NamedCerts == nil && !hasStatus {
		err := fmt.Errorf("unexpected Sunshine clients list response")
		st.Error = err.Error()
		return st, err
	}

	count := 0
	if parsed.NamedCerts != nil {
		count = len(*parsed.NamedCerts)
	}
	st.ClientCount = count
	st.Paired = count > 0
	if st.Paired {
		st.Status = "paired"
	} else {
		st.Status = "unpaired"
	}
	return st, nil
}

func classifySunshineTransportError(endpoint string, err error) *diag.DiagnosticError {
	if errors.Is(err, errRedirectNotAllowed) {
		return diag.New(
			diag.CodeSunshineRedirectBlocked,
			"Sunshine pairing refused an unexpected HTTP redirect",
			"Verify the target IP belongs to your CloudRig VM running Sunshine.",
			err.Error(),
			err,
		)
	}
	lower := strings.ToLower(err.Error())
	if strings.Contains(lower, "refusing to connect to sunshine host") ||
		strings.Contains(lower, "resolve sunshine host") {
		summary := err.Error()
		var urlErr *url.Error
		if errors.As(err, &urlErr) && urlErr.Err != nil {
			summary = urlErr.Err.Error()
		}
		return diag.New(
			diag.CodeSunshineUnreachable,
			summary,
			"Verify the target host resolves to a Tailscale or private LAN IP address.",
			err.Error(),
			err,
		)
	}
	var netErr net.Error
	isTimeout := errors.Is(err, context.DeadlineExceeded) ||
		(errors.As(err, &netErr) && netErr.Timeout()) ||
		strings.Contains(lower, "timeout") ||
		strings.Contains(lower, "timed out")
	if isTimeout {
		return diag.New(
			diag.CodeSunshineTimeout,
			fmt.Sprintf("Connection timeout while connecting to Sunshine at %s", endpoint),
			"Ensure the VM is running, Tailscale is connected, and Sunshine has finished starting.",
			err.Error(),
			err,
		)
	}
	if strings.Contains(lower, "connection refused") {
		return diag.New(
			diag.CodeSunshineUnreachable,
			"Could not connect to Sunshine (connection refused)",
			"First-boot setup may still be in progress. Click Check Bootstrap to confirm Sunshine is running.",
			err.Error(),
			err,
		)
	}
	if strings.Contains(lower, "no route to host") ||
		strings.Contains(lower, "network is unreachable") ||
		strings.Contains(lower, "no such host") {
		return diag.New(
			diag.CodeSunshineUnreachable,
			"Sunshine host is unreachable over the network",
			"Check that Tailscale is connected on this PC and the VM is running.",
			err.Error(),
			err,
		)
	}
	return diag.New(
		diag.CodeSunshineUnreachable,
		fmt.Sprintf("Failed to connect to Sunshine at %s", endpoint),
		"Verify Tailscale is connected and Sunshine is running on port 47990.",
		err.Error(),
		err,
	)
}

func classifySunshineHTTPError(statusCode int, raw []byte) *diag.DiagnosticError {
	bounded := diag.SanitizeDetail(string(raw), diag.MaxDetailBytes)
	switch {
	case statusCode == http.StatusUnauthorized || statusCode == http.StatusForbidden:
		return diag.New(
			diag.CodeSunshineUnauthorized,
			fmt.Sprintf("Sunshine authentication failed (HTTP %d)", statusCode),
			"Verify your Sunshine username and password in Config match the credentials configured on the VM.",
			bounded,
			nil,
		)
	case statusCode >= 500:
		return diag.New(
			diag.CodeSunshineServerError,
			fmt.Sprintf("Sunshine returned a server error (HTTP %d)", statusCode),
			"Check Sunshine status via Check Bootstrap or restart Sunshine on the VM, then retry pairing.",
			bounded,
			nil,
		)
	default:
		return diag.New(
			diag.CodeSunshineHTTPError,
			fmt.Sprintf("Sunshine rejected PIN (HTTP %d)", statusCode),
			"Ensure Moonlight is waiting on the 4-digit PIN screen and try pairing again.",
			bounded,
			nil,
		)
	}
}
