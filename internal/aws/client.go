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
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/skyzea1/cloudrig-slint/internal/config"
	"github.com/skyzea1/cloudrig-slint/internal/gcp"
	"github.com/skyzea1/cloudrig-slint/internal/toolpath"
)

// CreateOptions customizes AWS EC2 instance creation (e.g. one-shot On-Demand override).
type CreateOptions struct {
	ForceOnDemand bool
	OnProgress    func(string)
}

// IsCapacityError returns true when an AWS EC2 error indicates Availability Zone capacity exhaustion.
func IsCapacityError(err error) bool {
	if err == nil {
		return false
	}
	lower := strings.ToLower(err.Error())
	return strings.Contains(lower, "insufficientinstancecapacity") ||
		strings.Contains(lower, "insufficient instance capacity") ||
		strings.Contains(lower, "insufficientcapacity") ||
		strings.Contains(lower, "spotmaxpricetoolow")
}

func formatAZList(zones []string) string {
	switch len(zones) {
	case 0:
		return ""
	case 1:
		return zones[0]
	case 2:
		return zones[0] + " and " + zones[1]
	default:
		return strings.Join(zones[:len(zones)-1], ", ") + ", and " + zones[len(zones)-1]
	}
}

var (
	reRegion       = regexp.MustCompile(`^[a-z]{2}(-[a-z]+)+-[0-9]+$`)
	reInstanceID   = regexp.MustCompile(`^i-[0-9a-f]{8,17}$`)
	reInstanceType = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*\.[a-z0-9][a-z0-9-]*$`)
	reAMIID        = regexp.MustCompile(`^ami-[0-9a-f]{8,17}$`)
	reVolumeID     = regexp.MustCompile(`^vol-[0-9a-f]{8,17}$`)
)

type ec2Filter struct {
	Name   string   `json:"Name"`
	Values []string `json:"Values"`
}

type ebsBlockDevice struct {
	VolumeSize          int    `json:"VolumeSize"`
	VolumeType          string `json:"VolumeType"`
	DeleteOnTermination bool   `json:"DeleteOnTermination"`
}

type blockDeviceMapping struct {
	DeviceName string         `json:"DeviceName"`
	Ebs        ebsBlockDevice `json:"Ebs"`
}
type ec2Tag struct {
	Key   string `json:"Key"`
	Value string `json:"Value"`
}

type tagSpecification struct {
	ResourceType string   `json:"ResourceType"`
	Tags         []ec2Tag `json:"Tags"`
}

func hasControlChar(s string) bool {
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return true
		}
	}
	return false
}

// ValidateRegion checks that region is a valid AWS region identifier.
func ValidateRegion(region string) error {
	if region == "" || strings.HasPrefix(region, "-") || !reRegion.MatchString(region) {
		return fmt.Errorf("invalid AWS_REGION: must be a valid AWS region (e.g. ap-southeast-1)")
	}
	return nil
}

// ValidateInstanceID checks that id is a valid EC2 instance ID (i-...).
func ValidateInstanceID(id string) error {
	if id == "" || strings.HasPrefix(id, "-") || !reInstanceID.MatchString(id) {
		return fmt.Errorf("invalid EC2 instance ID: must match i-[0-9a-f]{8,17}")
	}
	return nil
}

// ValidateInstanceType checks that instType is a valid EC2 instance type.
func ValidateInstanceType(instType string) error {
	if instType == "" || strings.HasPrefix(instType, "-") || !reInstanceType.MatchString(instType) {
		return fmt.Errorf("invalid AWS_INSTANCE_TYPE: must be a valid EC2 instance type (e.g. g4dn.xlarge)")
	}
	return nil
}

// ValidateAMIID checks that ami is a valid EC2 AMI ID (ami-...).
func ValidateAMIID(ami string) error {
	if ami == "" || strings.HasPrefix(ami, "-") || !reAMIID.MatchString(ami) {
		return fmt.Errorf("invalid AWS AMI ID: must match ami-[0-9a-f]{8,17}")
	}
	return nil
}

// ValidateDiskType checks that diskType is one of the allowed EBS volume types.
func ValidateDiskType(diskType string) error {
	switch diskType {
	case "gp3", "gp2", "io2":
		return nil
	default:
		return fmt.Errorf("invalid AWS_DISK_TYPE: must be one of gp3, gp2, io2")
	}
}

// ValidateKeyName checks that an optional EC2 key pair name does not start with '-' or contain control characters.
func ValidateKeyName(keyName string) error {
	if keyName == "" {
		return nil
	}
	if strings.HasPrefix(keyName, "-") || hasControlChar(keyName) || len(keyName) > 255 {
		return fmt.Errorf("invalid AWS_KEY_NAME: must not start with '-' or contain control characters")
	}
	return nil
}

// ValidateInstanceName checks that an EC2 Name tag is non-empty, does not start with '-', and contains no control characters.
func ValidateInstanceName(name string) error {
	if name == "" || strings.HasPrefix(name, "-") || hasControlChar(name) || len(name) > 255 {
		return fmt.Errorf("invalid AWS_INSTANCE_NAME: must be non-empty and must not start with '-' or contain control characters")
	}
	return nil
}

// ValidateVolumeID checks that volID is a valid EBS volume ID (vol-...).
func ValidateVolumeID(volID string) error {
	if volID == "" || strings.HasPrefix(volID, "-") || !reVolumeID.MatchString(volID) {
		return fmt.Errorf("invalid EBS volume ID: must match vol-[0-9a-f]{8,17}")
	}
	return nil
}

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
	LastStartTime         string   `json:"last_start_time,omitempty"`
}

var (
	volumeDetachTimeout      = 60 * time.Second
	volumeDetachPollInterval = 2 * time.Second

	terminatedVolumesMu sync.Mutex
	terminatedVolumes   = map[string][]string{}
)

func terminatedVolumeKey(region, name string) string {
	return region + "\x00" + name
}

func recordTerminatedVolumes(region, name string, volumeIDs []string) {
	terminatedVolumesMu.Lock()
	defer terminatedVolumesMu.Unlock()
	key := terminatedVolumeKey(region, name)
	if len(volumeIDs) == 0 {
		delete(terminatedVolumes, key)
		return
	}
	cp := make([]string, len(volumeIDs))
	copy(cp, volumeIDs)
	terminatedVolumes[key] = cp
}

func consumeTerminatedVolumes(region, name string) []string {
	terminatedVolumesMu.Lock()
	defer terminatedVolumesMu.Unlock()
	key := terminatedVolumeKey(region, name)
	vols := terminatedVolumes[key]
	delete(terminatedVolumes, key)
	return vols
}

// FindAWSCLI prefers the official AWS CLI v2 native Windows binary over broken
// Python pip shims (e.g. ~/.local/bin/aws.cmd) when present.
func FindAWSCLI() string {
	return toolpath.Command("aws")
}

const maxUserDataBytes = 16384

var (
	// runAWSFunc is the command runner used by AWS operations (overridable in unit tests).
	runAWSFunc        = defaultRunAWS
	startWaitInterval = 3 * time.Second
	startWaitTimeout  = 5 * time.Minute
)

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
	if err := ValidateRegion(region); err != nil {
		return nil, err
	}
	full := append([]string{"--region", region, "--output", "json"}, args...)
	cmd := exec.CommandContext(ctx, FindAWSCLI(), full...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return nil, fmt.Errorf("aws %s failed: %s: %w", strings.Join(redactAWSArgs(args), " "), strings.TrimSpace(string(out)), err)
	}
	return out, nil
}

func runAWS(ctx context.Context, region string, args ...string) ([]byte, error) {
	if err := ValidateRegion(region); err != nil {
		return nil, err
	}
	return runAWSFunc(ctx, region, args...)
}

func wrapEC2PowerShellUserData(script string) (string, error) {
	if strings.Contains(strings.ToLower(script), "</powershell>") {
		return "", fmt.Errorf("windows boot script must not contain closing </powershell> tag")
	}
	if !strings.HasSuffix(script, "\n") {
		script += "\n"
	}
	return "<powershell>\n" + script + "</powershell>\n", nil
}

// GetStatus looks up the CloudRig EC2 instance by its Name tag.
func GetStatus(ctx context.Context, env *config.Env) (*InstanceStatus, error) {
	region := strings.TrimSpace(env.Get("AWS_REGION"))
	name := env.Get("AWS_INSTANCE_NAME")
	if err := ValidateRegion(region); err != nil {
		return nil, err
	}
	if err := ValidateInstanceName(name); err != nil {
		return nil, err
	}
	filtersJSON, err := json.Marshal([]ec2Filter{
		{Name: "tag:Name", Values: []string{name}},
		{Name: "instance-state-name", Values: []string{"pending", "running", "stopping", "stopped"}},
	})
	if err != nil {
		return nil, fmt.Errorf("encode EC2 filters: %w", err)
	}
	raw, err := runAWS(ctx, region, "ec2", "describe-instances",
		"--filters", string(filtersJSON),
	)
	if err != nil {
		return nil, err
	}
	var resp struct {
		Reservations []struct {
			Instances []struct {
				InstanceId            string `json:"InstanceId"`
				InstanceType          string `json:"InstanceType"`
				PublicIpAddress       string `json:"PublicIpAddress"`
				InstanceLifecycle     string `json:"InstanceLifecycle"`
				SpotInstanceRequestId string `json:"SpotInstanceRequestId"`
				LaunchTime            string `json:"LaunchTime"`
				State                 struct {
					Name string `json:"Name"`
				} `json:"State"`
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
			isSpot := inst.InstanceLifecycle == "spot"
			return &InstanceStatus{
				Provider:              "aws",
				Exists:                true,
				InstanceID:            inst.InstanceId,
				SpotInstanceRequestID: strings.TrimSpace(inst.SpotInstanceRequestId),
				VolumeIDs:             volumeIDs,
				Name:                  name,
				Region:                region,
				MachineType:           inst.InstanceType,
				Spot:                  isSpot,
				Status:                strings.ToUpper(inst.State.Name),
				ExternalIP:            inst.PublicIpAddress,
				EstHourlyUSD:          estimateInstanceHourlyUSD(ctx, region, inst.InstanceType, isSpot),
				LastStartTime:         normalizeRFC3339(inst.LaunchTime),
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

func listEligibleAvailabilityZones(ctx context.Context, region, instType string) ([]string, error) {
	filtersJSON, err := json.Marshal([]ec2Filter{
		{Name: "instance-type", Values: []string{instType}},
	})
	if err != nil {
		return nil, fmt.Errorf("encode instance-type offering filters: %w", err)
	}
	raw, err := runAWS(ctx, region, "ec2", "describe-instance-type-offerings",
		"--location-type", "availability-zone",
		"--filters", string(filtersJSON),
	)
	if err != nil {
		return nil, err
	}
	var resp struct {
		InstanceTypeOfferings []struct {
			Location string `json:"Location"`
		} `json:"InstanceTypeOfferings"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return nil, err
	}
	seen := make(map[string]bool, len(resp.InstanceTypeOfferings))
	out := make([]string, 0, len(resp.InstanceTypeOfferings))
	for _, o := range resp.InstanceTypeOfferings {
		loc := strings.TrimSpace(o.Location)
		if loc != "" && !seen[loc] {
			seen[loc] = true
			out = append(out, loc)
		}
	}
	slices.Sort(out)
	return out, nil
}

func normalizeRFC3339(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t.UTC().Format(time.RFC3339)
	}
	return s
}

func buildWindowsUserData(env *config.Env, customAMI string) (string, error) {
	if strings.TrimSpace(customAMI) == "" {
		bootstrapScript := gcp.BuildWindowsBootstrapScript(env)
		return gcp.BuildWindowsReinstallScript(env, false, bootstrapScript), nil
	}
	return wrapEC2PowerShellUserData(gcp.BuildWindowsBootScript(env))
}

// CreateInstance launches an EC2 GPU VM with duplicate protection and multi-AZ
// Spot capacity fallback.
func CreateInstance(ctx context.Context, env *config.Env) error {
	return CreateInstanceWithOptions(ctx, env, CreateOptions{})
}

// CreateInstanceWithOptions launches either:
//   - Linux mode: automated Ubuntu 22.04 GPU Spot/On-Demand VM
//   - Windows mode (default): Ubuntu 22.04 base AMI converted to Windows 11 Pro
//     via bin456789/reinstall (Feature 2 DD image or official ISO, no Windows Server fee)
//   - Windows mode (AWS_CUSTOM_AMI set): pre-baked custom Windows AMI
func CreateInstanceWithOptions(ctx context.Context, env *config.Env, opts CreateOptions) error {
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

	isWindows := strings.EqualFold(strings.TrimSpace(env.Get("VM_OS_MODE")), "windows")
	if err := env.EnsureProvisioningCredentials(isWindows); err != nil {
		return err
	}
	region := strings.TrimSpace(env.Get("AWS_REGION"))
	name := env.Get("AWS_INSTANCE_NAME")
	instType := strings.TrimSpace(env.Get("AWS_INSTANCE_TYPE"))
	diskGB := env.GetInt("AWS_DISK_GB", 80)
	useSpot := !opts.ForceOnDemand && env.Get("AWS_SPOT") != "0"
	keyName := strings.TrimSpace(env.Get("AWS_KEY_NAME"))

	diskType := strings.TrimSpace(env.Get("AWS_DISK_TYPE"))
	if diskType == "" {
		diskType = "gp3"
	}

	if err := ValidateRegion(region); err != nil {
		return err
	}
	if err := ValidateInstanceName(name); err != nil {
		return err
	}
	if err := ValidateInstanceType(instType); err != nil {
		return err
	}
	if err := ValidateDiskType(diskType); err != nil {
		return err
	}
	if diskGB < 40 {
		return fmt.Errorf("invalid AWS_DISK_GB: must be at least 40")
	}
	if err := ValidateKeyName(keyName); err != nil {
		return err
	}

	var amiID string
	var userData string

	if isWindows {
		amiID = strings.TrimSpace(env.Get("AWS_CUSTOM_AMI"))
		if amiID == "" {
			var err error
			userData, err = buildWindowsUserData(env, "")
			if err != nil {
				return err
			}
		} else {
			if err := ValidateAMIID(amiID); err != nil {
				return err
			}
			var err error
			userData, err = buildWindowsUserData(env, amiID)
			if err != nil {
				return err
			}
		}
	} else {
		script, err := gcp.BuildStartupScript(env)
		if err != nil {
			return err
		}
		userData = script
	}

	if len(userData) > maxUserDataBytes {
		return fmt.Errorf("user-data script is %d bytes, exceeding EC2 limit of %d bytes", len(userData), maxUserDataBytes)
	}

	// Guard against creating duplicate EC2 instances with the same Name tag.
	st, err := GetStatus(ctx, env)
	if err != nil {
		return fmt.Errorf("check existing AWS instance before launch: %w", err)
	}
	if st.Exists {
		return fmt.Errorf("AWS instance %q already exists (%s, status=%s) in %s; start or delete it before creating a new one",
			st.Name, st.InstanceID, st.Status, st.Region)
	}

	if amiID == "" {
		// Boot free Ubuntu 22.04 (used for both Linux mode and Windows 11 Pro reinstall)
		amiRaw, err := runAWS(ctx, region, "ssm", "get-parameter",
			"--name", "/aws/service/canonical/ubuntu/server/22.04/stable/current/amd64/hvm/ebs-gp2/ami-id",
			"--query", "Parameter.Value", "--output", "text")
		if err != nil {
			if isWindows {
				return fmt.Errorf("resolve Ubuntu 22.04 base AMI for Windows 11 Pro reinstall: %w", err)
			}
			return fmt.Errorf("resolve Ubuntu AMI: %w", err)
		}
		amiID = strings.TrimSpace(string(amiRaw))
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

	if err := ValidateAMIID(amiID); err != nil {
		return err
	}

	blockDevJSON, err := json.Marshal([]blockDeviceMapping{
		{
			DeviceName: "/dev/sda1",
			Ebs: ebsBlockDevice{
				VolumeSize:          diskGB,
				VolumeType:          diskType,
				DeleteOnTermination: true,
			},
		},
	})
	if err != nil {
		return fmt.Errorf("encode EC2 block device mappings: %w", err)
	}
	commonTags := []ec2Tag{
		{Key: "Name", Value: name},
		{Key: "ManagedBy", Value: "cloudrig-slint"},
	}
	tagSpecs := []tagSpecification{
		{ResourceType: "instance", Tags: commonTags},
		{ResourceType: "volume", Tags: commonTags},
	}
	if useSpot {
		tagSpecs = append(tagSpecs, tagSpecification{
			ResourceType: "spot-instances-request",
			Tags:         commonTags,
		})
	}
	tagsJSON, err := json.Marshal(tagSpecs)
	if err != nil {
		return fmt.Errorf("encode EC2 tag specifications: %w", err)
	}

	baseArgs := []string{
		"ec2", "run-instances",
		"--image-id", amiID,
		"--instance-type", instType,
		"--block-device-mappings", string(blockDevJSON),
		"--user-data", "file://" + tmpPath,
		"--tag-specifications", string(tagsJSON),
	}
	if keyName != "" {
		baseArgs = append(baseArgs, "--key-name", keyName)
	}
	if useSpot {
		baseArgs = append(baseArgs, "--instance-market-options", `{"MarketType":"spot","SpotOptions":{"SpotInstanceType":"persistent","InstanceInterruptionBehavior":"stop"}}`)
	}

	var raw []byte
	azs, azErr := listEligibleAvailabilityZones(ctx, region, instType)
	if azErr != nil || len(azs) == 0 {
		// Fall back to a single unplaced launch if AZ offerings couldn't be enumerated.
		raw, err = runAWS(ctx, region, baseArgs...)
		if err != nil {
			return err
		}
	} else {
		var exhaustedAZs []string
		var lastCapErr error
		launched := false

		for idx, az := range azs {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if idx > 0 && opts.OnProgress != nil {
				opts.OnProgress(fmt.Sprintf("Availability Zone %s out of capacity — retrying in %s (%d/%d)...", azs[idx-1], az, idx+1, len(azs)))
			}
			args := append(slices.Clone(baseArgs), "--placement", "AvailabilityZone="+az)
			var runErr error
			raw, runErr = runAWS(ctx, region, args...)
			if runErr != nil {
				if IsCapacityError(runErr) {
					exhaustedAZs = append(exhaustedAZs, az)
					lastCapErr = runErr
					continue
				}
				return runErr
			}
			launched = true
			break
		}

		if !launched {
			mode := "Spot"
			if !useSpot {
				mode = "On-Demand"
			}
			return fmt.Errorf("%s capacity exhausted across %s for %s (InsufficientInstanceCapacity): %w",
				mode, formatAZList(exhaustedAZs), instType, lastCapErr)
		}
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

// StartInstance starts a stopped EC2 instance and waits until it reaches RUNNING state.
func StartInstance(ctx context.Context, env *config.Env) error {
	st, err := requireExistingInstance(ctx, env)
	if err != nil {
		return err
	}
	if err := ValidateInstanceID(st.InstanceID); err != nil {
		return err
	}
	if _, err := runAWS(ctx, strings.TrimSpace(env.Get("AWS_REGION")), "ec2", "start-instances", "--instance-ids", st.InstanceID); err != nil {
		return err
	}
	return waitForInstanceRunning(ctx, env)
}

func waitForInstanceRunning(ctx context.Context, env *config.Env) error {
	waitCtx := ctx
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		waitCtx, cancel = context.WithTimeout(ctx, startWaitTimeout)
		defer cancel()
	}

	ticker := time.NewTicker(startWaitInterval)
	defer ticker.Stop()

	for {
		st, err := GetStatus(waitCtx, env)
		if err != nil {
			if waitCtx.Err() != nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				return fmt.Errorf("timed out waiting for AWS instance %q to reach RUNNING state: %w", env.Get("AWS_INSTANCE_NAME"), waitCtx.Err())
			}
			return fmt.Errorf("poll AWS instance status while starting: %w", err)
		}
		if !st.Exists {
			return fmt.Errorf("AWS instance %q disappeared while waiting for RUNNING state", env.Get("AWS_INSTANCE_NAME"))
		}
		if st.Status == "RUNNING" {
			return nil
		}

		select {
		case <-waitCtx.Done():
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return fmt.Errorf("timed out waiting for AWS instance %q to reach RUNNING state (last status: %s)", env.Get("AWS_INSTANCE_NAME"), st.Status)
		case <-ticker.C:
		}
	}
}

// StopInstance stops a running EC2 instance.
func StopInstance(ctx context.Context, env *config.Env) error {
	st, err := requireExistingInstance(ctx, env)
	if err != nil {
		return err
	}
	return StopInstanceByID(ctx, strings.TrimSpace(env.Get("AWS_REGION")), st.InstanceID)
}

// StopInstanceByID stops a specific EC2 instance by ID.
func StopInstanceByID(ctx context.Context, region, instanceID string) error {
	region = strings.TrimSpace(region)
	instanceID = strings.TrimSpace(instanceID)
	if err := ValidateRegion(region); err != nil {
		return err
	}
	if err := ValidateInstanceID(instanceID); err != nil {
		return err
	}
	_, err := runAWS(ctx, region, "ec2", "stop-instances", "--instance-ids", instanceID)
	return err
}

// DeleteInstance cancels any persistent Spot request, terminates the EC2 instance,
// and removes its EventBridge daily stop schedule.
func DeleteInstance(ctx context.Context, env *config.Env) error {
	st, err := requireExistingInstance(ctx, env)
	if err != nil {
		return err
	}
	if err := ValidateInstanceID(st.InstanceID); err != nil {
		return err
	}
	region := strings.TrimSpace(env.Get("AWS_REGION"))
	if st.SpotInstanceRequestID != "" {
		if _, err := runAWS(ctx, region, "ec2", "cancel-spot-instance-requests", "--spot-instance-request-ids", st.SpotInstanceRequestID); err != nil {
			return fmt.Errorf("cancel spot instance request %s: %w", st.SpotInstanceRequestID, err)
		}
	}
	if _, err := runAWS(ctx, region, "ec2", "terminate-instances", "--instance-ids", st.InstanceID); err != nil {
		return err
	}
	recordTerminatedVolumes(region, env.Get("AWS_INSTANCE_NAME"), st.VolumeIDs)
	return DeleteDailyStopSchedule(ctx, env)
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
		if err := ValidateVolumeID(id); err != nil {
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
// in the region as well as any detached volumes recorded from the terminated instance.
func DeleteRelatedVolumes(ctx context.Context, env *config.Env, extraVolumeIDs ...string) (int, error) {
	region := strings.TrimSpace(env.Get("AWS_REGION"))
	if err := ValidateRegion(region); err != nil {
		return 0, err
	}
	name := env.Get("AWS_INSTANCE_NAME")

	recorded := consumeTerminatedVolumes(region, name)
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

	filtersJSON, err := json.Marshal([]ec2Filter{
		{Name: "status", Values: []string{"available"}},
		{Name: "tag:ManagedBy", Values: []string{"cloudrig-slint"}},
	})
	if err != nil {
		return 0, fmt.Errorf("encode volume filters: %w", err)
	}
	raw, err := runAWS(ctx, region, "ec2", "describe-volumes",
		"--filters", string(filtersJSON))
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
		if err := ValidateVolumeID(volID); err != nil {
			continue
		}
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
