package stream

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRedactSecrets(t *testing.T) {
	cases := []struct {
		name      string
		in        string
		wantSub   string
		forbidden []string
	}{
		{
			name:      "password with equals and single quotes",
			in:        `+ bash /root/reinstall.sh windows --password='MARKER_WIN_PASS_12345' --allow-ping`,
			wantSub:   `--password=[REDACTED] --allow-ping`,
			forbidden: []string{"MARKER_WIN_PASS_12345"},
		},
		{
			name:      "password with space and double quotes",
			in:        `reinstall.sh --password "my secret pass" --lang=en-us`,
			wantSub:   `--password [REDACTED] --lang=en-us`,
			forbidden: []string{"my secret pass"},
		},
		{
			name:      "password with escaped single quote",
			in:        `reinstall.sh --password='p'\''ass123' --allow-ping`,
			wantSub:   `--password=[REDACTED] --allow-ping`,
			forbidden: []string{"ass123"},
		},
		{
			name:      "authkey with equals",
			in:        `& 'C:\Program Files\Tailscale\tailscale.exe' up --authkey='MARKER_TS_KEY_67890' --hostname='cloudrig-box'`,
			wantSub:   `--authkey=[REDACTED] --hostname='cloudrig-box'`,
			forbidden: []string{"MARKER_TS_KEY_67890"},
		},
		{
			name:      "authkey with space",
			in:        `tailscale up --authkey tskey-auth-k12345-abcdef --ssh`,
			wantSub:   `--authkey [REDACTED] --ssh`,
			forbidden: []string{"tskey-auth-k12345-abcdef"},
		},
		{
			name:      "sunshine creds two args",
			in:        `& 'C:\Program Files\Sunshine\sunshine.exe' --creds 'cloudrig' 'MARKER_SUN_PASS_54321' 2>$null`,
			wantSub:   `--creds [REDACTED] 2>$null`,
			forbidden: []string{"MARKER_SUN_PASS_54321"},
		},
		{
			name:      "sunshine creds inside su -c double quotes",
			in:        `su - gamer -c "sunshine --creds 'cloudrig' 'MARKER_SUN_PASS_54321'"`,
			wantSub:   `sunshine --creds [REDACTED]"`,
			forbidden: []string{"MARKER_SUN_PASS_54321"},
		},
		{
			name:      "env var assignments",
			in:        `export CLOUDRIG_TS_AUTH_KEY="tskey-auth-k999-xyz" CLOUDRIG_SUNSHINE_PASS='SunPass!23'`,
			wantSub:   `export CLOUDRIG_TS_AUTH_KEY=[REDACTED] CLOUDRIG_SUNSHINE_PASS=[REDACTED]`,
			forbidden: []string{"tskey-auth-k999-xyz", "SunPass!23"},
		},
		{
			name:      "standalone tskey-auth token",
			in:        `connecting with token tskey-auth-k12345CNTRL-secret987654_abc now`,
			wantSub:   `connecting with token [REDACTED] now`,
			forbidden: []string{"tskey-auth-k12345CNTRL-secret987654_abc"},
		},
		{
			name:      "preserves readiness markers",
			in:        `[cloudrig] Bootstrap complete at 2026-01-01T00:00:00Z C:\cloudrig-ready`,
			wantSub:   `[cloudrig] Bootstrap complete at 2026-01-01T00:00:00Z C:\cloudrig-ready`,
			forbidden: nil,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := RedactSecrets(tc.in)
			if !strings.Contains(got, tc.wantSub) {
				t.Errorf("RedactSecrets(%q) = %q, want substring %q", tc.in, got, tc.wantSub)
			}
			for _, f := range tc.forbidden {
				if strings.Contains(got, f) {
					t.Errorf("RedactSecrets(%q) leaked %q in %q", tc.in, f, got)
				}
			}
		})
	}
}

func TestRedactSecretsMatchesSharedFixtures(t *testing.T) {
	fixturePath := filepath.Join("..", "..", "testdata", "fixtures", "secret_redaction_cases.json")
	raw, err := os.ReadFile(fixturePath)
	if err != nil {
		t.Fatalf("read shared fixture %s: %v", fixturePath, err)
	}
	var cases []struct {
		Name      string   `json:"name"`
		Input     string   `json:"input"`
		Expected  string   `json:"expected"`
		Forbidden []string `json:"forbidden"`
	}
	if err := json.Unmarshal(raw, &cases); err != nil {
		t.Fatalf("parse shared fixture %s: %v", fixturePath, err)
	}
	if len(cases) == 0 {
		t.Fatalf("shared fixture %s contained no test cases", fixturePath)
	}

	for _, tc := range cases {
		t.Run(tc.Name, func(t *testing.T) {
			got := RedactSecrets(tc.Input)
			if got != tc.Expected {
				t.Errorf("RedactSecrets(%q)\n got: %q\nwant: %q", tc.Input, got, tc.Expected)
			}
			for _, f := range tc.Forbidden {
				if strings.Contains(got, f) {
					t.Errorf("RedactSecrets(%q) leaked %q in %q", tc.Input, f, got)
				}
			}
			if second := RedactSecrets(got); second != got {
				t.Errorf("RedactSecrets is not idempotent for %s:\n first: %q\nsecond: %q", tc.Name, got, second)
			}
		})
	}
}
