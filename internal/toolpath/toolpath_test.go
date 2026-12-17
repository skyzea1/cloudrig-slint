package toolpath

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func touchFile(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", path, err)
	}
	if err := os.WriteFile(path, []byte("stub"), 0o755); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func TestWindowsFallbacks(t *testing.T) {
	root := t.TempDir()
	pf := filepath.Join(root, "ProgramFiles")
	pf86 := filepath.Join(root, "ProgramFilesX86")
	localApp := filepath.Join(root, "LocalAppData")
	sysRoot := filepath.Join(root, "Windows")

	env := map[string]string{
		"ProgramFiles":      pf,
		"ProgramFiles(x86)": pf86,
		"LocalAppData":      localApp,
		"SystemRoot":        sysRoot,
	}

	awsPath := filepath.Join(pf, "Amazon", "AWSCLIV2", "aws.exe")
	gcloudPath := filepath.Join(localApp, "Google", "Cloud SDK", "google-cloud-sdk", "bin", "gcloud.cmd")
	tailscalePath := filepath.Join(pf, "Tailscale", "tailscale.exe")
	sshPath := filepath.Join(sysRoot, "System32", "OpenSSH", "ssh.exe")
	moonlightPath := filepath.Join(localApp, "Programs", "Moonlight Game Streaming", "Moonlight.exe")

	for _, p := range []string{awsPath, gcloudPath, tailscalePath, sshPath, moonlightPath} {
		touchFile(t, p)
	}

	r := resolver{
		goos:   "windows",
		getenv: func(k string) string { return env[k] },
		lookPath: func(file string) (string, error) {
			return "", errors.New("not in PATH")
		},
		stat: os.Stat,
	}

	cases := []struct {
		name string
		want string
	}{
		{"aws", awsPath},
		{"gcloud", gcloudPath},
		{"tailscale", tailscalePath},
		{"ssh", sshPath},
		{"Moonlight", moonlightPath},
		{"moonlight", moonlightPath},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := r.resolve(tc.name)
			if got != tc.want {
				t.Fatalf("resolve(%q) = %q, want %q", tc.name, got, tc.want)
			}
		})
	}
}

func TestWindowsAWSPrefersNativeCLIv2OverPATHShim(t *testing.T) {
	root := t.TempDir()
	pf := filepath.Join(root, "ProgramFiles")
	nativeAWS := filepath.Join(pf, "Amazon", "AWSCLIV2", "aws.exe")
	touchFile(t, nativeAWS)

	r := resolver{
		goos: "windows",
		getenv: func(k string) string {
			if k == "ProgramFiles" {
				return pf
			}
			return ""
		},
		lookPath: func(file string) (string, error) {
			if file == "aws" {
				return `C:\Users\gamer\.local\bin\aws.cmd`, nil
			}
			return "", errors.New("not found")
		},
		stat: os.Stat,
	}

	got := r.resolve("aws")
	if got != nativeAWS {
		t.Fatalf("expected native AWS CLI v2 %q over PATH shim, got %q", nativeAWS, got)
	}
}

func TestResolveUsesPATHWhenPresent(t *testing.T) {
	r := resolver{
		goos:   "windows",
		getenv: func(string) string { return "" },
		lookPath: func(file string) (string, error) {
			switch file {
			case "gcloud":
				return "/usr/bin/gcloud", nil
			case "moonlight-qt":
				return "/usr/bin/moonlight-qt", nil
			default:
				return "", errors.New("not found")
			}
		},
		stat: os.Stat,
	}

	if got := r.resolve("gcloud"); got != "/usr/bin/gcloud" {
		t.Fatalf("resolve(gcloud) = %q, want /usr/bin/gcloud", got)
	}
	if got := r.resolve("Moonlight"); got != "/usr/bin/moonlight-qt" {
		t.Fatalf("resolve(Moonlight) = %q, want /usr/bin/moonlight-qt", got)
	}
	if got := r.resolve("tailscale"); got != "" {
		t.Fatalf("resolve(tailscale) = %q, want empty", got)
	}
}

func TestWindowsPrefersNativeInstallsOverPATHShims(t *testing.T) {
	root := t.TempDir()
	pf := filepath.Join(root, "ProgramFiles")
	pf86 := filepath.Join(root, "ProgramFilesX86")
	localApp := filepath.Join(root, "LocalAppData")
	sysRoot := filepath.Join(root, "Windows")

	env := map[string]string{
		"ProgramFiles":      pf,
		"ProgramFiles(x86)": pf86,
		"LocalAppData":      localApp,
		"SystemRoot":        sysRoot,
	}

	nativePaths := map[string]string{
		"aws":       filepath.Join(pf, "Amazon", "AWSCLIV2", "aws.exe"),
		"gcloud":    filepath.Join(localApp, "Google", "Cloud SDK", "google-cloud-sdk", "bin", "gcloud.cmd"),
		"tailscale": filepath.Join(pf, "Tailscale", "tailscale.exe"),
		"ssh":       filepath.Join(sysRoot, "System32", "OpenSSH", "ssh.exe"),
		"moonlight": filepath.Join(pf, "Moonlight Game Streaming", "Moonlight.exe"),
	}
	for _, p := range nativePaths {
		touchFile(t, p)
	}

	shimPaths := map[string]string{
		"aws":       `C:\Users\gamer\.local\bin\aws.cmd`,
		"gcloud":    `C:\Users\gamer\.local\bin\gcloud.cmd`,
		"tailscale": `C:\Users\gamer\AppData\Local\Microsoft\WindowsApps\tailscale.exe`,
		"ssh":       `C:\msys64\usr\bin\ssh.exe`,
		"Moonlight": `C:\shims\Moonlight.cmd`,
		"moonlight": `C:\shims\moonlight.cmd`,
	}

	r := resolver{
		goos:   "windows",
		getenv: func(k string) string { return env[k] },
		lookPath: func(file string) (string, error) {
			if p, ok := shimPaths[file]; ok {
				return p, nil
			}
			return "", errors.New("not found")
		},
		stat: os.Stat,
	}

	cases := []struct {
		name string
		want string
	}{
		{"aws", nativePaths["aws"]},
		{"gcloud", nativePaths["gcloud"]},
		{"tailscale", nativePaths["tailscale"]},
		{"ssh", nativePaths["ssh"]},
		{"Moonlight", nativePaths["moonlight"]},
		{"moonlight", nativePaths["moonlight"]},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := r.resolve(tc.name)
			if got != tc.want {
				t.Fatalf("resolve(%q) = %q, want native install %q", tc.name, got, tc.want)
			}
		})
	}
}

func TestNonWindowsIgnoresWindowsNativePaths(t *testing.T) {
	root := t.TempDir()
	pf := filepath.Join(root, "ProgramFiles")
	nativeMoonlight := filepath.Join(pf, "Moonlight Game Streaming", "Moonlight.exe")
	touchFile(t, nativeMoonlight)

	r := resolver{
		goos: "linux",
		getenv: func(k string) string {
			if k == "ProgramFiles" {
				return pf
			}
			return ""
		},
		lookPath: func(file string) (string, error) {
			if file == "moonlight-qt" {
				return "/usr/bin/moonlight-qt", nil
			}
			return "", errors.New("not found")
		},
		stat: os.Stat,
	}

	if got := r.resolve("Moonlight"); got != "/usr/bin/moonlight-qt" {
		t.Fatalf("resolve(Moonlight) on linux = %q, want /usr/bin/moonlight-qt", got)
	}
	if got := r.resolve("aws"); got != "" {
		t.Fatalf("resolve(aws) on linux = %q, want empty", got)
	}
}

func TestCommandFallsBackToToolNameWhenMissing(t *testing.T) {
	const missing = "cloudrig-definitely-missing-binary-xyz"
	if got := Command(missing); got != missing {
		t.Fatalf("Command(%q) = %q, want %q", missing, got, missing)
	}
}
