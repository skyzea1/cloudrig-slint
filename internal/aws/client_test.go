package aws

import (
	"context"
	"encoding/base64"
	"errors"
	"strings"
	"testing"

	"github.com/skyzea1/cloudrig-slint/internal/config"
)

func stubExecAWS(t *testing.T, fn func(ctx context.Context, region string, args ...string) ([]byte, error)) {
	t.Helper()
	orig := runAWSFunc
	runAWSFunc = fn
	t.Cleanup(func() {
		runAWSFunc = orig
	})
}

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
			stubExecAWS(t, func(_ context.Context, _ string, args ...string) ([]byte, error) {
				capturedArgs = append([]string(nil), args...)
				return []byte(`{}`), nil
			})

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

func TestGetStatusOffline(t *testing.T) {
	env := &config.Env{
		Values: map[string]string{
			"AWS_REGION":        "ap-southeast-1",
			"AWS_INSTANCE_NAME": "cloudrig-spot",
		},
	}

	t.Run("running spot instance", func(t *testing.T) {
		stubExecAWS(t, func(_ context.Context, region string, args ...string) ([]byte, error) {
			if region != "ap-southeast-1" {
				t.Fatalf("unexpected region %q", region)
			}
			if len(args) < 2 || args[0] != "ec2" || args[1] != "describe-instances" {
				t.Fatalf("unexpected args %v", args)
			}
			return []byte(`{
				"Reservations": [{
					"Instances": [{
						"InstanceId": "i-0abc1234567890def",
						"InstanceType": "g4dn.xlarge",
						"PublicIpAddress": "198.51.100.10",
						"InstanceLifecycle": "spot",
						"State": {"Name": "running"}
					}]
				}]
			}`), nil
		})

		st, err := GetStatus(context.Background(), env)
		if err != nil {
			t.Fatalf("GetStatus failed: %v", err)
		}
		if !st.Exists || !st.Spot || st.Status != "RUNNING" || st.InstanceID != "i-0abc1234567890def" || st.MachineType != "g4dn.xlarge" || st.ExternalIP != "198.51.100.10" {
			t.Fatalf("unexpected status: %+v", st)
		}
	})

	t.Run("not found when reservations empty", func(t *testing.T) {
		stubExecAWS(t, func(_ context.Context, _ string, _ ...string) ([]byte, error) {
			return []byte(`{"Reservations": []}`), nil
		})
		st, err := GetStatus(context.Background(), env)
		if err != nil {
			t.Fatalf("GetStatus failed: %v", err)
		}
		if st.Exists || st.Status != "NOT_FOUND" {
			t.Fatalf("expected NOT_FOUND, got %+v", st)
		}
	})

	t.Run("propagates CLI error", func(t *testing.T) {
		stubExecAWS(t, func(_ context.Context, _ string, _ ...string) ([]byte, error) {
			return nil, errors.New("credentials expired")
		})
		if _, err := GetStatus(context.Background(), env); err == nil {
			t.Fatalf("expected error from GetStatus")
		}
	})
}

func TestLifecycleHelpersOffline(t *testing.T) {
	env := &config.Env{
		Values: map[string]string{
			"AWS_REGION":        "ap-southeast-1",
			"AWS_INSTANCE_NAME": "cloudrig-spot",
		},
	}

	var calls []string
	stubExecAWS(t, func(_ context.Context, _ string, args ...string) ([]byte, error) {
		calls = append(calls, strings.Join(args, " "))
		if len(args) >= 2 && args[1] == "describe-instances" {
			return []byte(`{"Reservations":[{"Instances":[{"InstanceId":"i-123","State":{"Name":"stopped"}}]}]}`), nil
		}
		if len(args) >= 2 && args[1] == "describe-volumes" {
			return []byte(`{"Volumes":[{"VolumeId":"vol-1"},{"VolumeId":"vol-2"}]}`), nil
		}
		return []byte(`{}`), nil
	})

	if err := StopInstanceByID(context.Background(), "ap-southeast-1", "i-123"); err != nil {
		t.Fatalf("StopInstanceByID failed: %v", err)
	}
	if err := StartInstance(context.Background(), env); err != nil {
		t.Fatalf("StartInstance failed: %v", err)
	}
	if err := DeleteInstance(context.Background(), env); err != nil {
		t.Fatalf("DeleteInstance failed: %v", err)
	}
	n, err := DeleteRelatedVolumes(context.Background(), env)
	if err != nil || n != 2 {
		t.Fatalf("DeleteRelatedVolumes = (%d, %v), want (2, nil)", n, err)
	}
	if len(calls) == 0 {
		t.Fatalf("expected stubbed AWS calls to be recorded")
	}
}
