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
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/skyzea1/cloudrig-slint/internal/config"
	"github.com/skyzea1/cloudrig-slint/internal/gcp"
)

func mockDescribePayload(instanceID, state, publicIP string) []byte {
	payload := map[string]any{
		"Reservations": []any{
			map[string]any{
				"Instances": []any{
					map[string]any{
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

func testStartAWSEnv(t *testing.T) *config.Env {
	t.Helper()
	env := config.Load(t.TempDir() + "/.env")
	_ = env.Set("AWS_REGION", "ap-southeast-1")
	_ = env.Set("AWS_INSTANCE_NAME", "cloudrig-box")
	return env
}

func TestStartInstanceWaitsForRunning(t *testing.T) {
	origRunner := runAWSFunc
	origDelay := startPollDelay
	t.Cleanup(func() {
		runAWSFunc = origRunner
		startPollDelay = origDelay
	})
	startPollDelay = 5 * time.Millisecond

	states := []struct {
		state string
		ip    string
	}{
		{"stopped", ""},
		{"pending", ""},
		{"pending", ""},
		{"running", "54.169.42.18"},
	}
	describeCalls := 0
	startCalls := 0

	runAWSFunc = func(ctx context.Context, region string, args ...string) ([]byte, error) {
		if len(args) >= 2 && args[1] == "start-instances" {
			startCalls++
			return []byte(`{}`), nil
		}
		if len(args) >= 2 && args[1] == "describe-instances" {
			idx := describeCalls
			if idx >= len(states) {
				idx = len(states) - 1
			}
			describeCalls++
			return mockDescribePayload("i-0123456789abcdef0", states[idx].state, states[idx].ip), nil
		}
		if len(args) >= 2 && (args[1] == "create-tags" || args[1] == "modify-instance-metadata-options" || args[1] == "modify-instance-attribute") {
			return []byte(`{}`), nil
		}
		if len(args) >= 2 && args[1] == "describe-spot-price-history" {
			return []byte(`{"SpotPriceHistory":[]}`), nil
		}
		t.Fatalf("unexpected aws args: %v", args)
		return nil, nil
	}

	env := testStartAWSEnv(t)
	if err := StartInstance(context.Background(), env); err != nil {
		t.Fatalf("StartInstance() returned error: %v", err)
	}
	if startCalls != 1 {
		t.Fatalf("expected 1 start-instances call, got %d", startCalls)
	}
	if describeCalls != 4 {
		t.Fatalf("expected 4 describe-instances calls (1 initial + 3 polls), got %d", describeCalls)
	}
}

func TestWaitUntilRunningHonorsContextCancel(t *testing.T) {
	origRunner := runAWSFunc
	origDelay := startPollDelay
	t.Cleanup(func() {
		runAWSFunc = origRunner
		startPollDelay = origDelay
	})
	startPollDelay = 50 * time.Millisecond

	runAWSFunc = func(ctx context.Context, region string, args ...string) ([]byte, error) {
		return mockDescribePayload("i-0123456789abcdef0", "pending", ""), nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()

	env := testStartAWSEnv(t)
	_, err := WaitUntilRunning(ctx, env)
	if err == nil {
		t.Fatal("expected error on context deadline, got nil")
	}
	if !strings.Contains(err.Error(), "timed out waiting for AWS instance") {
		t.Fatalf("unexpected error message: %v", err)
	}
}

func TestWaitUntilRunningFailsOnTerminated(t *testing.T) {
	origRunner := runAWSFunc
	origDelay := startPollDelay
	t.Cleanup(func() {
		runAWSFunc = origRunner
		startPollDelay = origDelay
	})
	startPollDelay = 5 * time.Millisecond

	runAWSFunc = func(ctx context.Context, region string, args ...string) ([]byte, error) {
		return mockDescribePayload("i-0123456789abcdef0", "terminated", ""), nil
	}

	env := testStartAWSEnv(t)
	_, err := WaitUntilRunning(context.Background(), env)
	if err == nil {
		t.Fatal("expected error for terminated instance, got nil")
	}
	if !strings.Contains(err.Error(), "TERMINATED") {
		t.Fatalf("expected TERMINATED in error, got: %v", err)
	}
}

func TestStartInstanceByIDWaitsForRunningAndReadsNameTag(t *testing.T) {
	origRunner := runAWSFunc
	origDelay := startPollDelay
	t.Cleanup(func() {
		runAWSFunc = origRunner
		startPollDelay = origDelay
	})
	startPollDelay = 5 * time.Millisecond

	describeCalls := 0
	startCalls := 0
	runAWSFunc = func(ctx context.Context, region string, args ...string) ([]byte, error) {
		if len(args) >= 2 && args[1] == "start-instances" {
			startCalls++
			return []byte(`{}`), nil
		}
		if len(args) >= 2 && args[1] == "describe-instances" {
			describeCalls++
			state := "pending"
			ip := ""
			if describeCalls >= 2 {
				state = "running"
				ip = "54.169.99.10"
			}
			payload := map[string]any{
				"Reservations": []any{
					map[string]any{
						"Instances": []any{
							map[string]any{
								"InstanceId":        "i-0123456789abcdef1",
								"InstanceType":      "g4dn.xlarge",
								"PublicIpAddress":   ip,
								"InstanceLifecycle": "spot",
								"State":             map[string]any{"Name": state},
								"Tags":              []any{map[string]any{"Key": "Name", "Value": "cloudrig-dev"}},
							},
						},
					},
				},
			}
			b, _ := json.Marshal(payload)
			return b, nil
		}
		if len(args) >= 2 && args[1] == "describe-spot-price-history" {
			return []byte(`{"SpotPriceHistory":[]}`), nil
		}
		t.Fatalf("unexpected aws args: %v", args)
		return nil, nil
	}

	if err := StartInstanceByID(context.Background(), "ap-southeast-1", "i-0123456789abcdef1"); err != nil {
		t.Fatalf("StartInstanceByID() error: %v", err)
	}
	if startCalls != 1 || describeCalls != 2 {
		t.Fatalf("expected 1 start + 2 describe calls, got start=%d describe=%d", startCalls, describeCalls)
	}

	st, err := GetStatusByID(context.Background(), "ap-southeast-1", "i-0123456789abcdef1")
	if err != nil {
		t.Fatalf("GetStatusByID() error: %v", err)
	}
	if st.Name != "cloudrig-dev" || st.ExternalIP != "54.169.99.10" {
		t.Fatalf("unexpected status: %+v", st)
	}
}

func testSpotFallbackAWSEnv() *config.Env {
	return &config.Env{
		Values: map[string]string{
			"AWS_REGION":        "ap-southeast-1",
			"AWS_INSTANCE_NAME": "cloudrig-box",
			"AWS_INSTANCE_TYPE": "g4dn.xlarge",
			"AWS_DISK_GB":       "80",
			"AWS_GAMES_DISK_GB": "0",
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
					var placement ec2Placement
					if err := json.Unmarshal([]byte(args[i+1]), &placement); err != nil {
						t.Fatalf("expected JSON --placement, got %q: %v", args[i+1], err)
					}
					az = placement.AvailabilityZone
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
					"AWS_GAMES_DISK_GB":  "0",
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
		if len(args) >= 2 && args[0] == "ec2" && (args[1] == "create-tags" || args[1] == "modify-instance-metadata-options" || args[1] == "modify-instance-attribute") {
			return []byte(`{}`), nil
		}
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
		if len(args) >= 2 && args[0] == "ec2" && (args[1] == "create-tags" || args[1] == "modify-instance-metadata-options" || args[1] == "modify-instance-attribute") {
			return []byte(`{}`), nil
		}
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
		if len(args) >= 2 && args[0] == "ec2" && (args[1] == "create-tags" || args[1] == "modify-instance-metadata-options" || args[1] == "modify-instance-attribute") {
			return []byte(`{}`), nil
		}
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

func withMockAWS(t *testing.T, fn func(ctx context.Context, region string, args ...string) ([]byte, error)) {
	t.Helper()
	prev := runAWSFunc
	prevCacheDir := awsPricingCacheDir
	prevSpotCacheDir := awsSpotUserCacheDir
	cacheDir := t.TempDir()
	spotCacheRoot := t.TempDir()
	runAWSFunc = fn
	awsPricingCacheDir = func() string { return cacheDir }
	awsSpotUserCacheDir = func() (string, error) { return spotCacheRoot, nil }
	t.Cleanup(func() {
		runAWSFunc = prev
		awsPricingCacheDir = prevCacheDir
		awsSpotUserCacheDir = prevSpotCacheDir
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
	var callsMu sync.Mutex
	var calls []awsCall
	var capturedUserData string
	var capturedUserDataPath string

	withMockAWS(t, func(ctx context.Context, region string, args ...string) ([]byte, error) {
		callsMu.Lock()
		calls = append(calls, awsCall{region: region, args: append([]string(nil), args...)})
		callsMu.Unlock()
		key := strings.Join(args[:2], " ")
		switch key {
		case "ec2 describe-instances":
			if slices.Contains(args, "--instance-ids") {
				return []byte(`{"Reservations":[{"Instances":[{"InstanceId":"i-0123456789abcdef1","BlockDeviceMappings":[{"DeviceName":"/dev/sda1","Ebs":{"VolumeId":"vol-00000000000000001"}},{"DeviceName":"/dev/sdf","Ebs":{"VolumeId":"vol-0123456789abcdef1"}}]}]}]}`), nil
			}
			return []byte(`{"Reservations":[]}`), nil
		case "ec2 describe-instance-type-offerings":
			return []byte(`{"InstanceTypeOfferings":[{"Location":"ap-southeast-1b"}]}`), nil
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
		case "ec2 wait", "ec2 create-tags":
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

	var sawRun, sawCreateTags bool
	for _, c := range calls {
		joined := strings.Join(c.args, " ")
		if strings.HasPrefix(joined, "ec2 create-volume") || strings.HasPrefix(joined, "ec2 attach-volume") {
			t.Fatalf("new games volume should be created via launch-time BDM, unexpected call: %s", joined)
		}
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

			// Verify --block-device-mappings is valid JSON with both /dev/sda1 and /dev/sdf (DeleteOnTermination: false).
			bdmIdx := slices.Index(c.args, "--block-device-mappings")
			if bdmIdx < 0 || bdmIdx+1 >= len(c.args) {
				t.Fatalf("missing --block-device-mappings")
			}
			var bdms []blockDeviceMapping
			if err := json.Unmarshal([]byte(c.args[bdmIdx+1]), &bdms); err != nil {
				t.Fatalf("--block-device-mappings must be valid JSON: %v", err)
			}
			if len(bdms) != 2 ||
				bdms[0].DeviceName != "/dev/sda1" || bdms[0].Ebs.VolumeSize != 80 || bdms[0].Ebs.VolumeType != "gp3" || !bdms[0].Ebs.DeleteOnTermination ||
				bdms[1].DeviceName != "/dev/sdf" || bdms[1].Ebs.VolumeSize != 100 || bdms[1].Ebs.VolumeType != "gp3" || bdms[1].Ebs.DeleteOnTermination {
				t.Fatalf("unexpected block-device-mappings: %+v", bdms)
			}
		}
		if strings.HasPrefix(joined, "ec2 create-tags") {
			sawCreateTags = true
			if !strings.Contains(joined, "--resources vol-0123456789abcdef1") {
				t.Fatalf("unexpected create-tags resources: %s", joined)
			}
			tagIdx := slices.Index(c.args, "--tags")
			if tagIdx < 0 || tagIdx+1 >= len(c.args) {
				t.Fatalf("missing --tags in create-tags")
			}
			var tags []ec2Tag
			if err := json.Unmarshal([]byte(c.args[tagIdx+1]), &tags); err != nil {
				t.Fatalf("create-tags --tags must be valid JSON: %v", err)
			}
			wantTags := []ec2Tag{
				{Key: "Name", Value: "cloudrig-box-games"},
				{Key: "ManagedBy", Value: "cloudrig-slint"},
			}
			if !slices.Equal(tags, wantTags) {
				t.Fatalf("unexpected create-tags payload: got %+v, want %+v", tags, wantTags)
			}
		}
	}
	if !sawRun || !sawCreateTags {
		t.Fatalf("missing expected lifecycle calls: run=%v createTags=%v", sawRun, sawCreateTags)
	}
}

func TestCreateInstanceReusesExistingGamesVolumeInSameAZ(t *testing.T) {
	var callsMu sync.Mutex
	var calls []awsCall
	withMockAWS(t, func(ctx context.Context, region string, args ...string) ([]byte, error) {
		callsMu.Lock()
		calls = append(calls, awsCall{region: region, args: append([]string(nil), args...)})
		callsMu.Unlock()
		key := strings.Join(args[:2], " ")
		switch key {
		case "ec2 describe-instances":
			return []byte(`{"Reservations":[]}`), nil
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
		case "ec2 cancel-spot-instance-requests", "ec2 terminate-instances", "ec2 wait", "scheduler delete-schedule":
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

func stubAWS(t *testing.T, fn func(ctx context.Context, region string, args ...string) ([]byte, error)) {
	t.Helper()
	origFn := runAWSFunc
	origStartPoll := startWaitInterval
	origTimeout := volumeDetachTimeout
	origPoll := volumeDetachPollInterval

	runAWSFunc = fn
	startWaitInterval = 5 * time.Millisecond
	volumeDetachTimeout = 40 * time.Millisecond
	volumeDetachPollInterval = 5 * time.Millisecond

	resetTerminatedState()

	t.Cleanup(func() {
		runAWSFunc = origFn
		startWaitInterval = origStartPoll
		volumeDetachTimeout = origTimeout
		volumeDetachPollInterval = origPoll
		resetTerminatedState()
	})
}

func testAWSEnv(overrides map[string]string) *config.Env {
	vals := map[string]string{
		"AWS_REGION":        "ap-southeast-1",
		"AWS_INSTANCE_NAME": "cloudrig-box",
		"AWS_INSTANCE_TYPE": "g4dn.xlarge",
		"AWS_DISK_GB":       "80",
		"AWS_GAMES_DISK_GB": "0",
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

func TestParseDescribeInstancesStatusUsesNameTag(t *testing.T) {
	raw := []byte(`{
		"Reservations": [{
			"Instances": [{
				"InstanceId": "i-0abc123def456",
				"InstanceType": "g4dn.xlarge",
				"PublicIpAddress": "54.169.10.20",
				"InstanceLifecycle": "spot",
				"SpotInstanceRequestId": "sir-98765432",
				"State": {"Name": "running"},
				"Tags": [
					{"Key": "ManagedBy", "Value": "cloudrig-slint"},
					{"Key": "Name", "Value": "cloudrig-secondary"}
				],
				"BlockDeviceMappings": [
					{"Ebs": {"VolumeId": "vol-11111111"}},
					{"Ebs": {"VolumeId": "vol-22222222"}},
					{"Ebs": {"VolumeId": "vol-11111111"}}
				]
			}]
		}]
	}`)

	st, err := parseDescribeInstancesStatus(context.Background(), raw, "i-0abc123def456", "ap-southeast-1", false)
	if err != nil {
		t.Fatalf("parseDescribeInstancesStatus error: %v", err)
	}
	if !st.Exists {
		t.Fatalf("expected Exists=true")
	}
	if st.InstanceID != "i-0abc123def456" {
		t.Fatalf("InstanceID = %q, want i-0abc123def456", st.InstanceID)
	}
	if st.SpotInstanceRequestID != "sir-98765432" {
		t.Fatalf("SpotInstanceRequestID = %q, want sir-98765432", st.SpotInstanceRequestID)
	}
	if !slices.Equal(st.VolumeIDs, []string{"vol-11111111", "vol-22222222"}) {
		t.Fatalf("VolumeIDs = %v, want [vol-11111111 vol-22222222]", st.VolumeIDs)
	}
	if st.Name != "cloudrig-secondary" {
		t.Fatalf("Name = %q, want cloudrig-secondary", st.Name)
	}
	if st.Status != "RUNNING" {
		t.Fatalf("Status = %q, want RUNNING", st.Status)
	}
	if !st.Spot {
		t.Fatalf("expected Spot=true")
	}
}

func TestParseDescribeInstancesStatusEmptyReturnsNotFound(t *testing.T) {
	raw := []byte(`{"Reservations": []}`)
	st, err := parseDescribeInstancesStatus(context.Background(), raw, "i-missing", "ap-southeast-1", false)
	if err != nil {
		t.Fatalf("parseDescribeInstancesStatus error: %v", err)
	}
	if st.Exists {
		t.Fatalf("expected Exists=false")
	}
	if st.Status != "NOT_FOUND" {
		t.Fatalf("Status = %q, want NOT_FOUND", st.Status)
	}
	if st.Name != "i-missing" {
		t.Fatalf("Name = %q, want i-missing", st.Name)
	}
}

func TestStartInstanceByIDWaitsUntilRunning(t *testing.T) {
	polls := 0
	var order []string
	stubAWS(t, func(ctx context.Context, region string, args ...string) ([]byte, error) {
		if len(args) >= 2 {
			order = append(order, args[0]+" "+args[1])
		}
		switch {
		case len(args) >= 2 && args[1] == "start-instances":
			if !slices.Contains(args, "i-0123456789abcdef1") {
				t.Fatalf("expected i-0123456789abcdef1 in start-instances args, got %v", args)
			}
			return []byte(`{}`), nil
		case len(args) >= 2 && args[1] == "describe-instances":
			polls++
			if polls < 2 {
				return []byte(`{"Reservations":[{"Instances":[{"InstanceId":"i-0123456789abcdef1","State":{"Name":"pending"}}]}]}`), nil
			}
			return []byte(`{"Reservations":[{"Instances":[{"InstanceId":"i-0123456789abcdef1","PublicIpAddress":"54.169.42.18","State":{"Name":"running"}}]}]}`), nil
		default:
			t.Fatalf("unexpected AWS command: %v", args)
			return nil, nil
		}
	})

	if err := StartInstanceByID(context.Background(), "ap-southeast-1", "i-0123456789abcdef1"); err != nil {
		t.Fatalf("StartInstanceByID() error: %v", err)
	}
	if polls != 2 {
		t.Fatalf("expected 2 describe-instances polls, got %d", polls)
	}
	wantOrder := []string{
		"ec2 start-instances",
		"ec2 describe-instances",
		"ec2 describe-instances",
	}
	if !slices.Equal(order, wantOrder) {
		t.Fatalf("command order = %v, want %v", order, wantOrder)
	}
}

func TestDeleteInstanceByIDSpotCancelsBeforeTerminateAndTracksVolumes(t *testing.T) {
	var order []string
	var deletedVols []string
	stubAWS(t, func(ctx context.Context, region string, args ...string) ([]byte, error) {
		if len(args) >= 2 {
			order = append(order, args[0]+" "+args[1])
		}
		switch {
		case len(args) >= 2 && args[1] == "describe-instances":
			return []byte(`{
				"Reservations": [{
					"Instances": [{
						"InstanceId": "i-0123456789abcdef2",
						"InstanceLifecycle": "spot",
						"SpotInstanceRequestId": "sir-spotbyid",
						"State": {"Name": "running"},
						"BlockDeviceMappings": [{"Ebs": {"VolumeId": "vol-0123456789abcdef2"}}]
					}]
				}]
			}`), nil
		case len(args) >= 2 && args[1] == "cancel-spot-instance-requests":
			if !slices.Contains(args, "sir-spotbyid") {
				t.Fatalf("expected sir-spotbyid in cancel args, got %v", args)
			}
			return []byte(`{}`), nil
		case len(args) >= 2 && args[1] == "terminate-instances":
			if !slices.Contains(args, "i-0123456789abcdef2") {
				t.Fatalf("expected i-0123456789abcdef2 in terminate args, got %v", args)
			}
			return []byte(`{}`), nil
		case len(args) >= 2 && args[1] == "describe-volumes" && slices.Contains(args, "--volume-ids"):
			return []byte(`{"Volumes":[{"VolumeId":"vol-0123456789abcdef2","State":"available"}]}`), nil
		case len(args) >= 2 && args[1] == "describe-volumes" && slices.Contains(args, "--filters"):
			return []byte(`{"Volumes":[]}`), nil
		case len(args) >= 2 && args[1] == "delete-volume":
			deletedVols = append(deletedVols, args[slices.Index(args, "--volume-id")+1])
			return []byte(`{}`), nil
		default:
			t.Fatalf("unexpected AWS command: %v", args)
			return nil, nil
		}
	})

	if err := DeleteInstanceByID(context.Background(), "ap-southeast-1", "i-0123456789abcdef2", false); err != nil {
		t.Fatalf("DeleteInstanceByID() error: %v", err)
	}
	wantOrder := []string{
		"ec2 describe-instances",
		"ec2 cancel-spot-instance-requests",
		"ec2 terminate-instances",
	}
	if !slices.Equal(order, wantOrder) {
		t.Fatalf("command order = %v, want %v", order, wantOrder)
	}

	n, err := DeleteRelatedVolumes(context.Background(), testAWSEnv(nil))
	if err != nil {
		t.Fatalf("DeleteRelatedVolumes() error: %v", err)
	}
	if n != 1 || !slices.Equal(deletedVols, []string{"vol-0123456789abcdef2"}) {
		t.Fatalf("deleted = %d (%v), want 1 ([vol-0123456789abcdef2])", n, deletedVols)
	}
}

func TestDeleteInstanceByIDSpotCancelFailureSkipsTerminate(t *testing.T) {
	calledTerminate := false
	stubAWS(t, func(ctx context.Context, region string, args ...string) ([]byte, error) {
		switch {
		case len(args) >= 2 && args[1] == "describe-instances":
			return []byte(`{
				"Reservations": [{
					"Instances": [{
						"InstanceId": "i-0123456789abcdef3",
						"InstanceLifecycle": "spot",
						"SpotInstanceRequestId": "sir-spotfail",
						"State": {"Name": "running"}
					}]
				}]
			}`), nil
		case len(args) >= 2 && args[1] == "cancel-spot-instance-requests":
			return nil, errors.New("AccessDenied")
		case len(args) >= 2 && args[1] == "terminate-instances":
			calledTerminate = true
			return []byte(`{}`), nil
		default:
			t.Fatalf("unexpected AWS command: %v", args)
			return nil, nil
		}
	})

	err := DeleteInstanceByID(context.Background(), "ap-southeast-1", "i-0123456789abcdef3", false)
	if err == nil || !strings.Contains(err.Error(), "sir-spotfail") {
		t.Fatalf("expected cancel error mentioning sir-spotfail, got: %v", err)
	}
	if calledTerminate {
		t.Fatal("terminate-instances must not be called when cancel-spot-instance-requests fails")
	}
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
		"AWS_GAMES_DISK_GB":  "0",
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
	var callsMu sync.Mutex
	var calls []awsCall
	stubAWS(t, func(ctx context.Context, region string, args ...string) ([]byte, error) {
		callsMu.Lock()
		calls = append(calls, awsCall{region: region, args: slices.Clone(args)})
		callsMu.Unlock()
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
		{Key: tailscaleHostnameTagKey, Value: "cloudrig-box"},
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
	var callsMu sync.Mutex
	var calls []awsCall
	stubAWS(t, func(ctx context.Context, region string, args ...string) ([]byte, error) {
		callsMu.Lock()
		calls = append(calls, awsCall{region: region, args: slices.Clone(args)})
		callsMu.Unlock()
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
		{Key: tailscaleHostnameTagKey, Value: "cloudrig-box"},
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

	if err := DeleteInstance(context.Background(), testAWSEnv(nil), false); err != nil {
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

	err := DeleteInstance(context.Background(), testAWSEnv(nil), false)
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

	if err := DeleteInstance(context.Background(), testAWSEnv(map[string]string{"AWS_SPOT": "0"}), false); err != nil {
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
	if err := DeleteInstance(context.Background(), env, false); err != nil {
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
	var callsMu sync.Mutex
	var calls [][]string
	stubExecAWS(t, func(_ context.Context, _ string, args ...string) ([]byte, error) {
		callsMu.Lock()
		calls = append(calls, slices.Clone(args))
		callsMu.Unlock()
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
		"AWS_GAMES_DISK_GB": "0",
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
		{Key: tailscaleHostnameTagKey, Value: config.DeriveTailscaleHostname(env.Get("TAILSCALE_HOSTNAME"), injectedName)},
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
		stubAWS(t, func(_ context.Context, _ string, _ ...string) ([]byte, error) {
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
		stubAWS(t, func(_ context.Context, _ string, _ ...string) ([]byte, error) {
			return nil, errors.New("credentials expired")
		})
		if _, err := GetStatus(context.Background(), env); err == nil {
			t.Fatalf("expected error from GetStatus")
		}
	})
}

func TestLifecycleHelpersOffline(t *testing.T) {
	origDelay := startPollDelay
	t.Cleanup(func() {
		startPollDelay = origDelay
	})
	startPollDelay = 5 * time.Millisecond

	env := &config.Env{
		Values: map[string]string{
			"AWS_REGION":        "ap-southeast-1",
			"AWS_INSTANCE_NAME": "cloudrig-spot",
		},
	}

	var calls []string
	started := false
	stubAWS(t, func(_ context.Context, _ string, args ...string) ([]byte, error) {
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

func TestCreateInstanceUserDataTempFile(t *testing.T) {
	tests := []struct {
		name           string
		overrides      map[string]string
		wantSSM        bool
		wantAMI        string
		wantScheme     string
		wantGzip       bool
		wantScriptFunc func(t *testing.T, env *config.Env) string
		wantPrefix     string
	}{
		{
			name: "linux mode passes gzipped startup script via fileb://",
			overrides: map[string]string{
				"VM_OS_MODE": "linux",
			},
			wantSSM:    true,
			wantAMI:    "ami-0123456789abcdef0",
			wantScheme: "fileb://",
			wantGzip:   true,
			wantScriptFunc: func(t *testing.T, env *config.Env) string {
				t.Helper()
				tsHost := config.DeriveTailscaleHostname(env.Get("TAILSCALE_HOSTNAME"), env.Get("AWS_INSTANCE_NAME"))
				s, err := gcp.BuildStartupScriptWithHostname(env, tsHost)
				if err != nil {
					t.Fatalf("BuildStartupScriptWithHostname: %v", err)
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
			wantSSM:    true,
			wantAMI:    "ami-0123456789abcdef0",
			wantScheme: "file://",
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
				"AWS_CUSTOM_AMI": "ami-0fedcba9876543210",
			},
			wantSSM:    false,
			wantAMI:    "ami-0fedcba9876543210",
			wantScheme: "file://",
			wantScriptFunc: func(_ *testing.T, env *config.Env) string {
				tsHost := config.DeriveTailscaleHostname(env.Get("TAILSCALE_HOSTNAME"), env.Get("AWS_INSTANCE_NAME"))
				return "<powershell>\n" + gcp.BuildWindowsBootScriptWithHostname(env, tsHost) + "</powershell>\n"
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
				gotRawBytes []byte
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
					if !strings.HasPrefix(udArg, tc.wantScheme) {
						t.Fatalf("--user-data = %q, want %s prefix", udArg, tc.wantScheme)
					}
					// Ensure secrets do not appear in CLI arguments.
					joined := strings.Join(args, " ")
					if strings.Contains(joined, "tskey-auth-secret-test") || strings.Contains(joined, "supersecret") {
						t.Fatalf("secrets leaked into AWS CLI arguments: %s", joined)
					}

					tmpFilePath = strings.TrimPrefix(udArg, tc.wantScheme)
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
					gotRawBytes = raw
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
			if len(gotRawBytes) > maxUserDataBytes {
				t.Fatalf("user-data payload is %d bytes, exceeds max %d", len(gotRawBytes), maxUserDataBytes)
			}

			var gotContent string
			if tc.wantGzip {
				if len(gotRawBytes) < 2 || gotRawBytes[0] != 0x1f || gotRawBytes[1] != 0x8b {
					t.Fatalf("expected gzip header (0x1f 0x8b), got %x", gotRawBytes[:min(2, len(gotRawBytes))])
				}
				if len(gotRawBytes) >= len(wantScript) {
					t.Fatalf("expected gzipped user-data (%d bytes) to be smaller than raw script (%d bytes)", len(gotRawBytes), len(wantScript))
				}
				gr, err := gzip.NewReader(bytes.NewReader(gotRawBytes))
				if err != nil {
					t.Fatalf("gzip.NewReader: %v", err)
				}
				unpacked, err := io.ReadAll(gr)
				if err != nil {
					_ = gr.Close()
					t.Fatalf("decompress gzipped user-data: %v", err)
				}
				if err := gr.Close(); err != nil {
					t.Fatalf("close gzip reader: %v", err)
				}
				gotContent = string(unpacked)
			} else {
				gotContent = string(gotRawBytes)
			}

			if !strings.HasPrefix(gotContent, tc.wantPrefix) {
				t.Fatalf("user-data content does not start with raw prefix %q: got %q", tc.wantPrefix, gotContent[:min(40, len(gotContent))])
			}
			if gotContent != wantScript {
				t.Fatalf("user-data content mismatch (got %d bytes, want %d bytes)", len(gotContent), len(wantScript))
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
		"AWS_CUSTOM_AMI":     "ami-0fedcba9876543210",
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
		"AWS_CUSTOM_AMI": "ami-0fedcba9876543210",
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

func TestSyncWatchdogMetadataRunningInstance(t *testing.T) {
	var calls []awsCall
	withMockAWS(t, func(ctx context.Context, region string, args ...string) ([]byte, error) {
		calls = append(calls, awsCall{region: region, args: slices.Clone(args)})
		if len(args) >= 2 && args[0] == "ec2" && args[1] == "describe-instances" {
			return makeDescribeResponse("i-0123456789abcdef0", "running", "54.169.10.20"), nil
		}
		return []byte(`{}`), nil
	})

	env := testAWSEnv(map[string]string{
		"GAME_IDLE_MIN":          "10",
		"GAME_MAX_SESSION_HOURS": "4",
	})
	if err := SyncWatchdogMetadata(context.Background(), env); err != nil {
		t.Fatalf("SyncWatchdogMetadata() error = %v", err)
	}

	var sawCreateTags, sawMetaOpts, sawModifyAttr bool
	for _, c := range calls {
		if len(c.args) < 2 || c.args[0] != "ec2" {
			continue
		}
		switch c.args[1] {
		case "create-tags":
			sawCreateTags = true
			joined := strings.Join(c.args, " ")
			if !strings.Contains(joined, `"Key":"CloudRigIdleMin","Value":"10"`) ||
				!strings.Contains(joined, `"Key":"CloudRigMaxSessionHours","Value":"4"`) {
				t.Fatalf("create-tags missing expected watchdog tags: %s", joined)
			}
		case "modify-instance-metadata-options":
			sawMetaOpts = true
			joined := strings.Join(c.args, " ")
			if !strings.Contains(joined, "--instance-metadata-tags enabled") {
				t.Fatalf("modify-instance-metadata-options missing enabled flag: %s", joined)
			}
		case "modify-instance-attribute":
			sawModifyAttr = true
		}
	}
	if !sawCreateTags || !sawMetaOpts {
		t.Fatalf("expected create-tags (%v) and modify-instance-metadata-options (%v)", sawCreateTags, sawMetaOpts)
	}
	if sawModifyAttr {
		t.Fatalf("running instance must not call modify-instance-attribute for user-data")
	}
}

func TestSyncWatchdogMetadataStoppedInstanceRefreshesUserData(t *testing.T) {
	var sawModifyAttr bool
	var userDataLen int
	withMockAWS(t, func(ctx context.Context, region string, args ...string) ([]byte, error) {
		if len(args) >= 2 && args[0] == "ec2" && args[1] == "describe-instances" {
			return makeDescribeResponse("i-0123456789abcdef0", "stopped", ""), nil
		}
		if len(args) >= 2 && args[0] == "ec2" && args[1] == "modify-instance-attribute" {
			sawModifyAttr = true
			for i := 0; i < len(args)-1; i++ {
				if args[i] == "--user-data" {
					path := strings.TrimPrefix(args[i+1], "fileb://")
					b, err := os.ReadFile(path)
					if err != nil {
						t.Fatalf("read refreshed user-data temp file: %v", err)
					}
					userDataLen = len(b)
				}
			}
		}
		return []byte(`{}`), nil
	})

	env := testAWSEnv(map[string]string{
		"GAME_IDLE_MIN":          "12",
		"GAME_MAX_SESSION_HOURS": "5",
		"TAILSCALE_AUTH_KEY":     "tskey-auth-test",
		"SUNSHINE_PASS":          "StrongPass123!",
	})
	if err := SyncWatchdogMetadata(context.Background(), env); err != nil {
		t.Fatalf("SyncWatchdogMetadata(stopped) error = %v", err)
	}
	if !sawModifyAttr {
		t.Fatalf("expected stopped instance to refresh user-data via modify-instance-attribute")
	}
	if userDataLen == 0 || userDataLen > maxUserDataBytes {
		t.Fatalf("unexpected refreshed user-data size: %d bytes", userDataLen)
	}
}

func TestStartInstanceSyncsWatchdogMetadataBeforeStart(t *testing.T) {
	origInterval := startWaitInterval
	t.Cleanup(func() { startWaitInterval = origInterval })
	startWaitInterval = 5 * time.Millisecond

	var order []string
	describeCalls := 0
	withMockAWS(t, func(ctx context.Context, region string, args ...string) ([]byte, error) {
		if len(args) >= 2 && args[0] == "ec2" {
			order = append(order, args[1])
			if args[1] == "describe-instances" {
				describeCalls++
				if describeCalls == 1 {
					return makeDescribeResponse("i-0123456789abcdef0", "stopped", ""), nil
				}
				return makeDescribeResponse("i-0123456789abcdef0", "running", "54.169.10.20"), nil
			}
		}
		return []byte(`{}`), nil
	})

	env := testAWSEnv(map[string]string{
		"GAME_IDLE_MIN":          "9",
		"GAME_MAX_SESSION_HOURS": "3",
	})
	if err := StartInstance(context.Background(), env); err != nil {
		t.Fatalf("StartInstance() error = %v", err)
	}

	idxTags := slices.Index(order, "create-tags")
	idxMeta := slices.Index(order, "modify-instance-metadata-options")
	idxStart := slices.Index(order, "start-instances")
	if idxTags < 0 || idxMeta < 0 || idxStart < 0 {
		t.Fatalf("missing expected EC2 calls in order: %v", order)
	}
	if !(idxTags < idxStart && idxMeta < idxStart) {
		t.Fatalf("expected create-tags and modify-instance-metadata-options before start-instances, got order %v", order)
	}
}

func TestCreateInstancePerVMTailscaleHostnames(t *testing.T) {
	provision := func(t *testing.T, vmName, osMode, customAMI string) (tagHost string, userData string) {
		t.Helper()
		stubAWS(t, func(ctx context.Context, region string, args ...string) ([]byte, error) {
			if len(args) >= 2 && args[0] == "ec2" && args[1] == "describe-instances" {
				return []byte(`{"Reservations":[]}`), nil
			}
			if len(args) >= 2 && args[0] == "ssm" && args[1] == "get-parameter" {
				return []byte("ami-0123456789abcdef0\n"), nil
			}
			if len(args) >= 2 && args[0] == "ec2" && args[1] == "describe-instance-type-offerings" {
				return []byte(`{"InstanceTypeOfferings":[{"Location":"ap-southeast-1a"}]}`), nil
			}
			if len(args) >= 2 && args[0] == "ec2" && args[1] == "run-instances" {
				specs := tagSpecsFromArgs(t, args)
				for _, tag := range specs[0].Tags {
					if tag.Key == tailscaleHostnameTagKey {
						tagHost = tag.Value
					}
				}
				udIdx := slices.Index(args, "--user-data")
				if udIdx < 0 || udIdx+1 >= len(args) {
					t.Fatalf("missing --user-data in args: %v", args)
				}
				udArg := args[udIdx+1]
				isBin := strings.HasPrefix(udArg, "fileb://")
				path := strings.TrimPrefix(strings.TrimPrefix(udArg, "fileb://"), "file://")
				raw, err := os.ReadFile(path)
				if err != nil {
					t.Fatalf("read user-data: %v", err)
				}
				if isBin {
					gz, err := gzip.NewReader(bytes.NewReader(raw))
					if err != nil {
						t.Fatalf("gunzip user-data: %v", err)
					}
					defer gz.Close()
					unpacked, err := io.ReadAll(gz)
					if err != nil {
						t.Fatalf("read gunzipped user-data: %v", err)
					}
					userData = string(unpacked)
				} else {
					userData = string(raw)
				}
				return []byte(`{"Instances":[{"InstanceId":"i-0123456789abcdef0"}]}`), nil
			}
			return []byte(`{}`), nil
		})

		env := testAWSEnv(map[string]string{
			"AWS_INSTANCE_NAME":  vmName,
			"VM_OS_MODE":         osMode,
			"AWS_CUSTOM_AMI":     customAMI,
			"AWS_GAMES_DISK_GB":  "0",
			"TAILSCALE_AUTH_KEY": "tskey-auth-test",
			"TAILSCALE_HOSTNAME": "cloudrig-box",
			"SUNSHINE_PASS":      "StrongPass123!@#",
			"WIN_PASSWORD":       "StrongWin123!@#",
		})
		if err := CreateInstance(context.Background(), env); err != nil {
			t.Fatalf("CreateInstance(%s, %s) failed: %v", vmName, osMode, err)
		}
		return tagHost, userData
	}

	// Linux: two distinct VMs get distinct tags and distinct CLOUDRIG_TS_HOSTNAME values.
	tag1, ud1 := provision(t, "rig-alpha", "linux", "")
	tag2, ud2 := provision(t, "rig-beta", "linux", "")
	if tag1 != "cloudrig-box-rig-alpha" || tag2 != "cloudrig-box-rig-beta" {
		t.Fatalf("unexpected Linux TailscaleHostname tags: got (%q, %q)", tag1, tag2)
	}
	if !strings.Contains(ud1, "export CLOUDRIG_TS_HOSTNAME='cloudrig-box-rig-alpha'") {
		t.Fatalf("Linux VM1 user-data missing derived hostname")
	}
	if !strings.Contains(ud2, "export CLOUDRIG_TS_HOSTNAME='cloudrig-box-rig-beta'") {
		t.Fatalf("Linux VM2 user-data missing derived hostname")
	}

	// Windows custom AMI: distinct tags and base64-encoded hostnames in PowerShell boot script.
	wtag1, wud1 := provision(t, "win-alpha", "windows", "ami-0123456789abcdef0")
	wtag2, wud2 := provision(t, "win-beta", "windows", "ami-0123456789abcdef0")
	if wtag1 != "cloudrig-box-win-alpha" || wtag2 != "cloudrig-box-win-beta" {
		t.Fatalf("unexpected Windows TailscaleHostname tags: got (%q, %q)", wtag1, wtag2)
	}
	if !strings.Contains(wud1, base64.StdEncoding.EncodeToString([]byte("cloudrig-box-win-alpha"))) {
		t.Fatalf("Windows VM1 boot script missing derived hostname")
	}
	if !strings.Contains(wud2, base64.StdEncoding.EncodeToString([]byte("cloudrig-box-win-beta"))) {
		t.Fatalf("Windows VM2 boot script missing derived hostname")
	}
}

func TestGetStatusTailscaleHostnameTagAndLegacyFallback(t *testing.T) {
	t.Run("reads TailscaleHostname tag", func(t *testing.T) {
		stubAWS(t, func(ctx context.Context, region string, args ...string) ([]byte, error) {
			return []byte(`{
				"Reservations": [{
					"Instances": [{
						"InstanceId": "i-0123456789abcdef0",
						"InstanceType": "g4dn.xlarge",
						"PublicIpAddress": "198.51.100.10",
						"State": {"Name": "running"},
						"Tags": [
							{"Key": "Name", "Value": "rig-beta"},
							{"Key": "TailscaleHostname", "Value": "cloudrig-box-rig-beta"}
						]
					}]
				}]
			}`), nil
		})
		env := testAWSEnv(map[string]string{
			"AWS_INSTANCE_NAME":  "rig-beta",
			"TAILSCALE_HOSTNAME": "cloudrig-box",
		})
		st, err := GetStatus(context.Background(), env)
		if err != nil {
			t.Fatalf("GetStatus failed: %v", err)
		}
		if st.TailscaleHostname != "cloudrig-box-rig-beta" {
			t.Fatalf("TailscaleHostname = %q, want %q", st.TailscaleHostname, "cloudrig-box-rig-beta")
		}
		stByID, err := GetStatusByID(context.Background(), "ap-southeast-1", "i-0123456789abcdef0")
		if err != nil {
			t.Fatalf("GetStatusByID failed: %v", err)
		}
		if stByID.TailscaleHostname != "cloudrig-box-rig-beta" {
			t.Fatalf("GetStatusByID TailscaleHostname = %q, want %q", stByID.TailscaleHostname, "cloudrig-box-rig-beta")
		}
	})

	t.Run("falls back to global TAILSCALE_HOSTNAME when tag is absent", func(t *testing.T) {
		stubAWS(t, func(ctx context.Context, region string, args ...string) ([]byte, error) {
			return []byte(`{
				"Reservations": [{
					"Instances": [{
						"InstanceId": "i-0123456789abcdef1",
						"InstanceType": "g4dn.xlarge",
						"PublicIpAddress": "198.51.100.11",
						"State": {"Name": "running"},
						"Tags": [{"Key": "Name", "Value": "legacy-rig"}]
					}]
				}]
			}`), nil
		})
		env := testAWSEnv(map[string]string{
			"AWS_INSTANCE_NAME":  "legacy-rig",
			"TAILSCALE_HOSTNAME": "legacy-tailscale-host",
		})
		st, err := GetStatus(context.Background(), env)
		if err != nil {
			t.Fatalf("GetStatus failed: %v", err)
		}
		if st.TailscaleHostname != "legacy-tailscale-host" {
			t.Fatalf("TailscaleHostname = %q, want %q", st.TailscaleHostname, "legacy-tailscale-host")
		}
	})
}

func TestCreateInstanceRollbackOnPostLaunchErrorDeletesNewVolume(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var (
		mu                sync.Mutex
		calls             []string
		rollbackCtxActive bool
	)
	withMockAWS(t, func(callCtx context.Context, region string, args ...string) ([]byte, error) {
		cmd := strings.Join(args[:2], " ")
		mu.Lock()
		calls = append(calls, strings.Join(args, " "))
		mu.Unlock()
		switch cmd {
		case "ec2 describe-instances":
			if slices.Contains(args, "--instance-ids") {
				return []byte(`{"Reservations":[{"Instances":[{"InstanceId":"i-0123456789abcdef5","SpotInstanceRequestId":"sir-rollback01","BlockDeviceMappings":[{"DeviceName":"/dev/sda1","Ebs":{"VolumeId":"vol-00000000000000001"}},{"DeviceName":"/dev/sdf","Ebs":{"VolumeId":"vol-0123456789abcdef5"}}]}]}]}`), nil
			}
			return []byte(`{"Reservations":[]}`), nil
		case "ec2 describe-volumes":
			return []byte(`{"Volumes":[]}`), nil
		case "ec2 describe-instance-type-offerings":
			return []byte(`{"InstanceTypeOfferings":[{"Location":"ap-southeast-1a"}]}`), nil
		case "ssm get-parameter":
			return []byte("ami-0123456789abcdef0\n"), nil
		case "ec2 run-instances":
			return []byte(`{"Instances":[{"InstanceId":"i-0123456789abcdef5","SpotInstanceRequestId":"sir-rollback01","Placement":{"AvailabilityZone":"ap-southeast-1a"},"BlockDeviceMappings":[{"DeviceName":"/dev/sdf","Ebs":{"VolumeId":"vol-0123456789abcdef5"}}]}]}`), nil
		case "ec2 create-tags":
			return []byte(`{}`), nil
		case "sts get-caller-identity":
			// Simulate caller context cancellation during EventBridge schedule setup.
			cancel()
			return nil, context.Canceled
		case "iam get-role", "scheduler get-schedule":
			<-callCtx.Done()
			return nil, callCtx.Err()
		case "ec2 cancel-spot-instance-requests", "ec2 terminate-instances", "ec2 wait", "ec2 delete-volume", "scheduler delete-schedule":
			if callCtx.Err() == nil {
				if _, ok := callCtx.Deadline(); ok {
					mu.Lock()
					rollbackCtxActive = true
					mu.Unlock()
				}
			}
			return []byte(`{}`), nil
		default:
			t.Errorf("unexpected aws call: %v", args)
			return nil, fmt.Errorf("unexpected aws call: %v", args)
		}
	})

	env := &config.Env{Values: map[string]string{
		"AWS_REGION":          "ap-southeast-1",
		"AWS_INSTANCE_NAME":   "cloudrig-box",
		"AWS_INSTANCE_TYPE":   "g4dn.xlarge",
		"AWS_DISK_GB":         "80",
		"AWS_GAMES_DISK_GB":   "100",
		"AWS_DISK_TYPE":       "gp3",
		"AWS_SPOT":            "1",
		"AWS_DAILY_STOP_CRON": "0 4 * * *",
		"AWS_TIMEZONE":        "UTC",
		"VM_OS_MODE":          "linux",
	}}

	err := CreateInstance(ctx, env)
	if err == nil {
		t.Fatalf("expected CreateInstance to fail when EventBridge setup fails")
	}
	if !rollbackCtxActive {
		t.Fatalf("expected rollback cleanup to run with a bounded non-canceled context")
	}

	var sawCancelSpot, sawTerminate, sawDeleteVol, sawDeleteSched bool
	for _, c := range calls {
		if strings.HasPrefix(c, "ec2 cancel-spot-instance-requests --spot-instance-request-ids sir-rollback01") {
			sawCancelSpot = true
		}
		if strings.HasPrefix(c, "ec2 terminate-instances --instance-ids i-0123456789abcdef5") {
			sawTerminate = true
		}
		if strings.HasPrefix(c, "ec2 delete-volume --volume-id vol-0123456789abcdef5") {
			sawDeleteVol = true
		}
		if strings.HasPrefix(c, "scheduler delete-schedule --name cloudrig-box-daily-stop") {
			sawDeleteSched = true
		}
	}
	if !sawCancelSpot || !sawTerminate || !sawDeleteVol || !sawDeleteSched {
		t.Fatalf("incomplete rollback: cancelSpot=%v terminate=%v deleteVol=%v deleteSched=%v; calls=%v",
			sawCancelSpot, sawTerminate, sawDeleteVol, sawDeleteSched, calls)
	}
}

func TestCreateInstanceRollbackPreservesExistingGamesVolume(t *testing.T) {
	var (
		mu    sync.Mutex
		calls []string
	)
	withMockAWS(t, func(ctx context.Context, region string, args ...string) ([]byte, error) {
		cmd := strings.Join(args[:2], " ")
		mu.Lock()
		calls = append(calls, strings.Join(args, " "))
		mu.Unlock()
		switch cmd {
		case "ec2 describe-instances":
			return []byte(`{"Reservations":[]}`), nil
		case "ec2 describe-volumes":
			return []byte(`{"Volumes":[{"VolumeId":"vol-0123456789abcdef9","AvailabilityZone":"ap-southeast-1c","Size":100}]}`), nil
		case "ssm get-parameter":
			return []byte("ami-0123456789abcdef0\n"), nil
		case "ec2 run-instances":
			return []byte(`{"Instances":[{"InstanceId":"i-0123456789abcdef9","SpotInstanceRequestId":"sir-existing01","Placement":{"AvailabilityZone":"ap-southeast-1c"}}]}`), nil
		case "ec2 wait":
			return []byte(`{}`), nil
		case "ec2 attach-volume":
			return nil, errors.New("VolumeInUse")
		case "ec2 cancel-spot-instance-requests", "ec2 terminate-instances":
			return []byte(`{}`), nil
		default:
			t.Errorf("unexpected aws call: %v", args)
			return nil, fmt.Errorf("unexpected aws call: %v", args)
		}
	})

	env := &config.Env{Values: map[string]string{
		"AWS_REGION":        "ap-southeast-1",
		"AWS_INSTANCE_NAME": "cloudrig-box",
		"AWS_INSTANCE_TYPE": "g4dn.xlarge",
		"AWS_DISK_GB":       "80",
		"AWS_GAMES_DISK_GB": "100",
		"AWS_SPOT":          "1",
		"VM_OS_MODE":        "linux",
	}}

	err := CreateInstance(context.Background(), env)
	if err == nil || !strings.Contains(err.Error(), "VolumeInUse") {
		t.Fatalf("expected VolumeInUse error, got: %v", err)
	}

	var sawCancelSpot, sawTerminate bool
	for _, c := range calls {
		if strings.HasPrefix(c, "ec2 delete-volume") {
			t.Fatalf("rollback must NEVER delete pre-existing games volume: %s", c)
		}
		if strings.HasPrefix(c, "ec2 cancel-spot-instance-requests --spot-instance-request-ids sir-existing01") {
			sawCancelSpot = true
		}
		if strings.HasPrefix(c, "ec2 terminate-instances --instance-ids i-0123456789abcdef9") {
			sawTerminate = true
		}
	}
	if !sawCancelSpot || !sawTerminate {
		t.Fatalf("expected rollback to cancel Spot request and terminate instance: cancelSpot=%v terminate=%v calls=%v", sawCancelSpot, sawTerminate, calls)
	}
}

func TestCreateInstancePinnedAZCapacityErrorGuidance(t *testing.T) {
	withMockAWS(t, func(ctx context.Context, region string, args ...string) ([]byte, error) {
		switch strings.Join(args[:2], " ") {
		case "ec2 describe-instances":
			return []byte(`{"Reservations":[]}`), nil
		case "ec2 describe-volumes":
			return []byte(`{"Volumes":[{"VolumeId":"vol-0123456789abcdef8","AvailabilityZone":"ap-southeast-1c","Size":100}]}`), nil
		case "ssm get-parameter":
			return []byte("ami-0123456789abcdef0\n"), nil
		case "ec2 run-instances":
			return nil, errors.New("InsufficientInstanceCapacity: no g4dn.xlarge Spot capacity in ap-southeast-1c")
		default:
			t.Errorf("unexpected aws call: %v", args)
			return nil, fmt.Errorf("unexpected aws call: %v", args)
		}
	})

	env := &config.Env{Values: map[string]string{
		"AWS_REGION":        "ap-southeast-1",
		"AWS_INSTANCE_NAME": "cloudrig-box",
		"AWS_INSTANCE_TYPE": "g4dn.xlarge",
		"AWS_DISK_GB":       "80",
		"AWS_GAMES_DISK_GB": "100",
		"AWS_SPOT":          "1",
		"VM_OS_MODE":        "linux",
	}}

	err := CreateInstance(context.Background(), env)
	if err == nil {
		t.Fatalf("expected pinned-AZ capacity error")
	}
	if !IsCapacityError(err) {
		t.Fatalf("expected IsCapacityError(err) to be true, got: %v", err)
	}
	for _, want := range []string{"vol-0123456789abcdef8", "ap-southeast-1c", "On-Demand", "snapshot"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("expected pinned-AZ error to contain %q, got: %v", want, err)
		}
	}
}

func TestDeleteInstanceDeletesScheduleWhenWaitFails(t *testing.T) {
	waitErr := errors.New("Waiter InstanceTerminated failed: Max attempts exceeded")
	schedErr := errors.New("AccessDeniedException: cannot delete schedule")

	t.Run("wait fails and schedule delete succeeds", func(t *testing.T) {
		var sawDeleteSchedule bool
		withMockAWS(t, func(ctx context.Context, region string, args ...string) ([]byte, error) {
			switch strings.Join(args[:2], " ") {
			case "ec2 describe-instances":
				return []byte(`{"Reservations":[{"Instances":[{"InstanceId":"i-0123456789abcdef7","InstanceType":"g4dn.xlarge","State":{"Name":"running"}}]}]}`), nil
			case "ec2 terminate-instances":
				return []byte(`{}`), nil
			case "ec2 wait":
				return nil, waitErr
			case "scheduler delete-schedule":
				sawDeleteSchedule = true
				return []byte(`{}`), nil
			default:
				return []byte(`{}`), nil
			}
		})

		env := &config.Env{Values: map[string]string{
			"AWS_REGION":        "ap-southeast-1",
			"AWS_INSTANCE_NAME": "cloudrig-box",
		}}
		err := DeleteInstance(context.Background(), env, true)
		if !sawDeleteSchedule {
			t.Fatalf("expected DeleteDailyStopSchedule to be called even when wait instance-terminated fails")
		}
		if !errors.Is(err, waitErr) {
			t.Fatalf("expected returned error to wrap waitErr, got: %v", err)
		}
	})

	t.Run("both wait and schedule delete fail and errors are joined", func(t *testing.T) {
		withMockAWS(t, func(ctx context.Context, region string, args ...string) ([]byte, error) {
			switch strings.Join(args[:2], " ") {
			case "ec2 describe-instances":
				return []byte(`{"Reservations":[{"Instances":[{"InstanceId":"i-0123456789abcdef7","InstanceType":"g4dn.xlarge","State":{"Name":"running"}}]}]}`), nil
			case "ec2 terminate-instances":
				return []byte(`{}`), nil
			case "ec2 wait":
				return nil, waitErr
			case "scheduler delete-schedule":
				return nil, schedErr
			default:
				return []byte(`{}`), nil
			}
		})

		env := &config.Env{Values: map[string]string{
			"AWS_REGION":        "ap-southeast-1",
			"AWS_INSTANCE_NAME": "cloudrig-box",
		}}
		err := DeleteInstance(context.Background(), env, true)
		if !errors.Is(err, waitErr) || !errors.Is(err, schedErr) {
			t.Fatalf("expected errors.Join of waitErr and schedErr, got: %v", err)
		}
	})
}

func TestCreateInstanceRunsIndependentStagesConcurrently(t *testing.T) {
	origDelay := schedulerRetryDelay
	schedulerRetryDelay = time.Millisecond
	t.Cleanup(func() { schedulerRetryDelay = origDelay })

	const (
		apiDelay  = 40 * time.Millisecond
		waitDelay = 120 * time.Millisecond
	)

	var (
		mu              sync.Mutex
		inFlight        int
		maxPreFlight    int
		maxPostFlight   int
		inPostLaunch    bool
		instWaitDone    bool
		watchdogStarted bool
		watchdogEarly   bool
		totalSimDelay   time.Duration
	)

	sleepCtx := func(ctx context.Context, d time.Duration) error {
		timer := time.NewTimer(d)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
			return nil
		}
	}

	withMockAWS(t, func(ctx context.Context, region string, args ...string) ([]byte, error) {
		key := strings.Join(args[:min(2, len(args))], " ")
		if key == "ec2 wait" && len(args) >= 3 {
			key = strings.Join(args[:3], " ")
		}

		delay := apiDelay
		if key == "ec2 wait instance-running" {
			delay = waitDelay
		}

		mu.Lock()
		totalSimDelay += delay
		inFlight++
		if !inPostLaunch {
			if inFlight > maxPreFlight {
				maxPreFlight = inFlight
			}
		} else {
			if inFlight > maxPostFlight {
				maxPostFlight = inFlight
			}
		}
		if strings.HasPrefix(key, "sts ") || strings.HasPrefix(key, "iam ") || strings.HasPrefix(key, "scheduler ") {
			watchdogStarted = true
			if !instWaitDone {
				watchdogEarly = true
			}
		}
		mu.Unlock()

		err := sleepCtx(ctx, delay)

		mu.Lock()
		inFlight--
		switch key {
		case "ec2 run-instances":
			inPostLaunch = true
		case "ec2 wait instance-running":
			instWaitDone = true
		}
		mu.Unlock()

		if err != nil {
			return nil, err
		}

		switch key {
		case "ec2 describe-instances":
			if slices.Contains(args, "--instance-ids") {
				return []byte(`{"Reservations":[{"Instances":[{"InstanceId":"i-0123456789abcdef0","BlockDeviceMappings":[{"DeviceName":"/dev/sda1","Ebs":{"VolumeId":"vol-00000000000000001"}},{"DeviceName":"/dev/sdf","Ebs":{"VolumeId":"vol-0123456789abcdef0"}}]}]}]}`), nil
			}
			return []byte(`{"Reservations":[]}`), nil
		case "ssm get-parameter":
			return []byte("ami-0123456789abcdef0\n"), nil
		case "ec2 describe-volumes":
			return []byte(`{"Volumes":[]}`), nil
		case "ec2 describe-instance-type-offerings":
			return []byte(`{"InstanceTypeOfferings":[{"Location":"ap-southeast-1a"}]}`), nil
		case "ec2 run-instances":
			return []byte(`{"Instances":[{"InstanceId":"i-0123456789abcdef0","Placement":{"AvailabilityZone":"ap-southeast-1a"}}]}`), nil
		case "ec2 wait instance-running", "ec2 create-tags":
			return []byte(`{}`), nil
		case "sts get-caller-identity":
			return []byte(`{"Account":"123456789012"}`), nil
		case "iam get-role":
			return []byte(`{"Role":{"Arn":"arn:aws:iam::123456789012:role/CloudRigEventBridgeStopRole"}}`), nil
		case "iam put-role-policy":
			return []byte(`{}`), nil
		case "scheduler get-schedule":
			return nil, fmt.Errorf("ResourceNotFoundException: Schedule does not exist")
		case "scheduler create-schedule":
			return []byte(`{"ScheduleArn":"arn:aws:scheduler:ap-southeast-1:123456789012:schedule/default/cloudrig-box-daily-stop"}`), nil
		default:
			return nil, fmt.Errorf("unexpected aws call: %v", args)
		}
	})

	env := &config.Env{Values: map[string]string{
		"AWS_REGION":          "ap-southeast-1",
		"AWS_INSTANCE_NAME":   "cloudrig-box",
		"AWS_INSTANCE_TYPE":   "g4dn.xlarge",
		"AWS_DISK_GB":         "80",
		"AWS_GAMES_DISK_GB":   "100",
		"AWS_DISK_TYPE":       "gp3",
		"AWS_SPOT":            "1",
		"VM_OS_MODE":          "linux",
		"AWS_CUSTOM_AMI":      "",
		"AWS_DAILY_STOP_CRON": "0 4 * * *",
		"AWS_TIMEZONE":        "UTC",
	}}

	start := time.Now()
	if err := CreateInstanceWithOptions(context.Background(), env, CreateOptions{}); err != nil {
		t.Fatalf("CreateInstanceWithOptions failed: %v", err)
	}
	elapsed := time.Since(start)

	if maxPreFlight < 3 {
		t.Fatalf("expected 3 pre-launch reads to run concurrently, got max concurrency %d", maxPreFlight)
	}
	if maxPostFlight < 2 {
		t.Fatalf("expected post-launch instance wait/tag and watchdog stages to overlap, got max concurrency %d", maxPostFlight)
	}
	if !watchdogStarted || !watchdogEarly {
		t.Fatalf("expected watchdog setup to overlap with post-launch waiters (started=%v early=%v)", watchdogStarted, watchdogEarly)
	}

	// Verify meaningful reduction in wall-clock time compared to sequential execution.
	maxAllowed := time.Duration(float64(totalSimDelay) * 0.70)
	if elapsed > maxAllowed {
		t.Fatalf("expected >=30%% wall-clock reduction: elapsed=%v, sequential_sum=%v, max_allowed=%v", elapsed, totalSimDelay, maxAllowed)
	}
}

func TestCreateInstanceReuseVolumeSkipsAZLookupAndOverlapsPostLaunch(t *testing.T) {
	const delay = 40 * time.Millisecond

	var (
		mu              sync.Mutex
		azLookupCalled  bool
		modifyDone      bool
		instWaitDone    bool
		attachBeforeRdy bool
		maxPostFlight   int
		inFlight        int
		inPostLaunch    bool
	)

	withMockAWS(t, func(ctx context.Context, region string, args ...string) ([]byte, error) {
		key := strings.Join(args[:min(2, len(args))], " ")
		if key == "ec2 wait" && len(args) >= 3 {
			key = strings.Join(args[:3], " ")
		}

		mu.Lock()
		inFlight++
		if inPostLaunch && inFlight > maxPostFlight {
			maxPostFlight = inFlight
		}
		if key == "ec2 describe-instance-type-offerings" {
			azLookupCalled = true
		}
		if key == "ec2 attach-volume" && (!modifyDone || !instWaitDone) {
			attachBeforeRdy = true
		}
		mu.Unlock()

		time.Sleep(delay)

		mu.Lock()
		inFlight--
		switch key {
		case "ec2 run-instances":
			inPostLaunch = true
		case "ec2 modify-volume":
			modifyDone = true
		case "ec2 wait instance-running":
			instWaitDone = true
		}
		mu.Unlock()

		switch key {
		case "ec2 describe-instances":
			return []byte(`{"Reservations":[]}`), nil
		case "ssm get-parameter":
			return []byte("ami-0123456789abcdef0\n"), nil
		case "ec2 describe-volumes":
			return []byte(`{"Volumes":[{"VolumeId":"vol-0123456789abcdef2","AvailabilityZone":"ap-southeast-1c","Size":100}]}`), nil
		case "ec2 run-instances":
			return []byte(`{"Instances":[{"InstanceId":"i-0123456789abcdef2","Placement":{"AvailabilityZone":"ap-southeast-1c"}}]}`), nil
		case "ec2 modify-volume", "ec2 wait instance-running", "ec2 attach-volume", "ec2 modify-instance-attribute":
			return []byte(`{}`), nil
		case "sts get-caller-identity":
			return []byte(`{"Account":"123456789012"}`), nil
		case "iam get-role":
			return []byte(`{"Role":{"Arn":"arn:aws:iam::123456789012:role/CloudRigEventBridgeStopRole"}}`), nil
		case "iam put-role-policy":
			return []byte(`{}`), nil
		case "scheduler get-schedule":
			return []byte(`{"Name":"cloudrig-box-daily-stop"}`), nil
		case "scheduler update-schedule":
			return []byte(`{}`), nil
		default:
			return nil, fmt.Errorf("unexpected aws call: %v", args)
		}
	})

	env := &config.Env{Values: map[string]string{
		"AWS_REGION":          "ap-southeast-1",
		"AWS_INSTANCE_NAME":   "cloudrig-box",
		"AWS_INSTANCE_TYPE":   "g4dn.xlarge",
		"AWS_DISK_GB":         "80",
		"AWS_GAMES_DISK_GB":   "200",
		"AWS_DISK_TYPE":       "gp3",
		"AWS_SPOT":            "1",
		"VM_OS_MODE":          "linux",
		"AWS_DAILY_STOP_CRON": "0 4 * * *",
		"AWS_TIMEZONE":        "UTC",
	}}

	if err := CreateInstanceWithOptions(context.Background(), env, CreateOptions{}); err != nil {
		t.Fatalf("CreateInstanceWithOptions failed: %v", err)
	}
	if azLookupCalled {
		t.Fatalf("expected listEligibleAvailabilityZones to be skipped when reusing an existing volume")
	}
	if attachBeforeRdy {
		t.Fatalf("ec2 attach-volume ran before modify-volume and instance-running completed")
	}
	if maxPostFlight < 3 {
		t.Fatalf("expected modify-volume, instance-running, and watchdog to overlap, got max concurrency %d", maxPostFlight)
	}
}

func TestCreateInstanceDuplicateCancelsPreLaunchSiblings(t *testing.T) {
	var canceledCount atomic.Int32

	withMockAWS(t, func(ctx context.Context, region string, args ...string) ([]byte, error) {
		key := strings.Join(args[:min(2, len(args))], " ")
		switch key {
		case "ec2 describe-instances":
			return []byte(`{"Reservations":[{"Instances":[{"InstanceId":"i-0123456789abcdef9","InstanceType":"g4dn.xlarge","State":{"Name":"running"}}]}]}`), nil
		case "ssm get-parameter", "ec2 describe-volumes":
			select {
			case <-ctx.Done():
				canceledCount.Add(1)
				return nil, ctx.Err()
			case <-time.After(2 * time.Second):
				return nil, fmt.Errorf("expected sibling %s to be canceled on duplicate instance", key)
			}
		default:
			return nil, fmt.Errorf("unexpected aws call: %v", args)
		}
	})

	env := &config.Env{Values: map[string]string{
		"AWS_REGION":        "ap-southeast-1",
		"AWS_INSTANCE_NAME": "cloudrig-box",
		"AWS_INSTANCE_TYPE": "g4dn.xlarge",
		"AWS_DISK_GB":       "80",
		"AWS_GAMES_DISK_GB": "100",
		"AWS_DISK_TYPE":     "gp3",
		"VM_OS_MODE":        "linux",
	}}

	err := CreateInstanceWithOptions(context.Background(), env, CreateOptions{})
	if err == nil || !strings.Contains(err.Error(), "already exists") || !strings.Contains(err.Error(), "i-0123456789abcdef9") {
		t.Fatalf("expected duplicate instance error, got: %v", err)
	}
	if got := canceledCount.Load(); got != 2 {
		t.Fatalf("expected 2 sibling pre-launch lookups to be canceled, got %d", got)
	}
}

func TestCreateInstancePostLaunchErrorCancelsSiblings(t *testing.T) {
	cases := []struct {
		name        string
		failKey     string
		wantErrText string
	}{
		{
			name:        "watchdog failure cancels instance wait",
			failKey:     "sts get-caller-identity",
			wantErrText: "configure AWS daily stop schedule",
		},
		{
			name:        "instance-running failure cancels watchdog",
			failKey:     "ec2 wait instance-running",
			wantErrText: "wait for instance i-0123456789abcdef0 to run before tagging games volume",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var tagCalled atomic.Bool
			var canceledSiblings atomic.Int32

			withMockAWS(t, func(ctx context.Context, region string, args ...string) ([]byte, error) {
				key := strings.Join(args[:min(2, len(args))], " ")
				if key == "ec2 wait" && len(args) >= 3 {
					key = strings.Join(args[:3], " ")
				}
				if key == tc.failKey {
					return nil, errors.New("boom")
				}
				switch key {
				case "ec2 describe-instances":
					if slices.Contains(args, "--instance-ids") {
						return []byte(`{"Reservations":[{"Instances":[{"InstanceId":"i-0123456789abcdef0","BlockDeviceMappings":[{"DeviceName":"/dev/sdf","Ebs":{"VolumeId":"vol-0123456789abcdef0"}}]}]}]}`), nil
					}
					return []byte(`{"Reservations":[]}`), nil
				case "ssm get-parameter":
					return []byte("ami-0123456789abcdef0\n"), nil
				case "ec2 describe-volumes":
					return []byte(`{"Volumes":[]}`), nil
				case "ec2 describe-instance-type-offerings":
					return []byte(`{"InstanceTypeOfferings":[{"Location":"ap-southeast-1a"}]}`), nil
				case "ec2 run-instances":
					return []byte(`{"Instances":[{"InstanceId":"i-0123456789abcdef0","Placement":{"AvailabilityZone":"ap-southeast-1a"}}]}`), nil
				case "ec2 wait instance-running", "sts get-caller-identity", "iam get-role", "scheduler get-schedule":
					select {
					case <-ctx.Done():
						canceledSiblings.Add(1)
						return nil, ctx.Err()
					case <-time.After(2 * time.Second):
						return nil, fmt.Errorf("expected sibling %s to be canceled", key)
					}
				case "ec2 create-tags":
					tagCalled.Store(true)
					return []byte(`{}`), nil
				case "ec2 terminate-instances", "ec2 wait volume-available", "ec2 delete-volume", "scheduler delete-schedule":
					return []byte(`{}`), nil
				default:
					return nil, fmt.Errorf("unexpected aws call: %v", args)
				}
			})

			env := &config.Env{Values: map[string]string{
				"AWS_REGION":          "ap-southeast-1",
				"AWS_INSTANCE_NAME":   "cloudrig-box",
				"AWS_INSTANCE_TYPE":   "g4dn.xlarge",
				"AWS_DISK_GB":         "80",
				"AWS_GAMES_DISK_GB":   "100",
				"AWS_DISK_TYPE":       "gp3",
				"VM_OS_MODE":          "linux",
				"AWS_DAILY_STOP_CRON": "0 4 * * *",
				"AWS_TIMEZONE":        "UTC",
			}}

			err := CreateInstanceWithOptions(context.Background(), env, CreateOptions{})
			if err == nil || !strings.Contains(err.Error(), tc.wantErrText) || !strings.Contains(err.Error(), "boom") {
				t.Fatalf("expected error containing %q and %q, got: %v", tc.wantErrText, "boom", err)
			}
			if tagCalled.Load() {
				t.Fatalf("ec2 create-tags must not be called when readiness fails")
			}
			if canceledSiblings.Load() == 0 {
				t.Fatalf("expected sibling post-launch calls to observe context cancellation")
			}
		})
	}
}

func TestLinuxUserDataSizeLimitAndHardening(t *testing.T) {
	env := baseAWSEnv(map[string]string{
		"VM_OS_MODE": "linux",
	})
	script, err := gcp.BuildStartupScript(env)
	if err != nil {
		t.Fatalf("BuildStartupScript: %v", err)
	}
	compressed, err := gzipUserData(script)
	if err != nil {
		t.Fatalf("gzipUserData: %v", err)
	}
	if len(compressed) > maxUserDataBytes {
		t.Fatalf("compressed Linux EC2 user-data is %d bytes, exceeding maxUserDataBytes (%d)", len(compressed), maxUserDataBytes)
	}
	archIdx := strings.Index(script, "dpkg --add-architecture i386")
	aptIdx := strings.Index(script, "apt-get update -y")
	if archIdx == -1 || aptIdx == -1 || archIdx >= aptIdx {
		t.Fatalf("expected dpkg --add-architecture i386 (idx %d) before apt-get update -y (idx %d)", archIdx, aptIdx)
	}
	if !strings.Contains(script, "/var/lib/cloudrig/cloudrig-failed") {
		t.Fatalf("expected Linux bootstrap script to reference /var/lib/cloudrig/cloudrig-failed")
	}
}

func TestBuildWindowsUserDataReadyGuardDriverRebootAndSizeLimit(t *testing.T) {
	env := &config.Env{
		Values: map[string]string{
			"VM_OS_MODE":             "windows",
			"TAILSCALE_AUTH_KEY":     "tskey-auth-aws-single-use",
			"TAILSCALE_HOSTNAME":     "aws-win-rig",
			"SUNSHINE_USER":          "cloudrig",
			"SUNSHINE_PASS":          "Str0ng!Pass#123456",
			"WIN_PASSWORD":           "WinStr0ng!Pass#9876",
			"GAME_IDLE_MIN":          "20",
			"GAME_MAX_SESSION_HOURS": "6",
		},
	}

	userData, err := buildWindowsUserData(env, "")
	if err != nil {
		t.Fatalf("buildWindowsUserData default failed: %v", err)
	}
	if len(userData) > maxUserDataBytes {
		t.Fatalf("AWS default Windows user-data is %d bytes, exceeds maxUserDataBytes (%d)", len(userData), maxUserDataBytes)
	}

	decodeHeredoc := func(marker string) string {
		t.Helper()
		re := regexp.MustCompile(`(?s)<<'` + regexp.QuoteMeta(marker) + `'[^\n]*\n([A-Za-z0-9+/=\r\n]+)\n` + regexp.QuoteMeta(marker))
		m := re.FindStringSubmatch(userData)
		if len(m) < 2 {
			t.Fatalf("heredoc marker %s not found in AWS user-data", marker)
		}
		decoded, err := base64.StdEncoding.DecodeString(strings.TrimSpace(m[1]))
		if err != nil {
			t.Fatalf("base64 decode %s: %v", marker, err)
		}
		gz, err := gzip.NewReader(bytes.NewReader(decoded))
		if err != nil {
			t.Fatalf("gzip reader %s: %v", marker, err)
		}
		defer gz.Close()
		raw, err := io.ReadAll(gz)
		if err != nil {
			t.Fatalf("gunzip %s: %v", marker, err)
		}
		return string(raw)
	}

	stagedBootstrap := decodeHeredoc("CLOUDRIG_BOOTSTRAP_B64")
	for _, want := range []string{
		"if (Test-Path 'C:\\cloudrig-ready')",
		"if (-not (Test-Path (Join-Path $sunConfDir 'sunshine.conf')))",
		"$rebootMarker = Join-Path $crDir 'driver-reboot-done'",
		"Restart-Computer -Force",
	} {
		if !strings.Contains(stagedBootstrap, want) {
			t.Fatalf("AWS staged bootstrap.ps1 missing %q", want)
		}
	}

	stagedBoot := decodeHeredoc("CLOUDRIG_BOOT_B64")
	for _, want := range []string{
		"$isReady = Test-Path 'C:\\cloudrig-ready'",
		"if (-not $ranMeta -and -not $isReady -and (Test-Path 'C:\\ProgramData\\CloudRig\\bootstrap.ps1'))",
		"& 'C:\\ProgramData\\CloudRig\\bootstrap.ps1'",
	} {
		if !strings.Contains(stagedBoot, want) {
			t.Fatalf("AWS staged boot.ps1 missing %q", want)
		}
	}

	// Verify AWS_CUSTOM_AMI user-data stays lightweight and is not filtered out by boot.ps1.
	customUserData, err := buildWindowsUserData(env, "ami-0123456789abcdef0")
	if err != nil {
		t.Fatalf("buildWindowsUserData custom AMI failed: %v", err)
	}
	if len(customUserData) > maxUserDataBytes {
		t.Fatalf("AWS custom AMI user-data is %d bytes, exceeds maxUserDataBytes (%d)", len(customUserData), maxUserDataBytes)
	}
	if strings.Contains(customUserData, "Invoke-CloudRigInstaller") {
		t.Fatalf("AWS custom AMI user-data must not contain Invoke-CloudRigInstaller marker")
	}
	if !strings.Contains(customUserData, "watchdog.json") {
		t.Fatalf("expected AWS custom AMI user-data to update watchdog.json")
	}
}

func TestLifecycleOperationsSkipPricingSubprocesses(t *testing.T) {
	for _, tc := range []struct {
		name      string
		lifecycle string
	}{
		{name: "spot", lifecycle: "spot"},
		{name: "ondemand", lifecycle: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			origStartPoll := startPollDelay
			startPollDelay = time.Millisecond
			t.Cleanup(func() {
				startPollDelay = origStartPoll
			})

			makeDescribe := func(state, ip string) []byte {
				inst := map[string]any{
					"InstanceId":      "i-0123456789abcdef0",
					"InstanceType":    "g4dn.xlarge",
					"PublicIpAddress": ip,
					"State":           map[string]any{"Name": state},
					"Tags":            []any{map[string]any{"Key": "Name", "Value": "cloudrig-box"}},
				}
				if tc.lifecycle != "" {
					inst["InstanceLifecycle"] = tc.lifecycle
					inst["SpotInstanceRequestId"] = "sir-12345678"
				}
				raw, _ := json.Marshal(map[string]any{
					"Reservations": []any{map[string]any{"Instances": []any{inst}}},
				})
				return raw
			}

			var pricingCalls atomic.Int32
			describeState := "stopped"
			describeIP := ""
			describeSeq := []string{}
			describeIdx := 0

			withMockAWS(t, func(_ context.Context, _ string, args ...string) ([]byte, error) {
				if len(args) < 2 {
					t.Fatalf("unexpected short args: %v", args)
				}
				cmd := args[0] + " " + args[1]
				switch cmd {
				case "pricing get-products", "ec2 describe-spot-price-history":
					pricingCalls.Add(1)
					t.Errorf("unexpected pricing subprocess during lifecycle op: %v", args)
					return nil, errors.New("pricing subprocess should not be called")
				case "ec2 describe-instances":
					state := describeState
					if len(describeSeq) > 0 {
						idx := describeIdx
						if idx >= len(describeSeq) {
							idx = len(describeSeq) - 1
						}
						state = describeSeq[idx]
						describeIdx++
					}
					if state == "NOT_FOUND" {
						return []byte(`{"Reservations":[]}`), nil
					}
					return makeDescribe(state, describeIP), nil
				case "ec2 describe-instance-type-offerings":
					return []byte(`{"InstanceTypeOfferings":[{"Location":"ap-southeast-1a"}]}`), nil
				case "ec2 run-instances":
					return []byte(`{"Instances":[{"InstanceId":"i-0123456789abcdef0","Placement":{"AvailabilityZone":"ap-southeast-1a"}}]}`), nil
				case "ec2 start-instances", "ec2 stop-instances", "ec2 terminate-instances", "ec2 cancel-spot-instance-requests",
					"ec2 create-tags", "ec2 modify-instance-metadata-options", "ec2 modify-instance-attribute":
					return []byte(`{}`), nil
				case "scheduler delete-schedule":
					return []byte(`{}`), nil
				default:
					t.Fatalf("unexpected aws command: %v", args)
					return nil, nil
				}
			})

			env := testAWSEnv(map[string]string{
				"AWS_SPOT": func() string {
					if tc.lifecycle == "spot" {
						return "1"
					}
					return "0"
				}(),
			})

			// 1. CreateInstanceWithOptions (existing instance guard -> error, no pricing)
			describeState = "running"
			describeIP = "198.51.100.10"
			if err := CreateInstanceWithOptions(context.Background(), env, CreateOptions{}); err == nil {
				t.Fatalf("expected duplicate-instance error from CreateInstanceWithOptions")
			}

			// 2. CreateInstanceWithOptions (fresh launch, no pricing)
			describeState = "NOT_FOUND"
			if err := CreateInstanceWithOptions(context.Background(), env, CreateOptions{}); err != nil {
				t.Fatalf("CreateInstanceWithOptions failed: %v", err)
			}

			// 3. StartInstance (requireExistingInstance + WaitUntilRunning)
			describeSeq = []string{"stopped", "pending", "running"}
			describeIdx = 0
			describeIP = "198.51.100.11"
			if err := StartInstance(context.Background(), env); err != nil {
				t.Fatalf("StartInstance failed: %v", err)
			}
			describeSeq = nil

			// 4. StopInstance
			describeState = "running"
			if err := StopInstance(context.Background(), env); err != nil {
				t.Fatalf("StopInstance failed: %v", err)
			}

			// 5. WaitUntilRunning
			describeSeq = []string{"pending", "running"}
			describeIdx = 0
			if st, err := WaitUntilRunning(context.Background(), env); err != nil || st.Status != "RUNNING" || st.EstHourlyUSD != 0 {
				t.Fatalf("WaitUntilRunning = (%+v, %v), want RUNNING with EstHourlyUSD=0", st, err)
			}

			// 6. WaitUntilRunningByID
			describeSeq = []string{"pending", "running"}
			describeIdx = 0
			if st, err := WaitUntilRunningByID(context.Background(), "ap-southeast-1", "i-0123456789abcdef0"); err != nil || st.Status != "RUNNING" || st.EstHourlyUSD != 0 {
				t.Fatalf("WaitUntilRunningByID = (%+v, %v), want RUNNING with EstHourlyUSD=0", st, err)
			}
			describeSeq = nil

			// 7. DeleteInstance
			describeState = "stopped"
			if err := DeleteInstance(context.Background(), env, false); err != nil {
				t.Fatalf("DeleteInstance failed: %v", err)
			}

			// 8. DeleteInstanceByID
			if err := DeleteInstanceByID(context.Background(), "ap-southeast-1", "i-0123456789abcdef0", false); err != nil {
				t.Fatalf("DeleteInstanceByID failed: %v", err)
			}

			if got := pricingCalls.Load(); got != 0 {
				t.Fatalf("expected 0 pricing subprocess calls across lifecycle ops, got %d", got)
			}
		})
	}
}

func TestGetStatusAndWithoutPricingMetadataParity(t *testing.T) {
	pricingPayload := `{"PriceList":["{\"terms\":{\"OnDemand\":{\"SKU.OFFER\":{\"priceDimensions\":{\"SKU.OFFER.DIM\":{\"unit\":\"Hrs\",\"pricePerUnit\":{\"USD\":\"0.7360000000\"}}}}}}}"]}`
	spotPayload := `{"SpotPriceHistory":[{"InstanceType":"g4dn.xlarge","SpotPrice":"0.2210"}]}`

	for _, tc := range []struct {
		name      string
		lifecycle string
		wantUSD   float64
	}{
		{name: "ondemand", lifecycle: "", wantUSD: 0.74},
		{name: "spot", lifecycle: "spot", wantUSD: 0.22},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inst := map[string]any{
				"InstanceId":      "i-0123456789abcdef9",
				"InstanceType":    "g4dn.xlarge",
				"PublicIpAddress": "203.0.113.42",
				"LaunchTime":      "2026-12-12T10:15:30Z",
				"State":           map[string]any{"Name": "running"},
				"Tags":            []any{map[string]any{"Key": "Name", "Value": "cloudrig-box"}},
				"BlockDeviceMappings": []any{
					map[string]any{"Ebs": map[string]any{"VolumeId": "vol-11111111"}},
				},
			}
			if tc.lifecycle != "" {
				inst["InstanceLifecycle"] = tc.lifecycle
				inst["SpotInstanceRequestId"] = "sir-87654321"
			}
			describeRaw, _ := json.Marshal(map[string]any{
				"Reservations": []any{map[string]any{"Instances": []any{inst}}},
			})

			var pricingCalls atomic.Int32
			withMockAWS(t, func(_ context.Context, _ string, args ...string) ([]byte, error) {
				switch strings.Join(args[:2], " ") {
				case "ec2 describe-instances":
					return describeRaw, nil
				case "pricing get-products":
					pricingCalls.Add(1)
					return []byte(pricingPayload), nil
				case "ec2 describe-spot-price-history":
					pricingCalls.Add(1)
					return []byte(spotPayload), nil
				default:
					t.Fatalf("unexpected aws call: %v", args)
					return nil, nil
				}
			})

			env := &config.Env{Values: map[string]string{
				"AWS_REGION":        "ap-southeast-1",
				"AWS_INSTANCE_NAME": "cloudrig-box",
			}}

			// WithoutPricing calls must issue 0 pricing subprocesses.
			noPriceByName, err := GetStatusWithoutPricing(context.Background(), env)
			if err != nil {
				t.Fatalf("GetStatusWithoutPricing error: %v", err)
			}
			noPriceByID, err := GetStatusByIDWithoutPricing(context.Background(), "ap-southeast-1", "i-0123456789abcdef9")
			if err != nil {
				t.Fatalf("GetStatusByIDWithoutPricing error: %v", err)
			}
			if got := pricingCalls.Load(); got != 0 {
				t.Fatalf("expected 0 pricing calls for *WithoutPricing helpers, got %d", got)
			}
			if noPriceByName.EstHourlyUSD != 0 || noPriceByID.EstHourlyUSD != 0 {
				t.Fatalf("expected EstHourlyUSD == 0 for *WithoutPricing, got name=%v id=%v", noPriceByName.EstHourlyUSD, noPriceByID.EstHourlyUSD)
			}

			// Priced calls must populate EstHourlyUSD and match all other metadata fields.
			pricedByName, err := GetStatus(context.Background(), env)
			if err != nil {
				t.Fatalf("GetStatus error: %v", err)
			}
			pricedByID, err := GetStatusByID(context.Background(), "ap-southeast-1", "i-0123456789abcdef9")
			if err != nil {
				t.Fatalf("GetStatusByID error: %v", err)
			}
			if pricedByName.EstHourlyUSD != tc.wantUSD || pricedByID.EstHourlyUSD != tc.wantUSD {
				t.Fatalf("priced EstHourlyUSD = (name:%v, id:%v), want %v", pricedByName.EstHourlyUSD, pricedByID.EstHourlyUSD, tc.wantUSD)
			}

			// Zero out EstHourlyUSD on priced copies and assert full metadata equality.
			wantByName := *pricedByName
			wantByName.EstHourlyUSD = 0
			if !statusMetadataEqual(&wantByName, noPriceByName) {
				t.Fatalf("GetStatusWithoutPricing metadata mismatch:\ngot:  %+v\nwant: %+v", noPriceByName, &wantByName)
			}
			wantByID := *pricedByID
			wantByID.EstHourlyUSD = 0
			if !statusMetadataEqual(&wantByID, noPriceByID) {
				t.Fatalf("GetStatusByIDWithoutPricing metadata mismatch:\ngot:  %+v\nwant: %+v", noPriceByID, &wantByID)
			}
		})
	}
}

func statusMetadataEqual(a, b *InstanceStatus) bool {
	return a.Provider == b.Provider &&
		a.Exists == b.Exists &&
		a.InstanceID == b.InstanceID &&
		a.SpotInstanceRequestID == b.SpotInstanceRequestID &&
		slices.Equal(a.VolumeIDs, b.VolumeIDs) &&
		a.Name == b.Name &&
		a.Region == b.Region &&
		a.MachineType == b.MachineType &&
		a.Spot == b.Spot &&
		a.Status == b.Status &&
		a.ExternalIP == b.ExternalIP &&
		a.EstHourlyUSD == b.EstHourlyUSD &&
		a.LastStartTime == b.LastStartTime
}

func TestSubprocessLatencyMultiPollAndRepeatedErrorStatus(t *testing.T) {
	const (
		describeDelay = 10 * time.Millisecond
		pricingDelay  = 50 * time.Millisecond
	)

	origStartPoll := startPollDelay
	startPollDelay = time.Millisecond
	t.Cleanup(func() {
		startPollDelay = origStartPoll
	})

	env := &config.Env{Values: map[string]string{
		"AWS_REGION":        "ap-southeast-1",
		"AWS_INSTANCE_NAME": "cloudrig-box",
	}}

	makeOnDemandDescribe := func(state string) []byte {
		raw, _ := json.Marshal(map[string]any{
			"Reservations": []any{
				map[string]any{
					"Instances": []any{
						map[string]any{
							"InstanceId":      "i-0123456789abcdef8",
							"InstanceType":    "g4dn.xlarge",
							"PublicIpAddress": "203.0.113.99",
							"State":           map[string]any{"Name": state},
							"Tags":            []any{map[string]any{"Key": "Name", "Value": "cloudrig-box"}},
						},
					},
				},
			},
		})
		return raw
	}

	t.Run("multi-poll WaitUntilRunning avoids pricing delay", func(t *testing.T) {
		states := []string{"pending", "pending", "pending", "running"}

		// Measure legacy-style polling (GetStatus on every poll with failing pricing, no cache).
		var legacyDescribeCalls, legacyPricingCalls atomic.Int32
		withMockAWS(t, func(_ context.Context, _ string, args ...string) ([]byte, error) {
			switch strings.Join(args[:2], " ") {
			case "ec2 describe-instances":
				time.Sleep(describeDelay)
				idx := int(legacyDescribeCalls.Add(1)) - 1
				if idx >= len(states) {
					idx = len(states) - 1
				}
				return makeOnDemandDescribe(states[idx]), nil
			case "pricing get-products":
				time.Sleep(pricingDelay)
				legacyPricingCalls.Add(1)
				return nil, errors.New("AccessDeniedException: User is not authorized to perform: pricing:GetProducts")
			default:
				t.Fatalf("unexpected aws call: %v", args)
				return nil, nil
			}
		})
		legacyStart := time.Now()
		for range states {
			// Clear cache before each poll to simulate pre-fix uncached failure behavior.
			_ = os.Remove(onDemandPriceCachePath("ap-southeast-1"))
			if _, err := GetStatus(context.Background(), env); err != nil {
				t.Fatalf("legacy GetStatus failed: %v", err)
			}
		}
		legacyElapsed := time.Since(legacyStart)

		// Measure decoupled WaitUntilRunning (uses GetStatusWithoutPricing).
		var afterDescribeCalls, afterPricingCalls atomic.Int32
		withMockAWS(t, func(_ context.Context, _ string, args ...string) ([]byte, error) {
			switch strings.Join(args[:2], " ") {
			case "ec2 describe-instances":
				time.Sleep(describeDelay)
				idx := int(afterDescribeCalls.Add(1)) - 1
				if idx >= len(states) {
					idx = len(states) - 1
				}
				return makeOnDemandDescribe(states[idx]), nil
			case "pricing get-products":
				time.Sleep(pricingDelay)
				afterPricingCalls.Add(1)
				return nil, errors.New("AccessDeniedException: User is not authorized to perform: pricing:GetProducts")
			default:
				t.Fatalf("unexpected aws call: %v", args)
				return nil, nil
			}
		})
		afterStart := time.Now()
		st, err := WaitUntilRunning(context.Background(), env)
		afterElapsed := time.Since(afterStart)
		if err != nil || st.Status != "RUNNING" {
			t.Fatalf("WaitUntilRunning = (%+v, %v), want RUNNING", st, err)
		}

		t.Logf("WaitUntilRunning (4 polls): before=%d subprocesses (%d pricing) in %v | after=%d subprocesses (%d pricing) in %v",
			legacyDescribeCalls.Load()+legacyPricingCalls.Load(), legacyPricingCalls.Load(), legacyElapsed,
			afterDescribeCalls.Load()+afterPricingCalls.Load(), afterPricingCalls.Load(), afterElapsed)

		if afterPricingCalls.Load() != 0 {
			t.Fatalf("WaitUntilRunning pricing calls = %d, want 0", afterPricingCalls.Load())
		}
		if afterElapsed >= legacyElapsed {
			t.Fatalf("expected decoupled WaitUntilRunning (%v) to be faster than legacy (%v)", afterElapsed, legacyElapsed)
		}
	})

	t.Run("repeated GetStatus error path caches negative backoff", func(t *testing.T) {
		const polls = 5

		// Baseline without negative cache (clearing cache between polls).
		var beforePricingCalls atomic.Int32
		withMockAWS(t, func(_ context.Context, _ string, args ...string) ([]byte, error) {
			switch strings.Join(args[:2], " ") {
			case "ec2 describe-instances":
				time.Sleep(describeDelay)
				return makeOnDemandDescribe("running"), nil
			case "pricing get-products":
				time.Sleep(pricingDelay)
				beforePricingCalls.Add(1)
				return nil, errors.New("AccessDeniedException: User is not authorized to perform: pricing:GetProducts")
			default:
				t.Fatalf("unexpected aws call: %v", args)
				return nil, nil
			}
		})
		beforeStart := time.Now()
		for range polls {
			_ = os.Remove(onDemandPriceCachePath("ap-southeast-1"))
			if _, err := GetStatus(context.Background(), env); err != nil {
				t.Fatalf("GetStatus failed: %v", err)
			}
		}
		beforeElapsed := time.Since(beforeStart)

		// With negative backoff cache active across repeated refreshes.
		var afterPricingCalls atomic.Int32
		withMockAWS(t, func(_ context.Context, _ string, args ...string) ([]byte, error) {
			switch strings.Join(args[:2], " ") {
			case "ec2 describe-instances":
				time.Sleep(describeDelay)
				return makeOnDemandDescribe("running"), nil
			case "pricing get-products":
				time.Sleep(pricingDelay)
				afterPricingCalls.Add(1)
				return nil, errors.New("AccessDeniedException: User is not authorized to perform: pricing:GetProducts")
			default:
				t.Fatalf("unexpected aws call: %v", args)
				return nil, nil
			}
		})
		afterStart := time.Now()
		for range polls {
			st, err := GetStatus(context.Background(), env)
			if err != nil {
				t.Fatalf("GetStatus failed: %v", err)
			}
			if st.EstHourlyUSD != 0 {
				t.Fatalf("EstHourlyUSD = %v, want 0 on permission failure", st.EstHourlyUSD)
			}
		}
		afterElapsed := time.Since(afterStart)

		t.Logf("Repeated GetStatus (%d refreshes on IAM error): before=%d pricing calls in %v | after=%d pricing calls in %v",
			polls, beforePricingCalls.Load(), beforeElapsed, afterPricingCalls.Load(), afterElapsed)

		if beforePricingCalls.Load() != polls {
			t.Fatalf("baseline pricing calls = %d, want %d", beforePricingCalls.Load(), polls)
		}
		if afterPricingCalls.Load() != 1 {
			t.Fatalf("cached error-path pricing calls = %d, want 1", afterPricingCalls.Load())
		}
		if afterElapsed >= beforeElapsed {
			t.Fatalf("expected negative-cached GetStatus (%v) to be faster than uncached (%v)", afterElapsed, beforeElapsed)
		}
	})
}

func TestDeleteInstanceByIDDeletesScheduleAndScopedVolumesOnly(t *testing.T) {
	const (
		targetInstID       = "i-0123456789abcdef9"
		targetInstName     = "cloudrig-secondary"
		targetAttachedVol  = "vol-0000000000000011"
		targetGamesVol     = "vol-0000000000000012"
		siblingGamesVol    = "vol-0000000000000099"
		expectedSchedName  = "cloudrig-secondary-daily-stop"
		expectedGamesTagNm = "cloudrig-secondary-games"
	)

	var (
		deletedSchedules []string
		deletedVols      []string
		capturedFilters  []ec2Filter
	)

	stubAWS(t, func(ctx context.Context, region string, args ...string) ([]byte, error) {
		switch {
		case len(args) >= 2 && args[0] == "ec2" && args[1] == "describe-instances":
			return []byte(`{
				"Reservations": [{
					"Instances": [{
						"InstanceId": "` + targetInstID + `",
						"State": {"Name": "running"},
						"Tags": [{"Key": "Name", "Value": "` + targetInstName + `"}],
						"BlockDeviceMappings": [{"Ebs": {"VolumeId": "` + targetAttachedVol + `"}}]
					}]
				}]
			}`), nil
		case len(args) >= 2 && args[0] == "ec2" && args[1] == "terminate-instances":
			return []byte(`{}`), nil
		case len(args) >= 2 && args[0] == "scheduler" && args[1] == "delete-schedule":
			name, ok := findArgValue(args, "--name")
			if !ok {
				t.Fatalf("missing --name in scheduler delete-schedule: %v", args)
			}
			deletedSchedules = append(deletedSchedules, name)
			return []byte(`{}`), nil
		case len(args) >= 2 && args[0] == "ec2" && args[1] == "describe-volumes" && slices.Contains(args, "--volume-ids"):
			volID, _ := findArgValue(args, "--volume-ids")
			return []byte(`{"Volumes":[{"VolumeId":"` + volID + `","State":"available"}]}`), nil
		case len(args) >= 2 && args[0] == "ec2" && args[1] == "describe-volumes" && slices.Contains(args, "--filters"):
			rawFilters, ok := findArgValue(args, "--filters")
			if !ok {
				t.Fatalf("missing --filters in describe-volumes: %v", args)
			}
			if err := json.Unmarshal([]byte(rawFilters), &capturedFilters); err != nil {
				t.Fatalf("unmarshal filters: %v", err)
			}
			// Simulate AWS EC2 filtering by tag:Name; sibling volume would be returned if filter were missing!
			hasNameFilter := false
			for _, f := range capturedFilters {
				if f.Name == "tag:Name" && slices.Equal(f.Values, []string{expectedGamesTagNm}) {
					hasNameFilter = true
				}
			}
			if hasNameFilter {
				return []byte(`{"Volumes":[{"VolumeId":"` + targetGamesVol + `"}]}`), nil
			}
			return []byte(`{"Volumes":[{"VolumeId":"` + targetGamesVol + `"},{"VolumeId":"` + siblingGamesVol + `"}]}`), nil
		case len(args) >= 2 && args[0] == "ec2" && args[1] == "delete-volume":
			volID, _ := findArgValue(args, "--volume-id")
			deletedVols = append(deletedVols, volID)
			return []byte(`{}`), nil
		default:
			t.Fatalf("unexpected AWS command: %v", args)
			return nil, nil
		}
	})

	if err := DeleteInstanceByID(context.Background(), "ap-southeast-1", targetInstID, false); err != nil {
		t.Fatalf("DeleteInstanceByID() error: %v", err)
	}
	if !slices.Equal(deletedSchedules, []string{expectedSchedName}) {
		t.Fatalf("deleted schedules = %v, want [%s]", deletedSchedules, expectedSchedName)
	}

	// Default env points to a DIFFERENT primary VM name ("cloudrig-box").
	env := testAWSEnv(map[string]string{"AWS_INSTANCE_NAME": "cloudrig-box"})
	n, err := DeleteRelatedVolumes(context.Background(), env)
	if err != nil {
		t.Fatalf("DeleteRelatedVolumes() error: %v", err)
	}
	if n != 2 {
		t.Fatalf("deleted count = %d, want 2 (deletedVols=%v)", n, deletedVols)
	}
	if slices.Contains(deletedVols, siblingGamesVol) {
		t.Fatalf("sibling volume %s must NOT be deleted! deletedVols=%v", siblingGamesVol, deletedVols)
	}
	wantDeleted := []string{targetAttachedVol, targetGamesVol}
	if !slices.Equal(deletedVols, wantDeleted) {
		t.Fatalf("deletedVols = %v, want %v", deletedVols, wantDeleted)
	}
	hasNameFilter := false
	for _, f := range capturedFilters {
		if f.Name == "tag:Name" && slices.Equal(f.Values, []string{expectedGamesTagNm}) {
			hasNameFilter = true
		}
	}
	if !hasNameFilter {
		t.Fatalf("expected tag:Name=%s filter in describe-volumes, got %+v", expectedGamesTagNm, capturedFilters)
	}
}

func TestTestConnection(t *testing.T) {
	origRunner := runAWSFunc
	t.Cleanup(func() { runAWSFunc = origRunner })

	t.Run("succeeds with caller identity", func(t *testing.T) {
		var gotRegion string
		var gotArgs []string
		runAWSFunc = func(ctx context.Context, region string, args ...string) ([]byte, error) {
			gotRegion = region
			gotArgs = append([]string(nil), args...)
			return []byte(`{"UserId":"AIDAEXAMPLE","Account":"123456789012","Arn":"arn:aws:iam::123456789012:user/cloudrig"}`), nil
		}

		env := testStartAWSEnv(t)
		id, err := TestConnection(context.Background(), env)
		if err != nil {
			t.Fatalf("TestConnection() error: %v", err)
		}
		if gotRegion != "ap-southeast-1" {
			t.Fatalf("region = %q, want ap-southeast-1", gotRegion)
		}
		if !slices.Equal(gotArgs, []string{"sts", "get-caller-identity"}) {
			t.Fatalf("args = %v, want [sts get-caller-identity]", gotArgs)
		}
		if id.Account != "123456789012" || id.ARN != "arn:aws:iam::123456789012:user/cloudrig" {
			t.Fatalf("unexpected identity: %+v", id)
		}
	})

	t.Run("falls back to us-east-1 when AWS_REGION is empty", func(t *testing.T) {
		var gotRegion string
		runAWSFunc = func(ctx context.Context, region string, args ...string) ([]byte, error) {
			gotRegion = region
			return []byte(`{"Account":"123456789012","Arn":"arn:aws:iam::123456789012:root"}`), nil
		}
		env := &config.Env{Values: map[string]string{}}
		if _, err := TestConnection(context.Background(), env); err != nil {
			t.Fatalf("TestConnection() error: %v", err)
		}
		if gotRegion != "us-east-1" {
			t.Fatalf("region = %q, want us-east-1", gotRegion)
		}
	})

	t.Run("redacts secret values on error", func(t *testing.T) {
		runAWSFunc = func(ctx context.Context, region string, args ...string) ([]byte, error) {
			return nil, errors.New("InvalidClientTokenId AWS_SECRET_ACCESS_KEY=SuperSecretKey999")
		}
		env := testStartAWSEnv(t)
		_, err := TestConnection(context.Background(), env)
		if err == nil {
			t.Fatal("expected error")
		}
		if strings.Contains(err.Error(), "SuperSecretKey999") {
			t.Fatalf("error leaked secret: %v", err)
		}
	})
}

func TestLinuxUserDataWatchdogGraceWithinLimit(t *testing.T) {
	env := baseAWSEnv(map[string]string{
		"VM_OS_MODE":             "linux",
		"GAME_IDLE_MIN":          "15",
		"GAME_MAX_SESSION_HOURS": "6",
	})
	script, err := gcp.BuildStartupScript(env)
	if err != nil {
		t.Fatalf("BuildStartupScript: %v", err)
	}
	compressed, err := gzipUserData(script)
	if err != nil {
		t.Fatalf("gzipUserData: %v", err)
	}
	if len(compressed) > maxUserDataBytes {
		t.Fatalf("gzipped Linux user-data is %d bytes, exceeds maxUserDataBytes (%d)", len(compressed), maxUserDataBytes)
	}
	for _, want := range []string{"/sbin/shutdown -h +2", "/sbin/shutdown -c", "notify-send", "DISPLAY=:0"} {
		if !strings.Contains(script, want) {
			t.Errorf("Linux startup script missing %q", want)
		}
	}
	if strings.Contains(script, "/sbin/shutdown -h now") {
		t.Errorf("Linux startup script must not use immediate '/sbin/shutdown -h now'")
	}
}
