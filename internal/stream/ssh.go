package stream

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"

	"github.com/skyzea1/cloudrig-slint/internal/diag"
	"github.com/skyzea1/cloudrig-slint/internal/toolpath"
)

// BootstrapStatus reports live VM bootstrap readiness, structured stage
// progress, failure diagnostics, and recent log lines.
type BootstrapStatus struct {
	Host          string           `json:"host"`
	Ready         bool             `json:"ready"`
	Failed        bool             `json:"failed,omitempty"`
	OverallState  string           `json:"overall_state,omitempty"`
	Source        string           `json:"source,omitempty"`
	Stages        []BootstrapStage `json:"stages,omitempty"`
	FailedStage   string           `json:"failed_stage,omitempty"`
	FailureReason string           `json:"failure_reason,omitempty"`
	RecoveryHint  string           `json:"recovery_hint,omitempty"`
	Lines         []string         `json:"lines"`
}

const bootstrapLogRemoteCmd = "if [ -f /var/lib/cloudrig/cloudrig-failed ]; then echo __FAILED__; echo __FAIL_META_BEGIN__; cat /var/lib/cloudrig/cloudrig-failed 2>/dev/null || true; echo __FAIL_META_END__; elif [ -f /var/lib/cloudrig/cloudrig-ready ] || [ -f /var/run/cloudrig-ready ]; then echo __READY__; else echo __INSTALLING__; fi; if [ -f /var/log/cloudrig-bootstrap.log ]; then echo __STAGES_BEGIN__; grep -F '[cloudrig:stage]' /var/log/cloudrig-bootstrap.log 2>/dev/null || true; echo __STAGES_END__; tail -n 40 /var/log/cloudrig-bootstrap.log 2>/dev/null; else echo 'Waiting for bootstrap log...'; fi"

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
		remoteCmd = `powershell -NoProfile -NonInteractive -Command "if (Test-Path 'C:\cloudrig-failed') { Write-Output '__FAILED__'; Write-Output '__FAIL_META_BEGIN__'; Get-Content -Path 'C:\cloudrig-failed' -ErrorAction SilentlyContinue; Write-Output '__FAIL_META_END__' } elseif (Test-Path 'C:\cloudrig-ready') { Write-Output '__READY__' } else { Write-Output '__INSTALLING__' }; if (Test-Path 'C:\cloudrig-bootstrap.log') { Write-Output '__STAGES_BEGIN__'; Select-String -Path 'C:\cloudrig-bootstrap.log' -SimpleMatch '[cloudrig:stage]' | ForEach-Object { $_.Line }; Write-Output '__STAGES_END__'; Get-Content -Path 'C:\cloudrig-bootstrap.log' -Tail 40 } else { Write-Output 'Waiting for bootstrap log...' }"`
		return sshTarget(host, osMode), remoteCmd
	}
	return sshTarget(host, osMode), bootstrapLogRemoteCmd
}

func parseBootstrapLogOutput(host, raw string) *BootstrapStatus {
	rawLines := strings.Split(strings.TrimRight(raw, "\r\n"), "\n")
	ready := false
	failed := false
	inFailMeta := false
	inStages := false
	var failMetaLines []string
	var stageLines []string
	lines := make([]string, 0, len(rawLines))

	for _, l := range rawLines {
		cleaned := strings.TrimRight(l, "\r")
		trimmed := strings.TrimSpace(cleaned)
		switch trimmed {
		case "__FAILED__":
			failed = true
			ready = false
			continue
		case "__READY__":
			if !failed {
				ready = true
			}
			continue
		case "__INSTALLING__":
			continue
		case "__FAIL_META_BEGIN__":
			inFailMeta = true
			continue
		case "__FAIL_META_END__":
			inFailMeta = false
			continue
		case "__STAGES_BEGIN__":
			inStages = true
			continue
		case "__STAGES_END__":
			inStages = false
			continue
		}
		if inFailMeta {
			failMetaLines = append(failMetaLines, cleaned)
			continue
		}
		if inStages {
			if trimmed != "" {
				stageLines = append(stageLines, RedactSecrets(cleaned))
			}
			continue
		}
		lines = append(lines, RedactSecrets(cleaned))
	}

	fm := parseFailMetaLines(failMetaLines)
	return finalizeBootstrapStatus(host, "SSH", ready && !failed, failed, stageLines, lines, fm, lines)
}

// FetchBootstrapLog queries the cloud VM over Tailscale SSH for bootstrap
// readiness and recent log lines. When osMode is "windows", it inspects
// C:\cloudrig-failed, C:\cloudrig-ready, and C:\cloudrig-bootstrap.log;
// otherwise it inspects /var/lib/cloudrig/cloudrig-failed,
// /var/lib/cloudrig/cloudrig-ready (or legacy /var/run/cloudrig-ready), and
// /var/log/cloudrig-bootstrap.log.
func FetchBootstrapLog(ctx context.Context, host, osMode string) (*BootstrapStatus, error) {
	if host == "" {
		return nil, diag.New(
			diag.CodeSSHTailscaleOffline,
			"No Tailscale or external host IP found for VM",
			"Ensure the VM is running and Tailscale is connected, then click Sync Cloud.",
			"",
			nil,
		)
	}
	target, remoteCmd := buildBootstrapLogSSHSpec(host, osMode)
	out, err := runSSHOutput(ctx, target, remoteCmd)
	if err != nil {
		return nil, classifySSHError(target, host, string(out), err)
	}
	return parseBootstrapLogOutput(host, string(out)), nil
}

func classifySSHError(target, host, rawOut string, err error) *diag.DiagnosticError {
	redacted := RedactSecrets(strings.TrimSpace(rawOut))
	detail := redacted
	if detail == "" && err != nil {
		detail = err.Error()
	}
	lower := strings.ToLower(detail)

	switch {
	case strings.Contains(lower, "remote host identification has changed") ||
		strings.Contains(lower, "host key verification failed") ||
		strings.Contains(lower, "offending") ||
		strings.Contains(lower, "man-in-the-middle"):
		return diag.New(
			diag.CodeSSHHostKeyMismatch,
			fmt.Sprintf("SSH to %s failed: Host key verification failed", target),
			fmt.Sprintf("The VM host key changed after recreation. Run `ssh-keygen -R %s` and retry.", host),
			detail,
			err,
		)
	case strings.Contains(lower, "permission denied") ||
		strings.Contains(lower, "authentication failed") ||
		strings.Contains(lower, "no more authentication methods") ||
		strings.Contains(lower, "publickey"):
		return diag.New(
			diag.CodeSSHAuthFailed,
			fmt.Sprintf("SSH to %s failed: Authentication failed", target),
			"Verify Tailscale SSH is enabled on your tailnet or check that your SSH key is authorized for the VM.",
			detail,
			err,
		)
	case strings.Contains(lower, "no route to host") ||
		strings.Contains(lower, "network is unreachable") ||
		strings.Contains(lower, "host is down") ||
		strings.Contains(lower, "could not resolve hostname") ||
		strings.Contains(lower, "temporary failure in name resolution") ||
		strings.Contains(lower, "tailscale"):
		return diag.New(
			diag.CodeSSHTailscaleOffline,
			fmt.Sprintf("SSH to %s failed: Tailscale peer is offline or unreachable", target),
			"Ensure Tailscale is connected on this PC and the VM has finished booting.",
			detail,
			err,
		)
	case errors.Is(err, context.DeadlineExceeded) ||
		strings.Contains(lower, "connection timed out") ||
		strings.Contains(lower, "operation timed out") ||
		strings.Contains(lower, "timed out"):
		return diag.New(
			diag.CodeSSHTimeout,
			fmt.Sprintf("SSH to %s failed: Connection timed out", target),
			"The VM may still be booting or Tailscale routing is not ready yet. Wait 1-2 minutes and retry Check Bootstrap.",
			detail,
			err,
		)
	case strings.Contains(lower, "connection refused"):
		return diag.New(
			diag.CodeSSHBootstrapFailed,
			fmt.Sprintf("SSH to %s failed: Connection refused (VM may still be booting)", target),
			"Wait 1-2 minutes for the VM SSH service to start, then retry Check Bootstrap.",
			detail,
			err,
		)
	default:
		return diag.New(
			diag.CodeSSHBootstrapFailed,
			fmt.Sprintf("SSH bootstrap log fetch failed for %s", target),
			"Verify the VM is running and reachable over Tailscale, then retry Check Bootstrap.",
			detail,
			err,
		)
	}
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
