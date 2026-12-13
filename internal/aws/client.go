// Package aws provides AWS EC2 Spot GPU lifecycle commands using the local
// AWS CLI so credentials and SigV4 signing work seamlessly on Windows.
package aws

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/skyzea1/cloudrig-slint/internal/config"
	"github.com/skyzea1/cloudrig-slint/internal/gcp"
)

// InstanceStatus mirrors the normalized status JSON used by the Rust GUI.
type InstanceStatus struct {
	Provider     string  `json:"provider"`
	Exists       bool    `json:"exists"`
	InstanceID   string  `json:"instance_id,omitempty"`
	Name         string  `json:"name"`
	Region       string  `json:"region"`
	MachineType  string  `json:"machine_type"`
	Spot         bool    `json:"spot"`
	Status       string  `json:"status"`
	ExternalIP   string  `json:"external_ip,omitempty"`
	EstHourlyUSD float64 `json:"est_hourly_usd"`
}

// FindAWSCLI prefers the official AWS CLI v2 native Windows binary over broken
// Python pip shims (e.g. ~/.local/bin/aws.cmd) when present.
func FindAWSCLI() string {
	if runtime.GOOS == "windows" {
		candidates := []string{
			filepath.Join(os.Getenv("ProgramFiles"), "Amazon", "AWSCLIV2", "aws.exe"),
			filepath.Join(os.Getenv("ProgramFiles(x86)"), "Amazon", "AWSCLIV2", "aws.exe"),
		}
		for _, c := range candidates {
			if _, err := os.Stat(c); err == nil {
				return c
			}
		}
	}
	return "aws"
}

const maxUserDataBytes = 16384

var runAWSFunc = defaultRunAWS

func redactAWSArgs(args []string) []string {
	redacted := make([]string, len(args))
	copy(redacted, args)
	for i := 0; i < len(redacted); i++ {
		if redacted[i] == "--user-data" && i+1 < len(redacted) {
			redacted[i+1] = "<redacted>"
			i++
		} else if strings.HasPrefix(redacted[i], "--user-data=") {
			redacted[i] = "--user-data=<redacted>"
		}
	}
	return redacted
}

func defaultRunAWS(ctx context.Context, region string, args ...string) ([]byte, error) {
	full := append([]string{"--region", region, "--output", "json"}, args...)
	cmd := exec.CommandContext(ctx, FindAWSCLI(), full...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return nil, fmt.Errorf("aws %s failed: %s: %w", strings.Join(redactAWSArgs(args), " "), strings.TrimSpace(string(out)), err)
	}
	return out, nil
}

func runAWS(ctx context.Context, region string, args ...string) ([]byte, error) {
	return runAWSFunc(ctx, region, args...)
}

// GetStatus looks up the CloudRig EC2 instance by its Name tag.
func GetStatus(ctx context.Context, env *config.Env) (*InstanceStatus, error) {
	region := env.Get("AWS_REGION")
	name := env.Get("AWS_INSTANCE_NAME")
	raw, err := runAWSFunc(ctx, region, "ec2", "describe-instances",
		"--filters",
		"Name=tag:Name,Values="+name,
		"Name=instance-state-name,Values=pending,running,stopping,stopped",
	)
	if err != nil {
		return nil, err
	}
	var resp struct {
		Reservations []struct {
			Instances []struct {
				InstanceId        string `json:"InstanceId"`
				InstanceType      string `json:"InstanceType"`
				PublicIpAddress   string `json:"PublicIpAddress"`
				InstanceLifecycle string `json:"InstanceLifecycle"`
				State             struct {
					Name string `json:"Name"`
				} `json:"State"`
			} `json:"Instances"`
		} `json:"Reservations"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return nil, err
	}
	for _, r := range resp.Reservations {
		for _, inst := range r.Instances {
			return &InstanceStatus{
				Provider:     "aws",
				Exists:       true,
				InstanceID:   inst.InstanceId,
				Name:         name,
				Region:       region,
				MachineType:  inst.InstanceType,
				Spot:         inst.InstanceLifecycle == "spot",
				Status:       strings.ToUpper(inst.State.Name),
				ExternalIP:   inst.PublicIpAddress,
				EstHourlyUSD: 0,
			}, nil
		}
	}
	return &InstanceStatus{
		Provider: "aws",
		Exists:   false,
		Name:     name,
		Region:   region,
		Status:   "NOT_FOUND",
	}, nil
}

// CreateInstance launches either:
//   - Linux mode: automated Ubuntu 22.04 GPU Spot VM
//   - Windows mode (default): Ubuntu 22.04 base AMI converted to Windows 11 Pro
//     via bin456789/reinstall (Feature 2 DD image or official ISO, no Windows Server fee)
//   - Windows mode (AWS_CUSTOM_AMI set): pre-baked custom Windows AMI
func CreateInstance(ctx context.Context, env *config.Env) error {
	for _, key := range []string{"GAME_IDLE_MIN", "GAME_MAX_SESSION_HOURS"} {
		if val := strings.TrimSpace(env.Get(key)); val != "" {
			if msg := config.Validate(key, val); msg != "" {
				return fmt.Errorf("invalid safety setting %s: %s", key, msg)
			}
		}
	}
	if cron := strings.TrimSpace(env.Get("AWS_DAILY_STOP_CRON")); cron != "" {
		if _, err := ToAWSSchedulerCron(cron); err != nil {
			return fmt.Errorf("invalid AWS_DAILY_STOP_CRON: %w", err)
		}
		tz := strings.TrimSpace(env.Get("AWS_TIMEZONE"))
		if tz == "" {
			tz = "UTC"
		}
		if msg := config.ValidateTimezone(tz); msg != "" {
			return fmt.Errorf("invalid AWS_TIMEZONE: %s", msg)
		}
	}

	region := env.Get("AWS_REGION")
	name := env.Get("AWS_INSTANCE_NAME")
	instType := env.Get("AWS_INSTANCE_TYPE")
	diskGB := env.GetInt("AWS_DISK_GB", 80)
	useSpot := env.Get("AWS_SPOT") != "0"
	keyName := env.Get("AWS_KEY_NAME")
	isWindows := strings.EqualFold(strings.TrimSpace(env.Get("VM_OS_MODE")), "windows")

	var amiID string
	var userData string

	if isWindows {
		amiID = strings.TrimSpace(env.Get("AWS_CUSTOM_AMI"))
		if amiID == "" {
			// Boot free Ubuntu 22.04 and convert to Windows 11 Pro via bin456789/reinstall
			amiRaw, err := runAWSFunc(ctx, region, "ssm", "get-parameter",
				"--name", "/aws/service/canonical/ubuntu/server/22.04/stable/current/amd64/hvm/ebs-gp2/ami-id",
				"--query", "Parameter.Value", "--output", "text")
			if err != nil {
				return fmt.Errorf("resolve Ubuntu 22.04 base AMI for Windows 11 Pro reinstall: %w", err)
			}
			amiID = strings.TrimSpace(string(amiRaw))
			userData = gcp.BuildWindowsReinstallScript(env, false)
		} else {
			userData = "<powershell>\n" + gcp.BuildWindowsBootScript(env) + "</powershell>\n"
		}
	} else {
		amiRaw, err := runAWSFunc(ctx, region, "ssm", "get-parameter",
			"--name", "/aws/service/canonical/ubuntu/server/22.04/stable/current/amd64/hvm/ebs-gp2/ami-id",
			"--query", "Parameter.Value", "--output", "text")
		if err != nil {
			return fmt.Errorf("resolve Ubuntu AMI: %w", err)
		}
		amiID = strings.TrimSpace(string(amiRaw))

		script, err := gcp.BuildStartupScript(env)
		if err != nil {
			return err
		}
		userData = script
	}

	if len(userData) > maxUserDataBytes {
		return fmt.Errorf("user-data script is %d bytes, exceeding EC2 limit of %d bytes", len(userData), maxUserDataBytes)
	}

	tmpFile, err := os.CreateTemp("", "cloudrig-userdata-*")
	if err != nil {
		return fmt.Errorf("create user-data temp file: %w", err)
	}
	tmpPath := tmpFile.Name()
	defer os.Remove(tmpPath)

	// os.File.Chmod is unsupported on Windows (returns syscall.EWINDOWS).
	if runtime.GOOS != "windows" {
		if err := tmpFile.Chmod(0o600); err != nil {
			_ = tmpFile.Close()
			return fmt.Errorf("chmod user-data temp file: %w", err)
		}
	}

	if _, err := tmpFile.WriteString(userData); err != nil {
		_ = tmpFile.Close()
		return fmt.Errorf("write user-data temp file: %w", err)
	}
	if err := tmpFile.Close(); err != nil {
		return fmt.Errorf("close user-data temp file: %w", err)
	}

	diskType := strings.TrimSpace(env.Get("AWS_DISK_TYPE"))
	if diskType == "" {
		diskType = "gp3"
	}
	blockDev := fmt.Sprintf(`[{"DeviceName":"/dev/sda1","Ebs":{"VolumeSize":%d,"VolumeType":"%s","DeleteOnTermination":true}}]`, diskGB, diskType)
	tags := fmt.Sprintf(`ResourceType=instance,Tags=[{Key=Name,Value=%s},{Key=ManagedBy,Value=cloudrig-slint}]`, name)

	args := []string{
		"ec2", "run-instances",
		"--image-id", amiID,
		"--instance-type", instType,
		"--block-device-mappings", blockDev,
		"--user-data", "file://" + tmpPath,
		"--tag-specifications", tags,
	}
	if keyName != "" {
		args = append(args, "--key-name", keyName)
	}
	if useSpot {
		args = append(args, "--instance-market-options", `{"MarketType":"spot","SpotOptions":{"SpotInstanceType":"persistent","InstanceInterruptionBehavior":"stop"}}`)
	}

	raw, err := runAWS(ctx, region, args...)
	if err != nil {
		return err
	}

	if cron := strings.TrimSpace(env.Get("AWS_DAILY_STOP_CRON")); cron != "" {
		var runResp struct {
			Instances []struct {
				InstanceId string `json:"InstanceId"`
			} `json:"Instances"`
		}
		if err := json.Unmarshal(raw, &runResp); err != nil || len(runResp.Instances) == 0 || runResp.Instances[0].InstanceId == "" {
			return fmt.Errorf("EC2 instance launched, but could not parse InstanceId to arm AWS daily stop schedule")
		}
		if err := EnsureDailyStopSchedule(ctx, env, runResp.Instances[0].InstanceId); err != nil {
			return fmt.Errorf("EC2 instance %s launched, but failed to configure AWS daily stop schedule: %w", runResp.Instances[0].InstanceId, err)
		}
	}
	return nil
}

func requireExistingInstance(ctx context.Context, env *config.Env) (*InstanceStatus, error) {
	st, err := GetStatus(ctx, env)
	if err != nil {
		return nil, fmt.Errorf("check AWS instance status: %w", err)
	}
	if !st.Exists {
		return nil, fmt.Errorf("no AWS instance named %q found in %s", env.Get("AWS_INSTANCE_NAME"), env.Get("AWS_REGION"))
	}
	return st, nil
}

// StartInstance starts a stopped EC2 instance.
func StartInstance(ctx context.Context, env *config.Env) error {
	st, err := requireExistingInstance(ctx, env)
	if err != nil {
		return err
	}
	_, err = runAWS(ctx, env.Get("AWS_REGION"), "ec2", "start-instances", "--instance-ids", st.InstanceID)
	return err
}

// StopInstance stops a running EC2 instance.
func StopInstance(ctx context.Context, env *config.Env) error {
	st, err := requireExistingInstance(ctx, env)
	if err != nil {
		return err
	}
	return StopInstanceByID(ctx, env.Get("AWS_REGION"), st.InstanceID)
}

// StopInstanceByID stops a specific EC2 instance by ID.
func StopInstanceByID(ctx context.Context, region, instanceID string) error {
	_, err := runAWS(ctx, region, "ec2", "stop-instances", "--instance-ids", instanceID)
	return err
}

// DeleteInstance terminates the EC2 instance and removes its EventBridge daily stop schedule.
func DeleteInstance(ctx context.Context, env *config.Env) error {
	st, err := requireExistingInstance(ctx, env)
	if err != nil {
		return err
	}
	if _, err := runAWSFunc(ctx, env.Get("AWS_REGION"), "ec2", "terminate-instances", "--instance-ids", st.InstanceID); err != nil {
		return err
	}
	return DeleteDailyStopSchedule(ctx, env)
}

// DeleteRelatedVolumes deletes unattached (available) CloudRig-managed EBS volumes in the region.
func DeleteRelatedVolumes(ctx context.Context, env *config.Env) (int, error) {
	region := env.Get("AWS_REGION")
	raw, err := runAWS(ctx, region, "ec2", "describe-volumes",
		"--filters", "Name=status,Values=available", "Name=tag:ManagedBy,Values=cloudrig-slint")
	if err != nil {
		return 0, err
	}
	var resp struct {
		Volumes []struct {
			VolumeId string `json:"VolumeId"`
		} `json:"Volumes"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return 0, err
	}
	deleted := 0
	for _, v := range resp.Volumes {
		if v.VolumeId == "" {
			continue
		}
		if _, err := runAWS(ctx, region, "ec2", "delete-volume", "--volume-id", v.VolumeId); err == nil {
			deleted++
		}
	}
	return deleted, nil
}
