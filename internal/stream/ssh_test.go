package stream

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestBuildBootstrapLogSSHSpecOSModes(t *testing.T) {
	winTarget, winCmd := buildBootstrapLogSSHSpec("100.64.0.10", "windows")
	if winTarget != "Administrator@100.64.0.10" {
		t.Fatalf("windows SSH target = %q, want Administrator@100.64.0.10", winTarget)
	}
	if !strings.Contains(winCmd, `C:\cloudrig-ready`) || !strings.Contains(winCmd, `C:\cloudrig-bootstrap.log`) {
		t.Fatalf("windows SSH cmd missing Windows paths: %s", winCmd)
	}

	linTarget, linCmd := buildBootstrapLogSSHSpec("100.64.0.10", "linux")
	if linTarget != "gamer@100.64.0.10" {
		t.Fatalf("linux SSH target = %q, want gamer@100.64.0.10", linTarget)
	}
	if !strings.Contains(linCmd, "/var/lib/cloudrig/cloudrig-ready") || !strings.Contains(linCmd, "/var/run/cloudrig-ready") || !strings.Contains(linCmd, "/var/log/cloudrig-bootstrap.log") {
		t.Fatalf("linux SSH cmd missing Linux paths: %s", linCmd)
	}
}

func TestParseBootstrapLogOutput(t *testing.T) {
	bs := parseBootstrapLogOutput("100.64.0.10", "__READY__\r\n[cloudrig] NVIDIA installed\r\n[cloudrig] Bootstrap complete\r\n")
	if !bs.Ready {
		t.Fatalf("expected Ready=true")
	}
	if len(bs.Lines) != 2 || bs.Lines[0] != "[cloudrig] NVIDIA installed" {
		t.Fatalf("unexpected parsed lines: %#v", bs.Lines)
	}

	bs2 := parseBootstrapLogOutput("100.64.0.10", "__INSTALLING__\nWaiting for bootstrap log...\n")
	if bs2.Ready {
		t.Fatalf("expected Ready=false")
	}
	if len(bs2.Lines) != 1 || bs2.Lines[0] != "Waiting for bootstrap log..." {
		t.Fatalf("unexpected installing lines: %#v", bs2.Lines)
	}
}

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

	bs, err := FetchBootstrapLog(context.Background(), "100.64.0.1", "linux")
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

func TestFetchBootstrapLogEmptyHost(t *testing.T) {
	_, err := FetchBootstrapLog(context.Background(), "", "linux")
	if err == nil {
		t.Fatalf("expected error for empty host")
	}
}

func TestFetchBootstrapLogReadinessAndParsing(t *testing.T) {
	orig := runSSHOutput
	t.Cleanup(func() { runSSHOutput = orig })

	t.Run("checks both persistent and legacy ready markers and parses ready state", func(t *testing.T) {
		var gotTarget, gotCmd string
		runSSHOutput = func(_ context.Context, target, remoteCmd string) ([]byte, error) {
			gotTarget = target
			gotCmd = remoteCmd
			return []byte("__READY__\n[cloudrig] Bootstrap complete\n"), nil
		}

		status, err := FetchBootstrapLog(context.Background(), "100.64.0.10", "linux")
		if err != nil {
			t.Fatalf("FetchBootstrapLog returned unexpected error: %v", err)
		}
		if gotTarget != "gamer@100.64.0.10" {
			t.Errorf("target = %q, want gamer@100.64.0.10", gotTarget)
		}
		if !strings.Contains(gotCmd, "/var/lib/cloudrig/cloudrig-ready") {
			t.Errorf("remoteCmd missing persistent marker check: %q", gotCmd)
		}
		if !strings.Contains(gotCmd, "/var/run/cloudrig-ready") {
			t.Errorf("remoteCmd missing legacy marker check: %q", gotCmd)
		}
		if !status.Ready {
			t.Errorf("expected Ready=true")
		}
		if len(status.Lines) != 1 || status.Lines[0] != "[cloudrig] Bootstrap complete" {
			t.Errorf("unexpected lines: %#v", status.Lines)
		}
	})

	t.Run("parses installing state", func(t *testing.T) {
		runSSHOutput = func(_ context.Context, _, _ string) ([]byte, error) {
			return []byte("__INSTALLING__\n[cloudrig] [4/8] Installing NVIDIA driver...\n"), nil
		}

		status, err := FetchBootstrapLog(context.Background(), "100.64.0.10", "linux")
		if err != nil {
			t.Fatalf("FetchBootstrapLog returned unexpected error: %v", err)
		}
		if status.Ready {
			t.Errorf("expected Ready=false")
		}
		if len(status.Lines) != 1 || status.Lines[0] != "[cloudrig] [4/8] Installing NVIDIA driver..." {
			t.Errorf("unexpected lines: %#v", status.Lines)
		}
	})

	t.Run("propagates ssh error", func(t *testing.T) {
		runSSHOutput = func(_ context.Context, _, _ string) ([]byte, error) {
			return []byte("Connection timed out"), errors.New("exit status 255")
		}

		_, err := FetchBootstrapLog(context.Background(), "100.64.0.10", "linux")
		if err == nil {
			t.Fatalf("expected error on ssh failure")
		}
		if !strings.Contains(err.Error(), "gamer@100.64.0.10") || !strings.Contains(err.Error(), "Connection timed out") {
			t.Errorf("unexpected error message: %v", err)
		}
	})
}

func TestBootstrapRemoteCmdShellEvaluation(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("bash behavioral test runs on Unix")
	}
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash not found in PATH")
	}

	tmpDir := t.TempDir()
	persistent := filepath.Join(tmpDir, "lib-ready")
	legacy := filepath.Join(tmpDir, "run-ready")
	logFile := filepath.Join(tmpDir, "bootstrap.log")
	if err := os.WriteFile(logFile, []byte("[cloudrig] ok\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	cmdStr := strings.ReplaceAll(bootstrapLogRemoteCmd, "/var/lib/cloudrig/cloudrig-ready", persistent)
	cmdStr = strings.ReplaceAll(cmdStr, "/var/run/cloudrig-ready", legacy)
	cmdStr = strings.ReplaceAll(cmdStr, "/var/log/cloudrig-bootstrap.log", logFile)

	// Neither exists -> __INSTALLING__
	out, err := exec.Command("bash", "-c", cmdStr).CombinedOutput()
	if err != nil {
		t.Fatalf("bash failed: %v\n%s", err, out)
	}
	if !strings.HasPrefix(string(out), "__INSTALLING__\n") {
		t.Fatalf("expected __INSTALLING__ when neither marker exists, got: %q", string(out))
	}

	// Only persistent exists -> __READY__
	if err := os.WriteFile(persistent, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	out, err = exec.Command("bash", "-c", cmdStr).CombinedOutput()
	if err != nil {
		t.Fatalf("bash failed: %v\n%s", err, out)
	}
	if !strings.HasPrefix(string(out), "__READY__\n") {
		t.Fatalf("expected __READY__ when persistent marker exists, got: %q", string(out))
	}

	// Only legacy exists -> __READY__
	if err := os.Remove(persistent); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(legacy, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	out, err = exec.Command("bash", "-c", cmdStr).CombinedOutput()
	if err != nil {
		t.Fatalf("bash failed: %v\n%s", err, out)
	}
	if !strings.HasPrefix(string(out), "__READY__\n") {
		t.Fatalf("expected __READY__ when legacy marker exists, got: %q", string(out))
	}
}

func TestOpenSSHSelectsUserByOSMode(t *testing.T) {
	orig := runInteractiveSSH
	t.Cleanup(func() { runInteractiveSSH = orig })

	tests := []struct {
		name       string
		host       string
		osMode     string
		wantTarget string
	}{
		{
			name:       "windows lowercase uses Administrator",
			host:       "34.124.10.2",
			osMode:     "windows",
			wantTarget: "Administrator@34.124.10.2",
		},
		{
			name:       "windows mixed case with whitespace uses Administrator",
			host:       " 34.124.10.2 ",
			osMode:     "  Windows  ",
			wantTarget: "Administrator@34.124.10.2",
		},
		{
			name:       "linux uses gamer",
			host:       "100.64.0.10",
			osMode:     "linux",
			wantTarget: "gamer@100.64.0.10",
		},
		{
			name:       "empty osMode defaults to gamer",
			host:       "54.169.10.20",
			osMode:     "",
			wantTarget: "gamer@54.169.10.20",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var gotTarget string
			runInteractiveSSH = func(_ context.Context, target string) error {
				gotTarget = target
				return nil
			}
			if err := OpenSSH(context.Background(), tc.host, tc.osMode); err != nil {
				t.Fatalf("OpenSSH(%q, %q) unexpected error: %v", tc.host, tc.osMode, err)
			}
			if gotTarget != tc.wantTarget {
				t.Fatalf("OpenSSH target = %q, want %q", gotTarget, tc.wantTarget)
			}
		})
	}

	t.Run("empty host returns error without launching ssh", func(t *testing.T) {
		called := false
		runInteractiveSSH = func(_ context.Context, _ string) error {
			called = true
			return nil
		}
		if err := OpenSSH(context.Background(), "   ", "windows"); err == nil {
			t.Fatalf("expected error for empty host")
		}
		if called {
			t.Fatalf("runInteractiveSSH must not be called for empty host")
		}
	})
}
