package config

import (
	"path/filepath"
	"testing"
)

func TestBudgetSettingsDefaultsAndValidation(t *testing.T) {
	env := Load(filepath.Join(t.TempDir(), "missing.env"))
	if env.Get("MONTHLY_BUDGET_USD") != "0" {
		t.Fatalf("expected default MONTHLY_BUDGET_USD=0, got %q", env.Get("MONTHLY_BUDGET_USD"))
	}
	if env.Get("SESSION_BUDGET_USD") != "0" {
		t.Fatalf("expected default SESSION_BUDGET_USD=0, got %q", env.Get("SESSION_BUDGET_USD"))
	}
	if env.Get("BUDGET_ALERT_PCT") != "80" {
		t.Fatalf("expected default BUDGET_ALERT_PCT=80, got %q", env.Get("BUDGET_ALERT_PCT"))
	}

	valid := [][2]string{
		{"MONTHLY_BUDGET_USD", "0"},
		{"MONTHLY_BUDGET_USD", "25"},
		{"MONTHLY_BUDGET_USD", "49.95"},
		{"SESSION_BUDGET_USD", "0"},
		{"SESSION_BUDGET_USD", "3.50"},
		{"BUDGET_ALERT_PCT", "0"},
		{"BUDGET_ALERT_PCT", "80"},
		{"BUDGET_ALERT_PCT", "100"},
	}
	for _, tc := range valid {
		if msg := Validate(tc[0], tc[1]); msg != "" {
			t.Fatalf("expected %s=%q to be valid, got error: %s", tc[0], tc[1], msg)
		}
	}

	invalid := [][2]string{
		{"MONTHLY_BUDGET_USD", ""},
		{"MONTHLY_BUDGET_USD", "-1"},
		{"MONTHLY_BUDGET_USD", "-0.01"},
		{"MONTHLY_BUDGET_USD", "abc"},
		{"MONTHLY_BUDGET_USD", "NaN"},
		{"MONTHLY_BUDGET_USD", "Inf"},
		{"SESSION_BUDGET_USD", "-5"},
		{"SESSION_BUDGET_USD", "ten"},
		{"BUDGET_ALERT_PCT", "-1"},
		{"BUDGET_ALERT_PCT", "101"},
		{"BUDGET_ALERT_PCT", "80.5"},
		{"BUDGET_ALERT_PCT", "high"},
	}
	for _, tc := range invalid {
		if msg := Validate(tc[0], tc[1]); msg == "" {
			t.Fatalf("expected %s=%q to be rejected", tc[0], tc[1])
		}
	}

	if err := env.SetBatch([][2]string{
		{"MONTHLY_BUDGET_USD", "35.50"},
		{"SESSION_BUDGET_USD", "4.25"},
		{"BUDGET_ALERT_PCT", "75"},
	}); err != nil {
		t.Fatalf("SetBatch failed: %v", err)
	}
	if got := env.GetFloat("MONTHLY_BUDGET_USD", 0); got != 35.50 {
		t.Fatalf("expected GetFloat=35.50, got %.2f", got)
	}
	if got := env.GetFloat("SESSION_BUDGET_USD", 0); got != 4.25 {
		t.Fatalf("expected GetFloat=4.25, got %.2f", got)
	}
}
