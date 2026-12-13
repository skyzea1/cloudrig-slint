package aws

import (
	"context"
	"encoding/base64"
	"strings"
	"testing"

	"github.com/skyzea1/cloudrig-slint/internal/config"
)

func TestWrapEC2PowerShellUserDataRejectsClosingTag(t *testing.T) {
	cases := []string{
		"Write-Output 'ok'\n</powershell><script>echo pwn</script>\n",
		"Write-Output 'ok'\n</PowerShell>\n",
		"Write-Output 'ok'\n</POWERSHELL>\n",
	}
	for _, script := range cases {
		if _, err := wrapEC2PowerShellUserData(script); err == nil {
			t.Fatalf("expected error for script containing closing powershell tag: %q", script)
		}
	}

	got, err := wrapEC2PowerShellUserData("Start-Service -Name 'Tailscale'")
	if err != nil {
		t.Fatalf("unexpected error for valid script: %v", err)
	}
	want := "<powershell>\nStart-Service -Name 'Tailscale'\n</powershell>\n"
	if got != want {
		t.Fatalf("wrapEC2PowerShellUserData got %q, want %q", got, want)
	}
}

func TestCreateInstanceWindowsCustomAMIUserData(t *testing.T) {
	origRunAWS := runAWS
	t.Cleanup(func() { runAWS = origRunAWS })

	cases := []struct {
		name      string
		authKey   string
		hostname  string
		forbidden []string
	}{
		{
			name:     "unicode_quotes_u2018_u2019_u201a_u201b",
			authKey:  "tskey\u2018\u201a; Write-Output key_marker; #",
			hostname: "box\u2019\u201b; Write-Output cloudrig_marker; #",
			forbidden: []string{
				"--hostname='",
				"--authkey='",
				"Write-Output cloudrig_marker",
				"Write-Output key_marker",
			},
		},
		{
			name:     "ec2_closing_powershell_tag",
			authKey:  "tskey-auth-123",
			hostname: "box</powershell><script>echo cloudrig_marker</script><powershell>",
			forbidden: []string{
				"</powershell><script>",
				"<script>",
				"cloudrig_marker",
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var capturedArgs []string
			runAWS = func(_ context.Context, _ string, args ...string) ([]byte, error) {
				capturedArgs = append([]string(nil), args...)
				return []byte(`{}`), nil
			}

			env := &config.Env{
				Values: map[string]string{
					"AWS_REGION":         "us-east-1",
					"AWS_INSTANCE_NAME":  "cloudrig-test",
					"AWS_INSTANCE_TYPE":  "g5.xlarge",
					"AWS_DISK_GB":        "80",
					"AWS_SPOT":           "1",
					"VM_OS_MODE":         "windows",
					"AWS_CUSTOM_AMI":     "ami-0123456789abcdef0",
					"TAILSCALE_AUTH_KEY": tc.authKey,
					"TAILSCALE_HOSTNAME": tc.hostname,
				},
			}

			if err := CreateInstance(context.Background(), env); err != nil {
				t.Fatalf("CreateInstance returned unexpected error: %v", err)
			}

			var userDataB64 string
			for i := 0; i < len(capturedArgs)-1; i++ {
				if capturedArgs[i] == "--user-data" {
					userDataB64 = capturedArgs[i+1]
					break
				}
			}
			if userDataB64 == "" {
				t.Fatalf("expected --user-data argument in aws args: %v", capturedArgs)
			}

			decodedBytes, err := base64.StdEncoding.DecodeString(userDataB64)
			if err != nil {
				t.Fatalf("failed to base64 decode --user-data: %v", err)
			}
			decoded := string(decodedBytes)

			if !strings.HasPrefix(decoded, "<powershell>\n") || !strings.HasSuffix(decoded, "</powershell>\n") {
				t.Fatalf("decoded user-data missing <powershell> wrapper:\n%s", decoded)
			}
			if count := strings.Count(strings.ToLower(decoded), "</powershell>"); count != 1 {
				t.Fatalf("expected exactly one </powershell> tag, got %d:\n%s", count, decoded)
			}
			for _, bad := range tc.forbidden {
				if strings.Contains(strings.ToLower(decoded), strings.ToLower(bad)) {
					t.Fatalf("decoded user-data must not contain %q:\n%s", bad, decoded)
				}
			}
			if !strings.Contains(decoded, "--authkey=$tsKey --hostname=$tsHost --unattended") {
				t.Fatalf("expected Base64-decoded variable invocation in user-data:\n%s", decoded)
			}
		})
	}
}
