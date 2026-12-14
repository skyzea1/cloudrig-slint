package aws

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/skyzea1/cloudrig-slint/internal/config"
	"github.com/skyzea1/cloudrig-slint/internal/gcp"
)

func testSpotFallbackAWSEnv() *config.Env {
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

	err := CreateInstance(context.Background(), testSpotFallbackAWSEnv())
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
			return []byte("ami-0123456789abcdef0\n"), nil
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

	if err := CreateInstance(context.Background(), testSpotFallbackAWSEnv()); err != nil {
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
			return []byte("ami-0123456789abcdef0\n"), nil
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
	err := CreateInstance(context.Background(), testSpotFallbackAWSEnv())
	if err == nil {
		t.Fatalf("expected error when all AZs exhausted")
	}
	if !IsCapacityError(err) || !strings.Contains(err.Error(), "ap-southeast-1a") || !strings.Contains(err.Error(), "ap-southeast-1b") {
		t.Fatalf("expected exhausted AZs in error, got: %v", err)
	}

	// Explicit ForceOnDemand omits --instance-market-options and succeeds.
	if err := CreateInstanceWithOptions(context.Background(), testSpotFallbackAWSEnv(), CreateOptions{ForceOnDemand: true}); err != nil {
		t.Fatalf("CreateInstanceWithOptions(ForceOnDemand) failed: %v", err)
	}
	if sawSpotFlagInOnDemand {
		t.Fatalf("ForceOnDemand must not pass --instance-market-options")
	}
}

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

	userData, err := buildWindowsUserData(env, "")
	if err != nil {
		t.Fatalf("buildWindowsUserData returned unexpected error: %v", err)
	}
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
	gz, err := gzip.NewReader(bytes.NewReader(decoded))
	if err != nil {
		t.Fatalf("failed to open gzip reader for staged bootstrap payload: %v", err)
	}
	defer gz.Close()
	raw, err := io.ReadAll(gz)
	if err != nil {
		t.Fatalf("failed to gunzip staged bootstrap payload: %v", err)
	}
	wantBootstrap := gcp.BuildWindowsBootstrapScript(env)
	if string(raw) != wantBootstrap {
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

	userData, err := buildWindowsUserData(env, "ami-1234567890abcdef0")
	if err != nil {
		t.Fatalf("buildWindowsUserData returned unexpected error: %v", err)
	}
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
			var gotUserData string
			stubExecAWS(t, func(_ context.Context, _ string, args ...string) ([]byte, error) {
				if len(args) >= 2 && args[0] == "ec2" && args[1] == "describe-instances" {
					return []byte(`{"Reservations":[]}`), nil
				}
				if len(args) >= 2 && args[0] == "ec2" && args[1] == "describe-instance-type-offerings" {
					return []byte(`{"InstanceTypeOfferings":[{"Location":"us-east-1a"}]}`), nil
				}
				udArg, ok := findArgValue(args, "--user-data")
				if !ok {
					t.Fatalf("expected --user-data argument in aws args: %v", args)
				}
				if !strings.HasPrefix(udArg, "file://") {
					t.Fatalf("expected --user-data to use file:// temp file, got %q", udArg)
				}
				raw, err := os.ReadFile(strings.TrimPrefix(udArg, "file://"))
				if err != nil {
					t.Fatalf("failed to read user-data temp file: %v", err)
				}
				gotUserData = string(raw)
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

			if !strings.HasPrefix(gotUserData, "<powershell>\n") || !strings.HasSuffix(gotUserData, "</powershell>\n") {
				t.Fatalf("user-data missing <powershell> wrapper:\n%s", gotUserData)
			}
			if count := strings.Count(strings.ToLower(gotUserData), "</powershell>"); count != 1 {
				t.Fatalf("expected exactly one </powershell> tag, got %d:\n%s", count, gotUserData)
			}
			for _, bad := range tc.forbidden {
				if strings.Contains(strings.ToLower(gotUserData), strings.ToLower(bad)) {
					t.Fatalf("user-data must not contain %q:\n%s", bad, gotUserData)
				}
			}
			if !strings.Contains(gotUserData, "[System.IO.File]::WriteAllText($tsKeyFile, $tsKey, (New-Object System.Text.UTF8Encoding($false)))") ||
				!strings.Contains(gotUserData, `"--authkey=file:$tsKeyFile" --hostname=$tsHost --unattended`) {
				t.Fatalf("expected Base64-decoded temp-file variable invocation in user-data:\n%s", gotUserData)
			}
		})
	}
}

func makeDescribeResponse(instanceID, state, publicIP string) []byte {
	payload := map[string]any{
		"Reservations": []map[string]any{
			{
				"Instances": []map[string]any{
					{
						"InstanceId":        instanceID,
						"InstanceType":      "g4dn.xlarge",
						"PublicIpAddress":   publicIP,
						"InstanceLifecycle": "spot",
						"State":             map[string]any{"Name": state},
					},
				},
			},
		},
	}
	b, _ := json.Marshal(payload)
	return b
}

func TestStartInstanceWaitsUntilRunning(t *testing.T) {
	origInterval := startWaitInterval
	origTimeout := startWaitTimeout
	t.Cleanup(func() {
		startWaitInterval = origInterval
		startWaitTimeout = origTimeout
	})

	startWaitInterval = 5 * time.Millisecond
	startWaitTimeout = time.Second

	describeCalls := 0
	startCalls := 0
	states := []string{"stopped", "pending", "pending", "running"}

	stubExecAWS(t, func(ctx context.Context, region string, args ...string) ([]byte, error) {
		if len(args) >= 2 && args[0] == "ec2" && args[1] == "start-instances" {
			startCalls++
			return []byte(`{}`), nil
		}
		if len(args) >= 2 && args[0] == "ec2" && args[1] == "describe-instances" {
			idx := describeCalls
			if idx >= len(states) {
				idx = len(states) - 1
			}
			describeCalls++
			ip := ""
			if states[idx] == "running" {
				ip = "54.169.10.20"
			}
			return makeDescribeResponse("i-0123456789abcdef0", states[idx], ip), nil
		}
		return nil, errors.New("unexpected aws command")
	})

	if err := StartInstance(context.Background(), testAWSEnv(nil)); err != nil {
		t.Fatalf("StartInstance returned unexpected error: %v", err)
	}
	if startCalls != 1 {
		t.Fatalf("expected 1 start-instances call, got %d", startCalls)
	}
	if describeCalls != len(states) {
		t.Fatalf("expected %d describe-instances calls, got %d", len(states), describeCalls)
	}
}

func TestStartInstanceRespectsContextCancel(t *testing.T) {
	origInterval := startWaitInterval
	origTimeout := startWaitTimeout
	t.Cleanup(func() {
		startWaitInterval = origInterval
		startWaitTimeout = origTimeout
	})

	startWaitInterval = 50 * time.Millisecond
	startWaitTimeout = 5 * time.Second

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	describeCalls := 0
	stubExecAWS(t, func(callCtx context.Context, region string, args ...string) ([]byte, error) {
		if len(args) >= 2 && args[0] == "ec2" && args[1] == "start-instances" {
			return []byte(`{}`), nil
		}
		if len(args) >= 2 && args[0] == "ec2" && args[1] == "describe-instances" {
			describeCalls++
			if describeCalls == 2 {
				cancel()
			}
			return makeDescribeResponse("i-0123456789abcdef0", "pending", ""), nil
		}
		return nil, errors.New("unexpected aws command")
	})

	err := StartInstance(ctx, testAWSEnv(nil))
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
}

func TestStartInstanceTimesOutIfNeverRunning(t *testing.T) {
	origInterval := startWaitInterval
	origTimeout := startWaitTimeout
	t.Cleanup(func() {
		startWaitInterval = origInterval
		startWaitTimeout = origTimeout
	})

	startWaitInterval = 5 * time.Millisecond
	startWaitTimeout = 30 * time.Millisecond

	stubExecAWS(t, func(callCtx context.Context, region string, args ...string) ([]byte, error) {
		if len(args) >= 2 && args[0] == "ec2" && args[1] == "start-instances" {
			return []byte(`{}`), nil
		}
		if len(args) >= 2 && args[0] == "ec2" && args[1] == "describe-instances" {
			return makeDescribeResponse("i-0123456789abcdef0", "pending", ""), nil
		}
		return nil, errors.New("unexpected aws command")
	})

	err := StartInstance(context.Background(), testAWSEnv(nil))
	if err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("expected timeout error, got %v", err)
	}
}

type awsCall struct {
	region string
	args   []string
}

func stubAWS(t *testing.T, fn func(ctx context.Context, region string, args ...string) ([]byte, error)) {
	t.Helper()
	stubExecAWS(t, fn)

	origTimeout := volumeDetachTimeout
	origPoll := volumeDetachPollInterval

	volumeDetachTimeout = 40 * time.Millisecond
	volumeDetachPollInterval = 5 * time.Millisecond

	terminatedVolumesMu.Lock()
	terminatedVolumes = map[string][]string{}
	terminatedVolumesMu.Unlock()

	t.Cleanup(func() {
		volumeDetachTimeout = origTimeout
		volumeDetachPollInterval = origPoll
		terminatedVolumesMu.Lock()
		terminatedVolumes = map[string][]string{}
		terminatedVolumesMu.Unlock()
	})
}

func testAWSEnv(overrides map[string]string) *config.Env {
	vals := map[string]string{
		"AWS_REGION":        "ap-southeast-1",
		"AWS_INSTANCE_NAME": "cloudrig-box",
		"AWS_INSTANCE_TYPE": "g4dn.xlarge",
		"AWS_DISK_GB":       "80",
		"AWS_DISK_TYPE":     "gp3",
		"AWS_SPOT":          "1",
		"VM_OS_MODE":        "windows",
		"AWS_CUSTOM_AMI":    "ami-0123456789abcdef0",
	}
	for k, v := range overrides {
		vals[k] = v
	}
	return &config.Env{Values: vals}
}

func makeTestEnv(overrides map[string]string) *config.Env {
	vals := map[string]string{
		"AWS_REGION":        "ap-southeast-1",
		"AWS_INSTANCE_NAME": "cloudrig-box",
		"AWS_INSTANCE_TYPE": "g4dn.xlarge",
		"AWS_DISK_GB":       "80",
		"AWS_DISK_TYPE":     "gp3",
		"AWS_SPOT":          "1",
		"AWS_KEY_NAME":      "",
		"AWS_CUSTOM_AMI":    "",
		"VM_OS_MODE":        "linux",
		"SUNSHINE_USER":     "cloudrig",
		"SUNSHINE_PASS":     "Str0ng!TestPass#2026",
	}
	for k, v := range overrides {
		vals[k] = v
	}
	return &config.Env{Values: vals}
}

func findArgValue(args []string, flag string) (string, bool) {
	for i := 0; i+1 < len(args); i++ {
		if args[i] == flag {
			return args[i+1], true
		}
	}
	return "", false
}

func baseAWSEnv(overrides map[string]string) *config.Env {
	vals := map[string]string{
		"AWS_REGION":         "us-east-1",
		"AWS_INSTANCE_NAME":  "cloudrig-test",
		"AWS_INSTANCE_TYPE":  "g5.xlarge",
		"AWS_DISK_GB":        "80",
		"AWS_SPOT":           "1",
		"TAILSCALE_AUTH_KEY": "tskey-auth-secret-test",
		"TAILSCALE_HOSTNAME": "cloudrig-box",
		"SUNSHINE_USER":      "gamer",
		"SUNSHINE_PASS":      "supersecret",
	}
	for k, v := range overrides {
		vals[k] = v
	}
	return &config.Env{Values: vals}
}

func tagSpecsFromArgs(t *testing.T, args []string) []tagSpecification {
	t.Helper()
	raw, ok := findArgValue(args, "--tag-specifications")
	if !ok {
		t.Fatalf("missing --tag-specifications in args: %v", args)
	}
	var specs []tagSpecification
	if err := json.Unmarshal([]byte(raw), &specs); err != nil {
		t.Fatalf("unmarshal --tag-specifications %q: %v", raw, err)
	}
	return specs
}

func assertTagSpecsEqual(t *testing.T, got, want []tagSpecification) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("tag specifications length mismatch:\ngot:  %+v\nwant: %+v", got, want)
	}
	for i := range want {
		if got[i].ResourceType != want[i].ResourceType || !slices.Equal(got[i].Tags, want[i].Tags) {
			t.Fatalf("tag specification[%d] mismatch:\ngot:  %+v\nwant: %+v", i, got[i], want[i])
		}
	}
}

func TestCreateInstanceTagSpecificationsSpot(t *testing.T) {
	var calls []awsCall
	stubAWS(t, func(ctx context.Context, region string, args ...string) ([]byte, error) {
		calls = append(calls, awsCall{region: region, args: slices.Clone(args)})
		return []byte(`{}`), nil
	})

	env := testAWSEnv(map[string]string{"AWS_SPOT": "1"})
	if err := CreateInstance(context.Background(), env); err != nil {
		t.Fatalf("CreateInstance() error: %v", err)
	}
	var runArgs []string
	for _, call := range calls {
		if len(call.args) >= 2 && call.args[0] == "ec2" && call.args[1] == "run-instances" {
			runArgs = call.args
		}
	}
	if runArgs == nil {
		t.Fatalf("expected ec2 run-instances call, got %+v", calls)
	}
	args := runArgs

	wantTags := []ec2Tag{
		{Key: "Name", Value: "cloudrig-box"},
		{Key: "ManagedBy", Value: "cloudrig-slint"},
	}
	wantSpecs := []tagSpecification{
		{ResourceType: "instance", Tags: wantTags},
		{ResourceType: "volume", Tags: wantTags},
		{ResourceType: "spot-instances-request", Tags: wantTags},
	}
	gotSpecs := tagSpecsFromArgs(t, args)
	assertTagSpecsEqual(t, gotSpecs, wantSpecs)

	marketIdx := slices.Index(args, "--instance-market-options")
	if marketIdx < 0 || marketIdx+1 >= len(args) {
		t.Fatalf("expected --instance-market-options in args: %v", args)
	}
	marketOpts := args[marketIdx+1]
	if !strings.Contains(marketOpts, `"SpotInstanceType":"persistent"`) || !strings.Contains(marketOpts, `"InstanceInterruptionBehavior":"stop"`) {
		t.Fatalf("expected persistent spot with stop interruption behavior, got %s", marketOpts)
	}
}

func TestCreateInstanceTagSpecificationsOnDemand(t *testing.T) {
	var calls []awsCall
	stubAWS(t, func(ctx context.Context, region string, args ...string) ([]byte, error) {
		calls = append(calls, awsCall{region: region, args: slices.Clone(args)})
		return []byte(`{}`), nil
	})

	env := testAWSEnv(map[string]string{"AWS_SPOT": "0"})
	if err := CreateInstance(context.Background(), env); err != nil {
		t.Fatalf("CreateInstance() error: %v", err)
	}
	var runArgs []string
	for _, call := range calls {
		if len(call.args) >= 2 && call.args[0] == "ec2" && call.args[1] == "run-instances" {
			runArgs = call.args
		}
	}
	if runArgs == nil {
		t.Fatalf("expected ec2 run-instances call, got %+v", calls)
	}
	args := runArgs

	wantTags := []ec2Tag{
		{Key: "Name", Value: "cloudrig-box"},
		{Key: "ManagedBy", Value: "cloudrig-slint"},
	}
	wantSpecs := []tagSpecification{
		{ResourceType: "instance", Tags: wantTags},
		{ResourceType: "volume", Tags: wantTags},
	}
	gotSpecs := tagSpecsFromArgs(t, args)
	assertTagSpecsEqual(t, gotSpecs, wantSpecs)
	if slices.Contains(args, "--instance-market-options") {
		t.Fatalf("did not expect --instance-market-options for On-Demand instance: %v", args)
	}
}

func TestGetStatusDecodesSpotRequestAndVolumes(t *testing.T) {
	stubAWS(t, func(ctx context.Context, region string, args ...string) ([]byte, error) {
		return []byte(`{
			"Reservations": [{
				"Instances": [{
					"InstanceId": "i-0abc1234",
					"InstanceType": "g4dn.xlarge",
					"PublicIpAddress": "203.0.113.10",
					"InstanceLifecycle": "spot",
					"SpotInstanceRequestId": "sir-98765432",
					"State": {"Name": "running"},
					"BlockDeviceMappings": [
						{"DeviceName": "/dev/sda1", "Ebs": {"VolumeId": "vol-11111111"}},
						{"DeviceName": "/dev/sdb", "Ebs": {"VolumeId": "vol-22222222"}},
						{"DeviceName": "/dev/sdc", "Ebs": {"VolumeId": "vol-11111111"}}
					]
				}]
			}]
		}`), nil
	})

	st, err := GetStatus(context.Background(), testAWSEnv(nil))
	if err != nil {
		t.Fatalf("GetStatus() error: %v", err)
	}
	if !st.Exists || st.InstanceID != "i-0abc1234" || !st.Spot {
		t.Fatalf("unexpected status: %+v", st)
	}
	if st.SpotInstanceRequestID != "sir-98765432" {
		t.Fatalf("SpotInstanceRequestID = %q, want sir-98765432", st.SpotInstanceRequestID)
	}
	wantVols := []string{"vol-11111111", "vol-22222222"}
	if !slices.Equal(st.VolumeIDs, wantVols) {
		t.Fatalf("VolumeIDs = %v, want %v", st.VolumeIDs, wantVols)
	}
}

func TestDeleteInstanceSpotCancelsBeforeTerminate(t *testing.T) {
	var order []string
	stubAWS(t, func(ctx context.Context, region string, args ...string) ([]byte, error) {
		if len(args) >= 2 {
			order = append(order, args[0]+" "+args[1])
		}
		switch {
		case len(args) >= 2 && args[1] == "describe-instances":
			return []byte(`{
				"Reservations": [{
					"Instances": [{
						"InstanceId": "i-0123456789abcdef1",
						"InstanceLifecycle": "spot",
						"SpotInstanceRequestId": "sir-spot001",
						"State": {"Name": "running"},
						"BlockDeviceMappings": [{"Ebs": {"VolumeId": "vol-0123456789abcdef1"}}]
					}]
				}]
			}`), nil
		case len(args) >= 2 && args[1] == "cancel-spot-instance-requests":
			if !slices.Contains(args, "sir-spot001") {
				t.Fatalf("expected sir-spot001 in cancel args, got %v", args)
			}
			return []byte(`{}`), nil
		case len(args) >= 2 && args[1] == "terminate-instances":
			if !slices.Contains(args, "i-0123456789abcdef1") {
				t.Fatalf("expected i-0123456789abcdef1 in terminate args, got %v", args)
			}
			return []byte(`{}`), nil
		case len(args) >= 2 && args[0] == "scheduler" && args[1] == "delete-schedule":
			return []byte(`{}`), nil
		default:
			t.Fatalf("unexpected AWS command: %v", args)
			return nil, nil
		}
	})

	if err := DeleteInstance(context.Background(), testAWSEnv(nil)); err != nil {
		t.Fatalf("DeleteInstance() error: %v", err)
	}
	wantOrder := []string{
		"ec2 describe-instances",
		"ec2 cancel-spot-instance-requests",
		"ec2 terminate-instances",
		"scheduler delete-schedule",
	}
	if !slices.Equal(order, wantOrder) {
		t.Fatalf("command order mismatch:\ngot:  %v\nwant: %v", order, wantOrder)
	}
}

func TestDeleteInstanceSpotCancelFailureSkipsTerminate(t *testing.T) {
	var calledTerminate bool
	stubAWS(t, func(ctx context.Context, region string, args ...string) ([]byte, error) {
		switch {
		case len(args) >= 2 && args[1] == "describe-instances":
			return []byte(`{
				"Reservations": [{
					"Instances": [{
						"InstanceId": "i-0123456789abcdef2",
						"InstanceLifecycle": "spot",
						"SpotInstanceRequestId": "sir-spot002",
						"State": {"Name": "running"}
					}]
				}]
			}`), nil
		case len(args) >= 2 && args[1] == "cancel-spot-instance-requests":
			return nil, errors.New("AccessDenied: cannot cancel spot request")
		case len(args) >= 2 && args[1] == "terminate-instances":
			calledTerminate = true
			return []byte(`{}`), nil
		default:
			t.Fatalf("unexpected AWS command: %v", args)
			return nil, nil
		}
	})

	err := DeleteInstance(context.Background(), testAWSEnv(nil))
	if err == nil {
		t.Fatal("expected error when cancel-spot-instance-requests fails, got nil")
	}
	if !strings.Contains(err.Error(), "sir-spot002") {
		t.Fatalf("expected error to mention spot request ID, got: %v", err)
	}
	if calledTerminate {
		t.Fatal("terminate-instances must not be called when cancel-spot-instance-requests fails")
	}
}

func TestDeleteInstanceOnDemandSkipsSpotCancel(t *testing.T) {
	var order []string
	stubAWS(t, func(ctx context.Context, region string, args ...string) ([]byte, error) {
		if len(args) >= 2 {
			order = append(order, args[0]+" "+args[1])
		}
		switch {
		case len(args) >= 2 && args[1] == "describe-instances":
			return []byte(`{
				"Reservations": [{
					"Instances": [{
						"InstanceId": "i-0123456789abcdef3",
						"State": {"Name": "stopped"}
					}]
				}]
			}`), nil
		case len(args) >= 2 && args[1] == "terminate-instances":
			return []byte(`{}`), nil
		case len(args) >= 2 && args[0] == "scheduler" && args[1] == "delete-schedule":
			return []byte(`{}`), nil
		default:
			t.Fatalf("unexpected AWS command: %v", args)
			return nil, nil
		}
	})

	if err := DeleteInstance(context.Background(), testAWSEnv(map[string]string{"AWS_SPOT": "0"})); err != nil {
		t.Fatalf("DeleteInstance() error: %v", err)
	}
	wantOrder := []string{
		"ec2 describe-instances",
		"ec2 terminate-instances",
		"scheduler delete-schedule",
	}
	if !slices.Equal(order, wantOrder) {
		t.Fatalf("command order mismatch:\ngot:  %v\nwant: %v", order, wantOrder)
	}
}

func TestDeleteRelatedVolumesLegacyAndTagged(t *testing.T) {
	const (
		volLegacyUntagged = "vol-0000000000000001"
		volAutoDeleted    = "vol-0000000000000002"
		volTaggedShared   = "vol-0000000000000003"
		volTaggedOrphan   = "vol-0000000000000004"
	)

	legacyPolls := 0
	var deletedIDs []string

	stubAWS(t, func(ctx context.Context, region string, args ...string) ([]byte, error) {
		switch {
		case len(args) >= 2 && args[1] == "describe-instances":
			return []byte(`{
				"Reservations": [{
					"Instances": [{
						"InstanceId": "i-0123456789abcdef4",
						"InstanceLifecycle": "spot",
						"SpotInstanceRequestId": "sir-legacy001",
						"State": {"Name": "running"},
						"BlockDeviceMappings": [
							{"Ebs": {"VolumeId": "` + volLegacyUntagged + `"}},
							{"Ebs": {"VolumeId": "` + volAutoDeleted + `"}},
							{"Ebs": {"VolumeId": "` + volTaggedShared + `"}}
						]
					}]
				}]
			}`), nil
		case len(args) >= 2 && args[1] == "cancel-spot-instance-requests":
			return []byte(`{}`), nil
		case len(args) >= 2 && args[1] == "terminate-instances":
			return []byte(`{}`), nil
		case len(args) >= 2 && args[0] == "scheduler" && args[1] == "delete-schedule":
			return []byte(`{}`), nil
		case len(args) >= 2 && args[1] == "describe-volumes" && slices.Contains(args, "--volume-ids"):
			volID := args[slices.Index(args, "--volume-ids")+1]
			switch volID {
			case volLegacyUntagged:
				legacyPolls++
				if legacyPolls == 1 {
					return []byte(`{"Volumes":[{"VolumeId":"` + volLegacyUntagged + `","State":"in-use"}]}`), nil
				}
				return []byte(`{"Volumes":[{"VolumeId":"` + volLegacyUntagged + `","State":"available"}]}`), nil
			case volAutoDeleted:
				return nil, errors.New("An error occurred (InvalidVolume.NotFound) when calling the DescribeVolumes operation")
			case volTaggedShared:
				return []byte(`{"Volumes":[{"VolumeId":"` + volTaggedShared + `","State":"available"}]}`), nil
			default:
				t.Fatalf("unexpected volume poll: %s", volID)
				return nil, nil
			}
		case len(args) >= 2 && args[1] == "describe-volumes" && slices.Contains(args, "--filters"):
			rawFilters, ok := findArgValue(args, "--filters")
			if !ok {
				t.Fatalf("missing --filters value in %v", args)
			}
			var gotFilters []ec2Filter
			if err := json.Unmarshal([]byte(rawFilters), &gotFilters); err != nil {
				t.Fatalf("unmarshal --filters %q: %v", rawFilters, err)
			}
			hasManagedBy := false
			for _, f := range gotFilters {
				if f.Name == "tag:ManagedBy" && slices.Equal(f.Values, []string{"cloudrig-slint"}) {
					hasManagedBy = true
				}
			}
			if !hasManagedBy {
				t.Fatalf("expected ManagedBy=cloudrig-slint JSON filter, got %+v", gotFilters)
			}
			return []byte(`{"Volumes":[{"VolumeId":"` + volTaggedShared + `"},{"VolumeId":"` + volTaggedOrphan + `"}]}`), nil
		case len(args) >= 2 && args[1] == "delete-volume":
			volID := args[slices.Index(args, "--volume-id")+1]
			deletedIDs = append(deletedIDs, volID)
			return []byte(`{}`), nil
		default:
			t.Fatalf("unexpected AWS command: %v", args)
			return nil, nil
		}
	})

	env := testAWSEnv(nil)
	if err := DeleteInstance(context.Background(), env); err != nil {
		t.Fatalf("DeleteInstance() error: %v", err)
	}
	n, err := DeleteRelatedVolumes(context.Background(), env)
	if err != nil {
		t.Fatalf("DeleteRelatedVolumes() error: %v", err)
	}
	if n != 3 {
		t.Fatalf("deleted count = %d, want 3", n)
	}
	wantDeleted := []string{volTaggedShared, volLegacyUntagged, volTaggedOrphan}
	if !slices.Equal(deletedIDs, wantDeleted) {
		t.Fatalf("deleted volume IDs = %v, want %v", deletedIDs, wantDeleted)
	}
	if legacyPolls < 2 {
		t.Fatalf("expected legacy volume to be polled until detached, got %d polls", legacyPolls)
	}
}

func TestDeleteRelatedVolumesDetachTimeoutAndDeleteError(t *testing.T) {
	const (
		volStuck = "vol-00000000000000a1"
		volOK    = "vol-00000000000000a2"
		volFail  = "vol-00000000000000a3"
	)

	stubAWS(t, func(ctx context.Context, region string, args ...string) ([]byte, error) {
		switch {
		case len(args) >= 2 && args[1] == "describe-volumes" && slices.Contains(args, "--volume-ids"):
			return []byte(`{"Volumes":[{"VolumeId":"` + volStuck + `","State":"in-use"}]}`), nil
		case len(args) >= 2 && args[1] == "describe-volumes" && slices.Contains(args, "--filters"):
			return []byte(`{"Volumes":[{"VolumeId":"` + volOK + `"},{"VolumeId":"` + volFail + `"}]}`), nil
		case len(args) >= 2 && args[1] == "delete-volume":
			volID := args[slices.Index(args, "--volume-id")+1]
			if volID == volFail {
				return nil, errors.New("UnauthorizedOperation")
			}
			return []byte(`{}`), nil
		default:
			t.Fatalf("unexpected AWS command: %v", args)
			return nil, nil
		}
	})

	n, err := DeleteRelatedVolumes(context.Background(), testAWSEnv(nil), volStuck)
	if n != 1 {
		t.Fatalf("deleted count = %d, want 1", n)
	}
	if err == nil {
		t.Fatal("expected error for detach timeout and delete-volume failure, got nil")
	}
	if !strings.Contains(err.Error(), volStuck) {
		t.Fatalf("expected timeout error mentioning %s, got: %v", volStuck, err)
	}
	if !strings.Contains(err.Error(), volFail) {
		t.Fatalf("expected delete error mentioning %s, got: %v", volFail, err)
	}
}

func TestCreateInstanceRejectsMalformedInputsBeforeExec(t *testing.T) {
	var calls [][]string
	stubExecAWS(t, func(_ context.Context, _ string, args ...string) ([]byte, error) {
		calls = append(calls, slices.Clone(args))
		return []byte(`{}`), nil
	})

	cases := []struct {
		name      string
		overrides map[string]string
	}{
		{
			name:      "json quote injection in AWS_DISK_TYPE",
			overrides: map[string]string{"AWS_DISK_TYPE": `gp3","SnapshotId":"snap-test`},
		},
		{
			name:      "leading dash in AWS_REGION",
			overrides: map[string]string{"AWS_REGION": "--endpoint-url"},
		},
		{
			name:      "leading dash in AWS_INSTANCE_TYPE",
			overrides: map[string]string{"AWS_INSTANCE_TYPE": "--dry-run"},
		},
		{
			name:      "leading dash in AWS_KEY_NAME",
			overrides: map[string]string{"AWS_KEY_NAME": "--key"},
		},
		{
			name:      "leading dash in AWS_INSTANCE_NAME",
			overrides: map[string]string{"AWS_INSTANCE_NAME": "--dry-run"},
		},
		{
			name: "malformed AWS_CUSTOM_AMI in windows mode",
			overrides: map[string]string{
				"VM_OS_MODE":     "windows",
				"AWS_CUSTOM_AMI": "--image-id",
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := makeTestEnv(tc.overrides)
			if err := CreateInstance(context.Background(), env); err == nil {
				t.Fatalf("expected error for %s, got nil", tc.name)
			}
		})
	}

	if len(calls) > 0 {
		t.Fatalf("expected aws CLI never to be executed, got calls: %v", calls)
	}
}

func TestCreateInstanceAndGetStatusUseSafeJSONEncoding(t *testing.T) {
	var calls [][]string
	stubExecAWS(t, func(_ context.Context, _ string, args ...string) ([]byte, error) {
		calls = append(calls, slices.Clone(args))
		if len(args) >= 2 && args[1] == "get-parameter" {
			return []byte("ami-0123456789abcdef0\n"), nil
		}
		if len(args) >= 2 && args[1] == "describe-instances" {
			return []byte(`{"Reservations":[]}`), nil
		}
		return []byte(`{}`), nil
	})

	// Shorthand delimiters in AWS_INSTANCE_NAME must be safely JSON-encoded, not parsed as shorthand.
	injectedName := "box},{Key=Injected,Value=1"
	env := makeTestEnv(map[string]string{
		"AWS_INSTANCE_NAME": injectedName,
		"AWS_DISK_TYPE":     "gp3",
	})

	if err := CreateInstance(context.Background(), env); err != nil {
		t.Fatalf("CreateInstance failed: %v", err)
	}
	if _, err := GetStatus(context.Background(), env); err != nil {
		t.Fatalf("GetStatus failed: %v", err)
	}

	var allArgs []string
	for _, c := range calls {
		allArgs = append(allArgs, c...)
	}
	joined := strings.Join(allArgs, "\n")

	if strings.Contains(joined, "{Key=Injected,Value=1}") {
		t.Fatalf("shorthand tag injection reproduced in aws argv:\n%s", joined)
	}
	if strings.Contains(joined, "ResourceType=instance") {
		t.Fatalf("expected JSON encoding for --tag-specifications, got shorthand:\n%s", joined)
	}
	if strings.Contains(joined, "Name=tag:Name,Values=") {
		t.Fatalf("expected JSON encoding for --filters, got shorthand:\n%s", joined)
	}

	// Verify the marshaled JSON arguments parse cleanly back to the exact expected structures.
	commonTags := []ec2Tag{
		{Key: "Name", Value: injectedName},
		{Key: "ManagedBy", Value: "cloudrig-slint"},
	}
	expectedTags, _ := json.Marshal([]tagSpecification{
		{ResourceType: "instance", Tags: commonTags},
		{ResourceType: "volume", Tags: commonTags},
		{ResourceType: "spot-instances-request", Tags: commonTags},
	})
	if !slices.Contains(allArgs, string(expectedTags)) {
		t.Fatalf("expected JSON tag specification %s in args:\n%s", string(expectedTags), joined)
	}

	expectedBlockDev, _ := json.Marshal([]blockDeviceMapping{
		{
			DeviceName: "/dev/sda1",
			Ebs: ebsBlockDevice{
				VolumeSize:          80,
				VolumeType:          "gp3",
				DeleteOnTermination: true,
			},
		},
	})
	if !slices.Contains(allArgs, string(expectedBlockDev)) {
		t.Fatalf("expected JSON block device mapping %s in args:\n%s", string(expectedBlockDev), joined)
	}

	expectedFilters, _ := json.Marshal([]ec2Filter{
		{Name: "tag:Name", Values: []string{injectedName}},
		{Name: "instance-state-name", Values: []string{"pending", "running", "stopping", "stopped"}},
	})
	if !slices.Contains(allArgs, string(expectedFilters)) {
		t.Fatalf("expected JSON filters %s in args:\n%s", string(expectedFilters), joined)
	}
}

func TestStopInstanceByIDValidation(t *testing.T) {
	var calls [][]string
	stubExecAWS(t, func(_ context.Context, _ string, args ...string) ([]byte, error) {
		calls = append(calls, slices.Clone(args))
		return []byte(`{}`), nil
	})

	for _, badID := range []string{"", "--dry-run", "-i", "i-123", "i-ZZZZZZZZ", "i-0123456789abcdef0 --dry-run"} {
		if err := StopInstanceByID(context.Background(), "ap-southeast-1", badID); err == nil {
			t.Errorf("expected StopInstanceByID to reject %q", badID)
		}
	}
	if len(calls) > 0 {
		t.Fatalf("expected aws CLI not to run on invalid IDs, got: %v", calls)
	}

	if err := StopInstanceByID(context.Background(), "ap-southeast-1", "i-0123456789abcdef0"); err != nil {
		t.Fatalf("expected valid instance ID to succeed, got: %v", err)
	}
	want := []string{"ec2", "stop-instances", "--instance-ids", "i-0123456789abcdef0"}
	if len(calls) != 1 || !slices.Equal(calls[0], want) {
		t.Fatalf("unexpected aws stop args: got %v, want %v", calls, want)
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
		_ = os.Remove(awsSpotCachePath("ap-southeast-1"))
		t.Cleanup(func() {
			_ = os.Remove(awsSpotCachePath("ap-southeast-1"))
		})
		stubExecAWS(t, func(_ context.Context, region string, args ...string) ([]byte, error) {
			if region != "ap-southeast-1" {
				t.Fatalf("unexpected region %q", region)
			}
			if len(args) < 2 || args[0] != "ec2" {
				t.Fatalf("unexpected args %v", args)
			}
			switch args[1] {
			case "describe-instances":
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
			case "describe-spot-price-history":
				return []byte(`{
					"SpotPriceHistory": [{
						"InstanceType": "g4dn.xlarge",
						"SpotPrice": "0.19"
					}]
				}`), nil
			default:
				t.Fatalf("unexpected args %v", args)
				return nil, nil
			}
		})

		st, err := GetStatus(context.Background(), env)
		if err != nil {
			t.Fatalf("GetStatus failed: %v", err)
		}
		if !st.Exists || !st.Spot || st.Status != "RUNNING" || st.InstanceID != "i-0abc1234567890def" || st.MachineType != "g4dn.xlarge" || st.ExternalIP != "198.51.100.10" || st.EstHourlyUSD != 0.19 {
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
	started := false
	stubExecAWS(t, func(_ context.Context, _ string, args ...string) ([]byte, error) {
		calls = append(calls, strings.Join(args, " "))
		if len(args) >= 2 && args[1] == "start-instances" {
			started = true
			return []byte(`{}`), nil
		}
		if len(args) >= 2 && args[1] == "describe-instances" {
			state := "stopped"
			if started {
				state = "running"
			}
			return []byte(`{"Reservations":[{"Instances":[{"InstanceId":"i-0123456789abcdef0","State":{"Name":"` + state + `"}}]}]}`), nil
		}
		if len(args) >= 2 && args[1] == "describe-volumes" {
			return []byte(`{"Volumes":[{"VolumeId":"vol-0123456789abcdef0"},{"VolumeId":"vol-0123456789abcdef1"}]}`), nil
		}
		return []byte(`{}`), nil
	})

	if err := StopInstanceByID(context.Background(), "ap-southeast-1", "i-0123456789abcdef0"); err != nil {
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

func TestCreateInstanceUserDataTempFile(t *testing.T) {
	tests := []struct {
		name           string
		overrides      map[string]string
		wantSSM        bool
		wantAMI        string
		wantScriptFunc func(t *testing.T, env *config.Env) string
		wantPrefix     string
	}{
		{
			name: "linux mode passes raw startup script via file://",
			overrides: map[string]string{
				"VM_OS_MODE": "linux",
			},
			wantSSM: true,
			wantAMI: "ami-0123456789abcdef0",
			wantScriptFunc: func(t *testing.T, env *config.Env) string {
				t.Helper()
				s, err := gcp.BuildStartupScript(env)
				if err != nil {
					t.Fatalf("BuildStartupScript: %v", err)
				}
				return s
			},
			wantPrefix: "#!/usr/bin/env bash\n",
		},
		{
			name: "windows reinstall mode passes raw reinstall script via file://",
			overrides: map[string]string{
				"VM_OS_MODE":     "windows",
				"AWS_CUSTOM_AMI": "",
			},
			wantSSM: true,
			wantAMI: "ami-0123456789abcdef0",
			wantScriptFunc: func(t *testing.T, env *config.Env) string {
				t.Helper()
				s, err := buildWindowsUserData(env, "")
				if err != nil {
					t.Fatalf("buildWindowsUserData: %v", err)
				}
				return s
			},
			wantPrefix: "#!/usr/bin/env bash\n",
		},
		{
			name: "custom windows AMI mode passes raw powershell script via file://",
			overrides: map[string]string{
				"VM_OS_MODE":     "windows",
				"AWS_CUSTOM_AMI": "ami-abcdef01234567890",
			},
			wantSSM: false,
			wantAMI: "ami-abcdef01234567890",
			wantScriptFunc: func(_ *testing.T, env *config.Env) string {
				return "<powershell>\n" + gcp.BuildWindowsBootScript(env) + "</powershell>\n"
			},
			wantPrefix: "<powershell>\n",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			env := baseAWSEnv(tc.overrides)
			wantScript := tc.wantScriptFunc(t, env)

			var (
				ssmCalls    int
				runCalls    int
				tmpFilePath string
				gotContent  string
				gotAMI      string
			)

			stubExecAWS(t, func(_ context.Context, region string, args ...string) ([]byte, error) {
				if region != "us-east-1" {
					t.Errorf("region = %q, want us-east-1", region)
				}
				if len(args) >= 2 && args[0] == "ec2" && args[1] == "describe-instances" {
					return []byte(`{"Reservations":[]}`), nil
				}
				if len(args) >= 2 && args[0] == "ec2" && args[1] == "describe-instance-type-offerings" {
					return []byte(`{"InstanceTypeOfferings":[]}`), nil
				}
				if len(args) >= 2 && args[0] == "ssm" && args[1] == "get-parameter" {
					ssmCalls++
					return []byte("ami-0123456789abcdef0\n"), nil
				}
				if len(args) >= 2 && args[0] == "ec2" && args[1] == "run-instances" {
					runCalls++
					gotAMI, _ = findArgValue(args, "--image-id")
					udArg, ok := findArgValue(args, "--user-data")
					if !ok {
						t.Fatalf("missing --user-data argument in %v", args)
					}
					if !strings.HasPrefix(udArg, "file://") {
						t.Fatalf("--user-data = %q, want file:// prefix", udArg)
					}
					// Ensure secrets do not appear in CLI arguments.
					joined := strings.Join(args, " ")
					if strings.Contains(joined, "tskey-auth-secret-test") || strings.Contains(joined, "supersecret") {
						t.Fatalf("secrets leaked into AWS CLI arguments: %s", joined)
					}

					tmpFilePath = strings.TrimPrefix(udArg, "file://")
					if runtime.GOOS != "windows" {
						info, err := os.Stat(tmpFilePath)
						if err != nil {
							t.Fatalf("stat temp user-data file %q: %v", tmpFilePath, err)
						}
						if perm := info.Mode().Perm(); perm != 0o600 {
							t.Fatalf("temp user-data file perm = %04o, want 0600", perm)
						}
					}
					raw, err := os.ReadFile(tmpFilePath)
					if err != nil {
						t.Fatalf("read temp user-data file %q: %v", tmpFilePath, err)
					}
					gotContent = string(raw)
					return []byte(`{"Instances":[{"InstanceId":"i-12345"}]}`), nil
				}
				t.Fatalf("unexpected runAWS call: %v", args)
				return nil, nil
			})

			if err := CreateInstance(context.Background(), env); err != nil {
				t.Fatalf("CreateInstance returned unexpected error: %v", err)
			}

			if tc.wantSSM && ssmCalls != 1 {
				t.Fatalf("ssm calls = %d, want 1", ssmCalls)
			}
			if !tc.wantSSM && ssmCalls != 0 {
				t.Fatalf("ssm calls = %d, want 0", ssmCalls)
			}
			if runCalls != 1 {
				t.Fatalf("ec2 run-instances calls = %d, want 1", runCalls)
			}
			if gotAMI != tc.wantAMI {
				t.Fatalf("--image-id = %q, want %q", gotAMI, tc.wantAMI)
			}
			if !strings.HasPrefix(gotContent, tc.wantPrefix) {
				t.Fatalf("user-data content does not start with raw prefix %q: got %q", tc.wantPrefix, gotContent[:min(40, len(gotContent))])
			}
			if gotContent != wantScript {
				t.Fatalf("user-data content mismatch (got %d bytes, want %d bytes)", len(gotContent), len(wantScript))
			}
			if len(gotContent) > maxUserDataBytes {
				t.Fatalf("user-data content is %d bytes, exceeds max %d", len(gotContent), maxUserDataBytes)
			}

			if _, err := os.Stat(tmpFilePath); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("expected temp file %q to be removed after CreateInstance, stat err = %v", tmpFilePath, err)
			}
		})
	}
}

func TestCreateInstanceRejectsOversizedUserData(t *testing.T) {
	env := baseAWSEnv(map[string]string{
		"VM_OS_MODE":         "windows",
		"AWS_CUSTOM_AMI":     "ami-abcdef01234567890",
		"TAILSCALE_AUTH_KEY": strings.Repeat("a", maxUserDataBytes+1),
	})

	runCalled := false
	stubExecAWS(t, func(_ context.Context, _ string, _ ...string) ([]byte, error) {
		runCalled = true
		return nil, nil
	})

	err := CreateInstance(context.Background(), env)
	if err == nil {
		t.Fatalf("expected error for oversized user-data, got nil")
	}
	if !strings.Contains(err.Error(), "16384") {
		t.Fatalf("expected error to mention 16384-byte limit, got: %v", err)
	}
	if runCalled {
		t.Fatalf("runAWS should not be called when user-data exceeds limit")
	}
}

func TestCreateInstanceRemovesTempFileOnRunAWSError(t *testing.T) {
	env := baseAWSEnv(map[string]string{
		"VM_OS_MODE":     "windows",
		"AWS_CUSTOM_AMI": "ami-abcdef01234567890",
	})

	var tmpFilePath string
	stubExecAWS(t, func(_ context.Context, _ string, args ...string) ([]byte, error) {
		if len(args) >= 2 && args[0] == "ec2" && args[1] == "describe-instances" {
			return []byte(`{"Reservations":[]}`), nil
		}
		if len(args) >= 2 && args[0] == "ec2" && args[1] == "describe-instance-type-offerings" {
			return []byte(`{"InstanceTypeOfferings":[]}`), nil
		}
		udArg, ok := findArgValue(args, "--user-data")
		if !ok {
			t.Fatalf("missing --user-data argument")
		}
		tmpFilePath = strings.TrimPrefix(udArg, "file://")
		if _, err := os.Stat(tmpFilePath); err != nil {
			t.Fatalf("expected temp file to exist during runAWS, err = %v", err)
		}
		return nil, errors.New("simulated aws failure")
	})

	err := CreateInstance(context.Background(), env)
	if err == nil || !strings.Contains(err.Error(), "simulated aws failure") {
		t.Fatalf("expected simulated aws failure, got: %v", err)
	}
	if _, err := os.Stat(tmpFilePath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected temp file %q to be removed on error, stat err = %v", tmpFilePath, err)
	}
}

func TestRedactAWSArgs(t *testing.T) {
	orig := []string{
		"ec2", "run-instances",
		"--image-id", "ami-123",
		"--user-data", "file:///tmp/secret-userdata",
		"--tag-specifications", "ResourceType=instance",
	}
	got := redactAWSArgs(orig)
	if got[5] != "<redacted>" {
		t.Fatalf("expected --user-data value to be redacted, got %q", got[5])
	}
	if orig[5] != "file:///tmp/secret-userdata" {
		t.Fatalf("redactAWSArgs mutated original slice: %v", orig)
	}
	if got[3] != "ami-123" || got[7] != "ResourceType=instance" {
		t.Fatalf("unexpected modification to non-user-data args: %v", got)
	}

	inline := []string{"ec2", "run-instances", "--user-data=secret-inline-payload"}
	gotInline := redactAWSArgs(inline)
	if gotInline[2] != "--user-data=<redacted>" {
		t.Fatalf("expected inline --user-data= value to be redacted, got %q", gotInline[2])
	}
	if inline[2] != "--user-data=secret-inline-payload" {
		t.Fatalf("redactAWSArgs mutated original inline slice: %v", inline)
	}
}
