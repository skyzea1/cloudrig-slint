package main

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

func TestContainsASCIIFold(t *testing.T) {
	tests := []struct {
		s      string
		needle string
		want   bool
	}{
		{"", "", true},
		{"abc", "", true},
		{"", "a", false},
		{"short", "longer-needle", false},
		{"[CloudRig] Starting", "[cloudrig]", true},
		{"[CLOUDRIG] Starting", "[cloudrig]", true},
		{"running Startup-Script now", "startup-script", true},
		{"ReInstall driver", "reinstall", true},
		{"TailScale connected", "tailscale", true},
		{"SUNSHINE service ready", "sunshine", true},
		{"NVIDIA GeForce RTX", "nvidia", true},
		{"GCEMetadataScripts: finished", "gcemetadatascripts", true},
		{"unrelated boot line", "[cloudrig]", false},
		{"partial cloudrig without brackets", "[cloudrig]", false},
		{"utf8 ✓ NVIDIA driver", "nvidia", true},
		{"suffix match tailscale", "tailscale", true},
	}

	for _, tc := range tests {
		got := containsASCIIFold(tc.s, tc.needle)
		if got != tc.want {
			t.Errorf("containsASCIIFold(%q, %q) = %v, want %v", tc.s, tc.needle, got, tc.want)
		}
	}
}

func TestExtractSerialBootstrapLines(t *testing.T) {
	const waitingMsg = "VM is booting — waiting for first-boot startup script output on Serial Port 1..."

	t.Run("empty and whitespace-only inputs", func(t *testing.T) {
		for _, raw := range []string{"", "   ", "\n\n\r\n  \t \r\n", "\r\r\r"} {
			ready, lines := extractSerialBootstrapLines(raw)
			if ready {
				t.Errorf("raw=%q: got ready=true, want false", raw)
			}
			want := []string{waitingMsg}
			if !slices.Equal(lines, want) {
				t.Errorf("raw=%q: got lines=%q, want %q", raw, lines, want)
			}
		}
	})

	t.Run("readiness markers", func(t *testing.T) {
		cases := []struct {
			name string
			raw  string
			want bool
		}{
			{"bootstrap complete", "[cloudrig] Bootstrap complete\n", true},
			{"windows path ready marker", "Created C:\\cloudrig-ready\n", true},
			{"plain ready marker", "marker: cloudrig-ready\n", true},
			{"not ready", "[cloudrig] Installing drivers...\n", false},
		}
		for _, tc := range cases {
			ready, _ := extractSerialBootstrapLines(tc.raw)
			if ready != tc.want {
				t.Errorf("%s: got ready=%v, want %v", tc.name, ready, tc.want)
			}
		}
	})

	t.Run("readiness marker earlier than last 40 relevant lines", func(t *testing.T) {
		var b strings.Builder
		b.WriteString("Created C:\\cloudrig-ready\n")
		for i := 1; i <= 50; i++ {
			fmt.Fprintf(&b, "[cloudrig] step %d\n", i)
		}
		ready, lines := extractSerialBootstrapLines(b.String())
		if !ready {
			t.Fatalf("got ready=false, want true when marker precedes last 40 relevant lines")
		}
		if len(lines) != 40 {
			t.Fatalf("got %d lines, want 40", len(lines))
		}
		if lines[0] != "[cloudrig] step 11" || lines[39] != "[cloudrig] step 50" {
			t.Fatalf("got range [%q .. %q], want [[cloudrig] step 11 .. [cloudrig] step 50]", lines[0], lines[39])
		}
	})

	t.Run("mixed-case keywords and filtering", func(t *testing.T) {
		raw := strings.Join([]string{
			"BIOS POST OK",
			"  [CloudRig] init  ",
			"random noise",
			"Running STARTUP-SCRIPT phase 1",
			"Attempting ReInstall of display adapter",
			"TailScale up succeeded",
			"SUNSHINE listening on 47989",
			"NVIDIA SMI OK",
			"GCEMetadataScripts: done",
			"more noise",
		}, "\n")

		ready, lines := extractSerialBootstrapLines(raw)
		if ready {
			t.Fatalf("got ready=true, want false")
		}
		want := []string{
			"[CloudRig] init",
			"Running STARTUP-SCRIPT phase 1",
			"Attempting ReInstall of display adapter",
			"TailScale up succeeded",
			"SUNSHINE listening on 47989",
			"NVIDIA SMI OK",
			"GCEMetadataScripts: done",
		}
		if !slices.Equal(lines, want) {
			t.Fatalf("got lines=%q, want %q", lines, want)
		}
	})

	t.Run("CRLF and interior carriage returns", func(t *testing.T) {
		raw := "  [cloudrig] downloading 10%\r50%\r100%  \r\n" +
			"progress\r\rupdate\r\n" +
			"  NVIDIA\r driver\r installed\r\n\r\n"

		ready, lines := extractSerialBootstrapLines(raw)
		if ready {
			t.Fatalf("got ready=true, want false")
		}
		want := []string{
			"[cloudrig] downloading 10%50%100%",
			"NVIDIA driver installed",
		}
		if !slices.Equal(lines, want) {
			t.Fatalf("got lines=%q, want %q", lines, want)
		}
	})

	t.Run("fallback non-empty lines truncated to last 40 in chronological order", func(t *testing.T) {
		var b strings.Builder
		for i := 1; i <= 55; i++ {
			fmt.Fprintf(&b, "boot message %d\r\n", i)
		}
		b.WriteString("\n  \r\n")

		ready, lines := extractSerialBootstrapLines(b.String())
		if ready {
			t.Fatalf("got ready=true, want false")
		}
		if len(lines) != 40 {
			t.Fatalf("got %d lines, want 40", len(lines))
		}
		if lines[0] != "boot message 16" || lines[39] != "boot message 55" {
			t.Fatalf("got range [%q .. %q], want [boot message 16 .. boot message 55]", lines[0], lines[39])
		}
	})

	t.Run("early relevant line still wins over more than 40 trailing non-empty lines", func(t *testing.T) {
		var b strings.Builder
		b.WriteString("GCEMetadataScripts: starting\n")
		for i := 1; i <= 60; i++ {
			fmt.Fprintf(&b, "generic kernel line %d\n", i)
		}
		ready, lines := extractSerialBootstrapLines(b.String())
		if ready {
			t.Fatalf("got ready=true, want false")
		}
		want := []string{"GCEMetadataScripts: starting"}
		if !slices.Equal(lines, want) {
			t.Fatalf("got lines=%q, want %q", lines, want)
		}
	})
}

func BenchmarkExtractSerialBootstrapLines1MiB(b *testing.B) {
	var sb strings.Builder
	sb.Grow(1024 * 1024)
	for i := 0; sb.Len() < 1024*1024; i++ {
		switch i % 25 {
		case 0:
			fmt.Fprintf(&sb, "2026-01-01T00:00:00Z [CloudRig] Bootstrap step %05d: checking NVIDIA / Tailscale / Sunshine status\r\n", i)
		case 12:
			fmt.Fprintf(&sb, "2026-01-01T00:00:00Z GCEMetadataScripts: windows-startup-script-ps1 progress %05d\r\n", i)
		default:
			fmt.Fprintf(&sb, "2026-01-01T00:00:00Z kernel: pci 0000:00:%02x.0: generic serial console boot line payload %05d\r\n", i%32, i)
		}
	}
	raw := sb.String()

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		ready, lines := extractSerialBootstrapLines(raw)
		if ready || len(lines) != 40 {
			b.Fatalf("unexpected result: ready=%v len=%d", ready, len(lines))
		}
	}
}
