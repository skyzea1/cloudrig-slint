package main

import (
	"crypto/ed25519"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/pem"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseKeyAllFormats(t *testing.T) {
	seed := make([]byte, ed25519.SeedSize)
	for i := range seed {
		seed[i] = byte(i + 1)
	}
	expectedPriv := ed25519.NewKeyFromSeed(seed)
	expectedPubHex := hex.EncodeToString(expectedPriv.Public().(ed25519.PublicKey))

	pkcs8, err := x509.MarshalPKCS8PrivateKey(expectedPriv)
	if err != nil {
		t.Fatalf("marshal pkcs8: %v", err)
	}
	pemBytes := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: pkcs8})

	cases := []struct {
		name string
		raw  string
	}{
		{"seed hex", hex.EncodeToString(seed)},
		{"private key hex", hex.EncodeToString(expectedPriv)},
		{"seed base64", base64.StdEncoding.EncodeToString(seed)},
		{"private key base64", base64.StdEncoding.EncodeToString(expectedPriv)},
		{"pkcs8 pem", string(pemBytes)},
		{"seed hex with whitespace", "  " + hex.EncodeToString(seed) + "\n"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotPub, err := derivePublicKeyHex(tc.raw)
			if err != nil {
				t.Fatalf("derivePublicKeyHex failed: %v", err)
			}
			if gotPub != expectedPubHex {
				t.Fatalf("pubkey mismatch: got %s, want %s", gotPub, expectedPubHex)
			}
		})
	}
}

func TestParseKeyRejectsInvalidInputs(t *testing.T) {
	invalid := []string{
		"",
		"   ",
		"not-a-valid-key",
		"deadbeef",
		"-----BEGIN PRIVATE KEY-----\ninvalid\n-----END PRIVATE KEY-----",
	}
	for _, raw := range invalid {
		if _, err := parseKey(raw); err == nil {
			t.Errorf("expected error for invalid key input %q", raw)
		}
	}
}

func TestSignManifestFileRoundTrip(t *testing.T) {
	seed := make([]byte, ed25519.SeedSize)
	for i := range seed {
		seed[i] = byte(0xA0 + i)
	}
	priv := ed25519.NewKeyFromSeed(seed)
	pub := priv.Public().(ed25519.PublicKey)
	rawKey := hex.EncodeToString(seed)

	dir := t.TempDir()
	manifestPath := filepath.Join(dir, "SHA256SUMS.txt")
	sigPath := filepath.Join(dir, "SHA256SUMS.txt.sig")

	manifest := []byte("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa  cloudrig-slint-gui-v0.6.0.exe\n")
	if err := os.WriteFile(manifestPath, manifest, 0644); err != nil {
		t.Fatalf("write manifest: %v", err)
	}

	if _, err := run([]string{"sign", manifestPath, sigPath}, rawKey); err != nil {
		t.Fatalf("run sign failed: %v", err)
	}

	sigRaw, err := os.ReadFile(sigPath)
	if err != nil {
		t.Fatalf("read sig: %v", err)
	}
	sigHex := strings.TrimSpace(string(sigRaw))
	if len(sigHex) != ed25519.SignatureSize*2 {
		t.Fatalf("unexpected signature hex length: got %d, want %d", len(sigHex), ed25519.SignatureSize*2)
	}
	sigBytes, err := hex.DecodeString(sigHex)
	if err != nil {
		t.Fatalf("decode sig hex: %v", err)
	}
	if !ed25519.Verify(pub, manifest, sigBytes) {
		t.Fatalf("ed25519 signature verification failed")
	}
}

func TestRunInvalidArgs(t *testing.T) {
	if _, err := run(nil, "00"); err == nil {
		t.Error("expected error for missing subcommand")
	}
	if _, err := run([]string{"unknown"}, "00"); err == nil {
		t.Error("expected error for unknown subcommand")
	}
	if _, err := run([]string{"sign", "only-one-arg"}, "00"); err == nil {
		t.Error("expected error for wrong sign arg count")
	}
}
