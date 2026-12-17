// Package toolpath resolves local CLI and desktop tool binaries consistently
// across PATH and standard Windows installation directories.
//
// It intentionally imports only the Go standard library so internal/stream,
// internal/gcp, and internal/aws can share it without circular dependencies.
package toolpath

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
)

type resolver struct {
	goos     string
	getenv   func(string) string
	lookPath func(string) (string, error)
	stat     func(string) (os.FileInfo, error)
}

func defaultResolver() resolver {
	return resolver{
		goos:     runtime.GOOS,
		getenv:   os.Getenv,
		lookPath: exec.LookPath,
		stat:     os.Stat,
	}
}

// Resolve locates the executable for a supported tool ("aws", "gcloud",
// "tailscale", "ssh", "moonlight"/"Moonlight") using PATH and standard
// Windows installation directories. It returns "" if the tool is not found.
func Resolve(name string) string {
	return defaultResolver().resolve(name)
}

// Command returns the resolved executable path for name, falling back to name
// itself when the binary cannot be located so exec.Command reports a standard
// executable-not-found error.
func Command(name string) string {
	if p := Resolve(name); p != "" {
		return p
	}
	return name
}

func (r resolver) joinIfSet(envKey string, elem ...string) string {
	base := r.getenv(envKey)
	if base == "" {
		return ""
	}
	parts := make([]string, 0, len(elem)+1)
	parts = append(parts, base)
	parts = append(parts, elem...)
	return filepath.Join(parts...)
}

func (r resolver) firstExisting(candidates []string) string {
	for _, c := range candidates {
		if c == "" {
			continue
		}
		if _, err := r.stat(c); err == nil {
			return c
		}
	}
	return ""
}

func (r resolver) windowsNativeCandidates(key string) []string {
	switch key {
	case "aws":
		return []string{
			r.joinIfSet("ProgramFiles", "Amazon", "AWSCLIV2", "aws.exe"),
			r.joinIfSet("ProgramFiles(x86)", "Amazon", "AWSCLIV2", "aws.exe"),
		}
	case "gcloud":
		return []string{
			r.joinIfSet("LocalAppData", "Google", "Cloud SDK", "google-cloud-sdk", "bin", "gcloud.cmd"),
			r.joinIfSet("ProgramFiles(x86)", "Google", "Cloud SDK", "google-cloud-sdk", "bin", "gcloud.cmd"),
			r.joinIfSet("ProgramFiles", "Google", "Cloud SDK", "google-cloud-sdk", "bin", "gcloud.cmd"),
		}
	case "tailscale":
		return []string{
			r.joinIfSet("ProgramFiles", "Tailscale", "tailscale.exe"),
			r.joinIfSet("ProgramFiles(x86)", "Tailscale", "tailscale.exe"),
		}
	case "ssh":
		return []string{
			r.joinIfSet("SystemRoot", "System32", "OpenSSH", "ssh.exe"),
		}
	case "moonlight":
		return []string{
			r.joinIfSet("ProgramFiles", "Moonlight Game Streaming", "Moonlight.exe"),
			r.joinIfSet("ProgramFiles(x86)", "Moonlight Game Streaming", "Moonlight.exe"),
			r.joinIfSet("LocalAppData", "Programs", "Moonlight Game Streaming", "Moonlight.exe"),
		}
	default:
		return nil
	}
}

func (r resolver) resolve(name string) string {
	key := strings.ToLower(strings.TrimSpace(name))

	if r.goos == "windows" {
		// Prefer official native Windows installs over potentially broken shims
		// or WindowsApps stubs earlier in PATH.
		if p := r.firstExisting(r.windowsNativeCandidates(key)); p != "" {
			return p
		}
	}

	if key == "moonlight" {
		for _, bin := range []string{"Moonlight", "moonlight", "moonlight-qt"} {
			if p, err := r.lookPath(bin); err == nil && p != "" {
				return p
			}
		}
		return ""
	}

	if p, err := r.lookPath(name); err == nil && p != "" {
		return p
	}
	return ""
}
