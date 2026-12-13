// Package aws provides AWS EC2 Spot GPU lifecycle commands using the local
// AWS CLI so credentials and SigV4 signing work seamlessly on Windows.
package aws

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/skyzea1/cloudrig-slint/internal/config"
	"github.com/skyzea1/cloudrig-slint/internal/gcp"
)

// InstanceStatus mirrors the normalized status JSON used by the Rust GUI.
type InstanceStatus struct {
	Provider              string   `json:"provider"`
	Exists                bool     `json:"exists"`
	InstanceID            string   `json:"instance_id,omitempty"`
	SpotInstanceRequestID string   `json:"spot_instance_request_id,omitempty"`
	VolumeIDs             []string `json:"volume_ids,omitempty"`
	Name                  string   `json:"name"`
	Region                string   `json:"region"`
	MachineType           string   `json:"machine_type"`
	Spot                  bool     `json:"spot"`
	Status                string   `json:"status"`
	ExternalIP            string   `json:"external_ip,omitempty"`
	EstHourlyUSD          float64  `json:"est_hourly_usd"`
}

const (
	defaultStartWaitTimeout = 180 * time.Second
	defaultStartPollDelay   = 3 * time.Second
)

var (
	runAWSFunc               = runAWSExec
	startPollDelay           = defaultStartPollDelay
	volumeDetachTimeout      = 60 * time.Second
	volumeDetachPollInterval = 2 * time.Second

	terminatedVolumesMu sync.Mutex
	terminatedVolumes   = map[string][]string{}
)

func recordTerminatedVolumes(region string, volumeIDs []string) {
	if len(volumeIDs) == 0 {
		return
	}
	terminatedVolumesMu.Lock()
	defer terminatedVolumesMu.Unlock()
	existing := terminatedVolumes[region]
	seen := make(map[string]struct{}, len(existing)+len(volumeIDs))
	for _, id := range existing {
		seen[id] = struct{}{}
	}
	for _, id := range volumeIDs {
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		existing = append(existing, id)
	}
	terminatedVolumes[region] = existing
}

func consumeTerminatedVolumes(region string) []string {
	terminatedVolumesMu.Lock()
	defer terminatedVolumesMu.Unlock()
	vols := terminatedVolumes[region]
	delete(terminatedVolumes, region)
	return vols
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

func runAWSExec(ctx context.Context, region string, args ...string) ([]byte, error) {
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
	raw, err := runAWS(ctx, region, "ec2", "describe-instances",
		"--filters",
		"Name=tag:Name,Values="+name,
		"Name=instance-state-name,Values=pending,running,stopping,stopped",
	)
	if err != nil {
		return nil, err
	}
	return parseDescribeInstancesStatus(raw, name, region)
}

// GetStatusByID looks up a specific CloudRig EC2 instance by its instance ID.
func GetStatusByID(ctx context.Context, region, instanceID string) (*InstanceStatus, error) {
	raw, err := runAWS(ctx, region, "ec2", "describe-instances",
		"--instance-ids", instanceID,
	)
	if err != nil {
		return nil, err
	}
	return parseDescribeInstancesStatus(raw, instanceID, region)
}

func parseDescribeInstancesStatus(raw []byte, fallbackName, region string) (*InstanceStatus, error) {
	var resp struct {
		Reservations []struct {
			Instances []struct {
				InstanceId            string `json:"InstanceId"`
				InstanceType          string `json:"InstanceType"`
				PublicIpAddress       string `json:"PublicIpAddress"`
				InstanceLifecycle     string `json:"InstanceLifecycle"`
				SpotInstanceRequestId string `json:"SpotInstanceRequestId"`
				State                 struct {
					Name string `json:"Name"`
				} `json:"State"`
				Tags []struct {
					Key   string `json:"Key"`
					Value string `json:"Value"`
				} `json:"Tags"`
				BlockDeviceMappings []struct {
					Ebs struct {
						VolumeId string `json:"VolumeId"`
					} `json:"Ebs"`
				} `json:"BlockDeviceMappings"`
			} `json:"Instances"`
		} `json:"Reservations"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return nil, err
	}
	for _, r := range resp.Reservations {
		for _, inst := range r.Instances {
			name := fallbackName
			for _, t := range inst.Tags {
				if t.Key == "Name" && strings.TrimSpace(t.Value) != "" {
					name = strings.TrimSpace(t.Value)
					break
				}
			}
			var volumeIDs []string
			seenVol := map[string]struct{}{}
			for _, bdm := range inst.BlockDeviceMappings {
				volID := strings.TrimSpace(bdm.Ebs.VolumeId)
				if volID == "" {
					continue
				}
				if _, ok := seenVol[volID]; ok {
					continue
				}
				seenVol[volID] = struct{}{}
				volumeIDs = append(volumeIDs, volID)
			}
			return &InstanceStatus{
				Provider:              "aws",
				Exists:                true,
				InstanceID:            inst.InstanceId,
				SpotInstanceRequestID: strings.TrimSpace(inst.SpotInstanceRequestId),
				VolumeIDs:             volumeIDs,
				Name:                  name,
				Region:                region,
				MachineType:           inst.InstanceType,
				Spot:                  inst.InstanceLifecycle == "spot",
				Status:                strings.ToUpper(inst.State.Name),
				ExternalIP:            inst.PublicIpAddress,
				EstHourlyUSD:          0,
			}, nil
		}
	}
	return &InstanceStatus{
		Provider: "aws",
		Exists:   false,
		Name:     fallbackName,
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
	var userData string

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
			userData = gcp.BuildWindowsReinstallScript(env, false)
		} else {
			userData = "<powershell>\n" + gcp.BuildWindowsBootScript(env) + "</powershell>\n"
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
	tagSpecs := []string{
		fmt.Sprintf(`ResourceType=instance,Tags=[{Key=Name,Value=%s},{Key=ManagedBy,Value=cloudrig-slint}]`, name),
		fmt.Sprintf(`ResourceType=volume,Tags=[{Key=Name,Value=%s},{Key=ManagedBy,Value=cloudrig-slint}]`, name),
	}
	if useSpot {
		tagSpecs = append(tagSpecs,
			fmt.Sprintf(`ResourceType=spot-instances-request,Tags=[{Key=Name,Value=%s},{Key=ManagedBy,Value=cloudrig-slint}]`, name),
		)
	}

	args := []string{
		"ec2", "run-instances",
		"--image-id", amiID,
		"--instance-type", instType,
		"--block-device-mappings", blockDev,
		"--user-data", "file://" + tmpPath,
		"--tag-specifications",
	}
	args = append(args, tagSpecs...)
	if keyName != "" {
		args = append(args, "--key-name", keyName)
	}
	if useSpot {
		args = append(args, "--instance-market-options", `{"MarketType":"spot","SpotOptions":{"SpotInstanceType":"persistent","InstanceInterruptionBehavior":"stop"}}`)
	}

	_, err = runAWS(ctx, region, args...)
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

// WaitUntilRunningByID polls EC2 until the specified instance reaches the
// RUNNING state or the context deadline/cancellation triggers.
func WaitUntilRunningByID(ctx context.Context, region, instanceID string) (*InstanceStatus, error) {
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, defaultStartWaitTimeout)
		defer cancel()
	}

	pollDelay := startPollDelay
	if pollDelay <= 0 {
		pollDelay = defaultStartPollDelay
	}

	for {
		st, err := GetStatusByID(ctx, region, instanceID)
		if err != nil {
			return nil, fmt.Errorf("wait for AWS instance %s running: %w", instanceID, err)
		}
		if !st.Exists {
			return nil, fmt.Errorf("AWS instance %s disappeared while waiting for running state", instanceID)
		}
		switch st.Status {
		case "RUNNING":
			return st, nil
		case "TERMINATED", "SHUTTING-DOWN":
			return nil, fmt.Errorf("AWS instance %s entered %s state while starting", st.InstanceID, st.Status)
		}

		timer := time.NewTimer(pollDelay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, fmt.Errorf("timed out waiting for AWS instance %s to reach RUNNING (last state: %s): %w", st.InstanceID, st.Status, ctx.Err())
		case <-timer.C:
		}
	}
}

// StartInstance starts a stopped EC2 instance and waits until it reaches RUNNING.
func StartInstance(ctx context.Context, env *config.Env) error {
	st, err := requireExistingInstance(ctx, env)
	if err != nil {
		return err
	}
	if st.Status == "RUNNING" {
		return nil
	}
	return StartInstanceByID(ctx, env.Get("AWS_REGION"), st.InstanceID)
}

// StartInstanceByID starts a specific EC2 instance by ID and waits until it reaches RUNNING.
func StartInstanceByID(ctx context.Context, region, instanceID string) error {
	if _, err := runAWS(ctx, region, "ec2", "start-instances", "--instance-ids", instanceID); err != nil {
		return err
	}
	_, err := WaitUntilRunningByID(ctx, region, instanceID)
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

func deleteInstanceStatus(ctx context.Context, region string, st *InstanceStatus) error {
	if st.SpotInstanceRequestID != "" {
		if _, err := runAWS(ctx, region, "ec2", "cancel-spot-instance-requests", "--spot-instance-request-ids", st.SpotInstanceRequestID); err != nil {
			return fmt.Errorf("cancel spot instance request %s: %w", st.SpotInstanceRequestID, err)
		}
	}
	if _, err := runAWS(ctx, region, "ec2", "terminate-instances", "--instance-ids", st.InstanceID); err != nil {
		return err
	}
	recordTerminatedVolumes(region, st.VolumeIDs)
	return nil
}

// DeleteInstance cancels any persistent Spot request before terminating the EC2 instance.
func DeleteInstance(ctx context.Context, env *config.Env) error {
	st, err := requireExistingInstance(ctx, env)
	if err != nil {
		return err
	}
	return deleteInstanceStatus(ctx, env.Get("AWS_REGION"), st)
}

// DeleteInstanceByID cancels any persistent Spot request before terminating a specific EC2 instance by ID.
func DeleteInstanceByID(ctx context.Context, region, instanceID string) error {
	st, err := GetStatusByID(ctx, region, instanceID)
	if err != nil {
		return fmt.Errorf("check AWS instance %s status: %w", instanceID, err)
	}
	if !st.Exists {
		return fmt.Errorf("no AWS instance %q found in %s", instanceID, region)
	}
	return deleteInstanceStatus(ctx, region, st)
}

func isVolumeNotFoundErr(err error) bool {
	return err != nil && strings.Contains(err.Error(), "InvalidVolume.NotFound")
}

// waitForDetachedVolumes polls the given volume IDs with a bounded timeout until
// each becomes available (ready to delete) or is already deleted by EC2.
func waitForDetachedVolumes(ctx context.Context, region string, volumeIDs []string) ([]string, []error) {
	if len(volumeIDs) == 0 {
		return nil, nil
	}
	pending := make([]string, 0, len(volumeIDs))
	seen := map[string]struct{}{}
	for _, id := range volumeIDs {
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		pending = append(pending, id)
	}
	if len(pending) == 0 {
		return nil, nil
	}

	deadline := time.Now().Add(volumeDetachTimeout)
	var ready []string
	var errs []error

	for len(pending) > 0 {
		var stillPending []string
		for _, volID := range pending {
			raw, err := runAWS(ctx, region, "ec2", "describe-volumes", "--volume-ids", volID)
			if err != nil {
				if isVolumeNotFoundErr(err) {
					continue
				}
				errs = append(errs, fmt.Errorf("describe volume %s: %w", volID, err))
				continue
			}
			var resp struct {
				Volumes []struct {
					VolumeId string `json:"VolumeId"`
					State    string `json:"State"`
				} `json:"Volumes"`
			}
			if err := json.Unmarshal(raw, &resp); err != nil {
				errs = append(errs, fmt.Errorf("decode volume %s: %w", volID, err))
				continue
			}
			if len(resp.Volumes) == 0 {
				continue
			}
			state := strings.ToLower(strings.TrimSpace(resp.Volumes[0].State))
			switch state {
			case "available":
				ready = append(ready, volID)
			case "deleting", "deleted":
				// Already being removed by EC2 (e.g. DeleteOnTermination=true).
			default:
				stillPending = append(stillPending, volID)
			}
		}
		pending = stillPending
		if len(pending) == 0 {
			break
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			errs = append(errs, fmt.Errorf("timed out waiting for volume(s) to detach: %s", strings.Join(pending, ", ")))
			break
		}
		sleep := volumeDetachPollInterval
		if sleep > remaining {
			sleep = remaining
		}
		timer := time.NewTimer(sleep)
		select {
		case <-ctx.Done():
			timer.Stop()
			errs = append(errs, fmt.Errorf("canceled waiting for volume(s) to detach (%s): %w", strings.Join(pending, ", "), ctx.Err()))
			return ready, errs
		case <-timer.C:
		}
	}
	return ready, errs
}

// DeleteRelatedVolumes deletes unattached (available) CloudRig-managed EBS volumes
// in the region as well as any detached volumes recorded from terminated instances.
func DeleteRelatedVolumes(ctx context.Context, env *config.Env, extraVolumeIDs ...string) (int, error) {
	region := env.Get("AWS_REGION")

	recorded := consumeTerminatedVolumes(region)
	recorded = append(recorded, extraVolumeIDs...)

	var errs []error
	toDelete := make([]string, 0)
	seen := map[string]struct{}{}
	addVolume := func(id string) {
		id = strings.TrimSpace(id)
		if id == "" {
			return
		}
		if _, ok := seen[id]; ok {
			return
		}
		seen[id] = struct{}{}
		toDelete = append(toDelete, id)
	}

	if len(recorded) > 0 {
		ready, waitErrs := waitForDetachedVolumes(ctx, region, recorded)
		for _, id := range ready {
			addVolume(id)
		}
		errs = append(errs, waitErrs...)
	}

	raw, err := runAWS(ctx, region, "ec2", "describe-volumes",
		"--filters", "Name=status,Values=available", "Name=tag:ManagedBy,Values=cloudrig-slint")
	if err != nil {
		errs = append(errs, err)
	} else {
		var resp struct {
			Volumes []struct {
				VolumeId string `json:"VolumeId"`
			} `json:"Volumes"`
		}
		if err := json.Unmarshal(raw, &resp); err != nil {
			errs = append(errs, err)
		} else {
			for _, v := range resp.Volumes {
				addVolume(v.VolumeId)
			}
		}
	}

	deleted := 0
	for _, volID := range toDelete {
		if _, err := runAWS(ctx, region, "ec2", "delete-volume", "--volume-id", volID); err != nil {
			if isVolumeNotFoundErr(err) {
				continue
			}
			errs = append(errs, fmt.Errorf("delete volume %s: %w", volID, err))
			continue
		}
		deleted++
	}
	return deleted, errors.Join(errs...)
}
