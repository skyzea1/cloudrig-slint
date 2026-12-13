// Package aws provides AWS EC2 Spot GPU lifecycle commands using the local
// AWS CLI so credentials and SigV4 signing work seamlessly on Windows.
package aws

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os/exec"
	"strings"
	"time"

	"github.com/skyzea1/cloudrig-slint/internal/config"
	"github.com/skyzea1/cloudrig-slint/internal/gcp"
	"github.com/skyzea1/cloudrig-slint/internal/toolpath"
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
	return toolpath.Command("aws")
}

var (
	runAWSFunc        = defaultRunAWS
	startPollInterval = 3 * time.Second
	startWaitTimeout  = 3 * time.Minute
)

func defaultRunAWS(ctx context.Context, region string, args ...string) ([]byte, error) {
	full := append([]string{"--region", region, "--output", "json"}, args...)
	cmd := exec.CommandContext(ctx, FindAWSCLI(), full...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return nil, fmt.Errorf("aws %s failed: %s: %w", strings.Join(args, " "), strings.TrimSpace(string(out)), err)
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
	raw, err := runAWS(ctx, region, "ec2", "describe-instances",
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
	region := env.Get("AWS_REGION")
	name := env.Get("AWS_INSTANCE_NAME")
	instType := env.Get("AWS_INSTANCE_TYPE")
	diskGB := env.GetInt("AWS_DISK_GB", 80)
	useSpot := env.Get("AWS_SPOT") != "0"
	keyName := env.Get("AWS_KEY_NAME")
	isWindows := strings.EqualFold(strings.TrimSpace(env.Get("VM_OS_MODE")), "windows")

	var amiID string
	var userDataB64 string

	if isWindows {
		amiID = strings.TrimSpace(env.Get("AWS_CUSTOM_AMI"))
		if amiID == "" {
			// Boot free Ubuntu 22.04 and convert to Windows 11 Pro via bin456789/reinstall
			amiRaw, err := runAWS(ctx, region, "ssm", "get-parameter",
				"--name", "/aws/service/canonical/ubuntu/server/22.04/stable/current/amd64/hvm/ebs-gp2/ami-id",
				"--query", "Parameter.Value", "--output", "text")
			if err != nil {
				return fmt.Errorf("resolve Ubuntu 22.04 base AMI for Windows 11 Pro reinstall: %w", err)
			}
			amiID = strings.TrimSpace(string(amiRaw))
			script := gcp.BuildWindowsReinstallScript(env, false)
			userDataB64 = base64.StdEncoding.EncodeToString([]byte(script))
		} else {
			ps := "<powershell>\n" + gcp.BuildWindowsBootScript(env) + "</powershell>\n"
			userDataB64 = base64.StdEncoding.EncodeToString([]byte(ps))
		}
	} else {
		amiRaw, err := runAWS(ctx, region, "ssm", "get-parameter",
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
		userDataB64 = base64.StdEncoding.EncodeToString([]byte(script))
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
		"--user-data", userDataB64,
		"--tag-specifications", tags,
	}
	if keyName != "" {
		args = append(args, "--key-name", keyName)
	}
	if useSpot {
		args = append(args, "--instance-market-options", `{"MarketType":"spot","SpotOptions":{"SpotInstanceType":"persistent","InstanceInterruptionBehavior":"stop"}}`)
	}

	_, err := runAWS(ctx, region, args...)
	return err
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

// StartInstance starts a stopped EC2 instance and waits until it reaches the
// running state.
func StartInstance(ctx context.Context, env *config.Env) error {
	st, err := requireExistingInstance(ctx, env)
	if err != nil {
		return err
	}
	region := env.Get("AWS_REGION")
	if _, err := runAWS(ctx, region, "ec2", "start-instances", "--instance-ids", st.InstanceID); err != nil {
		return err
	}
	return waitForRunning(ctx, region, st.InstanceID)
}

func waitForRunning(ctx context.Context, region, instanceID string) error {
	deadline := time.Now().Add(startWaitTimeout)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		state, err := describeInstanceState(ctx, region, instanceID)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return err
		}
		switch strings.ToLower(state) {
		case "running":
			return nil
		case "terminated", "shutting-down":
			return fmt.Errorf("AWS instance %s entered %s state while starting", instanceID, state)
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return fmt.Errorf("timed out waiting for AWS instance %s to reach running state (last state: %s)", instanceID, state)
		}
		wait := startPollInterval
		if remaining < wait {
			wait = remaining
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

func describeInstanceState(ctx context.Context, region, instanceID string) (string, error) {
	raw, err := runAWS(ctx, region, "ec2", "describe-instances", "--instance-ids", instanceID)
	if err != nil {
		return "", err
	}
	var resp struct {
		Reservations []struct {
			Instances []struct {
				State struct {
					Name string `json:"Name"`
				} `json:"State"`
			} `json:"Instances"`
		} `json:"Reservations"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return "", err
	}
	for _, r := range resp.Reservations {
		for _, inst := range r.Instances {
			return inst.State.Name, nil
		}
	}
	return "", fmt.Errorf("AWS instance %s not found while waiting for running state", instanceID)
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

// DeleteInstance terminates the EC2 instance.
func DeleteInstance(ctx context.Context, env *config.Env) error {
	st, err := requireExistingInstance(ctx, env)
	if err != nil {
		return err
	}
	_, err = runAWS(ctx, env.Get("AWS_REGION"), "ec2", "terminate-instances", "--instance-ids", st.InstanceID)
	return err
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
