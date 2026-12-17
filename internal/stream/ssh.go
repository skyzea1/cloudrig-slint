package stream

import (
	"context"
	"fmt"
	"os/exec"
	"strings"

	"github.com/skyzea1/cloudrig-slint/internal/toolpath"
)

// BootstrapStatus reports live VM bootstrap readiness and recent log lines.
type BootstrapStatus struct {
	Host   string   `json:"host"`
	Ready  bool     `json:"ready"`
	Failed bool     `json:"failed,omitempty"`
	Lines  []string `json:"lines"`
}

const bootstrapLogRemoteCmd = "if [ -f /var/lib/cloudrig/cloudrig-failed ]; then echo __FAILED__; elif [ -f /var/lib/cloudrig/cloudrig-ready ] || [ -f /var/run/cloudrig-ready ]; then echo __READY__; else echo __INSTALLING__; fi; tail -n 40 /var/log/cloudrig-bootstrap.log 2>/dev/null || echo 'Waiting for bootstrap log...'"

var runSSHOutput = func(ctx context.Context, target, remoteCmd string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, toolpath.Command("ssh"),
		"-o", "StrictHostKeyChecking=accept-new",
		"-o", "ConnectTimeout=6",
		"-o", "BatchMode=yes",
		target,
		remoteCmd,
	)
	return cmd.CombinedOutput()
}

// sshTarget returns the user@host SSH target for the given VM OS mode.
func sshTarget(host, osMode string) string {
	if strings.EqualFold(strings.TrimSpace(osMode), "windows") {
		return "Administrator@" + host
	}
	return "gamer@" + host
}

// buildBootstrapLogSSHSpec returns the SSH target user and remote command for
// inspecting bootstrap readiness and recent log lines on Linux or Windows VMs.
func buildBootstrapLogSSHSpec(host, osMode string) (target, remoteCmd string) {
	if strings.EqualFold(strings.TrimSpace(osMode), "windows") {
		remoteCmd = `powershell -NoProfile -NonInteractive -Command "if (Test-Path 'C:\cloudrig-failed') { Write-Output '__FAILED__' } elseif (Test-Path 'C:\cloudrig-ready') { Write-Output '__READY__' } else { Write-Output '__INSTALLING__' }; if (Test-Path 'C:\cloudrig-bootstrap.log') { Get-Content -Path 'C:\cloudrig-bootstrap.log' -Tail 40 } else { Write-Output 'Waiting for bootstrap log...' }"`
		return sshTarget(host, osMode), remoteCmd
	}
	return sshTarget(host, osMode), bootstrapLogRemoteCmd
}

func parseBootstrapLogOutput(host, raw string) *BootstrapStatus {
	rawLines := strings.Split(strings.TrimRight(raw, "\r\n"), "\n")
	ready := false
	failed := false
	lines := make([]string, 0, len(rawLines))
	for _, l := range rawLines {
		trimmed := strings.TrimSpace(l)
		if trimmed == "__FAILED__" {
			failed = true
			ready = false
			continue
		}
		if trimmed == "__READY__" {
			if !failed {
				ready = true
			}
			continue
		}
		if trimmed == "__INSTALLING__" {
			continue
		}
		lines = append(lines, RedactSecrets(strings.TrimRight(l, "\r")))
	}
	return &BootstrapStatus{Host: host, Ready: ready && !failed, Failed: failed, Lines: lines}
}

// FetchBootstrapLog queries the cloud VM over Tailscale SSH for bootstrap
// readiness and recent log lines. When osMode is "windows", it inspects
// C:\cloudrig-failed, C:\cloudrig-ready, and C:\cloudrig-bootstrap.log;
// otherwise it inspects /var/lib/cloudrig/cloudrig-failed,
// /var/lib/cloudrig/cloudrig-ready (or legacy /var/run/cloudrig-ready), and
// /var/log/cloudrig-bootstrap.log.
func FetchBootstrapLog(ctx context.Context, host, osMode string) (*BootstrapStatus, error) {
	if host == "" {
		return nil, fmt.Errorf("no Tailscale/external host IP found — is the VM running?")
	}
	target, remoteCmd := buildBootstrapLogSSHSpec(host, osMode)
	out, err := runSSHOutput(ctx, target, remoteCmd)
	if err != nil {
		return nil, fmt.Errorf("ssh to %s failed (VM may still be booting): %s: %w", target, RedactSecrets(strings.TrimSpace(string(out))), err)
	}
	return parseBootstrapLogOutput(host, string(out)), nil
}

// OpenSSH launches an interactive SSH session to the cloud VM, using
// Administrator@<host> when osMode is "windows" and gamer@<host> otherwise.
func OpenSSH(ctx context.Context, host, osMode string) error {
	return defaultStreamRuntime().openSSH(ctx, host, osMode)
}

func (r streamRuntime) openSSH(ctx context.Context, host, osMode string) error {
	host = strings.TrimSpace(host)
	if host == "" {
		return fmt.Errorf("no host IP found")
	}
	if strings.HasPrefix(host, "-") || strings.ContainsAny(host, " \t\r\n\"'&|^%<>`;$") {
		return fmt.Errorf("invalid SSH host %q", host)
	}
	rt := r.withDefaults()
	return rt.runInteractive(
		ctx,
		rt.commandName("ssh"),
		[]string{"-o", "StrictHostKeyChecking=accept-new", sshTarget(host, osMode)},
		rt.stdin,
		rt.stdout,
		rt.stderr,
	)
}
