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

	"github.com/skyzea1/cloudrig-slint/internal/diag"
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

func TestOutFailDiagnosticErrorNDJSON(t *testing.T) {
	var stderr bytes.Buffer
	o := &Out{Stderr: &stderr, JSON: true}

	longDetail := "raw\x00\x07 detail Bearer ya29.secret_token_value_12345 " + strings.Repeat("x", 800)
	d := diag.New(
		diag.CodeGCPQuotaExceeded,
		"GCP GPU quota exceeded",
		"Open Safety -> Check Live GPU Quotas.",
		longDetail,
		errors.New("underlying"),
	)
	o.Fail(d)

	var parsed map[string]any
	if err := json.Unmarshal(bytes.TrimSpace(stderr.Bytes()), &parsed); err != nil {
		t.Fatalf("invalid NDJSON: %v (%s)", err, stderr.String())
	}
	if parsed["t"] != "error" {
		t.Fatalf("t = %v, want error", parsed["t"])
	}
	if parsed["text"] != "GCP GPU quota exceeded" {
		t.Fatalf("text = %v, want summary", parsed["text"])
	}
	if parsed["code"] != diag.CodeGCPQuotaExceeded {
		t.Fatalf("code = %v, want %s", parsed["code"], diag.CodeGCPQuotaExceeded)
	}
	if parsed["hint"] != "Open Safety -> Check Live GPU Quotas." {
		t.Fatalf("hint = %v, want recovery hint", parsed["hint"])
	}
	detail, _ := parsed["detail"].(string)
	if len(detail) == 0 || len(detail) > diag.MaxDetailBytes {
		t.Fatalf("detail length = %d, want 1..%d", len(detail), diag.MaxDetailBytes)
	}
	if strings.Contains(detail, "ya29.secret_token_value_12345") {
		t.Fatalf("detail leaked bearer token: %q", detail)
	}
	for _, r := range detail {
		if r < 0x20 || r == 0x7f {
			t.Fatalf("detail contained control char %U", r)
		}
	}
}

func TestOutFailPlainErrorOmitsOptionalFields(t *testing.T) {
	var stderr bytes.Buffer
	o := &Out{Stderr: &stderr, JSON: true}
	o.Fail(errors.New("plain failure"))

	var parsed map[string]any
	if err := json.Unmarshal(bytes.TrimSpace(stderr.Bytes()), &parsed); err != nil {
		t.Fatalf("invalid NDJSON: %v", err)
	}
	for _, key := range []string{"code", "hint", "detail"} {
		if _, exists := parsed[key]; exists {
			t.Fatalf("plain error should omit %q, got %v", key, parsed)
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
			name: "GCP spot stockout with existing games disk preserves recovery details",
			emit: func(o *Out) {
				o.Fail(errors.New(`Spot capacity exhausted across asia-southeast1-c for n1-standard-4 + nvidia-tesla-t4 (ZONE_RESOURCE_POOL_EXHAUSTED): fallback to other zones was blocked to protect existing games disk "cloudrig-box-games" in asia-southeast1-c. Recovery options: (1) retry with --on-demand in asia-southeast1-c`))
			},
			wantType:     "error",
			wantCode:     "SPOT_STOCKOUT",
			wantCategory: "capacity",
			wantRecovery: "spot_stockout",
			wantHintSub:  "cloudrig-box-games",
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

	o.Fail(errors.New("timed out after 60s with SUNSHINE_PASS=SuperSecretPass999 Authorization: Bearer secret.jwt.token -----BEGIN PRIVATE KEY-----\nMIIEvAIBADANBg\n-----END PRIVATE KEY-----"))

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

func TestOutRedactsAllSecretClassesInJSONAndHumanModes(t *testing.T) {
	pemMsg := "pem:\n-----BEGIN PRIVATE KEY-----\nFAKE_OUTPUT_PEM_KEY_001\n-----END PRIVATE KEY-----\n" +
		`{"private_key": "-----BEGIN PRIVATE KEY-----\nFAKE_JSON_PEM_002\n-----END PRIVATE KEY-----\n"}`
	awsMsg := "aws AKIAIOSFODNN7EXAMPLE ASIAIOSFODNN7EXAMPLE AWS_SECRET_ACCESS_KEY=AwsSecretVal123 AWS_SESSION_TOKEN=AwsSessVal456 AWS_ACCESS_KEY_ID=AKIAIOSFODNN7EXAMPLE"
	bearerMsg := "Authorization: Bearer eyJfakeBearerTok.abc.def ya29.a0FakeOAuthToken99"
	ghMsg := "ghp_Out1 gho_Out2 ghu_Out3 ghs_Out4 ghr_Out5 github_pat_11Out6 tskey-auth-k111-secret222"
	flagMsg := "reinstall --password='WinPassSecret1' --authkey tskey-api-k222-sec --user-data Base64UserDataSecret --creds 'cloudrig' 'SunPassSecret2' 2>$null"
	envMsg := "CLOUDRIG_TS_AUTH_KEY=tskey-auth-env1 CLOUDRIG_SUNSHINE_PASS=SunEnv1 TAILSCALE_AUTH_KEY=tskey-auth-env2 SUNSHINE_PASS=SunEnv2 WIN_PASSWORD=WinEnv3 GITHUB_TOKEN=ghp_EnvTok9"

	forbidden := []string{
		"FAKE_OUTPUT_PEM_KEY_001",
		"FAKE_JSON_PEM_002",
		"AKIAIOSFODNN7EXAMPLE",
		"ASIAIOSFODNN7EXAMPLE",
		"AwsSecretVal123",
		"AwsSessVal456",
		"eyJfakeBearerTok.abc.def",
		"ya29.a0FakeOAuthToken99",
		"ghp_Out1",
		"gho_Out2",
		"ghu_Out3",
		"ghs_Out4",
		"ghr_Out5",
		"github_pat_11Out6",
		"tskey-auth-k111-secret222",
		"WinPassSecret1",
		"tskey-api-k222-sec",
		"Base64UserDataSecret",
		"SunPassSecret2",
		"tskey-auth-env1",
		"SunEnv1",
		"tskey-auth-env2",
		"SunEnv2",
		"WinEnv3",
		"ghp_EnvTok9",
	}

	for _, jsonMode := range []bool{false, true} {
		modeName := "human"
		if jsonMode {
			modeName = "json"
		}
		t.Run(modeName, func(t *testing.T) {
			var stderr bytes.Buffer
			o := &Out{Stderr: &stderr, JSON: jsonMode}

			o.Step("s-pem", pemMsg)
			o.OK("s-aws", awsMsg)
			o.Info(bearerMsg)
			o.Warn(ghMsg)
			o.Fail(errors.New(flagMsg))
			o.Die(envMsg)

			raw := stderr.String()
			for _, secret := range forbidden {
				if strings.Contains(raw, secret) {
					t.Errorf("mode=%s leaked secret %q in output:\n%s", modeName, secret, raw)
				}
			}

			if jsonMode {
				lines := strings.Split(strings.TrimSpace(raw), "\n")
				if len(lines) != 6 {
					t.Fatalf("expected 6 NDJSON lines, got %d:\n%s", len(lines), raw)
				}
				for i, line := range lines {
					var ev map[string]any
					if err := json.Unmarshal([]byte(line), &ev); err != nil {
						t.Fatalf("line %d invalid JSON: %v (%s)", i, err, line)
					}
					text, _ := ev["text"].(string)
					if !strings.Contains(text, "[REDACTED]") {
						t.Errorf("line %d text missing [REDACTED]: %q", i, text)
					}
				}
			} else {
				for _, prefix := range []string{"[step] ", "[info] ", "[warn] ", "[error] "} {
					if !strings.Contains(raw, prefix) {
						t.Errorf("human mode missing prefix %q in:\n%s", prefix, raw)
					}
				}
				if !strings.Contains(raw, "[REDACTED]") {
					t.Errorf("human mode missing [REDACTED] in:\n%s", raw)
				}
			}
		})
	}
}
