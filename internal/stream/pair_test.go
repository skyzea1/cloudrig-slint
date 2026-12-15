package stream

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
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

func TestPairSunshineUnauthorized401(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte("Unauthorized"))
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

	err = pairSunshine(context.Background(), host, portStr, "wrong-user", "wrong-pass", "1234")
	if err == nil {
		t.Fatal("expected HTTP 401 error, got nil")
	}
	if !strings.Contains(err.Error(), "sunshine rejected PIN (401)") {
		t.Fatalf("expected 401 rejection message, got %q", err.Error())
	}
}
