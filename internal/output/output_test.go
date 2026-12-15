package output

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestOutHumanMode(t *testing.T) {
	var stdout, stderr bytes.Buffer
	o := &Out{Stdout: &stdout, Stderr: &stderr, JSON: false}

	o.Step("s1", "Starting")
	o.OK("s1", "Started")
	o.Warn("Careful")
	o.Fail(nil) // should be a no-op
	o.Fail(errors.New("boom"))
	o.Die("fatal")
	o.End(0) // should be a no-op in human mode

	got := stderr.String()
	for _, want := range []string{
		"[step] Starting\n",
		"[step] Started\n",
		"[warn] Careful\n",
		"[error] boom\n",
		"[error] fatal\n",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("human stderr missing %q; got:\n%s", want, got)
		}
	}
	if strings.Contains(got, "[end]") {
		t.Fatalf("End() should not emit in human mode; got:\n%s", got)
	}
}

func TestOutNilStderrIsSafe(t *testing.T) {
	o := &Out{Stdout: &bytes.Buffer{}, Stderr: nil, JSON: true}
	o.Step("s", "msg")
	o.OK("s", "msg")
	o.Warn("msg")
	o.Fail(errors.New("err"))
	o.Die("die")
	o.End(1)
}

func TestOutPrintJSON(t *testing.T) {
	var stdout bytes.Buffer
	o := &Out{Stdout: &stdout, JSON: true}

	payload := map[string]any{"provider": "gcp", "ok": true}
	if err := o.PrintJSON(payload); err != nil {
		t.Fatalf("PrintJSON failed: %v", err)
	}
	var parsed map[string]any
	if err := json.Unmarshal(stdout.Bytes(), &parsed); err != nil {
		t.Fatalf("PrintJSON output invalid JSON: %v", err)
	}
	if parsed["provider"] != "gcp" || parsed["ok"] != true {
		t.Fatalf("unexpected PrintJSON output: %+v", parsed)
	}

	if err := o.PrintJSON(make(chan int)); err == nil {
		t.Fatalf("expected error marshaling unsupported type")
	}
}

func TestOutNDJSONMatchesSharedFixture(t *testing.T) {
	var stderr bytes.Buffer
	o := &Out{Stderr: &stderr, JSON: true}

	o.Step("gcp-start", "Starting GCP VM...")
	o.OK("gcp-start", "GCP VM is running")
	o.Step("ip-refresh", "Refreshing VM status and public IP...")
	o.OK("ip-refresh", "IP Assigned (54.169.42.18)")
	o.OK("ip-refresh", "VM running (waiting on Tailscale/private network)")
	o.Warn("Quota nearly exhausted")
	o.Die("Instance not found")
	o.End(0)

	gotLines := strings.Split(strings.TrimSpace(stderr.String()), "\n")

	fixturePath := filepath.Join("..", "..", "testdata", "fixtures", "ndjson_events.jsonl")
	rawFixture, err := os.ReadFile(fixturePath)
	if err != nil {
		t.Fatalf("read shared fixture %s: %v", fixturePath, err)
	}
	wantLines := strings.Split(strings.TrimSpace(string(rawFixture)), "\n")

	if len(gotLines) != len(wantLines) {
		t.Fatalf("NDJSON line count = %d, want %d\ngot:\n%s", len(gotLines), len(wantLines), stderr.String())
	}

	for i := range wantLines {
		var gotObj, wantObj map[string]any
		if err := json.Unmarshal([]byte(gotLines[i]), &gotObj); err != nil {
			t.Fatalf("line %d invalid JSON: %v (%s)", i, err, gotLines[i])
		}
		if err := json.Unmarshal([]byte(wantLines[i]), &wantObj); err != nil {
			t.Fatalf("fixture line %d invalid JSON: %v", i, err)
		}
		tsStr, ok := gotObj["ts"].(string)
		if !ok || tsStr == "" {
			t.Fatalf("line %d missing RFC3339 ts field: %v", i, gotObj)
		}
		if _, err := time.Parse(time.RFC3339, tsStr); err != nil {
			t.Fatalf("line %d invalid RFC3339 ts %q: %v", i, tsStr, err)
		}
		// Normalize dynamic timestamp before structural comparison.
		gotObj["ts"] = wantObj["ts"]
		if !reflect.DeepEqual(gotObj, wantObj) {
			t.Fatalf("line %d mismatch:\ngot:  %#v\nwant: %#v", i, gotObj, wantObj)
		}
	}
}
