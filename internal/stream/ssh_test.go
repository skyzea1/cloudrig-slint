package stream

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"
)

func TestBuildBootstrapLogSSHSpecOSModes(t *testing.T) {
	winTarget, winCmd := buildBootstrapLogSSHSpec("100.64.0.10", "windows")
	if winTarget != "Administrator@100.64.0.10" {
		t.Fatalf("windows SSH target = %q, want Administrator@100.64.0.10", winTarget)
	}
	if !strings.Contains(winCmd, `C:\cloudrig-failed`) || !strings.Contains(winCmd, `C:\cloudrig-ready`) || !strings.Contains(winCmd, `C:\cloudrig-bootstrap.log`) || !strings.Contains(winCmd, `[cloudrig:stage]`) {
		t.Fatalf("windows SSH cmd missing Windows paths or stage extraction: %s", winCmd)
	}

	linTarget, linCmd := buildBootstrapLogSSHSpec("100.64.0.10", "linux")
	if linTarget != "gamer@100.64.0.10" {
		t.Fatalf("linux SSH target = %q, want gamer@100.64.0.10", linTarget)
	}
	if !strings.Contains(linCmd, "/var/lib/cloudrig/cloudrig-failed") || !strings.Contains(linCmd, "__FAILED__") || !strings.Contains(linCmd, "/var/lib/cloudrig/cloudrig-ready") || !strings.Contains(linCmd, "/var/run/cloudrig-ready") || !strings.Contains(linCmd, "/var/log/cloudrig-bootstrap.log") || !strings.Contains(linCmd, "[cloudrig:stage]") {
		t.Fatalf("linux SSH cmd missing Linux paths, __FAILED__, or stage extraction: %s", linCmd)
	}
	if strings.Index(linCmd, "/var/lib/cloudrig/cloudrig-failed") >= strings.Index(linCmd, "/var/lib/cloudrig/cloudrig-ready") {
		t.Fatalf("linux SSH cmd must check cloudrig-failed before cloudrig-ready: %s", linCmd)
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
	if bs2.Ready || bs2.Failed {
		t.Fatalf("expected Ready=false, Failed=false; got Ready=%v Failed=%v", bs2.Ready, bs2.Failed)
	}
	if len(bs2.Lines) != 1 || bs2.Lines[0] != "Waiting for bootstrap log..." {
		t.Fatalf("unexpected installing lines: %#v", bs2.Lines)
	}

	bs3 := parseBootstrapLogOutput("100.64.0.10", "__FAILED__\n[cloudrig] Bootstrap failed: step=sunshine-install exit_code=22\n")
	if bs3.Ready || !bs3.Failed {
		t.Fatalf("expected Ready=false, Failed=true; got Ready=%v Failed=%v", bs3.Ready, bs3.Failed)
	}
	if len(bs3.Lines) != 1 || !strings.Contains(bs3.Lines[0], "Bootstrap failed") {
		t.Fatalf("unexpected failed lines: %#v", bs3.Lines)
	}

	bs4 := parseBootstrapLogOutput("100.64.0.10", "__READY__\n__FAILED__\n[cloudrig] Bootstrap failed\n")
	if bs4.Ready || !bs4.Failed {
		t.Fatalf("expected __FAILED__ to take precedence over __READY__; got Ready=%v Failed=%v", bs4.Ready, bs4.Failed)
	}
}

func TestBootstrapStatusFailedMatchesSharedFixture(t *testing.T) {
	raw := strings.Join([]string{
		"__FAILED__",
		"[cloudrig] Installing virtual-display-driver...",
		"[cloudrig] Bootstrap failed: step=virtual-display-driver exit_code=1603",
	}, "\r\n") + "\r\n"

	bs := parseBootstrapLogOutput("100.64.0.10", raw)
	if bs.Ready {
		t.Fatalf("expected Ready=false on failed bootstrap")
	}
	if !bs.Failed {
		t.Fatalf("expected Failed=true on failed bootstrap")
	}

	gotRaw, err := json.Marshal(bs)
	if err != nil {
		t.Fatalf("marshal BootstrapStatus: %v", err)
	}
	fixturePath := filepath.Join("..", "..", "testdata", "fixtures", "bootstrap_status_failed.json")
	wantRaw, err := os.ReadFile(fixturePath)
	if err != nil {
		t.Fatalf("read fixture %s: %v", fixturePath, err)
	}
	var gotObj, wantObj any
	if err := json.Unmarshal(gotRaw, &gotObj); err != nil {
		t.Fatalf("unmarshal got: %v", err)
	}
	if err := json.Unmarshal(wantRaw, &wantObj); err != nil {
		t.Fatalf("unmarshal fixture: %v", err)
	}
	if !reflect.DeepEqual(gotObj, wantObj) {
		t.Fatalf("BootstrapStatus JSON mismatch with shared fixture:\ngot:  %s\nwant: %s", gotRaw, wantRaw)
	}

	var decoded BootstrapStatus
	if err := json.Unmarshal(wantRaw, &decoded); err != nil {
		t.Fatalf("unmarshal fixture into BootstrapStatus: %v", err)
	}
	if decoded.Host != "100.64.0.10" || decoded.Ready || !decoded.Failed || len(decoded.Lines) != 2 {
		t.Fatalf("unexpected round-tripped BootstrapStatus: %+v", decoded)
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
		if !strings.Contains(gotCmd, "/var/lib/cloudrig/cloudrig-failed") {
			t.Errorf("remoteCmd missing failure marker check: %q", gotCmd)
		}
		if !strings.Contains(gotCmd, "/var/lib/cloudrig/cloudrig-ready") {
			t.Errorf("remoteCmd missing persistent marker check: %q", gotCmd)
		}
		if !strings.Contains(gotCmd, "/var/run/cloudrig-ready") {
			t.Errorf("remoteCmd missing legacy marker check: %q", gotCmd)
		}
		if !status.Ready || status.Failed {
			t.Errorf("expected Ready=true, Failed=false; got Ready=%v Failed=%v", status.Ready, status.Failed)
		}
		if len(status.Lines) != 1 || status.Lines[0] != "[cloudrig] Bootstrap complete" {
			t.Errorf("unexpected lines: %#v", status.Lines)
		}
	})

	t.Run("parses failed state", func(t *testing.T) {
		runSSHOutput = func(_ context.Context, _, _ string) ([]byte, error) {
			return []byte("__FAILED__\n[cloudrig] Bootstrap failed: step=sunshine-install exit_code=22\n"), nil
		}

		status, err := FetchBootstrapLog(context.Background(), "100.64.0.10", "linux")
		if err != nil {
			t.Fatalf("FetchBootstrapLog returned unexpected error: %v", err)
		}
		if status.Ready || !status.Failed {
			t.Errorf("expected Ready=false, Failed=true; got Ready=%v Failed=%v", status.Ready, status.Failed)
		}
		if len(status.Lines) != 1 || !strings.Contains(status.Lines[0], "Bootstrap failed") {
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
	failedFile := filepath.Join(tmpDir, "lib-failed")
	persistent := filepath.Join(tmpDir, "lib-ready")
	legacy := filepath.Join(tmpDir, "run-ready")
	logFile := filepath.Join(tmpDir, "bootstrap.log")
	if err := os.WriteFile(logFile, []byte("[cloudrig:stage] id=tailscale index=1 total=8 state=ok msg=Tailscale VPN connected\n[cloudrig] ok\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	cmdStr := strings.ReplaceAll(bootstrapLogRemoteCmd, "/var/lib/cloudrig/cloudrig-failed", failedFile)
	cmdStr = strings.ReplaceAll(cmdStr, "/var/lib/cloudrig/cloudrig-ready", persistent)
	cmdStr = strings.ReplaceAll(cmdStr, "/var/run/cloudrig-ready", legacy)
	cmdStr = strings.ReplaceAll(cmdStr, "/var/log/cloudrig-bootstrap.log", logFile)

	// Neither exists -> __INSTALLING__
	out, err := exec.Command("bash", "-c", cmdStr).CombinedOutput()
	if err != nil {
		t.Fatalf("bash failed: %v\n%s", err, out)
	}
	if !strings.HasPrefix(string(out), "__INSTALLING__\n") {
		t.Fatalf("expected __INSTALLING__ when no marker exists, got: %q", string(out))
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

	// Failed marker takes precedence even when legacy /var/run/cloudrig-ready exists and includes structured failure metadata
	if err := os.WriteFile(failedFile, []byte("step=sunshine\nindex=6\ntotal=8\nexit_code=22\nerror=Download failed\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err = exec.Command("bash", "-c", cmdStr).CombinedOutput()
	if err != nil {
		t.Fatalf("bash failed: %v\n%s", err, out)
	}
	if !strings.HasPrefix(string(out), "__FAILED__\n") {
		t.Fatalf("expected __FAILED__ to take precedence over legacy ready marker, got: %q", string(out))
	}
	bs := parseBootstrapLogOutput("100.64.0.10", string(out))
	if !bs.Failed || bs.Ready || bs.OverallState != "failed" {
		t.Fatalf("expected failed status from cloudrig-failed marker, got ready=%v failed=%v overall=%q", bs.Ready, bs.Failed, bs.OverallState)
	}
	if bs.FailureReason != "Download failed" {
		t.Fatalf("FailureReason = %q, want Download failed", bs.FailureReason)
	}

	// Failed marker also takes precedence when persistent ready marker exists -> __FAILED__
	if err := os.WriteFile(persistent, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	out, err = exec.Command("bash", "-c", cmdStr).CombinedOutput()
	if err != nil {
		t.Fatalf("bash failed: %v\n%s", err, out)
	}
	if !strings.HasPrefix(string(out), "__FAILED__\n") {
		t.Fatalf("expected __FAILED__ to take precedence over persistent ready marker, got: %q", string(out))
	}
}

func TestOpenSSH(t *testing.T) {
	t.Parallel()

	t.Run("rejects empty and invalid hosts without executing ssh", func(t *testing.T) {
		t.Parallel()
		called := false
		rt := streamRuntime{
			runInteractive: func(ctx context.Context, bin string, args []string, stdin io.Reader, stdout, stderr io.Writer) error {
				called = true
				return nil
			},
		}
		if err := rt.openSSH(context.Background(), "", "linux"); err == nil || !strings.Contains(err.Error(), "no host IP found") {
			t.Fatalf("expected empty host error, got %v", err)
		}
		for _, bad := range []string{"   ", "-oProxyCommand=calc", "100.64.0.1;whoami", "100.64.0.1 calc"} {
			if err := rt.openSSH(context.Background(), bad, "windows"); err == nil {
				t.Errorf("expected error for invalid host %q", bad)
			}
		}
		if called {
			t.Fatal("expected runInteractive not to be called for empty or invalid hosts")
		}
		if err := OpenSSH(context.Background(), "", "linux"); err == nil || !strings.Contains(err.Error(), "no host IP found") {
			t.Fatalf("expected exported OpenSSH empty host error, got %v", err)
		}
	})

	t.Run("selects ssh user by osMode", func(t *testing.T) {
		t.Parallel()
		cases := []struct {
			osMode string
			want   string
		}{
			{osMode: "windows", want: "Administrator@100.64.0.25"},
			{osMode: "Windows", want: "Administrator@100.64.0.25"},
			{osMode: "linux", want: "gamer@100.64.0.25"},
			{osMode: "", want: "gamer@100.64.0.25"},
		}
		for _, tc := range cases {
			var gotArgs []string
			rt := streamRuntime{
				commandName: func(name string) string { return "ssh" },
				runInteractive: func(ctx context.Context, bin string, args []string, stdin io.Reader, stdout, stderr io.Writer) error {
					gotArgs = slices.Clone(args)
					return nil
				},
			}
			if err := rt.openSSH(context.Background(), "100.64.0.25", tc.osMode); err != nil {
				t.Fatalf("openSSH(%q) returned unexpected error: %v", tc.osMode, err)
			}
			wantArgs := []string{"-o", "StrictHostKeyChecking=accept-new", tc.want}
			if !slices.Equal(gotArgs, wantArgs) {
				t.Fatalf("openSSH(%q) args = %v, want %v", tc.osMode, gotArgs, wantArgs)
			}
		}
	})

	t.Run("constructs ssh arguments and attaches configured stdio streams", func(t *testing.T) {
		t.Parallel()
		inBuf := strings.NewReader("ls\n")
		var outBuf, errBuf bytes.Buffer

		var gotBin string
		var gotArgs []string
		var gotIn io.Reader
		var gotOut, gotErr io.Writer

		rt := streamRuntime{
			commandName: func(name string) string {
				if name != "ssh" {
					t.Errorf("commandName(%q), want ssh", name)
				}
				return "/mock/ssh"
			},
			stdin:  inBuf,
			stdout: &outBuf,
			stderr: &errBuf,
			runInteractive: func(ctx context.Context, bin string, args []string, stdin io.Reader, stdout, stderr io.Writer) error {
				gotBin = bin
				gotArgs = slices.Clone(args)
				gotIn = stdin
				gotOut = stdout
				gotErr = stderr
				return nil
			},
		}

		if err := rt.openSSH(context.Background(), "100.64.0.10", "linux"); err != nil {
			t.Fatalf("openSSH returned unexpected error: %v", err)
		}
		if gotBin != "/mock/ssh" {
			t.Fatalf("bin = %q, want /mock/ssh", gotBin)
		}
		wantArgs := []string{"-o", "StrictHostKeyChecking=accept-new", "gamer@100.64.0.10"}
		if !slices.Equal(gotArgs, wantArgs) {
			t.Fatalf("args = %v, want %v", gotArgs, wantArgs)
		}
		if gotIn != inBuf || gotOut != &outBuf || gotErr != &errBuf {
			t.Fatal("expected configured stdin/stdout/stderr to be passed to runInteractive")
		}
	})

	t.Run("defaults standard streams to os stdio when unset", func(t *testing.T) {
		t.Parallel()
		var gotIn io.Reader
		var gotOut, gotErr io.Writer
		rt := streamRuntime{
			commandName: func(name string) string { return "ssh" },
			runInteractive: func(ctx context.Context, bin string, args []string, stdin io.Reader, stdout, stderr io.Writer) error {
				gotIn = stdin
				gotOut = stdout
				gotErr = stderr
				return nil
			},
		}
		if err := rt.openSSH(context.Background(), "100.64.0.10", "linux"); err != nil {
			t.Fatalf("openSSH returned unexpected error: %v", err)
		}
		if gotIn != os.Stdin || gotOut != os.Stdout || gotErr != os.Stderr {
			t.Fatal("expected default stdio streams to attach os.Stdin, os.Stdout, os.Stderr")
		}
	})

	t.Run("propagates interactive command error", func(t *testing.T) {
		t.Parallel()
		wantErr := errors.New("exit status 255")
		rt := streamRuntime{
			commandName: func(name string) string { return "ssh" },
			runInteractive: func(ctx context.Context, bin string, args []string, stdin io.Reader, stdout, stderr io.Writer) error {
				return wantErr
			},
		}
		err := rt.openSSH(context.Background(), "100.64.0.10", "linux")
		if !errors.Is(err, wantErr) {
			t.Fatalf("got %v, want %v", err, wantErr)
		}
	})
}
