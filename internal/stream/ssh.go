package stream

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
)

// BootstrapStatus reports live VM bootstrap readiness and recent log lines.
type BootstrapStatus struct {
	Host  string   `json:"host"`
	Ready bool     `json:"ready"`
	Lines []string `json:"lines"`
}

// FetchBootstrapLog queries the cloud VM over Tailscale SSH for
// /var/run/cloudrig-ready and the last 40 lines of /var/log/cloudrig-bootstrap.log.
func FetchBootstrapLog(ctx context.Context, host string) (*BootstrapStatus, error) {
	if host == "" {
		return nil, fmt.Errorf("no Tailscale/external host IP found — is the VM running?")
	}
	remoteCmd := "if [ -f /var/run/cloudrig-ready ]; then echo __READY__; else echo __INSTALLING__; fi; sudo -n tail -n 40 /var/log/cloudrig-bootstrap.log 2>/dev/null || tail -n 40 /var/log/cloudrig-bootstrap.log 2>/dev/null || echo 'Waiting for bootstrap log...'"
	cmd := exec.CommandContext(ctx, "ssh",
		"-o", "StrictHostKeyChecking=accept-new",
		"-o", "ConnectTimeout=6",
		"-o", "BatchMode=yes",
		"gamer@"+host,
		remoteCmd,
	)
	out, err := cmd.CombinedOutput()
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
	cmd := exec.CommandContext(ctx, "ssh",
		"-o", "StrictHostKeyChecking=accept-new",
		"gamer@"+host,
	)
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return cmd.Run()
}
