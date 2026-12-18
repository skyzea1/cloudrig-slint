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
	if got, ok := parsed["events_version"].(float64); !ok || int(got) != 7 {
		t.Fatalf("events_version = %v, want 7", parsed["events_version"])
	}
	schema, ok := parsed["error_schema"].(map[string]any)
	if !ok {
		t.Fatalf("contract JSON missing error_schema object: %v", parsed)
	}
	rawFields, ok := schema["fields"].([]any)
	if !ok || len(rawFields) < 4 {
		t.Fatalf("error_schema.fields missing or incomplete: %v", schema["fields"])
	}
	seen := map[string]bool{}
	for _, f := range rawFields {
		if m, ok := f.(map[string]any); ok {
			if name, ok := m["name"].(string); ok {
				seen[name] = true
			}
		}
	}
	for _, want := range []string{"code", "category", "hint", "recovery"} {
		if !seen[want] {
			t.Fatalf("error_schema.fields missing %q; got %v", want, seen)
		}
	}
	if len(Registry) < 8 {
		t.Fatalf("expected >= 8 commands in registry, got %d", len(Registry))
	}
	foundLatency := false
	for _, c := range Registry {
		if len(c.Path) > 0 && c.Path[0] == "latency" {
			foundLatency = true
			if !c.JSON {
				t.Fatalf("expected latency command to support JSON")
			}
			break
		}
	}
	if !foundLatency {
		t.Fatalf("expected latency command in contract Registry")
	}
}
