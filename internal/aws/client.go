// Package aws provides AWS EC2 Spot GPU lifecycle commands using the local
// AWS CLI so credentials and SigV4 signing work seamlessly on Windows.
package aws

import (
	"context"
	"encoding/base64"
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

// runAWSFunc executes the local AWS CLI v2 binary. It is a package variable so
// unit tests can substitute a mock runner without adding an AWS SDK dependency.
var runAWSFunc = runAWSExec

func runAWS(ctx context.Context, region string, args ...string) ([]byte, error) {
	return runAWSFunc(ctx, region, args...)
}

func runAWSExec(ctx context.Context, region string, args ...string) ([]byte, error) {
	full := append([]string{"--region", region, "--output", "json"}, args...)
	cmd := exec.CommandContext(ctx, FindAWSCLI(), full...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return nil, fmt.Errorf("aws %s failed: %s: %w", strings.Join(args, " "), strings.TrimSpace(string(out)), err)
	}
	return out, nil
}

// GamesVolumeName returns the canonical Name tag for an instance's persistent games EBS volume.
func GamesVolumeName(instanceName string) string {
	return instanceName + "-games"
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
			isSpot := inst.InstanceLifecycle == "spot"
			estHourly := lookupInstanceHourlyUSD(ctx, region, inst.InstanceType, isSpot)
			return &InstanceStatus{
				Provider:     "aws",
				Exists:       true,
				InstanceID:   inst.InstanceId,
				Name:         name,
				Region:       region,
				MachineType:  inst.InstanceType,
				Spot:         isSpot,
				Status:       strings.ToUpper(inst.State.Name),
				ExternalIP:   inst.PublicIpAddress,
				EstHourlyUSD: estHourly,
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

func lookupInstanceHourlyUSD(ctx context.Context, region, instanceType string, isSpot bool) float64 {
	if instanceType == "" {
		return 0
	}
	if isSpot {
		prices := fetchSpotPrices(ctx, region, []string{instanceType})
		return prices[instanceType]
	}
	price, err := fetchOnDemandPrice(ctx, region, instanceType)
	if err != nil {
		return 0
	}
	return price
}

// GetConsoleOutput fetches the latest EC2 console output for an instance
// (works before Tailscale or SSH is reachable).
func GetConsoleOutput(ctx context.Context, region, instanceID string) (string, error) {
	if strings.TrimSpace(instanceID) == "" {
		return "", fmt.Errorf("instance ID is required for EC2 console output")
	}
	raw, err := runAWS(ctx, region, "ec2", "get-console-output", "--instance-id", instanceID, "--latest")
	if err != nil {
		return "", err
	}
	var resp struct {
		Output string `json:"Output"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return "", fmt.Errorf("decode EC2 console output: %w", err)
	}
	return resp.Output, nil
}

type existingEBSVolume struct {
	VolumeID         string
	AvailabilityZone string
	SizeGB           int
}

func findAvailableGamesVolume(ctx context.Context, region, volName string) (*existingEBSVolume, error) {
	raw, err := runAWS(ctx, region, "ec2", "describe-volumes",
		"--filters",
		"Name=tag:Name,Values="+volName,
		"Name=tag:ManagedBy,Values=cloudrig-slint",
		"Name=status,Values=available",
	)
	if err != nil {
		return nil, err
	}
	var resp struct {
		Volumes []struct {
			VolumeId         string `json:"VolumeId"`
			AvailabilityZone string `json:"AvailabilityZone"`
			Size             int    `json:"Size"`
		} `json:"Volumes"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return nil, err
	}
	for _, v := range resp.Volumes {
		if v.VolumeId != "" {
			return &existingEBSVolume{
				VolumeID:         v.VolumeId,
				AvailabilityZone: v.AvailabilityZone,
				SizeGB:           v.Size,
			}, nil
		}
	}
	return nil, nil
}

// CreateInstance launches either:
//   - Linux mode: automated Ubuntu 22.04 GPU Spot VM
//   - Windows mode (default): Ubuntu 22.04 base AMI converted to Windows 11 Pro
//     via bin456789/reinstall (Feature 2 DD image or official ISO, no Windows Server fee)
//     with BuildWindowsBootstrapScript staged for Windows first boot
//   - Windows mode (AWS_CUSTOM_AMI set): pre-baked custom Windows AMI
func CreateInstance(ctx context.Context, env *config.Env) error {
	region := env.Get("AWS_REGION")
	name := env.Get("AWS_INSTANCE_NAME")
	instType := env.Get("AWS_INSTANCE_TYPE")
	diskGB := env.GetInt("AWS_DISK_GB", 80)
	gamesDiskGB := env.GetInt("AWS_GAMES_DISK_GB", 100)
	useSpot := env.Get("AWS_SPOT") != "0"
	keyName := env.Get("AWS_KEY_NAME")
	isWindows := strings.EqualFold(strings.TrimSpace(env.Get("VM_OS_MODE")), "windows")

	var amiID string
	var userDataB64 string

	if isWindows {
		amiID = strings.TrimSpace(env.Get("AWS_CUSTOM_AMI"))
		if amiID == "" {
			// Boot free Ubuntu 22.04, convert to Windows 11 Pro via bin456789/reinstall,
			// and stage BuildWindowsBootstrapScript into SetupComplete.cmd before reboot.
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

	var existingGamesVol *existingEBSVolume
	gamesVolName := GamesVolumeName(name)
	if gamesDiskGB > 0 {
		var err error
		existingGamesVol, err = findAvailableGamesVolume(ctx, region, gamesVolName)
		if err != nil {
			return fmt.Errorf("lookup persistent games volume %q: %w", gamesVolName, err)
		}
	}

	blockDev := fmt.Sprintf(`[{"DeviceName":"/dev/sda1","Ebs":{"VolumeSize":%d,"VolumeType":"%s","DeleteOnTermination":true}}]`, diskGB, diskType)
	instTags := fmt.Sprintf(`ResourceType=instance,Tags=[{Key=Name,Value=%s},{Key=ManagedBy,Value=cloudrig-slint}]`, name)
	volTags := fmt.Sprintf(`ResourceType=volume,Tags=[{Key=Name,Value=%s},{Key=ManagedBy,Value=cloudrig-slint}]`, name)

	args := []string{
		"ec2", "run-instances",
		"--image-id", amiID,
		"--instance-type", instType,
		"--block-device-mappings", blockDev,
		"--user-data", userDataB64,
		"--tag-specifications", instTags, volTags,
	}
	if existingGamesVol != nil && existingGamesVol.AvailabilityZone != "" {
		args = append(args, "--placement", "AvailabilityZone="+existingGamesVol.AvailabilityZone)
	}
	if keyName != "" {
		args = append(args, "--key-name", keyName)
	}
	if useSpot {
		args = append(args, "--instance-market-options", `{"MarketType":"spot","SpotOptions":{"SpotInstanceType":"persistent","InstanceInterruptionBehavior":"stop"}}`)
	}

	runRaw, err := runAWS(ctx, region, args...)
	if err != nil {
		return err
	}

	if gamesDiskGB <= 0 {
		return nil
	}

	var runResp struct {
		Instances []struct {
			InstanceId string `json:"InstanceId"`
			Placement  struct {
				AvailabilityZone string `json:"AvailabilityZone"`
			} `json:"Placement"`
		} `json:"Instances"`
	}
	if err := json.Unmarshal(runRaw, &runResp); err != nil || len(runResp.Instances) == 0 {
		return fmt.Errorf("parse launched EC2 instance for games volume attachment: %w", err)
	}
	instID := runResp.Instances[0].InstanceId
	az := runResp.Instances[0].Placement.AvailabilityZone

	var volID string
	if existingGamesVol != nil {
		volID = existingGamesVol.VolumeID
		if existingGamesVol.SizeGB > 0 && gamesDiskGB > existingGamesVol.SizeGB {
			_, _ = runAWS(ctx, region, "ec2", "modify-volume",
				"--volume-id", volID,
				"--size", fmt.Sprintf("%d", gamesDiskGB))
		}
	} else {
		if az == "" {
			return fmt.Errorf("launched EC2 instance %s did not report an AvailabilityZone for games volume creation", instID)
		}
		gamesTags := fmt.Sprintf(`ResourceType=volume,Tags=[{Key=Name,Value=%s},{Key=ManagedBy,Value=cloudrig-slint}]`, gamesVolName)
		volRaw, err := runAWS(ctx, region, "ec2", "create-volume",
			"--availability-zone", az,
			"--size", fmt.Sprintf("%d", gamesDiskGB),
			"--volume-type", diskType,
			"--tag-specifications", gamesTags,
		)
		if err != nil {
			return fmt.Errorf("create persistent games volume %q: %w", gamesVolName, err)
		}
		var volResp struct {
			VolumeId string `json:"VolumeId"`
		}
		if err := json.Unmarshal(volRaw, &volResp); err != nil || volResp.VolumeId == "" {
			return fmt.Errorf("parse created games volume %q: %w", gamesVolName, err)
		}
		volID = volResp.VolumeId
		if _, err := runAWS(ctx, region, "ec2", "wait", "volume-available", "--volume-ids", volID); err != nil {
			return fmt.Errorf("wait for games volume %s to become available: %w", volID, err)
		}
	}

	if _, err := runAWS(ctx, region, "ec2", "wait", "instance-running", "--instance-ids", instID); err != nil {
		return fmt.Errorf("wait for instance %s to run before attaching games volume %s: %w", instID, volID, err)
	}
	if _, err := runAWS(ctx, region, "ec2", "attach-volume",
		"--volume-id", volID,
		"--instance-id", instID,
		"--device", "/dev/sdf",
	); err != nil {
		return fmt.Errorf("attach persistent games volume %s to %s: %w", volID, instID, err)
	}
	if _, err := runAWS(ctx, region, "ec2", "modify-instance-attribute",
		"--instance-id", instID,
		"--block-device-mappings", `[{"DeviceName":"/dev/sdf","Ebs":{"DeleteOnTermination":false}}]`,
	); err != nil {
		return fmt.Errorf("preserve persistent games volume %s on termination: %w", volID, err)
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

// DeleteInstance terminates the EC2 instance. When waitTerminated is true, it
// waits for `aws ec2 wait instance-terminated` so attached EBS volumes become
// available before cleanup.
func DeleteInstance(ctx context.Context, env *config.Env, waitTerminated bool) error {
	st, err := requireExistingInstance(ctx, env)
	if err != nil {
		return err
	}
	region := env.Get("AWS_REGION")
	if _, err := runAWS(ctx, region, "ec2", "terminate-instances", "--instance-ids", st.InstanceID); err != nil {
		return err
	}
	if waitTerminated {
		if _, err := runAWS(ctx, region, "ec2", "wait", "instance-terminated", "--instance-ids", st.InstanceID); err != nil {
			return fmt.Errorf("wait for instance %s termination: %w", st.InstanceID, err)
		}
	}
	return nil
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
