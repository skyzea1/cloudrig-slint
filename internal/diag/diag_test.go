package diag

import (
	"errors"
	"strings"
	"testing"
	"unicode/utf8"
)

type sentinelErr struct{ msg string }

func (s *sentinelErr) Error() string { return s.msg }

func TestDiagnosticErrorUnwrapAndAs(t *testing.T) {
	cause := &sentinelErr{msg: "root cause"}
	d := New(CodeGCPQuotaExceeded, "GCP GPU quota exceeded", "Open Safety -> Check Live GPU Quotas.", "raw detail", cause)

	if d.Error() != "GCP GPU quota exceeded" {
		t.Fatalf("Error() = %q, want summary", d.Error())
	}
	if !errors.Is(d, cause) {
		t.Fatalf("errors.Is did not match wrapped cause")
	}
	var gotCause *sentinelErr
	if !errors.As(d, &gotCause) || gotCause != cause {
		t.Fatalf("errors.As did not unwrap cause")
	}
	wrapped := errors.Join(errors.New("outer"), d)
	gotDiag, ok := As(wrapped)
	if !ok || gotDiag.Code != CodeGCPQuotaExceeded {
		t.Fatalf("diag.As failed on wrapped error: ok=%v got=%+v", ok, gotDiag)
	}
}

func TestRedactSecretsAndSanitizeDetail(t *testing.T) {
	secretInputs := []struct {
		name      string
		in        string
		forbidden []string
	}{
		{
			name:      "bearer token",
			in:        "Authorization: Bearer ya29.a0AfH6SMB_SUPER_SECRET_TOKEN_12345 failed",
			forbidden: []string{"ya29.a0AfH6SMB_SUPER_SECRET_TOKEN_12345"},
		},
		{
			name:      "pem private key",
			in:        "key=-----BEGIN PRIVATE KEY-----\nMIIEvQIBADANBgkqhkiG9w0BAQEF\n-----END PRIVATE KEY----- end",
			forbidden: []string{"MIIEvQIBADANBgkqhkiG9w0BAQEF"},
		},
		{
			name:      "tailscale auth key",
			in:        "tailscale up --authkey=tskey-auth-k99999-secretvalue",
			forbidden: []string{"tskey-auth-k99999-secretvalue"},
		},
		{
			name:      "github pat classic and fine-grained",
			in:        "token ghp_1234567890abcdefghij1234567890abcdef and github_pat_11ABCDEFGH_0123456789abcdefghijklmnopqrstuvwxyz",
			forbidden: []string{"ghp_1234567890abcdefghij1234567890abcdef", "github_pat_11ABCDEFGH_0123456789abcdefghijklmnopqrstuvwxyz"},
		},
		{
			name:      "json private key and access token",
			in:        `{"private_key":"secret-key-body","access_token":"tok-abc-123"}`,
			forbidden: []string{"secret-key-body", "tok-abc-123"},
		},
	}

	for _, tc := range secretInputs {
		t.Run(tc.name, func(t *testing.T) {
			d := New("TEST", tc.in, tc.in, tc.in, nil)
			for _, f := range tc.forbidden {
				if strings.Contains(d.Summary, f) || strings.Contains(d.Hint, f) || strings.Contains(d.Detail, f) {
					t.Errorf("secret %q leaked in DiagnosticError: %+v", f, d)
				}
			}
		})
	}
}

func TestSanitizeDetailControlCharsAndTruncation(t *testing.T) {
	raw := "line1\x00\x07\x1b[31m\n\tline2\r\n" + strings.Repeat("é", 400)
	got := SanitizeDetail(raw, MaxDetailBytes)

	if len(got) > MaxDetailBytes {
		t.Fatalf("len(Detail) = %d, want <= %d", len(got), MaxDetailBytes)
	}
	if !utf8.ValidString(got) {
		t.Fatalf("truncated Detail is not valid UTF-8")
	}
	if !strings.HasSuffix(got, "...") {
		t.Fatalf("expected truncated Detail to end with '...', got %q", got[len(got)-10:])
	}
	for _, r := range got {
		if r < 0x20 || r == 0x7f {
			t.Fatalf("control character %U remained in Detail", r)
		}
	}
}
