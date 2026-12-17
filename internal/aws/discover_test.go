package aws

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/skyzea1/cloudrig-slint/internal/cloudutil"
	"github.com/skyzea1/cloudrig-slint/internal/config"
)

func stubFX(t *testing.T, rate float64) {
	t.Helper()
	orig := fetchUSDToMYRFunc
	fetchUSDToMYRFunc = func(_ context.Context, _ *http.Client) float64 {
		return rate
	}
	t.Cleanup(func() {
		fetchUSDToMYRFunc = orig
	})
}

func TestListInstancesMapsSpotFlag(t *testing.T) {
	stubExecAWS(t, func(_ context.Context, _ string, _ ...string) ([]byte, error) {
		return []byte(`{
			"Reservations": [{
				"Instances": [
					{
						"InstanceId": "i-0abc1234567890def",
						"InstanceType": "g4dn.xlarge",
						"PublicIpAddress": "198.51.100.10",
						"InstanceLifecycle": "spot",
						"State": {"Name": "running"},
						"Tags": [{"Key": "Name", "Value": "cloudrig-spot"}]
					},
					{
						"InstanceId": "i-0fed0987654321cba",
						"InstanceType": "g4dn.xlarge",
						"State": {"Name": "stopped"}
					}
				]
			}]
		}`), nil
	})

	vms, err := listInstances(context.Background(), "ap-southeast-1")
	if err != nil {
		t.Fatalf("listInstances unexpected error: %v", err)
	}
	if len(vms) != 2 {
		t.Fatalf("expected 2 instances, got %d", len(vms))
	}
	if vms[0].Name != "cloudrig-spot" || !vms[0].Spot || vms[0].Status != "RUNNING" {
		t.Fatalf("unexpected spot VMInfo: %+v", vms[0])
	}
	if vms[1].Name != "i-0fed0987654321cba" || vms[1].Spot || vms[1].Status != "STOPPED" {
		t.Fatalf("unexpected on-demand VMInfo: %+v", vms[1])
	}
}

func TestDiscoverOfflineMatchesSharedFixture(t *testing.T) {
	stubFX(t, 4.45)
	stubExecAWS(t, func(_ context.Context, _ string, args ...string) ([]byte, error) {
		if len(args) < 2 {
			return nil, errors.New("missing aws subcommand")
		}
		switch args[1] {
		case "describe-regions":
			return []byte(`{"Regions":[{"RegionName":"us-east-1"},{"RegionName":"ap-southeast-1"}]}`), nil
		case "describe-instance-type-offerings":
			return []byte(`{"InstanceTypeOfferings":[{"InstanceType":"g4dn.xlarge"},{"InstanceType":"g4dn.metal"}]}`), nil
		case "describe-instance-types":
			return []byte(`{
				"InstanceTypes": [{
					"InstanceType": "g4dn.xlarge",
					"VCpuInfo": {"DefaultVCpus": 4},
					"MemoryInfo": {"SizeInMiB": 16384},
					"GpuInfo": {
						"Gpus": [{
							"Name": "T4",
							"Manufacturer": "NVIDIA",
							"Count": 1,
							"MemoryInfo": {"SizeInMiB": 16384}
						}]
					}
				}]
			}`), nil
		case "describe-spot-price-history":
			return []byte(`{
				"SpotPriceHistory": [
					{"InstanceType": "g4dn.xlarge", "SpotPrice": "0.1810"},
					{"InstanceType": "g4dn.xlarge", "SpotPrice": "0.1580"}
				]
			}`), nil
		case "get-products":
			return []byte(`{"PriceList":[]}`), nil
		case "describe-instances":
			return []byte(`{
				"Reservations": [{
					"Instances": [
						{
							"InstanceId": "i-0abc1234567890def",
							"InstanceType": "g4dn.xlarge",
							"PublicIpAddress": "198.51.100.10",
							"InstanceLifecycle": "spot",
							"State": {"Name": "running"},
							"Tags": [{"Key": "Name", "Value": "cloudrig-spot"}]
						},
						{
							"InstanceId": "i-0fed0987654321cba",
							"InstanceType": "g4dn.xlarge",
							"State": {"Name": "stopped"}
						}
					]
				}]
			}`), nil
		case "describe-volumes":
			return []byte(`{
				"Volumes": [{
					"VolumeId": "vol-0123456789abcdef0",
					"Size": 100,
					"VolumeType": "gp3",
					"State": "in-use"
				}]
			}`), nil
		default:
			return nil, errors.New("unexpected aws command: " + args[1])
		}
	})

	env := &config.Env{Values: map[string]string{"AWS_REGION": "ap-southeast-1"}}
	res := Discover(context.Background(), env)

	gotRaw, err := json.Marshal(res)
	if err != nil {
		t.Fatalf("marshal DiscoveryResult: %v", err)
	}
	fixturePath := filepath.Join("..", "..", "testdata", "fixtures", "aws_discovery.json")
	wantRaw, err := os.ReadFile(fixturePath)
	if err != nil {
		t.Fatalf("read shared fixture %s: %v", fixturePath, err)
	}

	var gotObj, wantObj any
	if err := json.Unmarshal(gotRaw, &gotObj); err != nil {
		t.Fatalf("unmarshal got: %v", err)
	}
	if err := json.Unmarshal(wantRaw, &wantObj); err != nil {
		t.Fatalf("unmarshal fixture: %v", err)
	}
	if !reflect.DeepEqual(gotObj, wantObj) {
		t.Fatalf("Discover JSON mismatch with shared fixture:\ngot:  %s\nwant: %s", gotRaw, wantRaw)
	}
}

func TestDiscoverHandlesRegionError(t *testing.T) {
	stubFX(t, 4.45)
	stubExecAWS(t, func(_ context.Context, _ string, _ ...string) ([]byte, error) {
		return nil, errors.New("aws cli not configured")
	})

	env := &config.Env{Values: map[string]string{"AWS_REGION": "ap-southeast-1"}}
	res := Discover(context.Background(), env)
	if len(res.Warnings) != 1 || res.USDToMYR != 4.45 {
		t.Fatalf("expected 1 warning and fx rate 4.45, got %+v", res)
	}
}

func stubDiscoverDeps(
	t *testing.T,
	awsFn func(ctx context.Context, region string, args ...string) ([]byte, error),
	fxFn func(ctx context.Context, hc *http.Client) float64,
) {
	t.Helper()
	origAWS := runAWSFunc
	origFX := fetchUSDToMYRFunc
	origCacheDir := awsPricingCacheDir
	origSpotCacheDir := awsSpotUserCacheDir
	cacheDir := t.TempDir()
	spotCacheRoot := t.TempDir()
	runAWSFunc = awsFn
	fetchUSDToMYRFunc = fxFn
	awsPricingCacheDir = func() string { return cacheDir }
	awsSpotUserCacheDir = func() (string, error) { return spotCacheRoot, nil }
	t.Cleanup(func() {
		runAWSFunc = origAWS
		fetchUSDToMYRFunc = origFX
		awsPricingCacheDir = origCacheDir
		awsSpotUserCacheDir = origSpotCacheDir
	})
}

func fixtureAWSResponses() map[string][]byte {
	return map[string][]byte{
		"describe-regions": []byte(`{
			"Regions": [
				{"RegionName": "us-west-2"},
				{"RegionName": ""},
				{"RegionName": "ap-southeast-1"},
				{"RegionName": "eu-central-1"}
			]
		}`),
		"describe-instances": []byte(`{
			"Reservations": [
				{
					"Instances": [
						{
							"InstanceId": "i-111",
							"InstanceType": "g4dn.xlarge",
							"PublicIpAddress": "1.2.3.4",
							"State": {"Name": "running"},
							"Tags": [{"Key": "Name", "Value": "gaming-rig"}]
						},
						{
							"InstanceId": "i-222",
							"InstanceType": "g5.xlarge",
							"State": {"Name": "stopped"},
							"Tags": [{"Key": "Env", "Value": "dev"}]
						}
					]
				}
			]
		}`),
		"describe-volumes": []byte(`{
			"Volumes": [
				{"VolumeId": "vol-abc", "Size": 100, "VolumeType": "gp3", "State": "in-use"},
				{"VolumeId": "vol-def", "Size": 80, "VolumeType": "gp2", "State": "available"}
			]
		}`),
		"describe-instance-type-offerings": []byte(`{
			"InstanceTypeOfferings": [
				{"InstanceType": "g5.xlarge"},
				{"InstanceType": "g4dn.metal"},
				{"InstanceType": "g5.24xlarge"},
				{"InstanceType": "g5.48xlarge"},
				{"InstanceType": "g4dn.xlarge"},
				{"InstanceType": "g6.xlarge"},
				{"InstanceType": "g6e.xlarge"}
			]
		}`),
		"describe-instance-types": []byte(`{
			"InstanceTypes": [
				{
					"InstanceType": "g4dn.xlarge",
					"VCpuInfo": {"DefaultVCpus": 4},
					"MemoryInfo": {"SizeInMiB": 16384},
					"GpuInfo": {"Gpus": [{"Name": "T4", "Manufacturer": "NVIDIA", "Count": 1, "MemoryInfo": {"SizeInMiB": 16384}}]}
				},
				{
					"InstanceType": "g5.xlarge",
					"VCpuInfo": {"DefaultVCpus": 4},
					"MemoryInfo": {"SizeInMiB": 16384},
					"GpuInfo": {"Gpus": [{"Name": "A10G", "Manufacturer": "NVIDIA", "Count": 1, "MemoryInfo": {"SizeInMiB": 24576}}]}
				},
				{
					"InstanceType": "g6.xlarge",
					"VCpuInfo": {"DefaultVCpus": 4},
					"MemoryInfo": {"SizeInMiB": 16384},
					"GpuInfo": {"Gpus": [{"Name": "L4", "Manufacturer": "NVIDIA", "Count": 0, "MemoryInfo": {"SizeInMiB": 24576}}]}
				},
				{
					"InstanceType": "g6e.xlarge",
					"VCpuInfo": {"DefaultVCpus": 4},
					"MemoryInfo": {"SizeInMiB": 32768},
					"GpuInfo": {"Gpus": []}
				}
			]
		}`),
		"describe-spot-price-history": []byte(`{
			"SpotPriceHistory": [
				{"InstanceType": "g5.xlarge", "SpotPrice": "0.419"},
				{"InstanceType": "g5.xlarge", "SpotPrice": "0.354"},
				{"InstanceType": "g4dn.xlarge", "SpotPrice": "0.214"},
				{"InstanceType": "g4dn.xlarge", "SpotPrice": "0.0"},
				{"InstanceType": "g6e.xlarge", "SpotPrice": "0.999"},
				{"InstanceType": "unknown.type", "SpotPrice": "0.100"}
			]
		}`),
		"get-products": []byte(`{"PriceList":[]}`),
	}
}

func subcommandFromArgs(args []string) string {
	if len(args) >= 2 {
		return args[1]
	}
	return ""
}

func TestDiscoverConcurrentStages(t *testing.T) {
	fixtures := fixtureAWSResponses()

	// Stage 1 has 5 concurrent tasks: FX + 4 AWS CLI commands.
	// Release them only after all 5 have entered concurrently.
	var stage1Count atomic.Int32
	stage1Ready := make(chan struct{})
	var stage1Once sync.Once

	waitStage1 := func(ctx context.Context) error {
		if stage1Count.Add(1) == 5 {
			stage1Once.Do(func() { close(stage1Ready) })
		}
		select {
		case <-stage1Ready:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(2 * time.Second):
			return errors.New("timed out waiting for Stage 1 tasks to run concurrently")
		}
	}

	// Stage 2 has 2 concurrent AWS CLI commands: describe-instance-types and
	// describe-spot-price-history. Release them only after both have entered.
	var stage2Count atomic.Int32
	stage2Ready := make(chan struct{})
	var stage2Once sync.Once

	waitStage2 := func(ctx context.Context) error {
		if stage2Count.Add(1) == 2 {
			stage2Once.Do(func() { close(stage2Ready) })
		}
		select {
		case <-stage2Ready:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(2 * time.Second):
			return errors.New("timed out waiting for Stage 2 tasks to run concurrently")
		}
	}

	stubDiscoverDeps(
		t,
		func(ctx context.Context, region string, args ...string) ([]byte, error) {
			cmd := subcommandFromArgs(args)
			switch cmd {
			case "describe-regions", "describe-instances", "describe-volumes", "describe-instance-type-offerings":
				if err := waitStage1(ctx); err != nil {
					return nil, err
				}
			case "describe-instance-types", "describe-spot-price-history":
				if err := waitStage2(ctx); err != nil {
					return nil, err
				}
			case "get-products":
				return fixtures[cmd], nil
			default:
				return nil, fmt.Errorf("unexpected aws command: %v", args)
			}
			return fixtures[cmd], nil
		},
		func(ctx context.Context, _ *http.Client) float64 {
			if err := waitStage1(ctx); err != nil {
				return 0
			}
			return 4.32
		},
	)

	env := &config.Env{Values: map[string]string{"AWS_REGION": "ap-southeast-1"}}
	res := Discover(context.Background(), env)

	if len(res.Warnings) != 0 {
		t.Fatalf("unexpected warnings: %v", res.Warnings)
	}
	if res.USDToMYR != 4.32 {
		t.Fatalf("USDToMYR = %v, want 4.32", res.USDToMYR)
	}
	if len(res.Presets) != 3 {
		t.Fatalf("len(Presets) = %d, want 3", len(res.Presets))
	}
}

func TestDiscoverOutputParity(t *testing.T) {
	fixtures := fixtureAWSResponses()

	var seenRegions []string
	var mu sync.Mutex

	stubDiscoverDeps(
		t,
		func(ctx context.Context, region string, args ...string) ([]byte, error) {
			cmd := subcommandFromArgs(args)
			if cmd == "get-products" {
				if region != "us-east-1" {
					t.Errorf("expected pricing API region us-east-1, got %q", region)
				}
			} else {
				mu.Lock()
				seenRegions = append(seenRegions, region)
				mu.Unlock()
			}
			raw, ok := fixtures[cmd]
			if !ok {
				return nil, fmt.Errorf("unexpected aws command: %v", args)
			}
			return raw, nil
		},
		func(ctx context.Context, _ *http.Client) float64 {
			return 4.41
		},
	)

	// Empty AWS_REGION should default to ap-southeast-1.
	env := &config.Env{Values: map[string]string{}}
	got := Discover(context.Background(), env)

	for _, r := range seenRegions {
		if r != "ap-southeast-1" {
			t.Errorf("expected default region ap-southeast-1, got %q", r)
		}
	}

	want := &DiscoveryResult{
		Provider:   "aws",
		SyncStatus: "ok",
		Regions:    []string{"ap-southeast-1", "eu-central-1", "us-west-2"},
		Presets: []MachineOption{
			{
				MachineType: "g4dn.xlarge",
				GPULabel:    "NVIDIA T4 (16 GB VRAM, 4 vCPU / 16 GB)",
				GPUCount:    1,
				VCPU:        4,
				RAMGB:       16,
				EstSpotHour: 0.21,
				LivePrice:   true,
				InRegion:    true,
			},
			{
				MachineType: "g5.xlarge",
				GPULabel:    "NVIDIA A10G (24 GB VRAM, 4 vCPU / 16 GB)",
				GPUCount:    1,
				VCPU:        4,
				RAMGB:       16,
				EstSpotHour: 0.35,
				LivePrice:   true,
				InRegion:    true,
			},
			{
				MachineType: "g6.xlarge",
				GPULabel:    "NVIDIA L4 (24 GB VRAM, 4 vCPU / 16 GB)",
				GPUCount:    1,
				VCPU:        4,
				RAMGB:       16,
				EstSpotHour: 0,
				LivePrice:   false,
				InRegion:    true,
			},
		},
		Instances: []VMInfo{
			{
				Name:        "gaming-rig",
				InstanceID:  "i-111",
				Status:      "RUNNING",
				MachineType: "g4dn.xlarge",
				ExternalIP:  "1.2.3.4",
			},
			{
				Name:        "i-222",
				InstanceID:  "i-222",
				Status:      "STOPPED",
				MachineType: "g5.xlarge",
			},
		},
		Disks: []DiskInfo{
			{Name: "vol-abc", SizeGB: "100", Type: "gp3", Status: "in-use"},
			{Name: "vol-def", SizeGB: "80", Type: "gp2", Status: "available"},
		},
		USDToMYR: 4.41,
	}

	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Discover() mismatch:\ngot:  %+v\nwant: %+v", got, want)
	}
}

func TestDiscoverDescribeRegionsErrorCancelsSiblings(t *testing.T) {
	var cancelledCount atomic.Int32
	siblingsStarted := make(chan struct{}, 4)

	stubDiscoverDeps(
		t,
		func(ctx context.Context, region string, args ...string) ([]byte, error) {
			cmd := subcommandFromArgs(args)
			if cmd == "describe-regions" {
				// Wait until sibling commands are in flight so we can observe cancellation.
				for range 4 {
					select {
					case <-siblingsStarted:
					case <-time.After(2 * time.Second):
						t.Error("timed out waiting for sibling commands to start")
					}
				}
				return nil, errors.New("expired credentials")
			}

			siblingsStarted <- struct{}{}
			select {
			case <-ctx.Done():
				cancelledCount.Add(1)
				return nil, ctx.Err()
			case <-time.After(2 * time.Second):
				return nil, errors.New("sibling context was not cancelled")
			}
		},
		func(ctx context.Context, _ *http.Client) float64 {
			return 4.50
		},
	)

	env := &config.Env{Values: map[string]string{"AWS_REGION": "us-east-1"}}
	res := Discover(context.Background(), env)

	if cancelledCount.Load() != 4 {
		t.Fatalf("expected 4 sibling commands to be cancelled, got %d", cancelledCount.Load())
	}
	if res.Provider != "aws" {
		t.Errorf("Provider = %q, want aws", res.Provider)
	}
	if res.USDToMYR != 4.50 {
		t.Errorf("USDToMYR = %v, want 4.50", res.USDToMYR)
	}
	if !slices.Equal(res.Warnings, []string{"expired credentials"}) {
		t.Errorf("Warnings = %v, want [expired credentials]", res.Warnings)
	}
	if len(res.Regions) != 0 || len(res.Presets) != 0 || len(res.Instances) != 0 || len(res.Disks) != 0 {
		t.Errorf("expected no partial resources on describe-regions error, got %+v", res)
	}
}

func TestDiscoverSpotPricingFailureDegradesGracefully(t *testing.T) {
	fixtures := fixtureAWSResponses()

	stubDiscoverDeps(
		t,
		func(ctx context.Context, region string, args ...string) ([]byte, error) {
			cmd := subcommandFromArgs(args)
			if cmd == "describe-spot-price-history" {
				return nil, errors.New("spot API unavailable")
			}
			return fixtures[cmd], nil
		},
		func(ctx context.Context, _ *http.Client) float64 {
			return 4.45
		},
	)

	env := &config.Env{Values: map[string]string{"AWS_REGION": "ap-southeast-1"}}
	res := Discover(context.Background(), env)

	if len(res.Warnings) != 0 {
		t.Fatalf("unexpected warnings: %v", res.Warnings)
	}
	if len(res.Presets) != 3 {
		t.Fatalf("len(Presets) = %d, want 3", len(res.Presets))
	}
	wantTypes := []string{"g4dn.xlarge", "g5.xlarge", "g6.xlarge"}
	for i, p := range res.Presets {
		if p.MachineType != wantTypes[i] {
			t.Errorf("Presets[%d].MachineType = %q, want %q", i, p.MachineType, wantTypes[i])
		}
		if p.LivePrice {
			t.Errorf("Presets[%d].LivePrice = true, want false", i)
		}
		if p.EstSpotHour != 0 {
			t.Errorf("Presets[%d].EstSpotHour = %v, want 0", i, p.EstSpotHour)
		}
	}
}

func TestDiscoverCriticalPathTwoStages(t *testing.T) {
	fixtures := fixtureAWSResponses()
	const stageDelay = 60 * time.Millisecond

	var inFlight atomic.Int32
	var maxInFlight atomic.Int32
	recordStart := func() {
		cur := inFlight.Add(1)
		for {
			prev := maxInFlight.Load()
			if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
				break
			}
		}
	}

	stubDiscoverDeps(
		t,
		func(ctx context.Context, region string, args ...string) ([]byte, error) {
			recordStart()
			defer inFlight.Add(-1)
			select {
			case <-time.After(stageDelay):
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			return fixtures[subcommandFromArgs(args)], nil
		},
		func(ctx context.Context, _ *http.Client) float64 {
			recordStart()
			defer inFlight.Add(-1)
			select {
			case <-time.After(stageDelay):
			case <-ctx.Done():
			}
			return 4.45
		},
	)

	env := &config.Env{Values: map[string]string{"AWS_REGION": "ap-southeast-1"}}
	res := Discover(context.Background(), env)

	if len(res.Presets) != 3 {
		t.Fatalf("len(Presets) = %d, want 3", len(res.Presets))
	}
	// Stage 1 fans out EC2 offerings, instances, volumes, and FX concurrently; deterministic
	// concurrency check avoids wall-clock flakes under Windows -race runner jitter.
	if peak := maxInFlight.Load(); peak < 2 {
		t.Fatalf("peak concurrent discovery calls = %d, want >= 2 (2-stage parallel critical path)", peak)
	}
}

func TestEstimateInstanceHourlyUSDFromSpotCache(t *testing.T) {
	region := "test-aws-spot-cache"

	// Ensure cache hit does not invoke AWS CLI and uses an isolated cache directory.
	stubDiscoverDeps(
		t,
		func(ctx context.Context, region string, args ...string) ([]byte, error) {
			t.Fatalf("unexpected AWS CLI invocation on cache hit: %v", args)
			return nil, nil
		},
		func(ctx context.Context, _ *http.Client) float64 { return 0 },
	)

	saveAWSSpotCache(region, map[string]float64{
		"g4dn.xlarge": 0.194,
	})

	got := estimateInstanceHourlyUSD(context.Background(), region, "g4dn.xlarge", true)
	if got != 0.19 {
		t.Fatalf("estimateInstanceHourlyUSD(cached spot) = %.2f, want 0.19", got)
	}
}

func stubSpotCacheRoot(t *testing.T, fn func() (string, error)) {
	t.Helper()
	orig := awsSpotUserCacheDir
	awsSpotUserCacheDir = fn
	t.Cleanup(func() {
		awsSpotUserCacheDir = orig
	})
}

func TestAWSSpotCacheRejectsSymlinkTarget(t *testing.T) {
	cacheRoot := t.TempDir()
	stubSpotCacheRoot(t, func() (string, error) { return cacheRoot, nil })

	region := "ap-southeast-1"
	cachePath, err := awsSpotCachePath(region)
	if err != nil {
		t.Fatalf("awsSpotCachePath: %v", err)
	}
	cacheDir := filepath.Dir(cachePath)
	if err := os.MkdirAll(cacheDir, 0o700); err != nil {
		t.Fatalf("mkdir cache dir: %v", err)
	}

	canaryPath := filepath.Join(t.TempDir(), "canary.json")
	canaryEntry := awsSpotCacheEntry{
		UpdatedAt: time.Now().UTC(),
		Region:    region,
		Spot:      map[string]float64{"g4dn.xlarge": 0.99},
	}
	canaryRaw, err := json.Marshal(canaryEntry)
	if err != nil {
		t.Fatalf("marshal canary: %v", err)
	}
	if err := os.WriteFile(canaryPath, canaryRaw, 0o600); err != nil {
		t.Fatalf("write canary: %v", err)
	}
	if err := os.Symlink(canaryPath, cachePath); err != nil {
		if runtime.GOOS == "windows" {
			t.Skipf("symlink creation unsupported in this Windows environment: %v", err)
		}
		t.Fatalf("symlink %s -> %s: %v", cachePath, canaryPath, err)
	}

	if got, ok := loadAWSSpotCache(region); ok || got != nil {
		t.Fatalf("loadAWSSpotCache followed symlink: got=%v ok=%v, want nil, false", got, ok)
	}

	saveAWSSpotCache(region, map[string]float64{"g4dn.xlarge": 0.25})

	afterRaw, err := os.ReadFile(canaryPath)
	if err != nil {
		t.Fatalf("read canary after save: %v", err)
	}
	if string(afterRaw) != string(canaryRaw) {
		t.Fatalf("canary file was modified through symlink: got %q, want %q", string(afterRaw), string(canaryRaw))
	}

	entries, err := os.ReadDir(cacheDir)
	if err != nil {
		t.Fatalf("readdir cache dir: %v", err)
	}
	for _, entry := range entries {
		if strings.HasSuffix(entry.Name(), ".tmp") {
			t.Fatalf("leftover temporary cache file found: %s", entry.Name())
		}
	}
}

func TestAWSSpotCacheRejectsSymlinkDir(t *testing.T) {
	cacheRoot := t.TempDir()
	stubSpotCacheRoot(t, func() (string, error) { return cacheRoot, nil })

	targetDir := t.TempDir()
	cacheDir, err := awsSpotCacheDir()
	if err != nil {
		t.Fatalf("awsSpotCacheDir: %v", err)
	}
	if err := os.Symlink(targetDir, cacheDir); err != nil {
		if runtime.GOOS == "windows" {
			t.Skipf("symlink creation unsupported in this Windows environment: %v", err)
		}
		t.Fatalf("symlink dir %s -> %s: %v", cacheDir, targetDir, err)
	}

	saveAWSSpotCache("ap-southeast-1", map[string]float64{"g4dn.xlarge": 0.25})

	entries, err := os.ReadDir(targetDir)
	if err != nil {
		t.Fatalf("readdir target dir: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("expected no files written through symlinked cache dir, found %d", len(entries))
	}

	if got, ok := loadAWSSpotCache("ap-southeast-1"); ok || got != nil {
		t.Fatalf("loadAWSSpotCache read through symlinked cache dir: got=%v ok=%v", got, ok)
	}
}

func TestAWSSpotCacheAtomicUpdateAndPermissions(t *testing.T) {
	cacheRoot := t.TempDir()
	stubSpotCacheRoot(t, func() (string, error) { return cacheRoot, nil })

	region := "ap-southeast-1"
	saveAWSSpotCache(region, map[string]float64{"g4dn.xlarge": 0.194})
	saveAWSSpotCache(region, map[string]float64{"g5.xlarge": 0.416})

	got, ok := loadAWSSpotCache(region)
	if !ok {
		t.Fatalf("loadAWSSpotCache returned cache miss after atomic update")
	}
	want := map[string]float64{
		"g4dn.xlarge": 0.19,
		"g5.xlarge":   0.42,
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("loadAWSSpotCache = %v, want %v", got, want)
	}

	cachePath, err := awsSpotCachePath(region)
	if err != nil {
		t.Fatalf("awsSpotCachePath: %v", err)
	}
	cacheDir := filepath.Dir(cachePath)
	if runtime.GOOS != "windows" {
		dirInfo, err := os.Lstat(cacheDir)
		if err != nil {
			t.Fatalf("lstat cache dir: %v", err)
		}
		if perm := dirInfo.Mode().Perm(); perm != 0o700 {
			t.Fatalf("cache dir mode = %04o, want 0700", perm)
		}
		fileInfo, err := os.Lstat(cachePath)
		if err != nil {
			t.Fatalf("lstat cache file: %v", err)
		}
		if perm := fileInfo.Mode().Perm(); perm != 0o600 {
			t.Fatalf("cache file mode = %04o, want 0600", perm)
		}
	}

	entries, err := os.ReadDir(cacheDir)
	if err != nil {
		t.Fatalf("readdir cache dir: %v", err)
	}
	for _, entry := range entries {
		if strings.HasSuffix(entry.Name(), ".tmp") {
			t.Fatalf("leftover temporary cache file found: %s", entry.Name())
		}
	}
}

func TestAWSSpotCacheSkipsWhenUserCacheDirFails(t *testing.T) {
	stubSpotCacheRoot(t, func() (string, error) {
		return "", errors.New("cache dir unavailable")
	})

	region := "no-cache-dir-region"
	tmpFallback := filepath.Join(os.TempDir(), fmt.Sprintf("cloudrig-aws-spot-%s.json", sanitizeCacheRegion(region)))
	_ = os.Remove(tmpFallback)
	t.Cleanup(func() { _ = os.Remove(tmpFallback) })

	saveAWSSpotCache(region, map[string]float64{"g4dn.xlarge": 0.21})

	if _, err := os.Lstat(tmpFallback); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected no fallback write to os.TempDir(), stat err = %v", err)
	}
	if got, ok := loadAWSSpotCache(region); ok || got != nil {
		t.Fatalf("loadAWSSpotCache = (%v, %v), want (nil, false)", got, ok)
	}
}

func TestNormalizeRFC3339AndInstanceStatusJSON(t *testing.T) {
	if got := cloudutil.NormalizeRFC3339("2026-12-12T10:15:30.123-08:00"); got != "2026-12-12T18:15:30Z" {
		t.Fatalf("NormalizeRFC3339 = %q, want 2026-12-12T18:15:30Z", got)
	}
	if got := cloudutil.NormalizeRFC3339("  "); got != "" {
		t.Fatalf("NormalizeRFC3339(blank) = %q, want empty", got)
	}

	st := InstanceStatus{
		Provider:      "aws",
		Exists:        true,
		InstanceID:    "i-123456",
		Name:          "cloudrig-box",
		Region:        "ap-southeast-1",
		MachineType:   "g4dn.xlarge",
		Spot:          true,
		Status:        "RUNNING",
		EstHourlyUSD:  0.19,
		LastStartTime: "2026-12-12T18:15:30Z",
	}
	raw, err := json.Marshal(st)
	if err != nil {
		t.Fatalf("json.Marshal(InstanceStatus) failed: %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("json.Unmarshal failed: %v", err)
	}
	if decoded["last_start_time"] != "2026-12-12T18:15:30Z" {
		t.Fatalf("last_start_time = %v, want 2026-12-12T18:15:30Z", decoded["last_start_time"])
	}
	if decoded["est_hourly_usd"] != 0.19 {
		t.Fatalf("est_hourly_usd = %v, want 0.19", decoded["est_hourly_usd"])
	}
}

func TestDiscoverListInstancesAndVolumesErrorPropagation(t *testing.T) {
	stubFX(t, 4.45)

	t.Run("partial when listInstances fails but regions and volumes succeed", func(t *testing.T) {
		stubExecAWS(t, func(_ context.Context, _ string, args ...string) ([]byte, error) {
			switch args[1] {
			case "describe-regions":
				return []byte(`{"Regions":[{"RegionName":"ap-southeast-1"}]}`), nil
			case "describe-instance-type-offerings":
				return []byte(`{"InstanceTypeOfferings":[{"InstanceType":"g4dn.xlarge"}]}`), nil
			case "describe-instance-types":
				return []byte(`{"InstanceTypes":[{"InstanceType":"g4dn.xlarge","VCpuInfo":{"DefaultVCpus":4},"MemoryInfo":{"SizeInMiB":16384},"GpuInfo":{"Gpus":[{"Name":"T4","Manufacturer":"NVIDIA","Count":1,"MemoryInfo":{"SizeInMiB":16384}}]}}]}`), nil
			case "describe-spot-price-history":
				return []byte(`{"SpotPriceHistory":[{"InstanceType":"g4dn.xlarge","SpotPrice":"0.16"}]}`), nil
			case "get-products":
				return []byte(`{"PriceList":[]}`), nil
			case "describe-instances":
				return nil, errors.New("AccessDenied: ec2:DescribeInstances")
			case "describe-volumes":
				return []byte(`{"Volumes":[{"VolumeId":"vol-123","Size":100,"VolumeType":"gp3","State":"in-use"}]}`), nil
			default:
				return nil, errors.New("unexpected aws command: " + args[1])
			}
		})

		env := &config.Env{Values: map[string]string{"AWS_REGION": "ap-southeast-1"}}
		res := Discover(context.Background(), env)
		if res.SyncStatus != "partial" {
			t.Fatalf("SyncStatus = %q, want %q", res.SyncStatus, "partial")
		}
		if res.FatalError != "" {
			t.Fatalf("FatalError = %q, want empty for partial sync", res.FatalError)
		}
		if len(res.Disks) != 1 || res.Disks[0].Name != "vol-123" {
			t.Fatalf("expected valid disks to be preserved on partial sync, got %+v", res.Disks)
		}
		foundInstWarn := false
		for _, w := range res.Warnings {
			if w == "instances: AccessDenied: ec2:DescribeInstances" {
				foundInstWarn = true
			}
		}
		if !foundInstWarn {
			t.Fatalf("expected instances warning, got %v", res.Warnings)
		}
	})

	t.Run("failed when describe-regions fails", func(t *testing.T) {
		stubExecAWS(t, func(_ context.Context, _ string, _ ...string) ([]byte, error) {
			return nil, errors.New("ExpiredToken: security token included in the request is expired")
		})

		env := &config.Env{Values: map[string]string{"AWS_REGION": "ap-southeast-1"}}
		res := Discover(context.Background(), env)
		if res.SyncStatus != "failed" {
			t.Fatalf("SyncStatus = %q, want %q", res.SyncStatus, "failed")
		}
		if res.FatalError == "" {
			t.Fatalf("expected FatalError to be populated when describe-regions fails")
		}
	})

	t.Run("failed when instances, volumes, and presets all fail", func(t *testing.T) {
		stubExecAWS(t, func(_ context.Context, _ string, args ...string) ([]byte, error) {
			switch args[1] {
			case "describe-regions":
				return []byte(`{"Regions":[{"RegionName":"ap-southeast-1"}]}`), nil
			default:
				return nil, errors.New("UnauthorizedOperation")
			}
		})

		env := &config.Env{Values: map[string]string{"AWS_REGION": "ap-southeast-1"}}
		res := Discover(context.Background(), env)
		if res.SyncStatus != "failed" {
			t.Fatalf("SyncStatus = %q, want %q", res.SyncStatus, "failed")
		}
		if res.FatalError == "" {
			t.Fatalf("expected FatalError to be populated")
		}
	})
}

func TestListVolumesPopulatesAttachedTo(t *testing.T) {
	stubExecAWS(t, func(_ context.Context, _ string, _ ...string) ([]byte, error) {
		return []byte(`{
			"Volumes": [
				{
					"VolumeId": "vol-111",
					"Size": 100,
					"VolumeType": "gp3",
					"State": "in-use",
					"Attachments": [
						{"InstanceId": "i-old", "State": "detached"},
						{"InstanceId": "i-0abc1234567890def", "State": "attached"}
					]
				},
				{
					"VolumeId": "vol-222",
					"Size": 250,
					"VolumeType": "gp2",
					"State": "available",
					"Attachments": []
				}
			]
		}`), nil
	})

	disks, err := listVolumes(context.Background(), "ap-southeast-1")
	if err != nil {
		t.Fatalf("listVolumes failed: %v", err)
	}
	if len(disks) != 2 {
		t.Fatalf("expected 2 volumes, got %d", len(disks))
	}
	if disks[0].AttachedTo != "i-0abc1234567890def" {
		t.Fatalf("disks[0].AttachedTo = %q, want i-0abc1234567890def", disks[0].AttachedTo)
	}
	if disks[1].AttachedTo != "" {
		t.Fatalf("disks[1].AttachedTo = %q, want empty", disks[1].AttachedTo)
	}

	raw, err := json.Marshal(disks[1])
	if err != nil {
		t.Fatalf("json.Marshal(unattached) failed: %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("json.Unmarshal failed: %v", err)
	}
	if _, ok := decoded["attached_to"]; ok {
		t.Fatalf("expected attached_to to be omitted when empty, got %s", string(raw))
	}
}

func stubPricingClock(t *testing.T, start time.Time) *time.Time {
	t.Helper()
	now := start.UTC()
	orig := pricingNowFunc
	pricingNowFunc = func() time.Time { return now }
	t.Cleanup(func() {
		pricingNowFunc = orig
	})
	return &now
}

func TestAWSSpotCachePathUsesUserCacheDir(t *testing.T) {
	dir := t.TempDir()
	stubSpotCacheRoot(t, func() (string, error) { return dir, nil })

	got, err := awsSpotCachePath("ap-southeast-1")
	if err != nil {
		t.Fatalf("awsSpotCachePath: %v", err)
	}
	want := filepath.Join(dir, "cloudrig", "cloudrig-aws-spot-ap-southeast-1.json")
	if got != want {
		t.Fatalf("awsSpotCachePath = %q, want %q", got, want)
	}
}

func TestFetchOnDemandPricesNegativeBackoffCache(t *testing.T) {
	pricingPayload := `{"PriceList":["{\"terms\":{\"OnDemand\":{\"SKU.OFFER\":{\"priceDimensions\":{\"SKU.OFFER.DIM\":{\"unit\":\"Hrs\",\"pricePerUnit\":{\"USD\":\"0.7360000000\"}}}}}}}"]}`

	t.Run("IAM error backs off for 1h, preserves warning, and recovers after expiry", func(t *testing.T) {
		now := stubPricingClock(t, time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC))
		var calls atomic.Int32
		shouldFail := true

		stubDiscoverDeps(
			t,
			func(_ context.Context, _ string, args ...string) ([]byte, error) {
				if subcommandFromArgs(args) != "get-products" {
					t.Fatalf("unexpected aws call: %v", args)
				}
				calls.Add(1)
				if shouldFail {
					return nil, errors.New("AccessDeniedException: User is not authorized to perform: pricing:GetProducts")
				}
				return []byte(pricingPayload), nil
			},
			func(_ context.Context, _ *http.Client) float64 { return 0 },
		)

		// First call fails and writes 1h negative backoff.
		prices, warn := fetchOnDemandPrices(context.Background(), "ap-southeast-1", []string{"g4dn.xlarge"})
		if len(prices) != 0 {
			t.Fatalf("expected empty prices on error, got %v", prices)
		}
		if !strings.Contains(warn, "pricing:GetProducts") || !strings.Contains(warn, "AccessDeniedException") {
			t.Fatalf("expected IAM permission warning, got %q", warn)
		}
		if calls.Load() != 1 {
			t.Fatalf("calls = %d, want 1", calls.Load())
		}

		// Verify backoff TTL is 1 hour (still active at +59m).
		*now = now.Add(59 * time.Minute)
		prices2, warn2 := fetchOnDemandPrices(context.Background(), "ap-southeast-1", []string{"g4dn.xlarge"})
		if len(prices2) != 0 {
			t.Fatalf("expected empty prices during backoff, got %v", prices2)
		}
		if !strings.Contains(warn2, "pricing:GetProducts") || !strings.Contains(warn2, "AccessDeniedException") {
			t.Fatalf("expected cached IAM permission warning to be preserved, got %q", warn2)
		}
		if calls.Load() != 1 {
			t.Fatalf("expected 0 new subprocesses during 1h backoff, got %d total calls", calls.Load())
		}

		// Advance past 1 hour expiry and succeed -> clears negative backoff immediately.
		*now = now.Add(2 * time.Minute)
		shouldFail = false
		prices3, warn3 := fetchOnDemandPrices(context.Background(), "ap-southeast-1", []string{"g4dn.xlarge"})
		if warn3 != "" || prices3["g4dn.xlarge"] != 0.74 {
			t.Fatalf("after expiry got prices=%v warn=%q, want 0.74 and empty warn", prices3, warn3)
		}
		if calls.Load() != 2 {
			t.Fatalf("expected retry after expiry, calls = %d, want 2", calls.Load())
		}

		entry := loadOnDemandPriceCacheEntry("ap-southeast-1")
		if _, stillFailed := entry.FailedUntil["g4dn.xlarge"]; stillFailed {
			t.Fatalf("expected FailedUntil to be cleared after successful lookup, got %+v", entry.FailedUntil)
		}
		if _, stillErr := entry.LastError["g4dn.xlarge"]; stillErr {
			t.Fatalf("expected LastError to be cleared after successful lookup, got %+v", entry.LastError)
		}
	})

	t.Run("timeout backs off for 5m and retries after expiry", func(t *testing.T) {
		now := stubPricingClock(t, time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC))
		var calls atomic.Int32
		shouldFail := true

		stubDiscoverDeps(
			t,
			func(_ context.Context, _ string, _ ...string) ([]byte, error) {
				calls.Add(1)
				if shouldFail {
					return nil, context.DeadlineExceeded
				}
				return []byte(pricingPayload), nil
			},
			func(_ context.Context, _ *http.Client) float64 { return 0 },
		)

		prices, _ := fetchOnDemandPrices(context.Background(), "ap-southeast-1", []string{"g4dn.xlarge"})
		if len(prices) != 0 || calls.Load() != 1 {
			t.Fatalf("initial timeout call: prices=%v calls=%d", prices, calls.Load())
		}

		// Still in 5m backoff at +4m.
		*now = now.Add(4 * time.Minute)
		_, _ = fetchOnDemandPrices(context.Background(), "ap-southeast-1", []string{"g4dn.xlarge"})
		if calls.Load() != 1 {
			t.Fatalf("expected skip during 5m backoff, calls=%d", calls.Load())
		}

		// Past 5m backoff at +6m -> retries.
		*now = now.Add(2 * time.Minute)
		shouldFail = false
		prices2, warn2 := fetchOnDemandPrices(context.Background(), "ap-southeast-1", []string{"g4dn.xlarge"})
		if warn2 != "" || prices2["g4dn.xlarge"] != 0.74 || calls.Load() != 2 {
			t.Fatalf("retry after 5m backoff: prices=%v warn=%q calls=%d", prices2, warn2, calls.Load())
		}
	})

	t.Run("never overwrites valid positive cached prices with negative entry", func(t *testing.T) {
		now := stubPricingClock(t, time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC))
		var calls atomic.Int32

		stubDiscoverDeps(
			t,
			func(_ context.Context, _ string, _ ...string) ([]byte, error) {
				calls.Add(1)
				return nil, errors.New("AccessDeniedException: denied")
			},
			func(_ context.Context, _ *http.Client) float64 { return 0 },
		)

		saveOnDemandPriceCache("ap-southeast-1", map[string]float64{"g4dn.xlarge": 0.74})

		// Query both cached positive type and failing new type.
		prices, _ := fetchOnDemandPrices(context.Background(), "ap-southeast-1", []string{"g4dn.xlarge", "g5.xlarge"})
		if prices["g4dn.xlarge"] != 0.74 {
			t.Fatalf("expected cached positive price 0.74 to be returned, got %v", prices)
		}
		if calls.Load() != 1 {
			t.Fatalf("expected only 1 call for cache miss g5.xlarge, got %d", calls.Load())
		}

		// Even direct saveOnDemandPriceCacheUpdate with failure for g4dn.xlarge must not overwrite positive price.
		saveOnDemandPriceCacheUpdate("ap-southeast-1", nil, map[string]pricingFailure{
			"g4dn.xlarge": {until: now.Add(time.Hour), lastErr: "AccessDeniedException: denied"},
		})

		entry := loadOnDemandPriceCacheEntry("ap-southeast-1")
		if entry.Prices["g4dn.xlarge"] != 0.74 {
			t.Fatalf("positive cached price was overwritten: %+v", entry.Prices)
		}
		if _, hasNeg := entry.FailedUntil["g4dn.xlarge"]; hasNeg {
			t.Fatalf("valid positive price must not receive a negative backoff entry: %+v", entry.FailedUntil)
		}
		if _, hasNeg := entry.FailedUntil["g5.xlarge"]; !hasNeg {
			t.Fatalf("expected g5.xlarge to have negative backoff entry: %+v", entry.FailedUntil)
		}
	})
}

func TestFetchSpotPricesNegativeBackoffCache(t *testing.T) {
	spotPayload := `{"SpotPriceHistory":[{"InstanceType":"g4dn.xlarge","SpotPrice":"0.2210"}]}`

	t.Run("IAM permission error backs off for 1h and retries after expiry", func(t *testing.T) {
		now := stubPricingClock(t, time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC))
		var calls atomic.Int32
		shouldFail := true

		stubDiscoverDeps(
			t,
			func(_ context.Context, _ string, args ...string) ([]byte, error) {
				if subcommandFromArgs(args) != "describe-spot-price-history" {
					t.Fatalf("unexpected aws call: %v", args)
				}
				calls.Add(1)
				if shouldFail {
					return nil, errors.New("UnauthorizedOperation: You are not authorized to perform this operation")
				}
				return []byte(spotPayload), nil
			},
			func(_ context.Context, _ *http.Client) float64 { return 0 },
		)

		got := fetchSpotPrices(context.Background(), "ap-southeast-1", []string{"g4dn.xlarge"})
		if len(got) != 0 || calls.Load() != 1 {
			t.Fatalf("first spot failure: got=%v calls=%d", got, calls.Load())
		}

		// Still in 1h backoff at +59m.
		*now = now.Add(59 * time.Minute)
		got2 := fetchSpotPrices(context.Background(), "ap-southeast-1", []string{"g4dn.xlarge"})
		if len(got2) != 0 || calls.Load() != 1 {
			t.Fatalf("expected skip during 1h spot backoff: got=%v calls=%d", got2, calls.Load())
		}

		// After 1h expiry, retries and clears negative backoff.
		*now = now.Add(2 * time.Minute)
		shouldFail = false
		got3 := fetchSpotPrices(context.Background(), "ap-southeast-1", []string{"g4dn.xlarge"})
		if got3["g4dn.xlarge"] != 0.22 || calls.Load() != 2 {
			t.Fatalf("retry after spot backoff expiry: got=%v calls=%d", got3, calls.Load())
		}
		entry := loadAWSSpotCacheEntry("ap-southeast-1")
		if _, stillFailed := entry.FailedUntil["g4dn.xlarge"]; stillFailed {
			t.Fatalf("expected spot FailedUntil to be cleared on success: %+v", entry.FailedUntil)
		}
	})

	t.Run("timeout backs off for 5m and preserves existing positive spot prices", func(t *testing.T) {
		now := stubPricingClock(t, time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC))
		var calls atomic.Int32
		shouldFail := true

		stubDiscoverDeps(
			t,
			func(_ context.Context, _ string, _ ...string) ([]byte, error) {
				calls.Add(1)
				if shouldFail {
					return nil, context.DeadlineExceeded
				}
				return []byte(`{"SpotPriceHistory":[{"InstanceType":"g5.xlarge","SpotPrice":"0.354"}]}`), nil
			},
			func(_ context.Context, _ *http.Client) float64 { return 0 },
		)

		saveAWSSpotCache("ap-southeast-1", map[string]float64{"g4dn.xlarge": 0.21})

		// g4dn.xlarge comes from positive cache; g5.xlarge times out and gets 5m backoff.
		got := fetchSpotPrices(context.Background(), "ap-southeast-1", []string{"g4dn.xlarge", "g5.xlarge"})
		if got["g4dn.xlarge"] != 0.21 || got["g5.xlarge"] != 0 || calls.Load() != 1 {
			t.Fatalf("mixed spot lookup: got=%v calls=%d", got, calls.Load())
		}

		// During 5m backoff, no subprocesses are invoked and positive cache still serves g4dn.xlarge.
		*now = now.Add(4 * time.Minute)
		got2 := fetchSpotPrices(context.Background(), "ap-southeast-1", []string{"g4dn.xlarge", "g5.xlarge"})
		if got2["g4dn.xlarge"] != 0.21 || calls.Load() != 1 {
			t.Fatalf("during 5m spot backoff: got=%v calls=%d", got2, calls.Load())
		}

		// Attempt to write negative entry for g4dn.xlarge must not overwrite its valid positive price.
		saveAWSSpotCacheUpdate("ap-southeast-1", nil, map[string]pricingFailure{
			"g4dn.xlarge": {until: now.Add(5 * time.Minute), lastErr: "timeout"},
		})
		entry := loadAWSSpotCacheEntry("ap-southeast-1")
		if entry.Spot["g4dn.xlarge"] != 0.21 {
			t.Fatalf("positive spot cache was overwritten: %+v", entry.Spot)
		}
		if _, hasNeg := entry.FailedUntil["g4dn.xlarge"]; hasNeg {
			t.Fatalf("positive spot price must not have negative backoff entry: %+v", entry.FailedUntil)
		}

		// After 5m backoff expires, g5.xlarge retries and succeeds.
		*now = now.Add(2 * time.Minute)
		shouldFail = false
		got3 := fetchSpotPrices(context.Background(), "ap-southeast-1", []string{"g4dn.xlarge", "g5.xlarge"})
		if got3["g4dn.xlarge"] != 0.21 || got3["g5.xlarge"] != 0.35 || calls.Load() != 2 {
			t.Fatalf("after 5m spot backoff expiry: got=%v calls=%d", got3, calls.Load())
		}
	})
}
