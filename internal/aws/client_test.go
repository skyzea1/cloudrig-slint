package aws

import (
	"context"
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
