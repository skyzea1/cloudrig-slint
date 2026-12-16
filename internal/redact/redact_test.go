package redact

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type fixtureCase struct {
	Name      string   `json:"name"`
	Input     string   `json:"input"`
	Expected  string   `json:"expected"`
	Forbidden []string `json:"forbidden"`
}

func TestSecretsMatchesSharedFixtures(t *testing.T) {
	fixturePath := filepath.Join("..", "..", "testdata", "fixtures", "secret_redaction_cases.json")
	raw, err := os.ReadFile(fixturePath)
	if err != nil {
		t.Fatalf("read shared fixture %s: %v", fixturePath, err)
	}
	var cases []fixtureCase
	if err := json.Unmarshal(raw, &cases); err != nil {
		t.Fatalf("parse shared fixture %s: %v", fixturePath, err)
	}
	if len(cases) == 0 {
		t.Fatalf("shared fixture %s contained no test cases", fixturePath)
	}

	for _, tc := range cases {
		t.Run(tc.Name, func(t *testing.T) {
			got := Secrets(tc.Input)
			if got != tc.Expected {
				t.Errorf("Secrets(%q)\n got: %q\nwant: %q", tc.Input, got, tc.Expected)
			}
			for _, forbidden := range tc.Forbidden {
				if strings.Contains(got, forbidden) {
					t.Errorf("Secrets(%q) leaked forbidden substring %q in %q", tc.Input, forbidden, got)
				}
			}
			// Verify idempotency on already-redacted output.
			second := Secrets(got)
			if second != got {
				t.Errorf("Secrets is not idempotent for %s:\n first: %q\nsecond: %q", tc.Name, got, second)
			}
		})
	}
}
