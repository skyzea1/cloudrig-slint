package main

import (
	"crypto/ed25519"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/pem"
	"fmt"
	"os"
	"strings"
)

// parseKey parses an Ed25519 private key from PKCS#8 PEM, hex (32-byte seed or 64-byte key),
// or standard base64 (32-byte seed or 64-byte key).
func parseKey(raw string) (ed25519.PrivateKey, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil, fmt.Errorf("signing key is empty")
	}
	if strings.Contains(s, "BEGIN ") {
		block, _ := pem.Decode([]byte(s))
		if block == nil {
			return nil, fmt.Errorf("invalid PEM block")
		}
		k, err := x509.ParsePKCS8PrivateKey(block.Bytes)
		if err != nil {
			return nil, err
		}
		priv, ok := k.(ed25519.PrivateKey)
		if !ok {
			return nil, fmt.Errorf("PEM key is not Ed25519")
		}
		return priv, nil
	}
	if b, err := hex.DecodeString(s); err == nil {
		if len(b) == ed25519.SeedSize {
			return ed25519.NewKeyFromSeed(b), nil
		}
		if len(b) == ed25519.PrivateKeySize {
			return ed25519.PrivateKey(b), nil
		}
	}
	if b, err := base64.StdEncoding.DecodeString(s); err == nil {
		if len(b) == ed25519.SeedSize {
			return ed25519.NewKeyFromSeed(b), nil
		}
		if len(b) == ed25519.PrivateKeySize {
			return ed25519.PrivateKey(b), nil
		}
	}
	return nil, fmt.Errorf("unsupported Ed25519 private key format")
}

func derivePublicKeyHex(rawKey string) (string, error) {
	priv, err := parseKey(rawKey)
	if err != nil {
		return "", err
	}
	pub := priv.Public().(ed25519.PublicKey)
	return hex.EncodeToString(pub), nil
}

func signManifestFile(rawKey, manifestPath, sigOutPath string) error {
	priv, err := parseKey(rawKey)
	if err != nil {
		return fmt.Errorf("parse signing key: %w", err)
	}
	data, err := os.ReadFile(manifestPath)
	if err != nil {
		return fmt.Errorf("read manifest: %w", err)
	}
	sig := ed25519.Sign(priv, data)
	pub := priv.Public().(ed25519.PublicKey)
	if !ed25519.Verify(pub, data, sig) {
		return fmt.Errorf("self-verification of Ed25519 signature failed")
	}
	if err := os.WriteFile(sigOutPath, []byte(hex.EncodeToString(sig)+"\n"), 0644); err != nil {
		return fmt.Errorf("write signature: %w", err)
	}
	return nil
}

func run(args []string, rawKey string) (string, error) {
	if len(args) < 1 {
		return "", fmt.Errorf("usage: release-sign <pubkey | sign <manifest> <sig_out>>")
	}
	switch args[0] {
	case "pubkey":
		if len(args) != 1 {
			return "", fmt.Errorf("usage: release-sign pubkey")
		}
		return derivePublicKeyHex(rawKey)
	case "sign":
		if len(args) != 3 {
			return "", fmt.Errorf("usage: release-sign sign <manifest> <sig_out>")
		}
		if err := signManifestFile(rawKey, args[1], args[2]); err != nil {
			return "", err
		}
		return "", nil
	default:
		return "", fmt.Errorf("unknown subcommand %q (expected 'pubkey' or 'sign')", args[0])
	}
}

func main() {
	out, err := run(os.Args[1:], os.Getenv("RELEASE_SIGNING_KEY"))
	if err != nil {
		fmt.Fprintf(os.Stderr, "release-sign: %v\n", err)
		os.Exit(1)
	}
	if out != "" {
		fmt.Print(out)
	}
}
