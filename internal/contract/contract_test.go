package contract

import (
	"encoding/json"
	"testing"
)

func TestContractJSON(t *testing.T) {
	b, err := JSON()
	if err != nil {
		t.Fatalf("JSON() error: %v", err)
	}
	var parsed map[string]any
	if err := json.Unmarshal(b, &parsed); err != nil {
		t.Fatalf("invalid contract JSON: %v", err)
	}
	if len(Registry) < 8 {
		t.Fatalf("expected >= 8 commands in registry, got %d", len(Registry))
	}
}
