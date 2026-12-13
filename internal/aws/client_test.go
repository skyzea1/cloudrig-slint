package aws

import (
	"context"
	"encoding/base64"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/skyzea1/cloudrig-slint/internal/config"
)

func TestRunAWSRedactsUserDataOnError(t *testing.T) {
	orig := execCommandContext
	t.Cleanup(func() { execCommandContext = orig })

	execCommandContext = func(ctx context.Context, _ string, _ ...string) *exec.Cmd {
		return exec.CommandContext(ctx, "sh", "-c", "echo 'An error occurred (InsufficientInstanceCapacity)'; exit 1")
	}

	payload := base64.StdEncoding.EncodeToString([]byte("export CLOUDRIG_TS_AUTH_KEY='tskey-auth-secret-12345'\nexport CLOUDRIG_SUNSHINE_PASS='MySuperSecretPass!'\n"))
	_, err := runAWS(context.Background(), "ap-southeast-1",
		"ec2", "run-instances",
		"--image-id", "ami-0123456789abcdef0",
		"--user-data", payload,
		"--instance-type", "g4dn.xlarge",
	)
	if err == nil {
		t.Fatal("expected runAWS to return an error")
	}
	msg := err.Error()
	if !strings.Contains(msg, "[REDACTED]") {
		t.Fatalf("expected error to contain [REDACTED], got: %s", msg)
	}
	if strings.Contains(msg, payload) {
		t.Fatalf("error leaked base64 --user-data payload: %s", msg)
	}
	// Ensure zero bytes/prefix of the base64 payload leaked
	if strings.Contains(msg, payload[:16]) {
		t.Fatalf("error leaked prefix of base64 --user-data payload: %s", msg)
	}
	if !strings.Contains(msg, "--image-id ami-0123456789abcdef0") {
		t.Fatalf("expected non-sensitive args preserved, got: %s", msg)
	}
}

func TestRedactAWSArgsEqualsAndSensitiveFlags(t *testing.T) {
	args := []string{
		"ec2", "run-instances",
		"--user-data=dGVzdC1zZWNyZXQtcGF5bG9hZA==",
		"--password", "secret-pw",
		"--authkey=tskey-auth-abc123",
		"--token", "ghp_1234567890abcdef",
		"--instance-type", "g4dn.xlarge",
	}
	got := strings.Join(redactAWSArgs(args), " ")
	for _, secret := range []string{"dGVzdC1zZWNyZXQtcGF5bG9hZA==", "secret-pw", "tskey-auth-abc123", "ghp_1234567890abcdef"} {
		if strings.Contains(got, secret) {
			t.Fatalf("secret %q leaked in redacted args: %s", secret, got)
		}
	}
	if !strings.Contains(got, "--user-data=[REDACTED]") {
		t.Fatalf("expected --user-data=[REDACTED], got: %s", got)
	}
	if !strings.Contains(got, "--password [REDACTED]") {
		t.Fatalf("expected --password [REDACTED], got: %s", got)
	}
	if !strings.Contains(got, "--instance-type g4dn.xlarge") {
		t.Fatalf("expected non-sensitive flag preserved, got: %s", got)
	}
}

func TestCreateInstanceWritesTempUserDataFileAndCleansUpOnFailure(t *testing.T) {
	orig := execCommandContext
	t.Cleanup(func() { execCommandContext = orig })

	var capturedUserDataArg string
	var capturedMode os.FileMode
	var capturedContent string

	execCommandContext = func(ctx context.Context, _ string, args ...string) *exec.Cmd {
		joined := strings.Join(args, " ")
		if strings.Contains(joined, "ssm get-parameter") {
			return exec.CommandContext(ctx, "sh", "-c", "printf 'ami-0abcdef1234567890'")
		}
		for i := 0; i < len(args); i++ {
			if args[i] == "--user-data" && i+1 < len(args) {
				capturedUserDataArg = args[i+1]
				if strings.HasPrefix(capturedUserDataArg, "fileb://") {
					p := strings.TrimPrefix(capturedUserDataArg, "fileb://")
					if info, err := os.Stat(p); err == nil {
						capturedMode = info.Mode().Perm()
					}
					if b, err := os.ReadFile(p); err == nil {
						capturedContent = string(b)
					}
				}
			}
		}
		return exec.CommandContext(ctx, "sh", "-c", "echo 'Spot capacity unavailable'; exit 1")
	}

	envPath := filepath.Join(t.TempDir(), ".env")
	env := config.Load(envPath)
	env.Values["AWS_REGION"] = "ap-southeast-1"
	env.Values["AWS_INSTANCE_NAME"] = "cloudrig-test"
	env.Values["AWS_INSTANCE_TYPE"] = "g4dn.xlarge"
	env.Values["VM_OS_MODE"] = "linux"
	env.Values["TAILSCALE_AUTH_KEY"] = "tskey-auth-test-secret"

	err := CreateInstance(context.Background(), env)
	if err == nil {
		t.Fatal("expected CreateInstance to return error from failing run-instances")
	}
	if !strings.HasPrefix(capturedUserDataArg, "fileb://") {
		t.Fatalf("expected --user-data to use fileb://<path>, got %q", capturedUserDataArg)
	}
	tmpPath := strings.TrimPrefix(capturedUserDataArg, "fileb://")
	if _, statErr := os.Stat(tmpPath); !os.IsNotExist(statErr) {
		t.Fatalf("expected temp user-data file %q to be deleted on failure", tmpPath)
	}
	if runtime.GOOS != "windows" && capturedMode != 0o600 {
		t.Fatalf("expected temp user-data file mode 0600, got %04o", capturedMode)
	}
	if !strings.Contains(capturedContent, "CLOUDRIG_SUNSHINE_PASS=") {
		t.Fatalf("expected temp user-data file to contain startup script")
	}
	if strings.Contains(err.Error(), tmpPath) {
		t.Fatalf("expected temp user-data path redacted from error, got: %s", err.Error())
	}
	if !strings.Contains(err.Error(), "--user-data [REDACTED]") {
		t.Fatalf("expected --user-data [REDACTED] in error, got: %s", err.Error())
	}
	// Verify SUNSHINE_PASS was auto-generated and persisted to .env
	reloaded := config.Load(envPath)
	if strings.TrimSpace(reloaded.Get("SUNSHINE_PASS")) == "" {
		t.Fatal("expected SUNSHINE_PASS to be auto-generated and persisted before VM creation")
	}
	if reloaded.Get("SUNSHINE_PASS") == "cloudrig-pass" {
		t.Fatal("SUNSHINE_PASS must not be hardcoded cloudrig-pass")
	}
}
