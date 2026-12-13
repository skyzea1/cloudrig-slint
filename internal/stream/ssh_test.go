package stream

import (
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
	if !strings.Contains(linCmd, "/var/run/cloudrig-ready") || !strings.Contains(linCmd, "/var/log/cloudrig-bootstrap.log") {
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
