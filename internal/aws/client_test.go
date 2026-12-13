package aws

import (
	"context"
	"testing"

	"github.com/skyzea1/cloudrig-slint/internal/config"
)

func TestCreateInstanceRejectsLegacyDefaultCredentials(t *testing.T) {
	linuxEnv := &config.Env{
		Values: map[string]string{
			"AWS_REGION":        "ap-southeast-1",
			"AWS_INSTANCE_NAME": "cloudrig-box",
			"AWS_INSTANCE_TYPE": "g4dn.xlarge",
			"SUNSHINE_PASS":     "cloudrig-pass",
		},
	}
	if err := CreateInstance(context.Background(), linuxEnv); err == nil {
		t.Fatalf("expected aws.CreateInstance to reject legacy default SUNSHINE_PASS")
	}

	winEnv := &config.Env{
		Values: map[string]string{
			"VM_OS_MODE":        "windows",
			"AWS_REGION":        "ap-southeast-1",
			"AWS_INSTANCE_NAME": "cloudrig-box",
			"AWS_INSTANCE_TYPE": "g4dn.xlarge",
			"SUNSHINE_PASS":     "Str0ng!Pass#123456",
			"WIN_PASSWORD":      "CloudRig2026!",
		},
	}
	if err := CreateInstance(context.Background(), winEnv); err == nil {
		t.Fatalf("expected aws.CreateInstance to reject legacy default WIN_PASSWORD")
	}
}
