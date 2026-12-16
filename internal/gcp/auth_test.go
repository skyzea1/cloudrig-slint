package gcp

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func TestValidateTokenURI(t *testing.T) {
	valid := []string{
		"https://oauth2.googleapis.com/token",
		"https://accounts.google.com/o/oauth2/token",
		"https://OAUTH2.GOOGLEAPIS.COM/token",
		"https://ACCOUNTS.GOOGLE.COM/o/oauth2/token",
		"HTTPS://oauth2.googleapis.com/token",
	}
	for _, u := range valid {
		if err := validateTokenURI(u); err != nil {
			t.Errorf("validateTokenURI(%q) unexpected error: %v", u, err)
		}
	}

	invalid := []struct {
		name string
		uri  string
	}{
		{name: "http scheme", uri: "http://oauth2.googleapis.com/token"},
		{name: "http loopback", uri: "http://127.0.0.1:8080/canary-token"},
		{name: "https loopback", uri: "https://127.0.0.1/token"},
		{name: "https metadata ip", uri: "https://169.254.169.254/computeMetadata/v1/instance/service-accounts/default/token"},
		{name: "arbitrary host", uri: "https://evil.example.com/token"},
		{name: "suffix host trick", uri: "https://oauth2.googleapis.com.evil.com/token"},
		{name: "non-default port", uri: "https://oauth2.googleapis.com:8443/token"},
		{name: "explicit 443 port", uri: "https://oauth2.googleapis.com:443/token"},
		{name: "wrong path for oauth2 host", uri: "https://oauth2.googleapis.com/o/oauth2/token"},
		{name: "wrong path for accounts host", uri: "https://accounts.google.com/token"},
		{name: "trailing slash", uri: "https://oauth2.googleapis.com/token/"},
		{name: "userinfo credentials", uri: "https://user:pass@oauth2.googleapis.com/token"},
		{name: "userinfo host confusion", uri: "https://oauth2.googleapis.com@evil.example.com/token"},
		{name: "query string", uri: "https://oauth2.googleapis.com/token?foo=bar"},
		{name: "empty query marker", uri: "https://oauth2.googleapis.com/token?"},
		{name: "fragment", uri: "https://oauth2.googleapis.com/token#frag"},
		{name: "empty fragment marker", uri: "https://oauth2.googleapis.com/token#"},
		{name: "backslash", uri: `https://oauth2.googleapis.com\token`},
		{name: "dot segment", uri: "https://oauth2.googleapis.com/./token"},
		{name: "dotdot traversal", uri: "https://oauth2.googleapis.com/foo/../token"},
		{name: "encoded traversal", uri: "https://oauth2.googleapis.com/%2e%2e/token"},
		{name: "percent encoded path", uri: "https://oauth2.googleapis.com/%74oken"},
		{name: "empty", uri: ""},
		{name: "whitespace", uri: "   "},
	}
	for _, tc := range invalid {
		t.Run(tc.name, func(t *testing.T) {
			if err := validateTokenURI(tc.uri); err == nil {
				t.Errorf("validateTokenURI(%q) succeeded, expected error", tc.uri)
			}
		})
	}
}

func TestTokenFromServiceAccountRejectsUntrustedTokenURIBeforeSending(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate RSA key: %v", err)
	}
	pemBytes := pem.EncodeToMemory(&pem.Block{
		Type:  "RSA PRIVATE KEY",
		Bytes: x509.MarshalPKCS1PrivateKey(key),
	})

	saPath := filepath.Join(t.TempDir(), "sa.json")
	payload, err := json.Marshal(map[string]string{
		"type":         "service_account",
		"client_email": "test@example-project.iam.gserviceaccount.com",
		"private_key":  string(pemBytes),
		"token_uri":    srv.URL + "/canary-token",
	})
	if err != nil {
		t.Fatalf("marshal sa.json: %v", err)
	}
	if err := os.WriteFile(saPath, payload, 0o600); err != nil {
		t.Fatalf("write sa.json: %v", err)
	}

	_, _, err = tokenFromServiceAccount(context.Background(), saPath)
	if err == nil {
		t.Fatal("tokenFromServiceAccount succeeded for untrusted loopback token_uri, expected error")
	}
	if !strings.Contains(err.Error(), "token_uri") {
		t.Errorf("expected token_uri validation error, got: %v", err)
	}
	if got := hits.Load(); got != 0 {
		t.Errorf("expected 0 requests to loopback listener, got %d", got)
	}
}

func TestTokenFromServiceAccountValidatesTokenURIBeforeParsingPrivateKey(t *testing.T) {
	saPath := filepath.Join(t.TempDir(), "sa.json")
	payload, err := json.Marshal(map[string]string{
		"client_email": "test@example-project.iam.gserviceaccount.com",
		"private_key":  "not-a-valid-pem",
		"token_uri":    "http://127.0.0.1:12345/token",
	})
	if err != nil {
		t.Fatalf("marshal sa.json: %v", err)
	}
	if err := os.WriteFile(saPath, payload, 0o600); err != nil {
		t.Fatalf("write sa.json: %v", err)
	}

	_, _, err = tokenFromServiceAccount(context.Background(), saPath)
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if !strings.Contains(err.Error(), "token_uri") {
		t.Errorf("expected token_uri validation error before private_key parsing, got: %v", err)
	}
}

func TestTokenFromServiceAccountEmptyTokenURIFallsBackToDefault(t *testing.T) {
	saPath := filepath.Join(t.TempDir(), "sa.json")
	payload, err := json.Marshal(map[string]string{
		"client_email": "test@example-project.iam.gserviceaccount.com",
		"private_key":  "not-a-valid-pem",
		"token_uri":    "",
	})
	if err != nil {
		t.Fatalf("marshal sa.json: %v", err)
	}
	if err := os.WriteFile(saPath, payload, 0o600); err != nil {
		t.Fatalf("write sa.json: %v", err)
	}

	_, _, err = tokenFromServiceAccount(context.Background(), saPath)
	if err == nil {
		t.Fatal("expected private_key parse error, got nil")
	}
	if !strings.Contains(err.Error(), "invalid PEM private_key") {
		t.Errorf("expected empty token_uri to pass validation and reach parsePrivateKey, got: %v", err)
	}
}

func TestTokenHTTPClientRejectsRedirects(t *testing.T) {
	var targetHits atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer target.Close()

	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/steal", http.StatusFound)
	}))
	defer redirector.Close()

	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, redirector.URL, strings.NewReader("assertion=jwt"))
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	resp, err := tokenHTTPClient.Do(req)
	if resp != nil {
		resp.Body.Close()
	}
	if err == nil {
		t.Fatal("expected tokenHTTPClient.Do to reject redirect, got nil error")
	}
	if !errors.Is(err, errTokenRedirectNotAllowed) {
		t.Errorf("expected errTokenRedirectNotAllowed, got: %v", err)
	}
	if got := targetHits.Load(); got != 0 {
		t.Errorf("expected 0 requests to redirect target, got %d", got)
	}
}
