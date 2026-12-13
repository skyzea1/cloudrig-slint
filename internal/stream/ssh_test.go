package stream

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestFetchBootstrapLogRedactsSecrets(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell stub ssh test")
	}

	tmpDir := t.TempDir()
	argsFile := filepath.Join(tmpDir, "ssh-args.txt")
	sshStub := filepath.Join(tmpDir, "ssh")
	stubScript := `#!/usr/bin/env bash
printf '%s\n' "$*" > ` + argsFile + `
cat << 'EOF'
__READY__
[cloudrig] Starting bootstrap...
export CLOUDRIG_TS_AUTH_KEY="tskey-auth-k12345-secret999"
export CLOUDRIG_SUNSHINE_PASS="MARKER_SUN_PASS_54321"
bash /root/reinstall.sh windows --password='MARKER_WIN_PASS_12345' --allow-ping
tailscale up --authkey='MARKER_TS_KEY_67890' --hostname='cloudrig-box'
sunshine --creds 'cloudrig' 'MARKER_SUN_PASS_54321'
[cloudrig] Bootstrap complete
EOF
`
	if err := os.WriteFile(sshStub, []byte(stubScript), 0o755); err != nil {
		t.Fatalf("write stub ssh: %v", err)
	}

	t.Setenv("PATH", tmpDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	bs, err := FetchBootstrapLog(context.Background(), "100.64.0.1")
	if err != nil {
		t.Fatalf("FetchBootstrapLog failed: %v", err)
	}
	if !bs.Ready {
		t.Fatalf("expected bs.Ready=true")
	}
	rawArgs, err := os.ReadFile(argsFile)
	if err != nil {
		t.Fatalf("read captured ssh args: %v", err)
	}
	if strings.Contains(string(rawArgs), "sudo") {
		t.Fatalf("FetchBootstrapLog must not require sudo, got ssh args: %s", string(rawArgs))
	}

	joined := strings.Join(bs.Lines, "\n")
	for _, secret := range []string{
		"tskey-auth-k12345-secret999",
		"MARKER_WIN_PASS_12345",
		"MARKER_TS_KEY_67890",
		"MARKER_SUN_PASS_54321",
	} {
		if strings.Contains(joined, secret) {
			t.Errorf("FetchBootstrapLog leaked secret %q:\n%s", secret, joined)
		}
	}
	if !strings.Contains(joined, "[cloudrig] Bootstrap complete") {
		t.Errorf("expected readiness line preserved, got:\n%s", joined)
	}
	if !strings.Contains(joined, "[REDACTED]") {
		t.Errorf("expected [REDACTED] markers in output, got:\n%s", joined)
	}
}
