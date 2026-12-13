package aws

import (
	"context"
	"encoding/base64"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/skyzea1/cloudrig-slint/internal/config"
)

type awsCall struct {
	region string
	args   []string
}

func withMockAWS(t *testing.T, fn func(ctx context.Context, region string, args ...string) ([]byte, error)) {
	t.Helper()
	prev := runAWSFunc
	runAWSFunc = fn
	t.Cleanup(func() { runAWSFunc = prev })
}

func TestGetConsoleOutput(t *testing.T) {
	var got awsCall
	withMockAWS(t, func(ctx context.Context, region string, args ...string) ([]byte, error) {
		got = awsCall{region: region, args: append([]string(nil), args...)}
		return []byte(`{"InstanceId":"i-abc123","Output":"[cloudrig] Bootstrap complete\r\n"}`), nil
	})

	out, err := GetConsoleOutput(context.Background(), "ap-southeast-1", "i-abc123")
	if err != nil {
		t.Fatalf("GetConsoleOutput error: %v", err)
	}
	if !strings.Contains(out, "[cloudrig] Bootstrap complete") {
		t.Fatalf("unexpected console output: %q", out)
	}
	wantArgs := []string{"ec2", "get-console-output", "--instance-id", "i-abc123", "--latest"}
	if got.region != "ap-southeast-1" || !slices.Equal(got.args, wantArgs) {
		t.Fatalf("unexpected aws call: region=%q args=%v", got.region, got.args)
	}
}

func TestCreateInstanceCreatesAndAttachesPersistentGamesVolume(t *testing.T) {
	var calls []awsCall
	withMockAWS(t, func(ctx context.Context, region string, args ...string) ([]byte, error) {
		calls = append(calls, awsCall{region: region, args: append([]string(nil), args...)})
		key := strings.Join(args[:2], " ")
		switch key {
		case "ssm get-parameter":
			return []byte("ami-0ubuntu2204\n"), nil
		case "ec2 describe-volumes":
			return []byte(`{"Volumes":[]}`), nil
		case "ec2 run-instances":
			return []byte(`{"Instances":[{"InstanceId":"i-new123","Placement":{"AvailabilityZone":"ap-southeast-1b"}}]}`), nil
		case "ec2 create-volume":
			return []byte(`{"VolumeId":"vol-games01"}`), nil
		case "ec2 wait", "ec2 attach-volume", "ec2 modify-instance-attribute":
			return []byte(`{}`), nil
		default:
			t.Fatalf("unexpected aws call: %v", args)
			return nil, nil
		}
	})

	env := &config.Env{Values: map[string]string{
		"AWS_REGION":        "ap-southeast-1",
		"AWS_INSTANCE_NAME": "cloudrig-box",
		"AWS_INSTANCE_TYPE": "g4dn.xlarge",
		"AWS_DISK_GB":       "80",
		"AWS_GAMES_DISK_GB": "100",
		"AWS_DISK_TYPE":     "gp3",
		"AWS_SPOT":          "1",
		"VM_OS_MODE":        "windows",
		"AWS_CUSTOM_AMI":    "",
	}}

	if err := CreateInstance(context.Background(), env); err != nil {
		t.Fatalf("CreateInstance error: %v", err)
	}

	var sawRun, sawCreateVol, sawAttach, sawNoDelete bool
	for _, c := range calls {
		joined := strings.Join(c.args, " ")
		if strings.HasPrefix(joined, "ec2 run-instances") {
			sawRun = true
			if !strings.Contains(joined, "ResourceType=instance,Tags=[{Key=Name,Value=cloudrig-box},{Key=ManagedBy,Value=cloudrig-slint}]") {
				t.Fatalf("missing instance ManagedBy tag: %s", joined)
			}
			if !strings.Contains(joined, "ResourceType=volume,Tags=[{Key=Name,Value=cloudrig-box},{Key=ManagedBy,Value=cloudrig-slint}]") {
				t.Fatalf("missing volume ManagedBy tag: %s", joined)
			}
			// Verify default Windows user-data embeds SetupComplete.cmd / bootstrap script.
			idx := slices.Index(c.args, "--user-data")
			if idx < 0 || idx+1 >= len(c.args) {
				t.Fatalf("missing --user-data in run-instances")
			}
			decoded, err := base64.StdEncoding.DecodeString(c.args[idx+1])
			if err != nil {
				t.Fatalf("decode user-data: %v", err)
			}
			if !strings.Contains(string(decoded), "SetupComplete.cmd") || !strings.Contains(string(decoded), "CLOUDRIG_WIN_BOOTSTRAP_EOF") {
				t.Fatalf("expected AWS Windows user-data to stage BuildWindowsBootstrapScript")
			}
		}
		if strings.HasPrefix(joined, "ec2 create-volume") {
			sawCreateVol = true
			if !strings.Contains(joined, "--availability-zone ap-southeast-1b") ||
				!strings.Contains(joined, "--size 100") ||
				!strings.Contains(joined, "Value=cloudrig-box-games") ||
				!strings.Contains(joined, "Key=ManagedBy,Value=cloudrig-slint") {
				t.Fatalf("unexpected create-volume args: %s", joined)
			}
		}
		if strings.HasPrefix(joined, "ec2 attach-volume") {
			sawAttach = true
			if !strings.Contains(joined, "--volume-id vol-games01") || !strings.Contains(joined, "--instance-id i-new123") {
				t.Fatalf("unexpected attach-volume args: %s", joined)
			}
		}
		if strings.HasPrefix(joined, "ec2 modify-instance-attribute") && strings.Contains(joined, `"DeleteOnTermination":false`) {
			sawNoDelete = true
		}
	}
	if !sawRun || !sawCreateVol || !sawAttach || !sawNoDelete {
		t.Fatalf("missing expected lifecycle calls: run=%v createVol=%v attach=%v noDelete=%v", sawRun, sawCreateVol, sawAttach, sawNoDelete)
	}
}

func TestCreateInstanceReusesExistingGamesVolumeInSameAZ(t *testing.T) {
	var calls []awsCall
	withMockAWS(t, func(ctx context.Context, region string, args ...string) ([]byte, error) {
		calls = append(calls, awsCall{region: region, args: append([]string(nil), args...)})
		key := strings.Join(args[:2], " ")
		switch key {
		case "ssm get-parameter":
			return []byte("ami-0ubuntu2204\n"), nil
		case "ec2 describe-volumes":
			return []byte(`{"Volumes":[{"VolumeId":"vol-existing","AvailabilityZone":"ap-southeast-1c","Size":100}]}`), nil
		case "ec2 run-instances":
			return []byte(`{"Instances":[{"InstanceId":"i-reattach","Placement":{"AvailabilityZone":"ap-southeast-1c"}}]}`), nil
		case "ec2 wait", "ec2 attach-volume", "ec2 modify-instance-attribute":
			return []byte(`{}`), nil
		default:
			t.Fatalf("unexpected aws call: %v", args)
			return nil, nil
		}
	})

	env := &config.Env{Values: map[string]string{
		"AWS_REGION":        "ap-southeast-1",
		"AWS_INSTANCE_NAME": "cloudrig-box",
		"AWS_INSTANCE_TYPE": "g5.xlarge",
		"AWS_DISK_GB":       "80",
		"AWS_GAMES_DISK_GB": "100",
		"AWS_SPOT":          "0",
		"VM_OS_MODE":        "linux",
	}}

	if err := CreateInstance(context.Background(), env); err != nil {
		t.Fatalf("CreateInstance error: %v", err)
	}

	var sawPlacement, sawAttach bool
	for _, c := range calls {
		joined := strings.Join(c.args, " ")
		if strings.HasPrefix(joined, "ec2 create-volume") {
			t.Fatalf("should reuse existing volume instead of creating a new one")
		}
		if strings.HasPrefix(joined, "ec2 run-instances") && strings.Contains(joined, "--placement AvailabilityZone=ap-southeast-1c") {
			sawPlacement = true
		}
		if strings.HasPrefix(joined, "ec2 attach-volume") && strings.Contains(joined, "--volume-id vol-existing") {
			sawAttach = true
		}
	}
	if !sawPlacement || !sawAttach {
		t.Fatalf("expected placement in existing AZ and reattach: placement=%v attach=%v", sawPlacement, sawAttach)
	}
}

func TestDeleteInstanceWaitTerminated(t *testing.T) {
	var calls []awsCall
	withMockAWS(t, func(ctx context.Context, region string, args ...string) ([]byte, error) {
		calls = append(calls, awsCall{region: region, args: append([]string(nil), args...)})
		switch strings.Join(args[:2], " ") {
		case "ec2 describe-instances":
			return []byte(`{"Reservations":[{"Instances":[{"InstanceId":"i-term1","InstanceType":"g4dn.xlarge","InstanceLifecycle":"spot","State":{"Name":"running"}}]}]}`), nil
		case "ec2 describe-spot-price-history":
			return []byte(`{"SpotPriceHistory":[{"InstanceType":"g4dn.xlarge","SpotPrice":"0.21"}]}`), nil
		case "ec2 terminate-instances", "ec2 wait":
			return []byte(`{}`), nil
		default:
			t.Fatalf("unexpected aws call: %v", args)
			return nil, nil
		}
	})

	env := &config.Env{Values: map[string]string{
		"AWS_REGION":        "ap-southeast-1",
		"AWS_INSTANCE_NAME": "cloudrig-box",
	}}

	// Without waitTerminated: should not call ec2 wait instance-terminated.
	if err := DeleteInstance(context.Background(), env, false); err != nil {
		t.Fatalf("DeleteInstance(false) error: %v", err)
	}
	for _, c := range calls {
		if strings.Contains(strings.Join(c.args, " "), "instance-terminated") {
			t.Fatalf("did not expect wait instance-terminated when waitTerminated=false")
		}
	}

	// With waitTerminated: must call ec2 wait instance-terminated.
	calls = nil
	if err := DeleteInstance(context.Background(), env, true); err != nil {
		t.Fatalf("DeleteInstance(true) error: %v", err)
	}
	sawWait := false
	for _, c := range calls {
		if strings.Join(c.args, " ") == "ec2 wait instance-terminated --instance-ids i-term1" {
			sawWait = true
		}
	}
	if !sawWait {
		t.Fatalf("expected ec2 wait instance-terminated call when waitTerminated=true, got calls: %+v", calls)
	}
}

func TestGetStatusPopulatesOnDemandAndSpotEstHourlyUSD(t *testing.T) {
	pricingPayload := `{"PriceList":["{\"terms\":{\"OnDemand\":{\"SKU.OFFER\":{\"priceDimensions\":{\"SKU.OFFER.DIM\":{\"unit\":\"Hrs\",\"pricePerUnit\":{\"USD\":\"0.7360000000\"}}}}}}}"]}`
	withMockAWS(t, func(ctx context.Context, region string, args ...string) ([]byte, error) {
		switch strings.Join(args[:2], " ") {
		case "ec2 describe-instances":
			return []byte(`{"Reservations":[{"Instances":[{"InstanceId":"i-od1","InstanceType":"g4dn.xlarge","PublicIpAddress":"1.2.3.4","State":{"Name":"running"}}]}]}`), nil
		case "pricing get-products":
			if region != "us-east-1" {
				t.Fatalf("expected pricing API call in us-east-1, got %q", region)
			}
			return []byte(pricingPayload), nil
		default:
			t.Fatalf("unexpected aws call: %v", args)
			return nil, nil
		}
	})

	env := &config.Env{Values: map[string]string{
		"AWS_REGION":        "ap-southeast-1",
		"AWS_INSTANCE_NAME": "cloudrig-box",
	}}
	st, err := GetStatus(context.Background(), env)
	if err != nil {
		t.Fatalf("GetStatus error: %v", err)
	}
	if st.Spot {
		t.Fatalf("expected On-Demand instance (Spot=false)")
	}
	if st.EstHourlyUSD != 0.74 {
		t.Fatalf("EstHourlyUSD = %v, want 0.74", st.EstHourlyUSD)
	}
}

func TestDiscoverOnDemandPricingAndGracefulDegradation(t *testing.T) {
	pricingPayload := `{"PriceList":["{\"terms\":{\"OnDemand\":{\"SKU.OFFER\":{\"priceDimensions\":{\"SKU.OFFER.DIM\":{\"unit\":\"Hrs\",\"pricePerUnit\":{\"USD\":\"0.7360000000\"}}}}}}}"]}`

	t.Run("success", func(t *testing.T) {
		var mu sync.Mutex
		var pricingRegion string
		withMockAWS(t, func(ctx context.Context, region string, args ...string) ([]byte, error) {
			switch strings.Join(args[:2], " ") {
			case "ec2 describe-instance-type-offerings":
				return []byte(`{"InstanceTypeOfferings":[{"InstanceType":"g4dn.xlarge"}]}`), nil
			case "ec2 describe-instance-types":
				return []byte(`{"InstanceTypes":[{"InstanceType":"g4dn.xlarge","VCpuInfo":{"DefaultVCpus":4},"MemoryInfo":{"SizeInMiB":16384},"GpuInfo":{"Gpus":[{"Name":"T4","Manufacturer":"NVIDIA","Count":1,"MemoryInfo":{"SizeInMiB":16384}}]}}]}`), nil
			case "ec2 describe-spot-price-history":
				return []byte(`{"SpotPriceHistory":[{"InstanceType":"g4dn.xlarge","SpotPrice":"0.2210"}]}`), nil
			case "pricing get-products":
				mu.Lock()
				pricingRegion = region
				mu.Unlock()
				return []byte(pricingPayload), nil
			default:
				t.Fatalf("unexpected aws call: %v", args)
				return nil, nil
			}
		})

		presets, warnings := discoverLiveRegionGPUs(context.Background(), "ap-southeast-1")
		if len(warnings) != 0 {
			t.Fatalf("unexpected warnings: %v", warnings)
		}
		if pricingRegion != "us-east-1" {
			t.Fatalf("pricing region = %q, want us-east-1", pricingRegion)
		}
		if len(presets) != 1 {
			t.Fatalf("expected 1 preset, got %d", len(presets))
		}
		if presets[0].EstSpotHour != 0.22 || presets[0].EstOnDemandHour != 0.74 || !presets[0].LivePrice {
			t.Fatalf("unexpected preset pricing: %+v", presets[0])
		}
	})

	t.Run("missing pricing:GetProducts permission degrades gracefully", func(t *testing.T) {
		withMockAWS(t, func(ctx context.Context, region string, args ...string) ([]byte, error) {
			switch strings.Join(args[:2], " ") {
			case "ec2 describe-instance-type-offerings":
				return []byte(`{"InstanceTypeOfferings":[{"InstanceType":"g4dn.xlarge"}]}`), nil
			case "ec2 describe-instance-types":
				return []byte(`{"InstanceTypes":[{"InstanceType":"g4dn.xlarge","VCpuInfo":{"DefaultVCpus":4},"MemoryInfo":{"SizeInMiB":16384},"GpuInfo":{"Gpus":[{"Name":"T4","Manufacturer":"NVIDIA","Count":1,"MemoryInfo":{"SizeInMiB":16384}}]}}]}`), nil
			case "ec2 describe-spot-price-history":
				return []byte(`{"SpotPriceHistory":[{"InstanceType":"g4dn.xlarge","SpotPrice":"0.2210"}]}`), nil
			case "pricing get-products":
				return nil, errors.New("AccessDeniedException: User is not authorized to perform: pricing:GetProducts")
			default:
				t.Fatalf("unexpected aws call: %v", args)
				return nil, nil
			}
		})

		presets, warnings := discoverLiveRegionGPUs(context.Background(), "ap-southeast-1")
		if len(presets) != 1 || presets[0].EstSpotHour != 0.22 || presets[0].EstOnDemandHour != 0 {
			t.Fatalf("expected Spot discovery to succeed even when pricing fails: %+v", presets)
		}
		if len(warnings) == 0 || !strings.Contains(warnings[0], "pricing:GetProducts") {
			t.Fatalf("expected pricing warning, got: %v", warnings)
		}
	})
}
