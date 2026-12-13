package aws

import (
	"context"
	"encoding/base64"
	"errors"
	"regexp"
	"strings"
	"testing"

	"github.com/skyzea1/cloudrig-slint/internal/config"
	"github.com/skyzea1/cloudrig-slint/internal/gcp"
)

func TestBuildWindowsUserDataDefaultPassesHardenedBootstrap(t *testing.T) {
	env := &config.Env{
		Values: map[string]string{
			"VM_OS_MODE":         "windows",
			"TAILSCALE_AUTH_KEY": "tskey-auth-aws-test",
			"TAILSCALE_HOSTNAME": "aws-rig",
			"SUNSHINE_USER":      "cloudrig",
			"SUNSHINE_PASS":      "secret-pass",
		},
	}

	userData := buildWindowsUserData(env, "")
	if strings.Contains(userData, "--force-boot-mode bios") {
		t.Fatalf("AWS reinstall script should not pass GCP-only --force-boot-mode bios")
	}

	re := regexp.MustCompile(`(?s)<<'CLOUDRIG_BOOTSTRAP_B64'[^\n]*\n([A-Za-z0-9+/=\r\n]+)\nCLOUDRIG_BOOTSTRAP_B64`)
	m := re.FindStringSubmatch(userData)
	if len(m) < 2 {
		t.Fatalf("expected AWS default Windows user-data to stage hardened bootstrap payload")
	}
	decoded, err := base64.StdEncoding.DecodeString(strings.TrimSpace(m[1]))
	if err != nil {
		t.Fatalf("failed to decode staged bootstrap payload: %v", err)
	}
	wantBootstrap := gcp.BuildWindowsBootstrapScript(env)
	if string(decoded) != wantBootstrap {
		t.Fatalf("AWS staged bootstrap payload does not match BuildWindowsBootstrapScript")
	}
	if !strings.Contains(userData, "SetupComplete.cmd") {
		t.Fatalf("expected AWS default Windows user-data to stage SetupComplete.cmd")
	}
}

func TestBuildWindowsUserDataCustomAMI(t *testing.T) {
	env := &config.Env{
		Values: map[string]string{
			"TAILSCALE_AUTH_KEY": "tskey-auth-custom",
			"TAILSCALE_HOSTNAME": "aws-custom",
		},
	}

	userData := buildWindowsUserData(env, "ami-1234567890abcdef0")
	if !strings.HasPrefix(userData, "<powershell>\n") || !strings.HasSuffix(userData, "</powershell>\n") {
		t.Fatalf("expected custom AMI user-data wrapped in <powershell>, got:\n%s", userData)
	}
	if !strings.Contains(userData, "tailscale.exe") {
		t.Fatalf("expected custom AMI user-data to run BuildWindowsBootScript")
	}
}

func stubExecAWS(t *testing.T, fn func(ctx context.Context, region string, args ...string) ([]byte, error)) {
	t.Helper()
	orig := runAWSFunc
	runAWSFunc = fn
	t.Cleanup(func() {
		runAWSFunc = orig
	})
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
