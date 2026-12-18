package stream

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestIsPrivateOrTailscaleHost(t *testing.T) {
	tests := []struct {
		host string
		want bool
	}{
		// Valid private, loopback, and Tailscale IPs
		{"100.64.0.5", true},
		{"100.127.255.254", true},
		{"192.168.1.42", true},
		{"10.0.0.10", true},
		{"127.0.0.1", true},
		{"::1", true},
		{"[::1]", true},
		{"fd7a:115c:a1e0::1", true},
		{"[fd7a:115c:a1e0::1]", true},

		// Valid hostnames
		{"localhost", true},
		{"cloudrig-box", true},
		{"cloudrig-box.tailnet.ts.net", true},
		{"gaming-pc.local", true},
		{"desktop.lan", true},
		{"Gaming-PC.LOCAL", true},

		// Public IPs and hostnames
		{"8.8.8.8", false},
		{"34.126.10.20", false},
		{"2001:4860:4860::8888", false},
		{"[2001:4860:4860::8888]", false},
		{"example.com", false},
		{"", false},

		// URL-delimiter bypass attempts
		{"8.8.8.8/.local", false},
		{"127.0.0.1:8443/.local", false},
		{"example.com?.local", false},
		{"example.com#.local", false},
		{"user@host.local", false},
		{"evil.com\\.local", false},
		{"fe80::1%eth0", false},

		// Embedded ports, malformed brackets, trailing dots, invalid labels, whitespace
		{"127.0.0.1:47990", false},
		{"localhost:8080", false},
		{"[127.0.0.1]", false},
		{"[::1", false},
		{"::1]", false},
		{"gaming-pc.local.", false},
		{"localhost.", false},
		{".local", false},
		{".ts.net", false},
		{"a..local", false},
		{"-badhost", false},
		{"badhost-", false},
		{"host name", false},
		{"host\r\n", false},
		{" 127.0.0.1", false},

		// Numeric and hex single-label IP bypasses
		{"134744072", false},
		{"2130706433", false},
		{"010010010", false},
		{"0x08080808", false},
		{"0x7f000001", false},
		{"0X08080808", false},
	}
	for _, tc := range tests {
		if got := isPrivateOrTailscaleHost(tc.host); got != tc.want {
			t.Errorf("isPrivateOrTailscaleHost(%q) = %v, want %v", tc.host, got, tc.want)
		}
	}
}

func TestPairSunshineRejectsPublicHost(t *testing.T) {
	err := PairSunshine(context.Background(), "34.126.10.20", "cloudrig", "secret", "1234")
	if err == nil || !strings.Contains(err.Error(), "public host") {
		t.Fatalf("expected public host rejection, got %v", err)
	}
}

func TestPairSunshineEmptyHostAppliesToCloudAndOwnPC(t *testing.T) {
	err := PairSunshine(context.Background(), "", "cloudrig", "secret", "1234")
	if err == nil {
		t.Fatal("expected error for empty host, got nil")
	}
	msg := err.Error()
	if !strings.Contains(msg, "Own PC") || !strings.Contains(msg, "cloud VM") {
		t.Fatalf("expected error to mention both cloud VM and Own PC, got %q", msg)
	}
}

func TestPairSunshineRejectsCraftedHostWithoutConnecting(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"status":true}`))
	}))
	defer srv.Close()

	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatalf("parse test server URL: %v", err)
	}
	_, portStr, err := net.SplitHostPort(u.Host)
	if err != nil {
		t.Fatalf("split test server host:port: %v", err)
	}

	craftedHost := fmt.Sprintf("127.0.0.1:%s/.local", portStr)
	err = PairSunshine(context.Background(), craftedHost, "marker-user", "marker-pass", "1234")
	if err == nil {
		t.Fatalf("expected crafted host %q to be rejected", craftedHost)
	}
	if hits.Load() != 0 {
		t.Fatalf("expected 0 requests to test server, got %d", hits.Load())
	}
}

func TestPairSunshineRefusesRedirect(t *testing.T) {
	var targetHits atomic.Int32
	target := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetHits.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"status":true}`))
	}))
	defer target.Close()

	var primaryHits atomic.Int32
	primary := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		primaryHits.Add(1)
		http.Redirect(w, r, target.URL+"/steal", http.StatusTemporaryRedirect)
	}))
	defer primary.Close()

	u, err := url.Parse(primary.URL)
	if err != nil {
		t.Fatalf("parse primary test server URL: %v", err)
	}
	host, portStr, err := net.SplitHostPort(u.Host)
	if err != nil {
		t.Fatalf("split primary test server host:port: %v", err)
	}

	err = pairSunshine(context.Background(), host, portStr, "marker-user", "marker-pass", "1234")
	if err == nil {
		t.Fatal("expected HTTP 307 redirect to be refused, got nil error")
	}
	if !errors.Is(err, errRedirectNotAllowed) {
		t.Fatalf("expected errRedirectNotAllowed, got %v", err)
	}
	if primaryHits.Load() != 1 {
		t.Fatalf("expected 1 request to primary server, got %d", primaryHits.Load())
	}
	if targetHits.Load() != 0 {
		t.Fatalf("expected 0 requests to redirect target, got %d", targetHits.Load())
	}
}

func TestPairSunshineValidHostSuccess(t *testing.T) {
	var gotPath, gotUser, gotPass string
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotUser, gotPass, _ = r.BasicAuth()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":true}`))
	}))
	defer srv.Close()

	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatalf("parse test server URL: %v", err)
	}
	host, portStr, err := net.SplitHostPort(u.Host)
	if err != nil {
		t.Fatalf("split test server host:port: %v", err)
	}

	if err := pairSunshine(context.Background(), host, portStr, "cloudrig", "secret", "1234"); err != nil {
		t.Fatalf("expected valid pairing to succeed, got %v", err)
	}
	if gotPath != "/api/pin" {
		t.Fatalf("expected path /api/pin, got %q", gotPath)
	}
	if gotUser != "cloudrig" || gotPass != "secret" {
		t.Fatalf("unexpected basic auth credentials: user=%q pass=%q", gotUser, gotPass)
	}
}

func TestValidatePairPIN(t *testing.T) {
	valid := []struct {
		in   string
		want string
	}{
		{"0000", "0000"},
		{"1234", "1234"},
		{" 9876 ", "9876"},
	}
	for _, tc := range valid {
		got, err := ValidatePairPIN(tc.in)
		if err != nil || got != tc.want {
			t.Errorf("ValidatePairPIN(%q) = (%q, %v), want (%q, nil)", tc.in, got, err, tc.want)
		}
	}

	invalid := []string{
		"",
		"   ",
		"123",
		"12345",
		"abcd",
		"12a4",
		"12 4",
		"éé",    // 4 UTF-8 bytes, 2 chars, non-ASCII
		"１2",    // fullwidth digit + ASCII digit = 4 UTF-8 bytes
		"123\n", // trimmed len 3
	}
	for _, pin := range invalid {
		if got, err := ValidatePairPIN(pin); err == nil {
			t.Errorf("ValidatePairPIN(%q) = (%q, nil), want error", pin, got)
		}
	}
}

func TestPairSunshineValidationErrors(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name       string
		host       string
		pin        string
		wantSubstr string
	}{
		{name: "empty pin", host: "127.0.0.1", pin: "", wantSubstr: "must be 4 digits"},
		{name: "whitespace pin", host: "127.0.0.1", pin: "   ", wantSubstr: "must be 4 digits"},
		{name: "too short pin", host: "127.0.0.1", pin: "123", wantSubstr: "must be 4 digits"},
		{name: "too long pin", host: "127.0.0.1", pin: "12345", wantSubstr: "must be 4 digits"},
		{name: "empty host", host: "", pin: "1234", wantSubstr: "target host IP is empty"},
		{name: "whitespace host", host: "   ", pin: "1234", wantSubstr: "target host IP is empty"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			err := pairSunshine(context.Background(), tc.host, "47990", "cloudrig", "secret", tc.pin)
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.wantSubstr)
			}
			if !strings.Contains(err.Error(), tc.wantSubstr) {
				t.Fatalf("got error %q, want substring %q", err.Error(), tc.wantSubstr)
			}
		})
	}
}

func TestPairSunshineRejectsNonDigitPINWithoutHTTP(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"status":true}`))
	}))
	defer srv.Close()

	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatalf("parse test server URL: %v", err)
	}
	host, portStr, err := net.SplitHostPort(u.Host)
	if err != nil {
		t.Fatalf("split test server host:port: %v", err)
	}

	for _, badPIN := range []string{"", "abcd", "12a4", "éé", "123", "12345"} {
		err := pairSunshine(context.Background(), host, portStr, "cloudrig", "secret", badPIN)
		if err == nil || !strings.Contains(err.Error(), "4 digits") {
			t.Fatalf("pin %q: expected 4-digit PIN error, got %v", badPIN, err)
		}
	}
	if hits.Load() != 0 {
		t.Fatalf("expected 0 HTTP requests for invalid PINs, got %d", hits.Load())
	}
}

func TestPairSunshineRetriesTransientConnectionResetAndSucceeds(t *testing.T) {
	var attempts atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := attempts.Add(1)
		if n == 1 {
			hj, ok := w.(http.Hijacker)
			if !ok {
				t.Errorf("ResponseWriter does not support Hijacker")
				return
			}
			conn, _, err := hj.Hijack()
			if err != nil {
				t.Errorf("hijack failed: %v", err)
				return
			}
			_ = conn.Close()
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":true}`))
	}))
	defer srv.Close()

	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatalf("parse test server URL: %v", err)
	}
	host, portStr, err := net.SplitHostPort(u.Host)
	if err != nil {
		t.Fatalf("split test server host:port: %v", err)
	}

	opts := pairOptions{
		dialTimeout:         time.Second,
		tlsHandshakeTimeout: time.Second,
		attemptTimeout:      2 * time.Second,
		totalTimeout:        5 * time.Second,
		maxAttempts:         3,
		backoffs:            []time.Duration{10 * time.Millisecond, 20 * time.Millisecond},
	}
	if err := pairSunshineWithOptions(context.Background(), host, portStr, "cloudrig", "secret", "1234", opts); err != nil {
		t.Fatalf("expected transient reset on attempt 1 to recover on attempt 2, got %v", err)
	}
	if got := attempts.Load(); got != 2 {
		t.Fatalf("expected 2 attempts, got %d", got)
	}
}

func TestPairSunshineDialTimeoutRetriesAndStopsAtMaxAttempts(t *testing.T) {
	var dialCalls atomic.Int32
	opts := pairOptions{
		dialTimeout:         40 * time.Millisecond,
		tlsHandshakeTimeout: 40 * time.Millisecond,
		attemptTimeout:      120 * time.Millisecond,
		totalTimeout:        2 * time.Second,
		maxAttempts:         3,
		backoffs:            []time.Duration{10 * time.Millisecond, 10 * time.Millisecond},
		dialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			dialCalls.Add(1)
			return nil, &net.OpError{Op: "dial", Net: network, Err: context.DeadlineExceeded}
		},
	}

	err := pairSunshineWithOptions(context.Background(), "127.0.0.1", "47990", "cloudrig", "secret", "1234", opts)
	if err == nil {
		t.Fatal("expected dial timeout error, got nil")
	}
	if got := dialCalls.Load(); got != 3 {
		t.Fatalf("expected 3 dial attempts, got %d", got)
	}
}

func TestPairSunshineTLSHandshakeTimeout(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen tcp: %v", err)
	}
	defer ln.Close()

	var accepted atomic.Int32
	done := make(chan struct{})
	defer close(done)
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			accepted.Add(1)
			go func(c net.Conn) {
				defer c.Close()
				<-done
			}(conn)
		}
	}()

	host, portStr, err := net.SplitHostPort(ln.Addr().String())
	if err != nil {
		t.Fatalf("split listener addr: %v", err)
	}

	opts := pairOptions{
		dialTimeout:         500 * time.Millisecond,
		tlsHandshakeTimeout: 80 * time.Millisecond,
		attemptTimeout:      500 * time.Millisecond,
		totalTimeout:        2 * time.Second,
		maxAttempts:         2,
		backoffs:            []time.Duration{10 * time.Millisecond},
	}
	start := time.Now()
	err = pairSunshineWithOptions(context.Background(), host, portStr, "cloudrig", "secret", "1234", opts)
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("expected TLS handshake timeout error, got nil")
	}
	if !strings.Contains(strings.ToLower(err.Error()), "timeout") && !strings.Contains(strings.ToLower(err.Error()), "timed out") {
		t.Fatalf("expected timeout error, got %v", err)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("TLS handshake timeout took too long: %v", elapsed)
	}
	if got := accepted.Load(); got != 2 {
		t.Fatalf("expected 2 attempts against stalled TLS listener, got %d", got)
	}
}

func TestPairSunshineHonorsContextCancelDuringBackoff(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	var dialCalls atomic.Int32
	opts := pairOptions{
		dialTimeout:         50 * time.Millisecond,
		tlsHandshakeTimeout: 50 * time.Millisecond,
		attemptTimeout:      100 * time.Millisecond,
		totalTimeout:        5 * time.Second,
		maxAttempts:         3,
		backoffs:            []time.Duration{2 * time.Second, 2 * time.Second},
		dialContext: func(dctx context.Context, network, addr string) (net.Conn, error) {
			dialCalls.Add(1)
			go func() {
				time.Sleep(20 * time.Millisecond)
				cancel()
			}()
			return nil, io.ErrUnexpectedEOF
		},
	}

	start := time.Now()
	err := pairSunshineWithOptions(ctx, "127.0.0.1", "47990", "cloudrig", "secret", "1234", opts)
	elapsed := time.Since(start)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	if elapsed > time.Second {
		t.Fatalf("expected fast cancellation during backoff, took %v", elapsed)
	}
	if got := dialCalls.Load(); got != 1 {
		t.Fatalf("expected 1 attempt before cancellation, got %d", got)
	}
}

func TestPairSunshineNoRetryOnAuthAndClientErrors(t *testing.T) {
	tests := []struct {
		name       string
		statusCode int
		body       string
		wantSubstr string
	}{
		{
			name:       "http 401 unauthorized",
			statusCode: http.StatusUnauthorized,
			body:       "Unauthorized",
			wantSubstr: "Sunshine authentication failed (HTTP 401)",
		},
		{
			name:       "http 403 sunshine auth failure",
			statusCode: http.StatusForbidden,
			body:       "Forbidden",
			wantSubstr: "Sunshine authentication failed (HTTP 403)",
		},
		{
			name:       "http 400 bad request",
			statusCode: http.StatusBadRequest,
			body:       "invalid pin format",
			wantSubstr: "Sunshine rejected PIN (HTTP 400)",
		},
		{
			name:       "http 500 internal server error",
			statusCode: http.StatusInternalServerError,
			body:       "server crash",
			wantSubstr: "Sunshine returned a server error (HTTP 500)",
		},
		{
			name:       "status false rejected pin",
			statusCode: http.StatusOK,
			body:       `{"status":false}`,
			wantSubstr: "status=false",
		},
		{
			name:       "malformed non-json 200 response",
			statusCode: http.StatusOK,
			body:       `<html>not json</html>`,
			wantSubstr: "parse Sunshine pairing response JSON",
		},
		{
			name:       "missing status field in json 200 response",
			statusCode: http.StatusOK,
			body:       `{"ok":true}`,
			wantSubstr: "missing status field",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var hits atomic.Int32
			srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hits.Add(1)
				w.WriteHeader(tc.statusCode)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()

			u, err := url.Parse(srv.URL)
			if err != nil {
				t.Fatalf("parse test server URL: %v", err)
			}
			host, portStr, err := net.SplitHostPort(u.Host)
			if err != nil {
				t.Fatalf("split test server host:port: %v", err)
			}

			secretPass := "super-secret-sunshine-pass"
			err = pairSunshine(context.Background(), host, portStr, "cloudrig", secretPass, "1234")
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.wantSubstr)
			}
			if !strings.Contains(err.Error(), tc.wantSubstr) {
				t.Fatalf("error = %q, want substring %q", err.Error(), tc.wantSubstr)
			}
			if strings.Contains(err.Error(), secretPass) {
				t.Fatalf("error leaked SUNSHINE_PASS: %q", err.Error())
			}
			if got := hits.Load(); got != 1 {
				t.Fatalf("expected exactly 1 attempt (no retries), got %d", got)
			}
		})
	}
}

func TestPairSunshineContextCancelAndTimeout(t *testing.T) {
	t.Parallel()

	t.Run("pre-cancelled context", func(t *testing.T) {
		t.Parallel()
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"status":true}`))
		}))
		defer srv.Close()

		u, _ := url.Parse(srv.URL)
		host, portStr, _ := net.SplitHostPort(u.Host)

		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		err := pairSunshine(ctx, host, portStr, "cloudrig", "secret", "1234")
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
	})

	t.Run("request timeout", func(t *testing.T) {
		t.Parallel()
		release := make(chan struct{})
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-release:
			case <-r.Context().Done():
			}
		}))
		defer func() {
			close(release)
			srv.Close()
		}()

		u, _ := url.Parse(srv.URL)
		host, portStr, _ := net.SplitHostPort(u.Host)

		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()

		err := pairSunshine(ctx, host, portStr, "cloudrig", "secret", "1234")
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected context.DeadlineExceeded, got %v", err)
		}
	})
}

// startFakeDNSServer launches a local UDP DNS server on 127.0.0.1:0 that
// answers A (IPv4) and AAAA (IPv6) queries with the provided addresses, and
// temporarily points net.DefaultResolver at it for the duration of the test.
func startFakeDNSServer(t *testing.T, addrs ...netip.Addr) {
	t.Helper()

	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen fake DNS UDP socket: %v", err)
	}

	var v4Addrs, v6Addrs []netip.Addr
	for _, a := range addrs {
		if a.Is4() {
			v4Addrs = append(v4Addrs, a)
		} else if a.Is6() {
			v6Addrs = append(v6Addrs, a)
		}
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		buf := make([]byte, 1500)
		for {
			n, peer, err := pc.ReadFrom(buf)
			if err != nil {
				return
			}
			resp := buildFakeDNSResponse(buf[:n], v4Addrs, v6Addrs)
			if len(resp) > 0 {
				_, _ = pc.WriteTo(resp, peer)
			}
		}
	}()

	dnsAddr := pc.LocalAddr().String()
	origResolver := net.DefaultResolver
	net.DefaultResolver = &net.Resolver{
		PreferGo: true,
		Dial: func(ctx context.Context, network, address string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "udp", dnsAddr)
		},
	}

	t.Cleanup(func() {
		net.DefaultResolver = origResolver
		_ = pc.Close()
		<-done
	})
}

func buildFakeDNSResponse(req []byte, v4Addrs, v6Addrs []netip.Addr) []byte {
	if len(req) < 12 {
		return nil
	}
	// Parse end of QNAME starting at byte 12.
	idx := 12
	for idx < len(req) {
		l := int(req[idx])
		idx++
		if l == 0 {
			break
		}
		idx += l
	}
	if idx+4 > len(req) {
		return nil
	}
	qtype := binary.BigEndian.Uint16(req[idx : idx+2])
	qEnd := idx + 4

	var matching []netip.Addr
	switch qtype {
	case 1: // A
		matching = v4Addrs
	case 28: // AAAA
		matching = v6Addrs
	}

	resp := make([]byte, 0, qEnd+len(matching)*28)
	// Header: copy ID, set QR=1, AA=1, preserve RD, RA=1, RCODE=0.
	resp = append(resp, req[0], req[1], (req[2]&0x01)|0x84, 0x80)
	resp = binary.BigEndian.AppendUint16(resp, 1)                     // QDCOUNT
	resp = binary.BigEndian.AppendUint16(resp, uint16(len(matching))) // ANCOUNT
	resp = binary.BigEndian.AppendUint16(resp, 0)                     // NSCOUNT
	resp = binary.BigEndian.AppendUint16(resp, 0)                     // ARCOUNT
	// Echo Question section verbatim.
	resp = append(resp, req[12:qEnd]...)

	for _, addr := range matching {
		// Pointer to QNAME at offset 12.
		resp = append(resp, 0xc0, 0x0c)
		if qtype == 1 {
			resp = binary.BigEndian.AppendUint16(resp, 1)  // TYPE A
			resp = binary.BigEndian.AppendUint16(resp, 1)  // CLASS IN
			resp = binary.BigEndian.AppendUint32(resp, 60) // TTL
			resp = binary.BigEndian.AppendUint16(resp, 4)  // RDLENGTH
			b := addr.As4()
			resp = append(resp, b[:]...)
		} else {
			resp = binary.BigEndian.AppendUint16(resp, 28) // TYPE AAAA
			resp = binary.BigEndian.AppendUint16(resp, 1)  // CLASS IN
			resp = binary.BigEndian.AppendUint32(resp, 60) // TTL
			resp = binary.BigEndian.AppendUint16(resp, 16) // RDLENGTH
			b := addr.As16()
			resp = append(resp, b[:]...)
		}
	}
	return resp
}

func TestIsAllowedIPUnmapsIPv4MappedIPv6(t *testing.T) {
	tests := []struct {
		addr string
		want bool
	}{
		{"::ffff:127.0.0.1", true},
		{"::ffff:100.64.0.5", true},
		{"::ffff:192.168.1.10", true},
		{"::ffff:0.0.0.0", false},
		{"::ffff:8.8.8.8", false},
		{"0.0.0.0", false},
		{"::", false},
	}
	for _, tc := range tests {
		ip := netip.MustParseAddr(tc.addr)
		if got := isAllowedIP(ip); got != tc.want {
			t.Errorf("isAllowedIP(%q) = %v, want %v", tc.addr, got, tc.want)
		}
	}
}

func TestPairSunshineRejectsDisallowedResolvedIP(t *testing.T) {
	ln, err := net.Listen("tcp4", "0.0.0.0:0")
	if err != nil {
		t.Fatalf("listen TLS test server on 0.0.0.0:0: %v", err)
	}
	var hits atomic.Int32
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":true}`))
	}))
	srv.Listener = ln
	srv.StartTLS()
	defer srv.Close()

	_, portStr, err := net.SplitHostPort(ln.Addr().String())
	if err != nil {
		t.Fatalf("split listener host:port: %v", err)
	}

	cases := []struct {
		name      string
		resolved  []netip.Addr
		wantInErr string
	}{
		{
			name:      "unspecified 0.0.0.0",
			resolved:  []netip.Addr{netip.MustParseAddr("0.0.0.0")},
			wantInErr: "0.0.0.0",
		},
		{
			name:      "public IPv4",
			resolved:  []netip.Addr{netip.MustParseAddr("8.8.8.8")},
			wantInErr: "8.8.8.8",
		},
		{
			name:      "mixed allowed and disallowed records",
			resolved:  []netip.Addr{netip.MustParseAddr("127.0.0.1"), netip.MustParseAddr("8.8.8.8")},
			wantInErr: "8.8.8.8",
		},
		{
			name:      "IPv4-mapped IPv6 public address",
			resolved:  []netip.Addr{netip.MustParseAddr("::ffff:8.8.8.8")},
			wantInErr: "8.8.8.8",
		},
		{
			name:      "zero resolved records",
			resolved:  nil,
			wantInErr: "resolve Sunshine host",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			hits.Store(0)
			startFakeDNSServer(t, tc.resolved...)

			for _, host := range []string{"evil.ts.net", "untrusted-single-label", "spoofed.local"} {
				err := pairSunshine(context.Background(), host, portStr, "marker-user", "marker-pass", "1234")
				if err == nil {
					t.Fatalf("host %q: expected error for resolved %v, got nil", host, tc.resolved)
				}
				if !strings.Contains(err.Error(), tc.wantInErr) {
					t.Fatalf("host %q: expected error containing %q, got %v", host, tc.wantInErr, err)
				}
			}
			if hits.Load() != 0 {
				t.Fatalf("expected 0 requests to TLS server, got %d", hits.Load())
			}
		})
	}
}

func TestPairSunshineAllowsResolvedLoopbackHost(t *testing.T) {
	var gotPath, gotUser, gotPass, gotSNI string
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotUser, gotPass, _ = r.BasicAuth()
		if r.TLS != nil {
			gotSNI = r.TLS.ServerName
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":true}`))
	}))
	defer srv.Close()

	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatalf("parse test server URL: %v", err)
	}
	_, portStr, err := net.SplitHostPort(u.Host)
	if err != nil {
		t.Fatalf("split test server host:port: %v", err)
	}

	startFakeDNSServer(t, netip.MustParseAddr("127.0.0.1"))

	const host = "cloudrig-box.tailnet.ts.net"
	if err := pairSunshine(context.Background(), host, portStr, "cloudrig", "secret", "1234"); err != nil {
		t.Fatalf("expected pairing with loopback-resolved hostname to succeed, got %v", err)
	}
	if gotPath != "/api/pin" {
		t.Fatalf("expected path /api/pin, got %q", gotPath)
	}
	if gotUser != "cloudrig" || gotPass != "secret" {
		t.Fatalf("unexpected basic auth credentials: user=%q pass=%q", gotUser, gotPass)
	}
	if gotSNI != host {
		t.Fatalf("expected TLS ServerName %q to be preserved, got %q", host, gotSNI)
	}
}

func TestCheckSunshinePairingRejectsPublicHost(t *testing.T) {
	st, err := CheckSunshinePairing(context.Background(), "34.126.10.20", "cloudrig", "secret")
	if err == nil || !strings.Contains(err.Error(), "public host") {
		t.Fatalf("expected public host rejection, got status=%+v err=%v", st, err)
	}
	if st.Status != "unknown" || st.Paired {
		t.Fatalf("expected unknown/unpaired status, got %+v", st)
	}
}

func TestCheckSunshinePairingRefusesRedirect(t *testing.T) {
	var targetHits atomic.Int32
	target := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetHits.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"status":"true","named_certs":[{"name":"PC","uuid":"1"}]}`))
	}))
	defer target.Close()

	primary := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/steal", http.StatusTemporaryRedirect)
	}))
	defer primary.Close()

	u, err := url.Parse(primary.URL)
	if err != nil {
		t.Fatalf("parse primary test server URL: %v", err)
	}
	host, portStr, err := net.SplitHostPort(u.Host)
	if err != nil {
		t.Fatalf("split primary test server host:port: %v", err)
	}

	st, err := checkSunshinePairing(context.Background(), host, portStr, "cloudrig", "secret")
	if err == nil || !errors.Is(err, errRedirectNotAllowed) {
		t.Fatalf("expected errRedirectNotAllowed, got status=%+v err=%v", st, err)
	}
	if st.Status != "unknown" {
		t.Fatalf("expected unknown status on redirect, got %+v", st)
	}
	if targetHits.Load() != 0 {
		t.Fatalf("expected 0 requests to redirect target, got %d", targetHits.Load())
	}
}

func TestCheckSunshinePairingResponses(t *testing.T) {
	cases := []struct {
		name       string
		statusCode int
		body       string
		wantStatus string
		wantPaired bool
		wantCount  int
		wantErr    bool
	}{
		{
			name:       "paired with string status",
			statusCode: http.StatusOK,
			body:       `{"status":"true","named_certs":[{"name":"Desktop","uuid":"abc-123"},{"name":"Laptop","uuid":"def-456"}]}`,
			wantStatus: "paired",
			wantPaired: true,
			wantCount:  2,
		},
		{
			name:       "unpaired empty named_certs",
			statusCode: http.StatusOK,
			body:       `{"status":true,"named_certs":[]}`,
			wantStatus: "unpaired",
			wantPaired: false,
			wantCount:  0,
		},
		{
			name:       "status false error",
			statusCode: http.StatusOK,
			body:       `{"status":"false","named_certs":[]}`,
			wantStatus: "unknown",
			wantErr:    true,
		},
		{
			name:       "http 401 unauthorized",
			statusCode: http.StatusUnauthorized,
			body:       `unauthorized`,
			wantStatus: "unknown",
			wantErr:    true,
		},
		{
			name:       "invalid json",
			statusCode: http.StatusOK,
			body:       `not-json`,
			wantStatus: "unknown",
			wantErr:    true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var gotMethod, gotPath, gotUser, gotPass string
			srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gotMethod = r.Method
				gotPath = r.URL.Path
				gotUser, gotPass, _ = r.BasicAuth()
				w.WriteHeader(tc.statusCode)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()

			u, err := url.Parse(srv.URL)
			if err != nil {
				t.Fatalf("parse server URL: %v", err)
			}
			host, portStr, err := net.SplitHostPort(u.Host)
			if err != nil {
				t.Fatalf("split host:port: %v", err)
			}

			st, err := checkSunshinePairing(context.Background(), host, portStr, "cloudrig", "secret")
			if gotMethod != http.MethodGet {
				t.Errorf("expected GET method, got %q", gotMethod)
			}
			if gotPath != "/api/clients/list" {
				t.Errorf("expected /api/clients/list path, got %q", gotPath)
			}
			if gotUser != "cloudrig" || gotPass != "secret" {
				t.Errorf("unexpected basic auth: user=%q pass=%q", gotUser, gotPass)
			}
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error, got nil (status=%+v)", st)
				}
			} else if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if st.Status != tc.wantStatus || st.Paired != tc.wantPaired || st.ClientCount != tc.wantCount {
				t.Fatalf("got %+v, want status=%q paired=%v count=%d", st, tc.wantStatus, tc.wantPaired, tc.wantCount)
			}
		})
	}
}

func TestPairSunshineHTTPAndResponseErrors(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name       string
		statusCode int
		body       string
		wantErr    bool
		wantSubstr string
	}{
		{
			name:       "http 400 bad request",
			statusCode: http.StatusBadRequest,
			body:       "invalid pin format",
			wantErr:    true,
			wantSubstr: "Sunshine rejected PIN (HTTP 400)",
		},
		{
			name:       "http 401 unauthorized",
			statusCode: http.StatusUnauthorized,
			body:       "Unauthorized",
			wantErr:    true,
			wantSubstr: "Sunshine authentication failed (HTTP 401)",
		},
		{
			name:       "http 500 internal server error",
			statusCode: http.StatusInternalServerError,
			body:       "server crash",
			wantErr:    true,
			wantSubstr: "Sunshine returned a server error (HTTP 500)",
		},
		{
			name:       "status false payload",
			statusCode: http.StatusOK,
			body:       `{"status":false}`,
			wantErr:    true,
			wantSubstr: "status=false",
		},
		{
			name:       "malformed json on 200 rejected",
			statusCode: http.StatusOK,
			body:       "ok",
			wantErr:    true,
			wantSubstr: "parse Sunshine pairing response JSON",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.statusCode)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()

			u, err := url.Parse(srv.URL)
			if err != nil {
				t.Fatalf("parse server URL: %v", err)
			}
			host, portStr, err := net.SplitHostPort(u.Host)
			if err != nil {
				t.Fatalf("split host/port: %v", err)
			}

			err = pairSunshine(context.Background(), host, portStr, "cloudrig", "secret", "1234")
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error containing %q, got nil", tc.wantSubstr)
				}
				if !strings.Contains(err.Error(), tc.wantSubstr) {
					t.Fatalf("got error %q, want substring %q", err.Error(), tc.wantSubstr)
				}
			} else if err != nil {
				t.Fatalf("expected nil error, got %v", err)
			}
		})
	}
}
