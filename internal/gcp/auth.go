package gcp

import (
	"cmp"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/skyzea1/cloudrig-slint/internal/toolpath"
)

const (
	defaultTokenURI       = "https://oauth2.googleapis.com/token"
	maxTokenResponseBytes = 1 << 20 // 1 MiB
)

var tokenHTTPClient = &http.Client{Timeout: 15 * time.Second}

type serviceAccountKey struct {
	ClientEmail string `json:"client_email"`
	PrivateKey  string `json:"private_key"`
	TokenURI    string `json:"token_uri"`
}

type tokenResponse struct {
	AccessToken string `json:"access_token"`
	ExpiresIn   int    `json:"expires_in"`
	Error       string `json:"error"`
	ErrorDesc   string `json:"error_description"`
}

// AccessToken obtains a Google Cloud OAuth2 Bearer token either from a Service
// Account JSON key file (pure Go RS256 JWT, zero external deps) or by falling
// back to `gcloud auth print-access-token`.
func AccessToken(ctx context.Context, credFile string) (string, error) {
	tok, _, err := accessTokenWithExpiry(ctx, credFile)
	return tok, err
}

func accessTokenWithExpiry(ctx context.Context, credFile string) (string, time.Time, error) {
	if credFile == "" {
		credFile = os.Getenv("GOOGLE_APPLICATION_CREDENTIALS")
	}
	if credFile != "" {
		return tokenFromServiceAccount(ctx, credFile)
	}
	tok, err := tokenFromGcloud(ctx)
	if err != nil {
		return "", time.Time{}, err
	}
	return tok, time.Now().Add(15 * time.Minute), nil
}

func tokenFromGcloud(ctx context.Context) (string, error) {
	cmd := exec.CommandContext(ctx, toolpath.Command("gcloud"), "auth", "print-access-token")
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("gcp auth failed: set GCP_CREDENTIALS_FILE to a service account JSON key or run `gcloud auth login`: %w", err)
	}
	tok := strings.TrimSpace(string(out))
	if tok == "" {
		return "", fmt.Errorf("gcloud returned an empty access token; run `gcloud auth login`")
	}
	return tok, nil
}

func tokenFromServiceAccount(ctx context.Context, path string) (string, time.Time, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", time.Time{}, fmt.Errorf("read GCP credentials file %q: %w", path, err)
	}
	var sa serviceAccountKey
	if err := json.Unmarshal(raw, &sa); err != nil {
		return "", time.Time{}, fmt.Errorf("parse GCP service account JSON: %w", err)
	}
	if sa.ClientEmail == "" || sa.PrivateKey == "" {
		return "", time.Time{}, fmt.Errorf("gcp service account JSON missing client_email or private_key")
	}
	tokenURI := cmp.Or(sa.TokenURI, defaultTokenURI)

	privKey, err := parsePrivateKey(sa.PrivateKey)
	if err != nil {
		return "", time.Time{}, err
	}

	now := time.Now()
	header := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"RS256","typ":"JWT"}`))
	claimsMap := map[string]any{
		"iss":   sa.ClientEmail,
		"scope": "https://www.googleapis.com/auth/cloud-platform",
		"aud":   tokenURI,
		"iat":   now.Unix(),
		"exp":   now.Unix() + 3600,
	}
	claimsJSON, err := json.Marshal(claimsMap)
	if err != nil {
		return "", time.Time{}, fmt.Errorf("marshal GCP JWT claims: %w", err)
	}
	claims := base64.RawURLEncoding.EncodeToString(claimsJSON)

	signingInput := header + "." + claims
	digest := sha256.Sum256([]byte(signingInput))
	sig, err := rsa.SignPKCS1v15(rand.Reader, privKey, crypto.SHA256, digest[:])
	if err != nil {
		return "", time.Time{}, fmt.Errorf("sign GCP JWT: %w", err)
	}
	assertion := signingInput + "." + base64.RawURLEncoding.EncodeToString(sig)

	form := url.Values{}
	form.Set("grant_type", "urn:ietf:params:oauth:grant-type:jwt-bearer")
	form.Set("assertion", assertion)

	encodedForm := form.Encode()
	var resp *http.Response
	for attempt := 0; attempt < 3; attempt++ {
		req, reqErr := http.NewRequestWithContext(ctx, http.MethodPost, tokenURI, strings.NewReader(encodedForm))
		if reqErr != nil {
			return "", time.Time{}, reqErr
		}
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		resp, err = tokenHTTPClient.Do(req)
		if err == nil {
			break
		}
		if attempt < 2 && ctx.Err() == nil {
			time.Sleep(time.Duration(attempt+1) * 600 * time.Millisecond)
		}
	}
	if err != nil {
		return "", time.Time{}, fmt.Errorf("request GCP OAuth2 token: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxTokenResponseBytes))
	if err != nil {
		return "", time.Time{}, fmt.Errorf("read GCP token response: %w", err)
	}
	var tr tokenResponse
	if err := json.Unmarshal(body, &tr); err != nil {
		return "", time.Time{}, fmt.Errorf("decode GCP token response: %w", err)
	}
	if resp.StatusCode != http.StatusOK || tr.AccessToken == "" {
		return "", time.Time{}, fmt.Errorf("gcp OAuth2 error (%d): %s %s", resp.StatusCode, tr.Error, tr.ErrorDesc)
	}
	ttl := 55 * time.Minute
	if tr.ExpiresIn > 0 {
		ttl = time.Duration(tr.ExpiresIn) * time.Second
	}
	return tr.AccessToken, now.Add(ttl), nil
}

func parsePrivateKey(pemStr string) (*rsa.PrivateKey, error) {
	block, _ := pem.Decode([]byte(strings.TrimSpace(pemStr)))
	if block == nil {
		return nil, fmt.Errorf("invalid PEM private_key in GCP credentials file")
	}
	if k, err := x509.ParsePKCS8PrivateKey(block.Bytes); err == nil {
		if rk, ok := k.(*rsa.PrivateKey); ok {
			return rk, nil
		}
		return nil, fmt.Errorf("gcp private_key is not RSA")
	}
	rk, err := x509.ParsePKCS1PrivateKey(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("parse GCP private_key: %w", err)
	}
	return rk, nil
}
