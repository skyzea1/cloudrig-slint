package aws

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/skyzea1/cloudrig-slint/internal/config"
)

type awsCall struct {
	region string
	args   []string
}

func withMockAWS(t *testing.T, fn func(ctx context.Context, region string, args ...string) ([]byte, error)) {
	t.Helper()
	prev := runAWSFunc
	prevCacheDir := awsPricingCacheDir
	cacheDir := t.TempDir()
	runAWSFunc = fn
	awsPricingCacheDir = func() string { return cacheDir }
	t.Cleanup(func() {
		runAWSFunc = prev
		awsPricingCacheDir = prevCacheDir
	})
}

func stubExecAWS(t *testing.T, fn func(ctx context.Context, region string, args ...string) ([]byte, error)) {
	t.Helper()
	withMockAWS(t, fn)
}

func TestGetConsoleOutput(t *testing.T) {
	var got awsCall
	withMockAWS(t, func(ctx context.Context, region string, args ...string) ([]byte, error) {
		got = awsCall{region: region, args: append([]string(nil), args...)}
		return []byte(`{"InstanceId":"i-0123456789abcdef0","Output":"[cloudrig] Bootstrap complete\r\n"}`), nil
	})

	out, err := GetConsoleOutput(context.Background(), "ap-southeast-1", "i-0123456789abcdef0")
	if err != nil {
		t.Fatalf("GetConsoleOutput error: %v", err)
	}
	if !strings.Contains(out, "[cloudrig] Bootstrap complete") {
		t.Fatalf("unexpected console output: %q", out)
	}
	wantArgs := []string{"ec2", "get-console-output", "--instance-id", "i-0123456789abcdef0", "--latest"}
	if got.region != "ap-southeast-1" || !slices.Equal(got.args, wantArgs) {
		t.Fatalf("unexpected aws call: region=%q args=%v", got.region, got.args)
	}
}

func TestCreateInstanceRawTempFileUserDataJSONArgsAndPersistentGamesVolume(t *testing.T) {
	var calls []awsCall
	var capturedUserData string
	var capturedUserDataPath string

	withMockAWS(t, func(ctx context.Context, region string, args ...string) ([]byte, error) {
		calls = append(calls, awsCall{region: region, args: append([]string(nil), args...)})
		key := strings.Join(args[:2], " ")
		switch key {
		case "ssm get-parameter":
			return []byte("ami-0123456789abcdef0\n"), nil
		case "ec2 describe-volumes":
			return []byte(`{"Volumes":[]}`), nil
		case "ec2 run-instances":
			idx := slices.Index(args, "--user-data")
			if idx < 0 || idx+1 >= len(args) {
				t.Fatalf("missing --user-data in run-instances")
			}
			val := args[idx+1]
			if !strings.HasPrefix(val, "file://") {
				t.Fatalf("expected --user-data file:// path, got %q", val)
			}
			capturedUserDataPath = strings.TrimPrefix(val, "file://")
			b, err := os.ReadFile(capturedUserDataPath)
			if err != nil {
				t.Fatalf("read user-data temp file %q: %v", capturedUserDataPath, err)
			}
			capturedUserData = string(b)
			return []byte(`{"Instances":[{"InstanceId":"i-0123456789abcdef1","Placement":{"AvailabilityZone":"ap-southeast-1b"}}]}`), nil
		case "ec2 create-volume":
			return []byte(`{"VolumeId":"vol-0123456789abcdef1"}`), nil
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

	// Verify temp user-data file was cleaned up after CreateInstance returned.
	if capturedUserDataPath == "" {
		t.Fatalf("expected temp user-data file path to be captured")
	}
	if _, err := os.Stat(capturedUserDataPath); !os.IsNotExist(err) {
		t.Fatalf("expected temp user-data file %q to be deleted, stat err=%v", capturedUserDataPath, err)
	}
	if !strings.HasPrefix(capturedUserData, "#!/usr/bin/env bash\n") {
		t.Fatalf("expected raw bash user-data (not base64), got prefix: %q", capturedUserData[:min(40, len(capturedUserData))])
	}
	if !strings.Contains(capturedUserData, "SetupComplete.cmd") || !strings.Contains(capturedUserData, "CLOUDRIG_BOOTSTRAP_B64") {
		t.Fatalf("expected AWS Windows user-data to stage first-boot handoff")
	}

	var sawRun, sawCreateVol, sawAttach, sawNoDelete bool
	for _, c := range calls {
		joined := strings.Join(c.args, " ")
		if strings.HasPrefix(joined, "ec2 run-instances") {
			sawRun = true
			// Verify --tag-specifications is valid JSON containing instance, volume, and spot-instances-request.
			tagIdx := slices.Index(c.args, "--tag-specifications")
			if tagIdx < 0 || tagIdx+1 >= len(c.args) {
				t.Fatalf("missing --tag-specifications")
			}
			var specs []tagSpecification
			if err := json.Unmarshal([]byte(c.args[tagIdx+1]), &specs); err != nil {
				t.Fatalf("--tag-specifications must be valid JSON: %v (raw=%s)", err, c.args[tagIdx+1])
			}
			resTypes := make([]string, 0, len(specs))
			for _, s := range specs {
				resTypes = append(resTypes, s.ResourceType)
			}
			for _, want := range []string{"instance", "volume", "spot-instances-request"} {
				if !slices.Contains(resTypes, want) {
					t.Fatalf("expected ResourceType %q in --tag-specifications, got %v", want, resTypes)
				}
			}

			// Verify --block-device-mappings is valid JSON.
			bdmIdx := slices.Index(c.args, "--block-device-mappings")
			if bdmIdx < 0 || bdmIdx+1 >= len(c.args) {
				t.Fatalf("missing --block-device-mappings")
			}
			var bdms []blockDeviceMapping
			if err := json.Unmarshal([]byte(c.args[bdmIdx+1]), &bdms); err != nil {
				t.Fatalf("--block-device-mappings must be valid JSON: %v", err)
			}
			if len(bdms) != 1 || bdms[0].Ebs.VolumeSize != 80 || bdms[0].Ebs.VolumeType != "gp3" {
				t.Fatalf("unexpected block-device-mappings: %+v", bdms)
			}
		}
		if strings.HasPrefix(joined, "ec2 create-volume") {
			sawCreateVol = true
			tagIdx := slices.Index(c.args, "--tag-specifications")
			if tagIdx < 0 || tagIdx+1 >= len(c.args) {
				t.Fatalf("missing --tag-specifications in create-volume")
			}
			var specs []tagSpecification
			if err := json.Unmarshal([]byte(c.args[tagIdx+1]), &specs); err != nil {
				t.Fatalf("create-volume --tag-specifications must be valid JSON: %v", err)
			}
			if len(specs) != 1 || specs[0].ResourceType != "volume" || specs[0].Tags[0].Value != "cloudrig-box-games" {
				t.Fatalf("unexpected create-volume tags: %+v", specs)
			}
		}
		if strings.HasPrefix(joined, "ec2 attach-volume") {
			sawAttach = true
			if !strings.Contains(joined, "--volume-id vol-0123456789abcdef1") || !strings.Contains(joined, "--instance-id i-0123456789abcdef1") {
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
			return []byte("ami-0123456789abcdef0\n"), nil
		case "ec2 describe-volumes":
			return []byte(`{"Volumes":[{"VolumeId":"vol-0123456789abcdef2","AvailabilityZone":"ap-southeast-1c","Size":100}]}`), nil
		case "ec2 run-instances":
			return []byte(`{"Instances":[{"InstanceId":"i-0123456789abcdef2","Placement":{"AvailabilityZone":"ap-southeast-1c"}}]}`), nil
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
		if strings.HasPrefix(joined, "ec2 run-instances") && strings.Contains(joined, `{"AvailabilityZone":"ap-southeast-1c"}`) {
			sawPlacement = true
		}
		if strings.HasPrefix(joined, "ec2 attach-volume") && strings.Contains(joined, "--volume-id vol-0123456789abcdef2") {
			sawAttach = true
		}
	}
	if !sawPlacement || !sawAttach {
		t.Fatalf("expected placement in existing AZ and reattach: placement=%v attach=%v", sawPlacement, sawAttach)
	}
}

func TestCreateInstanceRejectsInvalidInputsAndOversizedUserData(t *testing.T) {
	called := false
	withMockAWS(t, func(ctx context.Context, region string, args ...string) ([]byte, error) {
		called = true
		return nil, nil
	})

	badEnv := &config.Env{Values: map[string]string{
		"AWS_REGION":        "--bad-region",
		"AWS_INSTANCE_NAME": "cloudrig-box",
		"AWS_INSTANCE_TYPE": "g4dn.xlarge",
	}}
	if err := CreateInstance(context.Background(), badEnv); err == nil {
		t.Fatalf("expected invalid AWS_REGION to fail")
	}
	if called {
		t.Fatalf("aws CLI should not be invoked when validation fails")
	}

	// Oversized user-data check (> 16384 bytes)
	bigKey := strings.Repeat("a", maxUserDataBytes+100)
	bigEnv := &config.Env{Values: map[string]string{
		"AWS_REGION":         "ap-southeast-1",
		"AWS_INSTANCE_NAME":  "cloudrig-box",
		"AWS_INSTANCE_TYPE":  "g4dn.xlarge",
		"AWS_DISK_GB":        "80",
		"AWS_GAMES_DISK_GB":  "0",
		"VM_OS_MODE":         "windows",
		"AWS_CUSTOM_AMI":     "ami-0123456789abcdef0",
		"TAILSCALE_AUTH_KEY": bigKey,
	}}
	if err := CreateInstance(context.Background(), bigEnv); err == nil || !strings.Contains(err.Error(), "exceeding EC2 limit") {
		t.Fatalf("expected oversized user-data error, got: %v", err)
	}
}

func TestDeleteInstanceCancelsPersistentSpotRequestBeforeTerminate(t *testing.T) {
	var order []string
	withMockAWS(t, func(ctx context.Context, region string, args ...string) ([]byte, error) {
		cmd := strings.Join(args[:2], " ")
		order = append(order, cmd)
		switch cmd {
		case "ec2 describe-instances":
			return []byte(`{"Reservations":[{"Instances":[{"InstanceId":"i-0123456789abcdef3","InstanceType":"g4dn.xlarge","InstanceLifecycle":"spot","SpotInstanceRequestId":"sir-abc12345","State":{"Name":"running"},"BlockDeviceMappings":[{"Ebs":{"VolumeId":"vol-0123456789abcdef3"}}]}]}]}`), nil
		case "ec2 describe-spot-price-history":
			return []byte(`{"SpotPriceHistory":[{"InstanceType":"g4dn.xlarge","SpotPrice":"0.21"}]}`), nil
		case "ec2 cancel-spot-instance-requests", "ec2 terminate-instances", "ec2 wait":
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

	if err := DeleteInstance(context.Background(), env, true); err != nil {
		t.Fatalf("DeleteInstance(true) error: %v", err)
	}

	cancelIdx := slices.Index(order, "ec2 cancel-spot-instance-requests")
	termIdx := slices.Index(order, "ec2 terminate-instances")
	waitIdx := slices.Index(order, "ec2 wait")
	if cancelIdx < 0 || termIdx < 0 || waitIdx < 0 || !(cancelIdx < termIdx && termIdx < waitIdx) {
		t.Fatalf("expected cancel -> terminate -> wait ordering, got: %v", order)
	}
}

func TestDeleteInstanceAbortsTerminateWhenSpotCancelFails(t *testing.T) {
	terminated := false
	withMockAWS(t, func(ctx context.Context, region string, args ...string) ([]byte, error) {
		switch strings.Join(args[:2], " ") {
		case "ec2 describe-instances":
			return []byte(`{"Reservations":[{"Instances":[{"InstanceId":"i-0123456789abcdef4","InstanceType":"g4dn.xlarge","InstanceLifecycle":"spot","SpotInstanceRequestId":"sir-fail999","State":{"Name":"running"}}]}]}`), nil
		case "ec2 describe-spot-price-history":
			return []byte(`{"SpotPriceHistory":[{"InstanceType":"g4dn.xlarge","SpotPrice":"0.21"}]}`), nil
		case "ec2 cancel-spot-instance-requests":
			return nil, errors.New("AccessDenied")
		case "ec2 terminate-instances":
			terminated = true
			return []byte(`{}`), nil
		default:
			return []byte(`{}`), nil
		}
	})

	env := &config.Env{Values: map[string]string{
		"AWS_REGION":        "ap-southeast-1",
		"AWS_INSTANCE_NAME": "cloudrig-box",
	}}
	if err := DeleteInstance(context.Background(), env, false); err == nil {
		t.Fatalf("expected error when cancel-spot-instance-requests fails")
	}
	if terminated {
		t.Fatalf("terminate-instances must NOT be called when Spot request cancellation fails")
	}
}

func TestGetStatusPopulatesOnDemandAndSpotEstHourlyUSD(t *testing.T) {
	pricingPayload := `{"PriceList":["{\"terms\":{\"OnDemand\":{\"SKU.OFFER\":{\"priceDimensions\":{\"SKU.OFFER.DIM\":{\"unit\":\"Hrs\",\"pricePerUnit\":{\"USD\":\"0.7360000000\"}}}}}}}"]}`
	withMockAWS(t, func(ctx context.Context, region string, args ...string) ([]byte, error) {
		switch strings.Join(args[:2], " ") {
		case "ec2 describe-instances":
			return []byte(`{"Reservations":[{"Instances":[{"InstanceId":"i-0123456789abcdef5","InstanceType":"g4dn.xlarge","PublicIpAddress":"1.2.3.4","State":{"Name":"running"}}]}]}`), nil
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

func TestDiscoverOnDemandPricingCacheAndGracefulDegradation(t *testing.T) {
	pricingPayload := `{"PriceList":["{\"terms\":{\"OnDemand\":{\"SKU.OFFER\":{\"priceDimensions\":{\"SKU.OFFER.DIM\":{\"unit\":\"Hrs\",\"pricePerUnit\":{\"USD\":\"0.7360000000\"}}}}}}}"]}`

	t.Run("caches On-Demand prices across discovery runs", func(t *testing.T) {
		var mu sync.Mutex
		var pricingRegion string
		var pricingCalls atomic.Int32
		withMockAWS(t, func(ctx context.Context, region string, args ...string) ([]byte, error) {
			switch strings.Join(args[:2], " ") {
			case "ec2 describe-instance-type-offerings":
				return []byte(`{"InstanceTypeOfferings":[{"InstanceType":"g4dn.xlarge"}]}`), nil
			case "ec2 describe-instance-types":
				return []byte(`{"InstanceTypes":[{"InstanceType":"g4dn.xlarge","VCpuInfo":{"DefaultVCpus":4},"MemoryInfo":{"SizeInMiB":16384},"GpuInfo":{"Gpus":[{"Name":"T4","Manufacturer":"NVIDIA","Count":1,"MemoryInfo":{"SizeInMiB":16384}}]}}]}`), nil
			case "ec2 describe-spot-price-history":
				return []byte(`{"SpotPriceHistory":[{"InstanceType":"g4dn.xlarge","SpotPrice":"0.2210"}]}`), nil
			case "pricing get-products":
				pricingCalls.Add(1)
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
		if len(presets) != 1 || presets[0].EstSpotHour != 0.22 || presets[0].EstOnDemandHour != 0.74 || !presets[0].LivePrice {
			t.Fatalf("unexpected preset pricing: %+v", presets)
		}
		if got := pricingCalls.Load(); got != 1 {
			t.Fatalf("first discovery pricing calls = %d, want 1", got)
		}

		// Second discovery should hit the TTL file cache with 0 pricing subprocesses.
		presets2, warnings2 := discoverLiveRegionGPUs(context.Background(), "ap-southeast-1")
		if len(warnings2) != 0 || len(presets2) != 1 || presets2[0].EstOnDemandHour != 0.74 {
			t.Fatalf("unexpected cached discovery result: presets=%+v warnings=%v", presets2, warnings2)
		}
		if got := pricingCalls.Load(); got != 1 {
			t.Fatalf("second discovery should hit cache without calling pricing API, calls = %d", got)
		}

		// Expired cache should refresh.
		expired := onDemandPriceCacheEntry{
			UpdatedAt: time.Now().UTC().Add(-(awsOnDemandCacheTTL + time.Minute)),
			Region:    "ap-southeast-1",
			Prices:    map[string]float64{"g4dn.xlarge": 0.99},
		}
		raw, _ := json.Marshal(expired)
		_ = os.WriteFile(onDemandPriceCachePath("ap-southeast-1"), raw, 0o600)

		presets3, _ := discoverLiveRegionGPUs(context.Background(), "ap-southeast-1")
		if len(presets3) != 1 || presets3[0].EstOnDemandHour != 0.74 {
			t.Fatalf("expected refreshed pricing after TTL expiry, got: %+v", presets3)
		}
		if got := pricingCalls.Load(); got != 2 {
			t.Fatalf("expired cache should trigger fresh pricing call, calls = %d", got)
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

func TestGetStatusOffline(t *testing.T) {
	env := &config.Env{
		Values: map[string]string{
			"AWS_REGION":        "ap-southeast-1",
			"AWS_INSTANCE_NAME": "cloudrig-spot",
		},
	}

	t.Run("running spot instance", func(t *testing.T) {
		withMockAWS(t, func(_ context.Context, region string, args ...string) ([]byte, error) {
			if region != "ap-southeast-1" {
				t.Fatalf("unexpected region %q", region)
			}
			if len(args) >= 2 && args[0] == "ec2" && args[1] == "describe-spot-price-history" {
				return []byte(`{"SpotPriceHistory":[]}`), nil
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
		withMockAWS(t, func(_ context.Context, _ string, _ ...string) ([]byte, error) {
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
		withMockAWS(t, func(_ context.Context, _ string, _ ...string) ([]byte, error) {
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
	withMockAWS(t, func(_ context.Context, _ string, args ...string) ([]byte, error) {
		calls = append(calls, strings.Join(args, " "))
		if len(args) >= 2 && args[1] == "describe-instances" {
			return []byte(`{"Reservations":[{"Instances":[{"InstanceId":"i-0123456789abcdef0","State":{"Name":"stopped"}}]}]}`), nil
		}
		if len(args) >= 2 && args[1] == "describe-volumes" {
			return []byte(`{"Volumes":[{"VolumeId":"vol-0123456789abcdef1","State":"available"},{"VolumeId":"vol-0123456789abcdef2","State":"available"}]}`), nil
		}
		return []byte(`{}`), nil
	})

	if err := StopInstanceByID(context.Background(), "ap-southeast-1", "i-0123456789abcdef0"); err != nil {
		t.Fatalf("StopInstanceByID failed: %v", err)
	}
	if err := StartInstance(context.Background(), env); err != nil {
		t.Fatalf("StartInstance failed: %v", err)
	}
	if err := DeleteInstance(context.Background(), env, false); err != nil {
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
