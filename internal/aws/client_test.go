package aws

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/skyzea1/cloudrig-slint/internal/config"
	"github.com/skyzea1/cloudrig-slint/internal/gcp"
)

func findArgValue(args []string, flag string) (string, bool) {
	for i := 0; i+1 < len(args); i++ {
		if args[i] == flag {
			return args[i+1], true
		}
	}
	return "", false
}

func stubRunAWS(t *testing.T, fn func(ctx context.Context, region string, args ...string) ([]byte, error)) {
	t.Helper()
	orig := runAWS
	runAWS = fn
	t.Cleanup(func() {
		runAWS = orig
	})
}

func baseAWSEnv(overrides map[string]string) *config.Env {
	vals := map[string]string{
		"AWS_REGION":         "us-east-1",
		"AWS_INSTANCE_NAME":  "cloudrig-test",
		"AWS_INSTANCE_TYPE":  "g5.xlarge",
		"AWS_DISK_GB":        "80",
		"AWS_SPOT":           "1",
		"TAILSCALE_AUTH_KEY": "tskey-auth-secret-test",
		"TAILSCALE_HOSTNAME": "cloudrig-box",
		"SUNSHINE_USER":      "gamer",
		"SUNSHINE_PASS":      "supersecret",
	}
	for k, v := range overrides {
		vals[k] = v
	}
	return &config.Env{Values: vals}
}

func TestCreateInstanceUserDataTempFile(t *testing.T) {
	tests := []struct {
		name           string
		overrides      map[string]string
		wantSSM        bool
		wantAMI        string
		wantScriptFunc func(t *testing.T, env *config.Env) string
		wantPrefix     string
	}{
		{
			name: "linux mode passes raw startup script via file://",
			overrides: map[string]string{
				"VM_OS_MODE": "linux",
			},
			wantSSM: true,
			wantAMI: "ami-ubuntu2204",
			wantScriptFunc: func(t *testing.T, env *config.Env) string {
				t.Helper()
				s, err := gcp.BuildStartupScript(env)
				if err != nil {
					t.Fatalf("BuildStartupScript: %v", err)
				}
				return s
			},
			wantPrefix: "#!/usr/bin/env bash\n",
		},
		{
			name: "windows reinstall mode passes raw reinstall script via file://",
			overrides: map[string]string{
				"VM_OS_MODE":     "windows",
				"AWS_CUSTOM_AMI": "",
			},
			wantSSM: true,
			wantAMI: "ami-ubuntu2204",
			wantScriptFunc: func(_ *testing.T, env *config.Env) string {
				return gcp.BuildWindowsReinstallScript(env, false)
			},
			wantPrefix: "#!/usr/bin/env bash\n",
		},
		{
			name: "custom windows AMI mode passes raw powershell script via file://",
			overrides: map[string]string{
				"VM_OS_MODE":     "windows",
				"AWS_CUSTOM_AMI": "ami-customwin11",
			},
			wantSSM: false,
			wantAMI: "ami-customwin11",
			wantScriptFunc: func(_ *testing.T, env *config.Env) string {
				return "<powershell>\n" + gcp.BuildWindowsBootScript(env) + "</powershell>\n"
			},
			wantPrefix: "<powershell>\n",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			env := baseAWSEnv(tc.overrides)
			wantScript := tc.wantScriptFunc(t, env)

			var (
				ssmCalls    int
				runCalls    int
				tmpFilePath string
				gotContent  string
				gotAMI      string
			)

			stubRunAWS(t, func(_ context.Context, region string, args ...string) ([]byte, error) {
				if region != "us-east-1" {
					t.Errorf("region = %q, want us-east-1", region)
				}
				if len(args) >= 2 && args[0] == "ssm" && args[1] == "get-parameter" {
					ssmCalls++
					return []byte("ami-ubuntu2204\n"), nil
				}
				if len(args) >= 2 && args[0] == "ec2" && args[1] == "run-instances" {
					runCalls++
					gotAMI, _ = findArgValue(args, "--image-id")
					udArg, ok := findArgValue(args, "--user-data")
					if !ok {
						t.Fatalf("missing --user-data argument in %v", args)
					}
					if !strings.HasPrefix(udArg, "file://") {
						t.Fatalf("--user-data = %q, want file:// prefix", udArg)
					}
					// Ensure secrets do not appear in CLI arguments.
					joined := strings.Join(args, " ")
					if strings.Contains(joined, "tskey-auth-secret-test") || strings.Contains(joined, "supersecret") {
						t.Fatalf("secrets leaked into AWS CLI arguments: %s", joined)
					}

					tmpFilePath = strings.TrimPrefix(udArg, "file://")
					raw, err := os.ReadFile(tmpFilePath)
					if err != nil {
						t.Fatalf("read temp user-data file %q: %v", tmpFilePath, err)
					}
					gotContent = string(raw)
					return []byte(`{"Instances":[{"InstanceId":"i-12345"}]}`), nil
				}
				t.Fatalf("unexpected runAWS call: %v", args)
				return nil, nil
			})

			if err := CreateInstance(context.Background(), env); err != nil {
				t.Fatalf("CreateInstance returned unexpected error: %v", err)
			}

			if tc.wantSSM && ssmCalls != 1 {
				t.Fatalf("ssm calls = %d, want 1", ssmCalls)
			}
			if !tc.wantSSM && ssmCalls != 0 {
				t.Fatalf("ssm calls = %d, want 0", ssmCalls)
			}
			if runCalls != 1 {
				t.Fatalf("ec2 run-instances calls = %d, want 1", runCalls)
			}
			if gotAMI != tc.wantAMI {
				t.Fatalf("--image-id = %q, want %q", gotAMI, tc.wantAMI)
			}
			if !strings.HasPrefix(gotContent, tc.wantPrefix) {
				t.Fatalf("user-data content does not start with raw prefix %q: got %q", tc.wantPrefix, gotContent[:min(40, len(gotContent))])
			}
			if gotContent != wantScript {
				t.Fatalf("user-data content mismatch (got %d bytes, want %d bytes)", len(gotContent), len(wantScript))
			}
			if len(gotContent) > maxUserDataBytes {
				t.Fatalf("user-data content is %d bytes, exceeds max %d", len(gotContent), maxUserDataBytes)
			}

			if _, err := os.Stat(tmpFilePath); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("expected temp file %q to be removed after CreateInstance, stat err = %v", tmpFilePath, err)
			}
		})
	}
}

func TestCreateInstanceRejectsOversizedUserData(t *testing.T) {
	env := baseAWSEnv(map[string]string{
		"VM_OS_MODE":         "windows",
		"AWS_CUSTOM_AMI":     "ami-customwin11",
		"TAILSCALE_AUTH_KEY": strings.Repeat("a", maxUserDataBytes+1),
	})

	runCalled := false
	stubRunAWS(t, func(_ context.Context, _ string, _ ...string) ([]byte, error) {
		runCalled = true
		return nil, nil
	})

	err := CreateInstance(context.Background(), env)
	if err == nil {
		t.Fatalf("expected error for oversized user-data, got nil")
	}
	if !strings.Contains(err.Error(), "16384") {
		t.Fatalf("expected error to mention 16384-byte limit, got: %v", err)
	}
	if runCalled {
		t.Fatalf("runAWS should not be called when user-data exceeds limit")
	}
}

func TestCreateInstanceRemovesTempFileOnRunAWSError(t *testing.T) {
	env := baseAWSEnv(map[string]string{
		"VM_OS_MODE":     "windows",
		"AWS_CUSTOM_AMI": "ami-customwin11",
	})

	var tmpFilePath string
	stubRunAWS(t, func(_ context.Context, _ string, args ...string) ([]byte, error) {
		udArg, ok := findArgValue(args, "--user-data")
		if !ok {
			t.Fatalf("missing --user-data argument")
		}
		tmpFilePath = strings.TrimPrefix(udArg, "file://")
		if _, err := os.Stat(tmpFilePath); err != nil {
			t.Fatalf("expected temp file to exist during runAWS, err = %v", err)
		}
		return nil, errors.New("simulated aws failure")
	})

	err := CreateInstance(context.Background(), env)
	if err == nil || !strings.Contains(err.Error(), "simulated aws failure") {
		t.Fatalf("expected simulated aws failure, got: %v", err)
	}
	if _, err := os.Stat(tmpFilePath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected temp file %q to be removed on error, stat err = %v", tmpFilePath, err)
	}
}
