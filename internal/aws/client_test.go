package aws

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/skyzea1/cloudrig-slint/internal/config"
)

func setupMockAWS(t *testing.T) (logPath string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell mock used in Linux/macOS test environment")
	}
	dir := t.TempDir()
	logPath = filepath.Join(dir, "aws-argv.log")
	mockScript := filepath.Join(dir, "aws")
	script := `#!/bin/sh
printf 'CALL:' >> "$MOCK_AWS_LOG"
for arg in "$@"; do
  printf ' [%s]' "$arg" >> "$MOCK_AWS_LOG"
done
printf '\n' >> "$MOCK_AWS_LOG"

# Return minimal valid responses for ssm and ec2 calls.
for arg in "$@"; do
  if [ "$arg" = "get-parameter" ]; then
    echo "ami-0123456789abcdef0"
    exit 0
  fi
  if [ "$arg" = "describe-instances" ]; then
    echo '{"Reservations":[]}'
    exit 0
  fi
done
echo '{}'
`
	if err := os.WriteFile(mockScript, []byte(script), 0o755); err != nil {
		t.Fatalf("write mock aws: %v", err)
	}
	t.Setenv("MOCK_AWS_LOG", logPath)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return logPath
}

func makeTestEnv(overrides map[string]string) *config.Env {
	vals := map[string]string{
		"AWS_REGION":        "ap-southeast-1",
		"AWS_INSTANCE_NAME": "cloudrig-box",
		"AWS_INSTANCE_TYPE": "g4dn.xlarge",
		"AWS_DISK_GB":       "80",
		"AWS_DISK_TYPE":     "gp3",
		"AWS_SPOT":          "1",
		"AWS_KEY_NAME":      "",
		"AWS_CUSTOM_AMI":    "",
		"VM_OS_MODE":        "linux",
		"SUNSHINE_USER":     "cloudrig",
		"SUNSHINE_PASS":     "cloudrig-pass",
	}
	for k, v := range overrides {
		vals[k] = v
	}
	return &config.Env{Values: vals}
}

func TestCreateInstanceRejectsMalformedInputsBeforeExec(t *testing.T) {
	logPath := setupMockAWS(t)

	cases := []struct {
		name      string
		overrides map[string]string
	}{
		{
			name:      "json quote injection in AWS_DISK_TYPE",
			overrides: map[string]string{"AWS_DISK_TYPE": `gp3","SnapshotId":"snap-test`},
		},
		{
			name:      "leading dash in AWS_REGION",
			overrides: map[string]string{"AWS_REGION": "--endpoint-url"},
		},
		{
			name:      "leading dash in AWS_INSTANCE_TYPE",
			overrides: map[string]string{"AWS_INSTANCE_TYPE": "--dry-run"},
		},
		{
			name:      "leading dash in AWS_KEY_NAME",
			overrides: map[string]string{"AWS_KEY_NAME": "--key"},
		},
		{
			name:      "leading dash in AWS_INSTANCE_NAME",
			overrides: map[string]string{"AWS_INSTANCE_NAME": "--dry-run"},
		},
		{
			name: "malformed AWS_CUSTOM_AMI in windows mode",
			overrides: map[string]string{
				"VM_OS_MODE":     "windows",
				"AWS_CUSTOM_AMI": "--image-id",
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := makeTestEnv(tc.overrides)
			if err := CreateInstance(context.Background(), env); err == nil {
				t.Fatalf("expected error for %s, got nil", tc.name)
			}
		})
	}

	if data, err := os.ReadFile(logPath); err == nil && len(data) > 0 {
		t.Fatalf("expected mock aws never to be executed, got log:\n%s", string(data))
	}
}

func TestCreateInstanceAndGetStatusUseSafeJSONEncoding(t *testing.T) {
	logPath := setupMockAWS(t)

	// Shorthand delimiters in AWS_INSTANCE_NAME must be safely JSON-encoded, not parsed as shorthand.
	injectedName := "box},{Key=Injected,Value=1"
	env := makeTestEnv(map[string]string{
		"AWS_INSTANCE_NAME": injectedName,
		"AWS_DISK_TYPE":     "gp3",
	})

	if err := CreateInstance(context.Background(), env); err != nil {
		t.Fatalf("CreateInstance failed: %v", err)
	}
	if _, err := GetStatus(context.Background(), env); err != nil {
		t.Fatalf("GetStatus failed: %v", err)
	}

	rawLog, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("read mock aws log: %v", err)
	}
	logStr := string(rawLog)

	if strings.Contains(logStr, "{Key=Injected,Value=1}") {
		t.Fatalf("shorthand tag injection reproduced in aws argv:\n%s", logStr)
	}
	if strings.Contains(logStr, "ResourceType=instance") {
		t.Fatalf("expected JSON encoding for --tag-specifications, got shorthand:\n%s", logStr)
	}
	if strings.Contains(logStr, "Name=tag:Name,Values=") {
		t.Fatalf("expected JSON encoding for --filters, got shorthand:\n%s", logStr)
	}

	// Verify the marshaled JSON arguments parse cleanly back to the exact expected structures.
	expectedTags, _ := json.Marshal([]tagSpecification{
		{
			ResourceType: "instance",
			Tags: []ec2Tag{
				{Key: "Name", Value: injectedName},
				{Key: "ManagedBy", Value: "cloudrig-slint"},
			},
		},
	})
	if !strings.Contains(logStr, "["+string(expectedTags)+"]") {
		t.Fatalf("expected JSON tag specification %s in log:\n%s", string(expectedTags), logStr)
	}

	expectedBlockDev, _ := json.Marshal([]blockDeviceMapping{
		{
			DeviceName: "/dev/sda1",
			Ebs: ebsBlockDevice{
				VolumeSize:          80,
				VolumeType:          "gp3",
				DeleteOnTermination: true,
			},
		},
	})
	if !strings.Contains(logStr, "["+string(expectedBlockDev)+"]") {
		t.Fatalf("expected JSON block device mapping %s in log:\n%s", string(expectedBlockDev), logStr)
	}

	expectedFilters, _ := json.Marshal([]ec2Filter{
		{Name: "tag:Name", Values: []string{injectedName}},
		{Name: "instance-state-name", Values: []string{"pending", "running", "stopping", "stopped"}},
	})
	if !strings.Contains(logStr, "["+string(expectedFilters)+"]") {
		t.Fatalf("expected JSON filters %s in log:\n%s", string(expectedFilters), logStr)
	}
}

func TestStopInstanceByIDValidation(t *testing.T) {
	logPath := setupMockAWS(t)

	for _, badID := range []string{"", "--dry-run", "-i", "i-123", "i-ZZZZZZZZ", "i-0123456789abcdef0 --dry-run"} {
		if err := StopInstanceByID(context.Background(), "ap-southeast-1", badID); err == nil {
			t.Errorf("expected StopInstanceByID to reject %q", badID)
		}
	}
	if data, err := os.ReadFile(logPath); err == nil && len(data) > 0 {
		t.Fatalf("expected mock aws not to run on invalid IDs, got:\n%s", string(data))
	}

	if err := StopInstanceByID(context.Background(), "ap-southeast-1", "i-0123456789abcdef0"); err != nil {
		t.Fatalf("expected valid instance ID to succeed, got: %v", err)
	}
	rawLog, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("read mock aws log: %v", err)
	}
	if !strings.Contains(string(rawLog), "[--instance-ids] [i-0123456789abcdef0]") {
		t.Fatalf("unexpected aws stop argv log:\n%s", string(rawLog))
	}
}
