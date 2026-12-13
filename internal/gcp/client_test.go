package gcp

import (
	"encoding/base64"
	"fmt"
	"strings"
	"testing"

	"github.com/skyzea1/cloudrig-slint/internal/config"
)

func TestBuildWindowsBootScriptEscaping(t *testing.T) {
	cases := []struct {
		name      string
		authKey   string
		hostname  string
		wantKey   string
		wantHost  string
		forbidden []string
	}{
		{
			name:     "ascii_quotes_and_newlines",
			authKey:  "tskey-auth-'evil'\nwhoami",
			hostname: "box'01\r\n",
			wantKey:  "tskey-auth-'evil'\nwhoami",
			wantHost: "box'01",
			forbidden: []string{
				"\nwhoami",
				"--authkey='",
				"--hostname='",
			},
		},
		{
			name:     "unicode_single_quotes_u2018_u2019_u201a_u201b",
			authKey:  "tskey\u2018; Write-Output key_marker; #",
			hostname: "box\u2019\u201a\u201b; Write-Output cloudrig_marker; #",
			wantKey:  "tskey\u2018; Write-Output key_marker; #",
			wantHost: "box\u2019\u201a\u201b; Write-Output cloudrig_marker; #",
			forbidden: []string{
				"Write-Output key_marker",
				"Write-Output cloudrig_marker",
				"--authkey='",
				"--hostname='",
			},
		},
		{
			name:     "ec2_closing_powershell_tag",
			authKey:  "tskey-auth-123",
			hostname: "box</powershell><script>echo cloudrig_marker</script><powershell>",
			wantKey:  "tskey-auth-123",
			wantHost: "box</powershell><script>echo cloudrig_marker</script><powershell>",
			forbidden: []string{
				"</powershell>",
				"<script>",
				"cloudrig_marker",
			},
		},
		{
			name:     "normal_ascii_values",
			authKey:  "tskey-auth-abc123",
			hostname: "my-gaming-rig",
			wantKey:  "tskey-auth-abc123",
			wantHost: "my-gaming-rig",
			forbidden: []string{
				"--authkey='",
				"--hostname='",
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := &config.Env{
				Values: map[string]string{
					"TAILSCALE_AUTH_KEY": tc.authKey,
					"TAILSCALE_HOSTNAME": tc.hostname,
				},
			}
			script := BuildWindowsBootScript(env)
			for _, bad := range tc.forbidden {
				if strings.Contains(strings.ToLower(script), strings.ToLower(bad)) {
					t.Fatalf("script must not contain %q:\n%s", bad, script)
				}
			}
			wantKeyLine := fmt.Sprintf("$tsKey = [System.Text.Encoding]::UTF8.GetString([System.Convert]::FromBase64String('%s'))",
				base64.StdEncoding.EncodeToString([]byte(tc.wantKey)))
			wantHostLine := fmt.Sprintf("$tsHost = [System.Text.Encoding]::UTF8.GetString([System.Convert]::FromBase64String('%s'))",
				base64.StdEncoding.EncodeToString([]byte(tc.wantHost)))
			if !strings.Contains(script, wantKeyLine) {
				t.Fatalf("expected Base64 $tsKey assignment %q, got:\n%s", wantKeyLine, script)
			}
			if !strings.Contains(script, wantHostLine) {
				t.Fatalf("expected Base64 $tsHost assignment %q, got:\n%s", wantHostLine, script)
			}
			if !strings.Contains(script, "--authkey=$tsKey --hostname=$tsHost --unattended") {
				t.Fatalf("expected tailscale.exe to receive $tsKey and $tsHost variables, got:\n%s", script)
			}
		})
	}

	t.Run("empty_auth_key_omits_tailscale_up", func(t *testing.T) {
		env := &config.Env{
			Values: map[string]string{
				"TAILSCALE_AUTH_KEY": "   ",
				"TAILSCALE_HOSTNAME": "box\u2019; Write-Output cloudrig_marker; #",
			},
		}
		script := BuildWindowsBootScript(env)
		if strings.Contains(script, "tailscale.exe") || strings.Contains(script, "$tsKey") || strings.Contains(script, "$tsHost") {
			t.Fatalf("expected tailscale.exe up to be omitted when TAILSCALE_AUTH_KEY is empty, got:\n%s", script)
		}
	})
}

func TestBuildWindowsBootstrapScriptEscaping(t *testing.T) {
	authKey := "tskey\u2018\u2019; Write-Output key_marker; #"
	hostname := "box\u201a\u201b</powershell><script>echo host_marker</script>"
	sunUser := "admin\u2019; Write-Output user_marker; #"
	sunPass := "p@ss'\u2018\nWrite-Output pass_marker</PowerShell>"

	env := &config.Env{
		Values: map[string]string{
			"TAILSCALE_AUTH_KEY": authKey,
			"TAILSCALE_HOSTNAME": hostname,
			"SUNSHINE_USER":      sunUser,
			"SUNSHINE_PASS":      sunPass,
		},
	}
	script := BuildWindowsBootstrapScript(env)

	for _, bad := range []string{
		"key_marker",
		"host_marker",
		"user_marker",
		"pass_marker",
		"</powershell>",
		"--authkey='",
		"--hostname='",
		"--creds '",
	} {
		if strings.Contains(strings.ToLower(script), strings.ToLower(bad)) {
			t.Fatalf("bootstrap script must not contain %q:\n%s", bad, script)
		}
	}

	wantLines := []string{
		fmt.Sprintf("$tsKey = [System.Text.Encoding]::UTF8.GetString([System.Convert]::FromBase64String('%s'))",
			base64.StdEncoding.EncodeToString([]byte(authKey))),
		fmt.Sprintf("$tsHost = [System.Text.Encoding]::UTF8.GetString([System.Convert]::FromBase64String('%s'))",
			base64.StdEncoding.EncodeToString([]byte(hostname))),
		"& 'C:\\Program Files\\Tailscale\\tailscale.exe' up --authkey=$tsKey --hostname=$tsHost --unattended 2>$null",
		fmt.Sprintf("  $sunUser = [System.Text.Encoding]::UTF8.GetString([System.Convert]::FromBase64String('%s'))",
			base64.StdEncoding.EncodeToString([]byte(sunUser))),
		fmt.Sprintf("  $sunPass = [System.Text.Encoding]::UTF8.GetString([System.Convert]::FromBase64String('%s'))",
			base64.StdEncoding.EncodeToString([]byte(sunPass))),
		"  & 'C:\\Program Files\\Sunshine\\sunshine.exe' --creds $sunUser $sunPass 2>$null",
	}
	for _, want := range wantLines {
		if !strings.Contains(script, want) {
			t.Fatalf("bootstrap script missing expected line %q", want)
		}
	}

	t.Run("empty_auth_key_omits_tailscale_up", func(t *testing.T) {
		emptyEnv := &config.Env{Values: map[string]string{}}
		s := BuildWindowsBootstrapScript(emptyEnv)
		if strings.Contains(s, "tailscale.exe' up") || strings.Contains(s, "$tsKey") {
			t.Fatalf("expected tailscale.exe up to be omitted when TAILSCALE_AUTH_KEY is empty")
		}
		if !strings.Contains(s, "--creds $sunUser $sunPass") {
			t.Fatalf("expected sunshine --creds $sunUser $sunPass to still be present")
		}
	})
}

func TestEscapePowerShellSingleQuoted(t *testing.T) {
	in := "a'b\u2018c\u2019d\u201ae\u201bf\rg\nh\x00i\u0085j\u2028k\u2029l"
	want := "a''b\u2018\u2018c\u2019\u2019d\u201a\u201ae\u201b\u201bfghijkl"
	if got := escapePowerShellSingleQuoted(in); got != want {
		t.Fatalf("escapePowerShellSingleQuoted(%q) = %q, want %q", in, got, want)
	}
}

func TestHelpers(t *testing.T) {
	if got := RegionFromZone("asia-southeast1-b"); got != "asia-southeast1" {
		t.Fatalf("RegionFromZone got %q, want asia-southeast1", got)
	}
	if got := shortName("https://compute.googleapis.com/compute/v1/projects/p/zones/z/machineTypes/g2-standard-4"); got != "g2-standard-4" {
		t.Fatalf("shortName got %q, want g2-standard-4", got)
	}
	if got := GamesDiskName("cloudrig-box"); got != "cloudrig-box-games" {
		t.Fatalf("GamesDiskName got %q", got)
	}
	if got := SchedulePolicyName("cloudrig-box"); got != "cloudrig-box-daily-stop" {
		t.Fatalf("SchedulePolicyName got %q", got)
	}
}
