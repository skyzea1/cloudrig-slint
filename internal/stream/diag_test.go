package stream

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"

	"github.com/skyzea1/cloudrig-slint/internal/diag"
)

func TestFetchBootstrapLogClassifiesSSHFailures(t *testing.T) {
	orig := runSSHOutput
	t.Cleanup(func() { runSSHOutput = orig })

	tests := []struct {
		name     string
		output   string
		runErr   error
		wantCode string
		wantHint string
	}{
		{
			name:     "offline tailscale peer",
			output:   "ssh: connect to host 100.64.0.10 port 22: No route to host",
			runErr:   errors.New("exit status 255"),
			wantCode: diag.CodeSSHTailscaleOffline,
			wantHint: "Tailscale",
		},
		{
			name:     "connection timeout",
			output:   "ssh: connect to host 100.64.0.10 port 22: Connection timed out",
			runErr:   errors.New("exit status 255"),
			wantCode: diag.CodeSSHTimeout,
			wantHint: "Check Bootstrap",
		},
		{
			name:     "host key mismatch",
			output:   "WARNING: REMOTE HOST IDENTIFICATION HAS CHANGED!\nHost key verification failed.",
			runErr:   errors.New("exit status 255"),
			wantCode: diag.CodeSSHHostKeyMismatch,
			wantHint: "ssh-keygen -R",
		},
		{
			name:     "authentication failure",
			output:   "gamer@100.64.0.10: Permission denied (publickey).",
			runErr:   errors.New("exit status 255"),
			wantCode: diag.CodeSSHAuthFailed,
			wantHint: "Tailscale SSH",
		},
		{
			name:     "failed bootstrap connection refused",
			output:   "ssh: connect to host 100.64.0.10 port 22: Connection refused",
			runErr:   errors.New("exit status 255"),
			wantCode: diag.CodeSSHBootstrapFailed,
			wantHint: "Check Bootstrap",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			runSSHOutput = func(_ context.Context, _, _ string) ([]byte, error) {
				return []byte(tc.output), tc.runErr
			}
			_, err := FetchBootstrapLog(context.Background(), "100.64.0.10", "linux")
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

func TestPairSunshineClassifiesHTTP401And500WithBoundedDetail(t *testing.T) {
	tests := []struct {
		name       string
		statusCode int
		body       string
		wantCode   string
		wantHint   string
	}{
		{
			name:       "http 401 unauthorized",
			statusCode: http.StatusUnauthorized,
			body:       "<html><body>Unauthorized: " + strings.Repeat("Z", 4096) + "</body></html>",
			wantCode:   diag.CodeSunshineUnauthorized,
			wantHint:   "username and password",
		},
		{
			name:       "http 500 server error",
			statusCode: http.StatusInternalServerError,
			body:       "Internal Server Error: " + strings.Repeat("E", 4096),
			wantCode:   diag.CodeSunshineServerError,
			wantHint:   "Check Bootstrap",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.statusCode)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()

			u, err := url.Parse(srv.URL)
			if err != nil {
				t.Fatalf("parse URL: %v", err)
			}
			host, portStr, err := net.SplitHostPort(u.Host)
			if err != nil {
				t.Fatalf("split host:port: %v", err)
			}

			err = pairSunshine(context.Background(), host, portStr, "cloudrig", "secret", "1234")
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
			if len(d.Summary) > 120 {
				t.Errorf("Summary unexpectedly embedded raw body: %q", d.Summary)
			}
			if len(d.Detail) > diag.MaxDetailBytes {
				t.Errorf("Detail length = %d, want <= %d", len(d.Detail), diag.MaxDetailBytes)
			}
		})
	}
}

func TestSummarizeDepFailureClassifiesShimTimeoutPermission(t *testing.T) {
	tests := []struct {
		name    string
		tool    string
		raw     string
		err     error
		wantSub string
	}{
		{
			name:    "broken aws python shim",
			tool:    "aws",
			raw:     "Traceback (most recent call last):\nModuleNotFoundError: No module named 'awscli'",
			err:     errors.New("exit status 1"),
			wantSub: "reinstall AWS CLI v2",
		},
		{
			name:    "generic broken shim",
			tool:    "gcloud",
			raw:     "Traceback (most recent call last):\nImportError: cannot import name foo",
			err:     errors.New("exit status 1"),
			wantSub: "broken python shim",
		},
		{
			name:    "timeout",
			tool:    "tailscale",
			raw:     "",
			err:     context.DeadlineExceeded,
			wantSub: "timed out",
		},
		{
			name:    "permission denied",
			tool:    "ssh",
			raw:     "Access is denied.",
			err:     os.ErrPermission,
			wantSub: "permission denied",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := summarizeDepFailure(tc.tool, "", tc.raw, tc.err, nil)
			if !strings.Contains(strings.ToLower(got), strings.ToLower(tc.wantSub)) {
				t.Errorf("summarizeDepFailure(%q) = %q, want substring %q", tc.tool, got, tc.wantSub)
			}
			if strings.Contains(got, "Traceback") {
				t.Errorf("summarizeDepFailure leaked traceback: %q", got)
			}
		})
	}
}
