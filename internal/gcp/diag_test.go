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
	"testing"

	"github.com/skyzea1/cloudrig-slint/internal/diag"
)

func TestFormatGCEAPIErrorClassifiesTypedDiagnostics(t *testing.T) {
	tests := []struct {
		name       string
		statusCode int
		body       string
		wantCode   string
		wantHint   string
	}{
		{
			name:       "quota exceeded",
			statusCode: http.StatusForbidden,
			body:       `{"error":{"code":403,"message":"Quota 'GPUS_ALL_REGIONS' exceeded. Limit: 0.0 globally.","errors":[{"reason":"quotaExceeded","message":"Quota 'GPUS_ALL_REGIONS' exceeded."}]}}`,
			wantCode:   diag.CodeGCPQuotaExceeded,
			wantHint:   "Check Live GPU Quotas",
		},
		{
			name:       "zone resource pool exhausted",
			statusCode: http.StatusServiceUnavailable,
			body:       `{"error":{"code":503,"status":"RESOURCE_EXHAUSTED","message":"ZONE_RESOURCE_POOL_EXHAUSTED in asia-southeast1-a"}}`,
			wantCode:   diag.CodeGCPZoneStockout,
			wantHint:   "On-Demand",
		},
		{
			name:       "permission denied",
			statusCode: http.StatusForbidden,
			body:       `{"error":{"code":403,"status":"PERMISSION_DENIED","message":"Required 'compute.instances.create' permission"}}`,
			wantCode:   diag.CodeGCPPermissionDenied,
			wantHint:   "Compute Admin",
		},
		{
			name:       "unauthenticated",
			statusCode: http.StatusUnauthorized,
			body:       `{"error":{"code":401,"status":"UNAUTHENTICATED","message":"Request had invalid authentication credentials."}}`,
			wantCode:   diag.CodeGCPUnauthenticated,
			wantHint:   "gcloud auth login",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := formatGCEAPIError(http.MethodPost, "https://compute.googleapis.com/compute/v1/projects/p/zones/z/instances", tc.statusCode, []byte(tc.body))
			d, ok := diag.As(err)
			if !ok {
				t.Fatalf("expected *diag.DiagnosticError, got %T: %v", err, err)
			}
			if d.Code != tc.wantCode {
				t.Errorf("Code = %q, want %q", d.Code, tc.wantCode)
			}
			if !strings.Contains(d.Hint, tc.wantHint) {
				t.Errorf("Hint = %q, want substring %q", d.Hint, tc.wantHint)
			}
			var apiErr *APIError
			if !errors.As(err, &apiErr) || apiErr.StatusCode != tc.statusCode {
				t.Errorf("expected wrapped *APIError with status %d, got %+v", tc.statusCode, apiErr)
			}
		})
	}
}

func TestFormatGCEAPIErrorCapsLargeBody(t *testing.T) {
	huge := strings.Repeat("A", 16384)
	err := formatGCEAPIError(http.MethodGet, "https://compute.googleapis.com/x", 500, []byte(huge))
	d, ok := diag.As(err)
	if !ok {
		t.Fatalf("expected *diag.DiagnosticError, got %T", err)
	}
	if len(d.Detail) > diag.MaxDetailBytes {
		t.Fatalf("Detail length = %d, want <= %d", len(d.Detail), diag.MaxDetailBytes)
	}
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		t.Fatalf("expected wrapped *APIError")
	}
	if len(apiErr.Body) > diag.MaxDetailBytes {
		t.Fatalf("APIError.Body length = %d, want <= %d", len(apiErr.Body), diag.MaxDetailBytes)
	}
}

func TestPollOpClassifiesOperationErrors(t *testing.T) {
	tests := []struct {
		name     string
		opCode   string
		opMsg    string
		wantCode string
	}{
		{
			name:     "quota exceeded op",
			opCode:   "QUOTA_EXCEEDED",
			opMsg:    "Quota 'NVIDIA_T4_GPUS' exceeded. Limit: 0.0 in region asia-southeast1.",
			wantCode: diag.CodeGCPQuotaExceeded,
		},
		{
			name:     "zone stockout op",
			opCode:   "ZONE_RESOURCE_POOL_EXHAUSTED",
			opMsg:    "The zone 'projects/p/zones/asia-southeast1-a' does not have enough resources available.",
			wantCode: diag.CodeGCPZoneStockout,
		},
		{
			name:     "permission denied op",
			opCode:   "PERMISSION_DENIED",
			opMsg:    "Permission denied on resource.",
			wantCode: diag.CodeGCPPermissionDenied,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := newMockGCPClient(t, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"name":   "op-123",
					"status": "DONE",
					"error": map[string]any{
						"errors": []map[string]string{
							{"code": tc.opCode, "message": tc.opMsg},
						},
					},
				})
			})
			c.Zone = "asia-southeast1-a"
			err := c.waitOp(context.Background(), "op-123")
			d, ok := diag.As(err)
			if !ok {
				t.Fatalf("expected *diag.DiagnosticError, got %T: %v", err, err)
			}
			if d.Code != tc.wantCode {
				t.Errorf("Code = %q, want %q", d.Code, tc.wantCode)
			}
			if d.Hint == "" {
				t.Errorf("expected non-empty Hint for %s", tc.opCode)
			}
		})
	}
}

func TestTokenFromGcloudClassifiesStderr(t *testing.T) {
	orig := runGcloudTokenFunc
	t.Cleanup(func() { runGcloudTokenFunc = orig })

	tests := []struct {
		name     string
		stderr   string
		wantCode string
		wantHint string
	}{
		{
			name:     "invalid_grant reauth",
			stderr:   "ERROR: (gcloud.auth.print-access-token) There was a problem refreshing your current auth tokens: ('invalid_grant: Token has been expired or revoked.', ...)",
			wantCode: diag.CodeGCPAuthExpired,
			wantHint: "gcloud auth login",
		},
		{
			name:     "invalid_client",
			stderr:   "ERROR: invalid_client: The OAuth client was not found.",
			wantCode: diag.CodeGCPAuthInvalidClient,
			wantHint: "gcloud auth login",
		},
		{
			name:     "no active account",
			stderr:   "ERROR: (gcloud.auth.print-access-token) You do not currently have an active account selected.",
			wantCode: diag.CodeGCPAuthMissing,
			wantHint: "gcloud auth login",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			runGcloudTokenFunc = func(context.Context) (string, string, error) {
				return "", tc.stderr, errors.New("exit status 1")
			}
			_, err := tokenFromGcloud(context.Background())
			d, ok := diag.As(err)
			if !ok {
				t.Fatalf("expected *diag.DiagnosticError, got %T: %v", err, err)
			}
			if d.Code != tc.wantCode {
				t.Errorf("Code = %q, want %q", d.Code, tc.wantCode)
			}
			if !strings.Contains(d.Hint, tc.wantHint) {
				t.Errorf("Hint = %q, want substring %q", d.Hint, tc.wantHint)
			}
		})
	}
}

func TestTokenFromServiceAccountClassifiesInvalidGrant(t *testing.T) {
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate rsa key: %v", err)
	}
	pemBytes := pem.EncodeToMemory(&pem.Block{
		Type:  "RSA PRIVATE KEY",
		Bytes: x509.MarshalPKCS1PrivateKey(priv),
	})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":"invalid_grant","error_description":"Invalid JWT: Token must be a short-lived token."}`))
	}))
	defer srv.Close()

	origClient := tokenHTTPClient
	tokenHTTPClient = &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			cloned := req.Clone(req.Context())
			cloned.URL.Scheme = "http"
			cloned.URL.Host = strings.TrimPrefix(srv.URL, "http://")
			return srv.Client().Transport.RoundTrip(cloned)
		}),
	}
	t.Cleanup(func() { tokenHTTPClient = origClient })

	keyFile := filepath.Join(t.TempDir(), "sa.json")
	payload, _ := json.Marshal(serviceAccountKey{
		ClientEmail: "test@example.iam.gserviceaccount.com",
		PrivateKey:  string(pemBytes),
		TokenURI:    defaultTokenURI,
	})
	if err := os.WriteFile(keyFile, payload, 0o600); err != nil {
		t.Fatalf("write key file: %v", err)
	}

	_, _, err = tokenFromServiceAccount(context.Background(), keyFile)
	d, ok := diag.As(err)
	if !ok {
		t.Fatalf("expected *diag.DiagnosticError, got %T: %v", err, err)
	}
	if d.Code != diag.CodeGCPAuthExpired {
		t.Errorf("Code = %q, want %q", d.Code, diag.CodeGCPAuthExpired)
	}
	if !strings.Contains(d.Summary, "invalid_grant") {
		t.Errorf("Summary = %q, want mention of invalid_grant", d.Summary)
	}
	if d.Hint == "" {
		t.Errorf("expected non-empty Hint")
	}
	if strings.Contains(d.Detail, "PRIVATE KEY") {
		t.Errorf("Detail must not leak private key: %q", d.Detail)
	}
}
