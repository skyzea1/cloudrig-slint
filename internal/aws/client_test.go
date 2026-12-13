package aws

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/skyzea1/cloudrig-slint/internal/config"
)

func testAWSEnv() *config.Env {
	return &config.Env{
		Values: map[string]string{
			"AWS_REGION":        "ap-southeast-1",
			"AWS_INSTANCE_NAME": "cloudrig-box",
			"AWS_INSTANCE_TYPE": "g4dn.xlarge",
			"AWS_DISK_GB":       "80",
			"AWS_DISK_TYPE":     "gp3",
			"AWS_SPOT":          "1",
			"VM_OS_MODE":        "linux",
		},
	}
}

func TestCreateInstanceRejectsDuplicate(t *testing.T) {
	orig := runAWSFunc
	defer func() { runAWSFunc = orig }()

	runInstancesCalled := false
	runAWSFunc = func(ctx context.Context, region string, args ...string) ([]byte, error) {
		if len(args) >= 2 && args[0] == "ec2" && args[1] == "describe-instances" {
			return []byte(`{"Reservations":[{"Instances":[{"InstanceId":"i-123456","InstanceType":"g4dn.xlarge","InstanceLifecycle":"spot","State":{"Name":"stopped"}}]}]}`), nil
		}
		if len(args) >= 2 && args[0] == "ec2" && args[1] == "run-instances" {
			runInstancesCalled = true
		}
		return nil, fmt.Errorf("unexpected aws call: %v", args)
	}

	err := CreateInstance(context.Background(), testAWSEnv())
	if err == nil {
		t.Fatalf("expected error when instance already exists")
	}
	if !strings.Contains(err.Error(), "already exists") || !strings.Contains(err.Error(), "i-123456") {
		t.Fatalf("expected clear duplicate error, got: %v", err)
	}
	if runInstancesCalled {
		t.Fatalf("run-instances must not be called when an instance already exists")
	}
}

func TestCreateInstanceMultiAZFallback(t *testing.T) {
	orig := runAWSFunc
	defer func() { runAWSFunc = orig }()

	var attemptedAZs []string
	var sawSpotMarket bool
	runAWSFunc = func(ctx context.Context, region string, args ...string) ([]byte, error) {
		if len(args) >= 2 && args[0] == "ec2" && args[1] == "describe-instances" {
			return []byte(`{"Reservations":[]}`), nil
		}
		if len(args) >= 2 && args[0] == "ssm" && args[1] == "get-parameter" {
			return []byte("ami-0ubuntu2204\n"), nil
		}
		if len(args) >= 2 && args[0] == "ec2" && args[1] == "describe-instance-type-offerings" {
			return []byte(`{"InstanceTypeOfferings":[{"Location":"ap-southeast-1b"},{"Location":"ap-southeast-1a"}]}`), nil
		}
		if len(args) >= 2 && args[0] == "ec2" && args[1] == "run-instances" {
			if slices.Contains(args, "--instance-market-options") {
				sawSpotMarket = true
			}
			az := ""
			for i := 0; i < len(args)-1; i++ {
				if args[i] == "--placement" {
					az = strings.TrimPrefix(args[i+1], "AvailabilityZone=")
				}
			}
			attemptedAZs = append(attemptedAZs, az)
			if az == "ap-southeast-1a" {
				return nil, fmt.Errorf("An error occurred (InsufficientInstanceCapacity) when calling the RunInstances operation: We currently do not have sufficient g4dn.xlarge capacity in ap-southeast-1a")
			}
			return []byte(`{"Instances":[{"InstanceId":"i-new"}]}`), nil
		}
		return nil, fmt.Errorf("unexpected aws call: %v", args)
	}

	if err := CreateInstance(context.Background(), testAWSEnv()); err != nil {
		t.Fatalf("CreateInstance failed: %v", err)
	}
	if !sawSpotMarket {
		t.Fatalf("expected --instance-market-options for Spot launch")
	}
	if len(attemptedAZs) != 2 || attemptedAZs[0] != "ap-southeast-1a" || attemptedAZs[1] != "ap-southeast-1b" {
		t.Fatalf("expected fallback from ap-southeast-1a to ap-southeast-1b, got %v", attemptedAZs)
	}
}

func TestCreateInstanceAllAZsExhaustedAndForceOnDemand(t *testing.T) {
	orig := runAWSFunc
	defer func() { runAWSFunc = orig }()

	var sawSpotFlagInOnDemand bool
	runAWSFunc = func(ctx context.Context, region string, args ...string) ([]byte, error) {
		if len(args) >= 2 && args[0] == "ec2" && args[1] == "describe-instances" {
			return []byte(`{"Reservations":[]}`), nil
		}
		if len(args) >= 2 && args[0] == "ssm" && args[1] == "get-parameter" {
			return []byte("ami-0ubuntu2204\n"), nil
		}
		if len(args) >= 2 && args[0] == "ec2" && args[1] == "describe-instance-type-offerings" {
			return []byte(`{"InstanceTypeOfferings":[{"Location":"ap-southeast-1a"},{"Location":"ap-southeast-1b"}]}`), nil
		}
		if len(args) >= 2 && args[0] == "ec2" && args[1] == "run-instances" {
			if slices.Contains(args, "--instance-market-options") {
				return nil, fmt.Errorf("InsufficientInstanceCapacity: no spot capacity")
			}
			sawSpotFlagInOnDemand = false
			return []byte(`{"Instances":[{"InstanceId":"i-ondemand"}]}`), nil
		}
		return nil, fmt.Errorf("unexpected aws call: %v", args)
	}

	// Spot launch fails across all AZs without silently switching to On-Demand.
	err := CreateInstance(context.Background(), testAWSEnv())
	if err == nil {
		t.Fatalf("expected error when all AZs exhausted")
	}
	if !IsCapacityError(err) || !strings.Contains(err.Error(), "ap-southeast-1a") || !strings.Contains(err.Error(), "ap-southeast-1b") {
		t.Fatalf("expected exhausted AZs in error, got: %v", err)
	}

	// Explicit ForceOnDemand omits --instance-market-options and succeeds.
	if err := CreateInstanceWithOptions(context.Background(), testAWSEnv(), CreateOptions{ForceOnDemand: true}); err != nil {
		t.Fatalf("CreateInstanceWithOptions(ForceOnDemand) failed: %v", err)
	}
	if sawSpotFlagInOnDemand {
		t.Fatalf("ForceOnDemand must not pass --instance-market-options")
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
