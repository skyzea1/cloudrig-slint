package stream

import (
	"context"
	"fmt"
	"os"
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

const bootstrapLogRemoteCmd = "if [ -f /var/lib/cloudrig/cloudrig-ready ] || [ -f /var/run/cloudrig-ready ]; then echo __READY__; else echo __INSTALLING__; fi; tail -n 40 /var/log/cloudrig-bootstrap.log 2>/dev/null || echo 'Waiting for bootstrap log...'"

var runSSHOutput = func(ctx context.Context, host, remoteCmd string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, toolpath.Command("ssh"),
		"-o", "StrictHostKeyChecking=accept-new",
		"-o", "ConnectTimeout=6",
		"-o", "BatchMode=yes",
		"gamer@"+host,
		remoteCmd,
	)
	return cmd.CombinedOutput()
}

// FetchBootstrapLog queries the cloud VM over Tailscale SSH for
// /var/lib/cloudrig/cloudrig-ready (or legacy /var/run/cloudrig-ready)
// and the last 40 lines of /var/log/cloudrig-bootstrap.log.
func FetchBootstrapLog(ctx context.Context, host string) (*BootstrapStatus, error) {
	if host == "" {
		return nil, fmt.Errorf("no Tailscale/external host IP found — is the VM running?")
	}
	out, err := runSSHOutput(ctx, host, bootstrapLogRemoteCmd)
	if err != nil {
		return nil, fmt.Errorf("ssh to gamer@%s failed (VM may still be booting): %s: %w", host, RedactSecrets(strings.TrimSpace(string(out))), err)
	}
	rawLines := strings.Split(strings.TrimRight(string(out), "\r\n"), "\n")
	ready := false
	lines := make([]string, 0, len(rawLines))
	for _, l := range rawLines {
		trimmed := strings.TrimSpace(l)
		if trimmed == "__READY__" {
			ready = true
			continue
		}
		if trimmed == "__INSTALLING__" {
			continue
		}
		lines = append(lines, RedactSecrets(l))
	}
	return &BootstrapStatus{Host: host, Ready: ready, Lines: lines}, nil
}

// OpenSSH launches an interactive SSH session to the cloud VM.
func OpenSSH(ctx context.Context, host string) error {
	if host == "" {
		return fmt.Errorf("no host IP found")
	}
	cmd := exec.CommandContext(ctx, toolpath.Command("ssh"),
		"-o", "StrictHostKeyChecking=accept-new",
		"gamer@"+host,
	)
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return cmd.Run()
}
