package aws

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/skyzea1/cloudrig-slint/internal/config"
)

func stubFX(t *testing.T, rate float64) {
	t.Helper()
	orig := fetchUSDToMYR
	fetchUSDToMYR = func(_ context.Context, _ *http.Client) float64 {
		return rate
	}
	t.Cleanup(func() {
		fetchUSDToMYR = orig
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

	vms := listInstances(context.Background(), "ap-southeast-1")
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
