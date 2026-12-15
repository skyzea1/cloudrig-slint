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

func TestOutNDJSONv7ClassifiedErrorsAndWarnings(t *testing.T) {
	cases := []struct {
		name         string
		emit         func(o *Out)
		wantType     string
		wantCode     string
		wantCategory string
		wantRecovery string
		wantHintSub  string
	}{
		{
			name: "expired GCP credentials via Fail",
			emit: func(o *Out) {
				o.Fail(errors.New("gcp auth failed: set GCP_CREDENTIALS_FILE to a service account JSON key or run `gcloud auth login`"))
			},
			wantType:     "error",
			wantCode:     "GCP_AUTH_EXPIRED",
			wantCategory: "auth",
			wantRecovery: "refresh_gcp_auth",
			wantHintSub:  "gcloud auth login",
		},
		{
			name:         "broken aws.cmd python shim via Die",
			emit:         func(o *Out) { o.Die("aws.cmd failed: ModuleNotFoundError: No module named 'awscli'") },
			wantType:     "error",
			wantCode:     "AWS_CLI_BROKEN",
			wantCategory: "tool",
			wantRecovery: "reinstall_aws_cli",
			wantHintSub:  "AWS CLI v2",
		},
		{
			name: "SSH connection failure via Fail",
			emit: func(o *Out) {
				o.Fail(errors.New("ssh to gamer@100.64.0.2 failed (VM may still be booting): Connection refused"))
			},
			wantType:     "error",
			wantCode:     "SSH_CONNECT_FAILED",
			wantCategory: "network",
			wantRecovery: "check_bootstrap",
			wantHintSub:  "Check Bootstrap",
		},
		{
			name:         "Sunshine pairing rejection via Die",
			emit:         func(o *Out) { o.Die("sunshine rejected PIN (401): unauthorized") },
			wantType:     "error",
			wantCode:     "SUNSHINE_PAIR_FAILED",
			wantCategory: "pairing",
			wantRecovery: "retry_pair",
			wantHintSub:  "Sunshine pairing failed",
		},
		{
			name: "GCP spot stockout with zones via Fail",
			emit: func(o *Out) {
				o.Fail(errors.New("ZONE_RESOURCE_POOL_EXHAUSTED across asia-southeast1-a, asia-southeast1-b"))
			},
			wantType:     "error",
			wantCode:     "SPOT_STOCKOUT",
			wantCategory: "capacity",
			wantRecovery: "spot_stockout",
			wantHintSub:  "asia-southeast1-a, asia-southeast1-b",
		},
		{
			name:         "GPU quota warning via Warn",
			emit:         func(o *Out) { o.Warn("PREEMPTIBLE_NVIDIA_L4_GPUS quota limit is 0") },
			wantType:     "warn",
			wantCode:     "GPU_QUOTA_EXCEEDED",
			wantCategory: "quota",
			wantRecovery: "check_quota",
			wantHintSub:  "Check Live GPU Quotas",
		},
		{
			name:         "IAM 403 error via Fail",
			emit:         func(o *Out) { o.Fail(errors.New("HTTP 403 AccessDenied: caller does not have permission")) },
			wantType:     "error",
			wantCode:     "CLOUD_IAM_DENIED",
			wantCategory: "auth",
			wantRecovery: "check_iam",
			wantHintSub:  "Compute Admin",
		},
		{
			name:         "Tailscale auth key via Warn",
			emit:         func(o *Out) { o.Warn("Tailscale auth key has expired") },
			wantType:     "warn",
			wantCode:     "TAILSCALE_AUTH_EXPIRED",
			wantCategory: "auth",
			wantRecovery: "refresh_tailscale_key",
			wantHintSub:  "Tailscale Auth Key",
		},
		{
			name:         "Missing Moonlight via Die",
			emit:         func(o *Out) { o.Die("Moonlight client not found on system") },
			wantType:     "error",
			wantCode:     "MOONLIGHT_NOT_FOUND",
			wantCategory: "tool",
			wantRecovery: "install_moonlight",
			wantHintSub:  "Moonlight PC client",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var stderr bytes.Buffer
			o := &Out{Stderr: &stderr, JSON: true}
			tc.emit(o)

			line := strings.TrimSpace(stderr.String())
			var got event
			if err := json.Unmarshal([]byte(line), &got); err != nil {
				t.Fatalf("unmarshal NDJSON line %q: %v", line, err)
			}
			if got.Type != tc.wantType {
				t.Errorf("t = %q, want %q", got.Type, tc.wantType)
			}
			if got.Text == "" {
				t.Errorf("text must remain populated for v6 compatibility")
			}
			if got.Code != tc.wantCode {
				t.Errorf("code = %q, want %q", got.Code, tc.wantCode)
			}
			if got.Category != tc.wantCategory {
				t.Errorf("category = %q, want %q", got.Category, tc.wantCategory)
			}
			if got.Recovery != tc.wantRecovery {
				t.Errorf("recovery = %q, want %q", got.Recovery, tc.wantRecovery)
			}
			if !strings.Contains(got.Hint, tc.wantHintSub) {
				t.Errorf("hint = %q, want substring %q", got.Hint, tc.wantHintSub)
			}
		})
	}
}

func TestOutRedactsSecretsInTextAndHint(t *testing.T) {
	var stderr bytes.Buffer
	o := &Out{Stderr: &stderr, JSON: true}

	o.Fail(errors.New("timed out after 60s with SUNSHINE_PASS=SuperSecretPass999 Bearer secret.jwt.token -----BEGIN PRIVATE KEY-----\nMIIEvAIBADANBg\n-----END PRIVATE KEY-----"))

	raw := stderr.String()
	for _, forbidden := range []string{"SuperSecretPass999", "secret.jwt.token", "MIIEvAIBADANBg"} {
		if strings.Contains(raw, forbidden) {
			t.Fatalf("NDJSON error output leaked secret %q: %s", forbidden, raw)
		}
	}
	var got event
	if err := json.Unmarshal([]byte(strings.TrimSpace(raw)), &got); err != nil {
		t.Fatalf("unmarshal NDJSON: %v", err)
	}
	if got.Code != "ACTION_TIMEOUT" {
		t.Fatalf("code = %q, want ACTION_TIMEOUT", got.Code)
	}
	if !strings.Contains(got.Text, "[REDACTED]") || !strings.Contains(got.Hint, "[REDACTED]") {
		t.Fatalf("expected [REDACTED] in text and hint; got text=%q hint=%q", got.Text, got.Hint)
	}
}
