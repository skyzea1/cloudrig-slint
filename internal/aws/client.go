// Package aws provides AWS EC2 Spot GPU lifecycle commands using the local
// AWS CLI so credentials and SigV4 signing work seamlessly on Windows.
package aws

import (
	"bytes"
	"cmp"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/skyzea1/cloudrig-slint/internal/cloudutil"
	"github.com/skyzea1/cloudrig-slint/internal/config"
	"github.com/skyzea1/cloudrig-slint/internal/diag"
	"github.com/skyzea1/cloudrig-slint/internal/gcp"
	"github.com/skyzea1/cloudrig-slint/internal/stream"
	"github.com/skyzea1/cloudrig-slint/internal/toolpath"
)

const maxUserDataBytes = 16384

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
	if d, ok := diag.As(err); ok && d.Code == diag.CodeAWSSpotStockout {
		return true
	}
	lower := strings.ToLower(err.Error())
	return strings.Contains(lower, "insufficientinstancecapacity") ||
		strings.Contains(lower, "insufficient instance capacity") ||
		strings.Contains(lower, "insufficientcapacity") ||
		strings.Contains(lower, "spotmaxpricetoolow")
}

var (
	reRegion       = regexp.MustCompile(`^[a-z]{2}(-[a-z]+)+-[0-9]+$`)
	reAZ           = regexp.MustCompile(`^[a-z]{2}(-[a-z]+)+-[0-9]+[a-z]$`)
	reInstanceID   = regexp.MustCompile(`^i-[0-9a-f]{8,17}$`)
	reInstanceType = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*\.[a-z0-9][a-z0-9-]*$`)
	reAMIID        = regexp.MustCompile(`^ami-[0-9a-f]{8,17}$`)
	reVolumeID     = regexp.MustCompile(`^vol-[0-9a-f]{8,17}$`)
	reSnapshotID   = regexp.MustCompile(`^snap-[0-9a-f]{8,17}$`)
)

type ec2Filter struct {
	Name   string   `json:"Name"`
	Values []string `json:"Values"`
}

type ebsBlockDevice struct {
	VolumeSize          int    `json:"VolumeSize,omitempty"`
	VolumeType          string `json:"VolumeType,omitempty"`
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

type ec2Placement struct {
	AvailabilityZone string `json:"AvailabilityZone"`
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

// ValidateAvailabilityZone checks that az is a valid AWS Availability Zone identifier.
func ValidateAvailabilityZone(az string) error {
	if az == "" || strings.HasPrefix(az, "-") || !reAZ.MatchString(az) {
		return fmt.Errorf("invalid AWS availability zone: must be a valid AZ (e.g. ap-southeast-1a)")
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

// ValidateSnapshotID checks that snapID is a valid EBS snapshot ID (snap-...).
func ValidateSnapshotID(snapID string) error {
	if snapID == "" || strings.HasPrefix(snapID, "-") || !reSnapshotID.MatchString(snapID) {
		return fmt.Errorf("invalid EBS snapshot ID: must match snap-[0-9a-f]{8,17}")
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
	TailscaleHostname     string   `json:"tailscale_hostname,omitempty"`
	TailscaleIP           string   `json:"tailscale_ip,omitempty"`
	SunshineReady         bool     `json:"sunshine_ready"`
	EstHourlyUSD          float64  `json:"est_hourly_usd"`
	LastStartTime         string   `json:"last_start_time,omitempty"`
}

const (
	tailscaleHostnameTagKey = "TailscaleHostname"
	defaultStartWaitTimeout = 180 * time.Second
	defaultStartPollDelay   = 3 * time.Second
)

var (
	// runAWSFunc executes the local AWS CLI v2 binary. It is a package variable so
	// unit tests can substitute a mock runner without adding an AWS SDK dependency.
	runAWSFunc               = runAWSExec
	startPollDelay           = defaultStartPollDelay
	startWaitInterval        = defaultStartPollDelay
	startWaitTimeout         = defaultStartWaitTimeout
	volumeDetachTimeout      = 60 * time.Second
	volumeDetachPollInterval = 2 * time.Second
	rollbackCleanupTimeout   = 90 * time.Second

	terminatedVolumesMu       sync.Mutex
	terminatedVolumes         = map[string][]string{}
	terminatedInstanceNames   = map[string]string{}
	terminatedInstanceTracked = map[string]bool{}
)

func resetTerminatedState() {
	terminatedVolumesMu.Lock()
	defer terminatedVolumesMu.Unlock()
	terminatedVolumes = map[string][]string{}
	terminatedInstanceNames = map[string]string{}
	terminatedInstanceTracked = map[string]bool{}
}

func recordTerminatedInstance(region, instanceName string, volumeIDs []string) {
	terminatedVolumesMu.Lock()
	defer terminatedVolumesMu.Unlock()
	terminatedInstanceNames[region] = strings.TrimSpace(instanceName)
	terminatedInstanceTracked[region] = true
	if len(volumeIDs) == 0 {
		return
	}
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

func consumeTerminatedInstance(region string) (instanceName string, tracked bool, volumeIDs []string) {
	terminatedVolumesMu.Lock()
	defer terminatedVolumesMu.Unlock()
	volumeIDs = terminatedVolumes[region]
	instanceName = terminatedInstanceNames[region]
	tracked = terminatedInstanceTracked[region]
	delete(terminatedVolumes, region)
	delete(terminatedInstanceNames, region)
	delete(terminatedInstanceTracked, region)
	return instanceName, tracked, volumeIDs
}

// FindAWSCLI prefers the official AWS CLI v2 native Windows binary over broken
// Python pip shims (e.g. ~/.local/bin/aws.cmd) when present.
func FindAWSCLI() string {
	return toolpath.Command("aws")
}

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

func runAWS(ctx context.Context, region string, args ...string) ([]byte, error) {
	if err := ValidateRegion(region); err != nil {
		return nil, err
	}
	return runAWSFunc(ctx, region, args...)
}

func runAWSExec(ctx context.Context, region string, args ...string) ([]byte, error) {
	full := append([]string{"--region", region, "--output", "json"}, args...)
	cmd := exec.CommandContext(ctx, FindAWSCLI(), full...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		errOut := strings.TrimSpace(stderr.String())
		if errOut == "" {
			errOut = strings.TrimSpace(stdout.String())
		}
		return nil, classifyAWSError(args, errOut, err)
	}
	return stdout.Bytes(), nil
}

func classifyAWSError(args []string, rawStderr string, cause error) *diag.DiagnosticError {
	cmdDesc := strings.Join(redactAWSArgs(args), " ")
	detail := strings.TrimSpace(rawStderr)
	if detail == "" && cause != nil {
		detail = cause.Error()
	}
	lower := strings.ToLower(detail)

	switch {
	case strings.Contains(detail, "ModuleNotFoundError: No module named 'awscli'") ||
		(strings.Contains(lower, "traceback (most recent call last)") && strings.Contains(lower, "awscli")):
		return diag.New(
			diag.CodeAWSBrokenCLI,
			"AWS CLI is broken (missing Python awscli module)",
			"Install AWS CLI v2 from Config -> Tools & Updates.",
			detail,
			cause,
		)
	case strings.Contains(lower, "expiredtoken") || strings.Contains(lower, "expiredtokenexception"):
		return diag.New(
			diag.CodeAWSAuthExpired,
			"AWS credentials have expired (ExpiredToken)",
			"Refresh your AWS session credentials or run `aws configure` / `aws sso login`.",
			detail,
			cause,
		)
	case strings.Contains(lower, "invalidclienttokenid") ||
		strings.Contains(lower, "unrecognizedclientexception") ||
		strings.Contains(lower, "signaturedoesnotmatch"):
		return diag.New(
			diag.CodeAWSAuthInvalid,
			"AWS access key or credentials are invalid (InvalidClientTokenId)",
			"Verify your AWS Access Key ID and Secret Access Key via `aws configure`.",
			detail,
			cause,
		)
	case strings.Contains(lower, "accessdeniedexception") ||
		strings.Contains(lower, "accessdenied") ||
		strings.Contains(lower, "unauthorizedoperation"):
		return diag.New(
			diag.CodeAWSAccessDenied,
			"AWS credentials lack required permissions (AccessDeniedException)",
			"Grant the required EC2, Service Quotas, or Cost Explorer IAM permissions to your AWS user or role.",
			detail,
			cause,
		)
	case strings.Contains(lower, "vcpulimitexceeded"):
		return diag.New(
			diag.CodeAWSQuotaExceeded,
			"AWS EC2 GPU vCPU quota exceeded (VcpuLimitExceeded)",
			"Open Safety -> Check Live GPU Quotas to request a G/VT vCPU limit increase in AWS Service Quotas.",
			detail,
			cause,
		)
	case strings.Contains(lower, "optinrequired"):
		return diag.New(
			diag.CodeAWSOptInRequired,
			"AWS account requires opt-in for this region or service (OptInRequired)",
			"Enable this AWS region or accept the required service/Marketplace opt-in in the AWS Console.",
			detail,
			cause,
		)
	case strings.Contains(lower, "insufficientinstancecapacity") ||
		strings.Contains(lower, "insufficient instance capacity") ||
		strings.Contains(lower, "insufficientcapacity") ||
		strings.Contains(lower, "spotmaxpricetoolow"):
		return diag.New(
			diag.CodeAWSSpotStockout,
			"AWS Spot GPU capacity is temporarily exhausted (InsufficientInstanceCapacity)",
			"Retry Spot or launch On-Demand.",
			detail,
			cause,
		)
	default:
		firstLine := lastMeaningfulLine(detail)
		summary := fmt.Sprintf("AWS CLI command failed (%s)", cmdDesc)
		if firstLine != "" {
			summary = fmt.Sprintf("AWS CLI command failed: %s", diag.SanitizeDetail(firstLine, 200))
		}
		return diag.New(
			diag.CodeAWSCLIError,
			summary,
			"",
			detail,
			cause,
		)
	}
}

func lastMeaningfulLine(raw string) string {
	lines := strings.Split(strings.TrimSpace(raw), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		line := strings.TrimSpace(lines[i])
		if line != "" {
			return line
		}
	}
	return ""
}

func formatAWSReportError(err error) *diag.DiagnosticError {
	if err == nil {
		return nil
	}
	if d, ok := diag.As(err); ok {
		return d
	}
	return classifyAWSError(nil, err.Error(), err)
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

// CallerIdentity holds the authenticated AWS principal returned by STS.
type CallerIdentity struct {
	UserID  string `json:"UserId"`
	Account string `json:"Account"`
	ARN     string `json:"Arn"`
}

// TestConnection verifies AWS CLI credentials via `aws sts get-caller-identity`.
func TestConnection(ctx context.Context, env *config.Env) (*CallerIdentity, error) {
	region := "us-east-1"
	if env != nil {
		region = cmp.Or(strings.TrimSpace(env.Get("AWS_REGION")), "us-east-1")
	}
	if err := ValidateRegion(region); err != nil {
		return nil, err
	}
	raw, err := runAWS(ctx, region, "sts", "get-caller-identity")
	if err != nil {
		return nil, errors.New(stream.RedactSecrets(err.Error()))
	}
	var id CallerIdentity
	if err := json.Unmarshal(raw, &id); err != nil {
		return nil, fmt.Errorf("parse aws sts get-caller-identity response: %w", err)
	}
	if strings.TrimSpace(id.Account) == "" && strings.TrimSpace(id.ARN) == "" {
		return nil, fmt.Errorf("aws sts get-caller-identity returned empty caller identity")
	}
	return &id, nil
}

// GetStatus looks up the CloudRig EC2 instance by its Name tag, including hourly cost estimation.
func GetStatus(ctx context.Context, env *config.Env) (*InstanceStatus, error) {
	return getStatus(ctx, env, true)
}

// GetStatusWithoutPricing looks up the CloudRig EC2 instance by its Name tag without invoking pricing APIs.
func GetStatusWithoutPricing(ctx context.Context, env *config.Env) (*InstanceStatus, error) {
	return getStatus(ctx, env, false)
}

func getStatus(ctx context.Context, env *config.Env, includePricing bool) (*InstanceStatus, error) {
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
	st, err := parseDescribeInstancesStatus(ctx, raw, name, region, includePricing)
	if err != nil {
		return nil, err
	}
	if st.Exists && strings.TrimSpace(st.TailscaleHostname) == "" {
		st.TailscaleHostname = strings.TrimSpace(env.Get("TAILSCALE_HOSTNAME"))
	}
	return st, nil
}

// GetStatusByID looks up a specific CloudRig EC2 instance by its instance ID, including hourly cost estimation.
func GetStatusByID(ctx context.Context, region, instanceID string) (*InstanceStatus, error) {
	return getStatusByID(ctx, region, instanceID, true)
}

// GetStatusByIDWithoutPricing looks up a specific CloudRig EC2 instance by its instance ID without invoking pricing APIs.
func GetStatusByIDWithoutPricing(ctx context.Context, region, instanceID string) (*InstanceStatus, error) {
	return getStatusByID(ctx, region, instanceID, false)
}

func getStatusByID(ctx context.Context, region, instanceID string, includePricing bool) (*InstanceStatus, error) {
	region = strings.TrimSpace(region)
	instanceID = strings.TrimSpace(instanceID)
	if err := ValidateRegion(region); err != nil {
		return nil, err
	}
	if err := ValidateInstanceID(instanceID); err != nil {
		return nil, err
	}
	raw, err := runAWS(ctx, region, "ec2", "describe-instances",
		"--instance-ids", instanceID,
	)
	if err != nil {
		return nil, err
	}
	return parseDescribeInstancesStatus(ctx, raw, instanceID, region, includePricing)
}

func parseDescribeInstancesStatus(ctx context.Context, raw []byte, fallbackName, region string, includePricing bool) (*InstanceStatus, error) {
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
			tsHostname := ""
			for _, t := range inst.Tags {
				switch t.Key {
				case "Name":
					if v := strings.TrimSpace(t.Value); v != "" {
						name = v
					}
				case tailscaleHostnameTagKey:
					if v := strings.TrimSpace(t.Value); v != "" {
						tsHostname = v
					}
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
			isSpot := inst.InstanceLifecycle == "spot"
			var estHourlyUSD float64
			if includePricing {
				estHourlyUSD = estimateInstanceHourlyUSD(ctx, region, inst.InstanceType, isSpot)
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
				Spot:                  isSpot,
				Status:                strings.ToUpper(inst.State.Name),
				ExternalIP:            inst.PublicIpAddress,
				TailscaleHostname:     tsHostname,
				EstHourlyUSD:          estHourlyUSD,
				LastStartTime:         cloudutil.NormalizeRFC3339(inst.LaunchTime),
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

// GetConsoleOutput fetches the latest EC2 console output for an instance
// (works before Tailscale or SSH is reachable).
func GetConsoleOutput(ctx context.Context, region, instanceID string) (string, error) {
	region = strings.TrimSpace(region)
	instanceID = strings.TrimSpace(instanceID)
	if err := ValidateRegion(region); err != nil {
		return "", err
	}
	if err := ValidateInstanceID(instanceID); err != nil {
		return "", err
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
	filtersJSON, err := json.Marshal([]ec2Filter{
		{Name: "tag:Name", Values: []string{volName}},
		{Name: "tag:ManagedBy", Values: []string{"cloudrig-slint"}},
		{Name: "status", Values: []string{"available"}},
	})
	if err != nil {
		return nil, fmt.Errorf("encode games volume filters: %w", err)
	}
	raw, err := runAWS(ctx, region, "ec2", "describe-volumes",
		"--filters", string(filtersJSON),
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

type instanceBlockDeviceMapping struct {
	DeviceName string `json:"DeviceName"`
	Ebs        struct {
		VolumeId string `json:"VolumeId"`
	} `json:"Ebs"`
}

func envForAWSProvider(env *config.Env) *config.Env {
	if env == nil {
		return nil
	}
	provider := strings.TrimSpace(env.Get("CLOUD_PROVIDER"))
	if provider == "" || strings.EqualFold(provider, "aws") {
		return env
	}
	cloned := make(map[string]string, len(env.Values)+1)
	for k, v := range env.Values {
		cloned[k] = v
	}
	cloned["CLOUD_PROVIDER"] = "aws"
	return &config.Env{
		Path:       env.Path,
		Values:     cloned,
		LoadErrors: env.LoadErrors,
	}
}

func findGamesVolumeIDFromBDMs(bdms []instanceBlockDeviceMapping) string {
	for _, bdm := range bdms {
		dev := strings.TrimSpace(bdm.DeviceName)
		if dev == "/dev/sdf" || dev == "/dev/xvdf" {
			if volID := strings.TrimSpace(bdm.Ebs.VolumeId); volID != "" {
				return volID
			}
		}
	}
	return ""
}

func describeInstanceLaunchMeta(ctx context.Context, region, instanceID string) (spotReqID, gamesVolID string, err error) {
	raw, err := runAWS(ctx, region, "ec2", "describe-instances", "--instance-ids", instanceID)
	if err != nil {
		return "", "", err
	}
	var resp struct {
		Reservations []struct {
			Instances []struct {
				SpotInstanceRequestId string                       `json:"SpotInstanceRequestId"`
				BlockDeviceMappings   []instanceBlockDeviceMapping `json:"BlockDeviceMappings"`
			} `json:"Instances"`
		} `json:"Reservations"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return "", "", err
	}
	for _, r := range resp.Reservations {
		for _, inst := range r.Instances {
			return strings.TrimSpace(inst.SpotInstanceRequestId), findGamesVolumeIDFromBDMs(inst.BlockDeviceMappings), nil
		}
	}
	return "", "", fmt.Errorf("instance %s not found in describe-instances response", instanceID)
}

func rollbackLaunchedInstance(
	ctx context.Context,
	env *config.Env,
	region, instID, spotReqID, createdGamesVolID string,
	useSpot, expectNewGamesVol, deleteSchedule bool,
) error {
	timeout := rollbackCleanupTimeout
	if timeout <= 0 {
		timeout = 90 * time.Second
	}
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), timeout)
	defer cancel()

	var errs []error
	hasInstID := ValidateInstanceID(instID) == nil
	if hasInstID && ((useSpot && spotReqID == "") || (expectNewGamesVol && createdGamesVolID == "")) {
		if descSpotID, descVolID, err := describeInstanceLaunchMeta(cleanupCtx, region, instID); err == nil {
			if spotReqID == "" {
				spotReqID = descSpotID
			}
			if expectNewGamesVol && createdGamesVolID == "" {
				createdGamesVolID = descVolID
			}
		}
	}

	if spotReqID != "" {
		if _, err := runAWS(cleanupCtx, region, "ec2", "cancel-spot-instance-requests", "--spot-instance-request-ids", spotReqID); err != nil {
			errs = append(errs, fmt.Errorf("rollback cancel spot request %s: %w", spotReqID, err))
		}
	}

	if hasInstID {
		if _, err := runAWS(cleanupCtx, region, "ec2", "terminate-instances", "--instance-ids", instID); err != nil {
			errs = append(errs, fmt.Errorf("rollback terminate instance %s: %w", instID, err))
		}
	}

	// Never delete a pre-existing games volume; only clean up a volume newly created for this failed launch.
	if expectNewGamesVol && ValidateVolumeID(createdGamesVolID) == nil {
		if _, err := runAWS(cleanupCtx, region, "ec2", "wait", "volume-available", "--volume-ids", createdGamesVolID); err != nil && !isVolumeNotFoundErr(err) {
			// Best-effort wait before attempting delete-volume; still try delete-volume below.
			errs = append(errs, fmt.Errorf("rollback wait for newly created volume %s: %w", createdGamesVolID, err))
		}
		if _, err := runAWS(cleanupCtx, region, "ec2", "delete-volume", "--volume-id", createdGamesVolID); err != nil && !isVolumeNotFoundErr(err) {
			errs = append(errs, fmt.Errorf("rollback delete newly created volume %s: %w", createdGamesVolID, err))
		}
	}

	if deleteSchedule {
		if err := DeleteDailyStopSchedule(cleanupCtx, env); err != nil {
			errs = append(errs, fmt.Errorf("rollback delete daily stop schedule: %w", err))
		}
	}

	return errors.Join(errs...)
}

func buildWindowsUserData(env *config.Env, customAMI string) (string, error) {
	tsHostname := config.DeriveTailscaleHostname(env.Get("TAILSCALE_HOSTNAME"), env.Get("AWS_INSTANCE_NAME"))
	return buildWindowsUserDataWithHostname(env, customAMI, tsHostname)
}

func buildWindowsUserDataWithHostname(env *config.Env, customAMI, tailscaleHostname string) (string, error) {
	awsEnv := envForAWSProvider(env)
	if strings.TrimSpace(customAMI) == "" {
		bootstrapScript := gcp.BuildWindowsBootstrapScriptWithHostname(awsEnv, tailscaleHostname)
		return gcp.BuildWindowsReinstallScript(awsEnv, false, bootstrapScript), nil
	}
	return wrapEC2PowerShellUserData(gcp.BuildWindowsBootScriptWithHostname(awsEnv, tailscaleHostname))
}

func gzipUserData(script string) ([]byte, error) {
	var buf bytes.Buffer
	gw, err := gzip.NewWriterLevel(&buf, gzip.BestCompression)
	if err != nil {
		return nil, fmt.Errorf("init gzip writer: %w", err)
	}
	if _, err := io.WriteString(gw, script); err != nil {
		_ = gw.Close()
		return nil, fmt.Errorf("compress user-data: %w", err)
	}
	if err := gw.Close(); err != nil {
		return nil, fmt.Errorf("finalize compressed user-data: %w", err)
	}
	return buf.Bytes(), nil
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
//     with BuildWindowsBootstrapScript staged for Windows first boot
//   - Windows mode (AWS_CUSTOM_AMI set): pre-baked custom Windows AMI
func CreateInstanceWithOptions(ctx context.Context, env *config.Env, opts CreateOptions) error {
	if err := env.ValidateSafetySettings(); err != nil {
		return err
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
	gamesDiskGB := env.GetInt("AWS_GAMES_DISK_GB", 100)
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
	if gamesDiskGB < 0 {
		return fmt.Errorf("invalid AWS_GAMES_DISK_GB: must be 0 or greater")
	}
	if err := ValidateKeyName(keyName); err != nil {
		return err
	}

	var amiID string
	var userDataBytes []byte
	userDataScheme := "file://"
	tsHostname := config.DeriveTailscaleHostname(env.Get("TAILSCALE_HOSTNAME"), name)

	if isWindows {
		amiID = strings.TrimSpace(env.Get("AWS_CUSTOM_AMI"))
		if amiID == "" {
			userData, err := buildWindowsUserDataWithHostname(env, "", tsHostname)
			if err != nil {
				return err
			}
			userDataBytes = []byte(userData)
		} else {
			if err := ValidateAMIID(amiID); err != nil {
				return err
			}
			userData, err := buildWindowsUserDataWithHostname(env, amiID, tsHostname)
			if err != nil {
				return err
			}
			userDataBytes = []byte(userData)
		}
	} else {
		script, err := gcp.BuildStartupScriptWithHostname(envForAWSProvider(env), tsHostname)
		if err != nil {
			return err
		}
		// Gzip Linux user-data and pass via fileb:// so EC2 cloud-init decompresses
		// it natively with ample headroom under EC2's 16,384-byte limit.
		compressed, err := gzipUserData(script)
		if err != nil {
			return err
		}
		userDataBytes = compressed
		userDataScheme = "fileb://"
	}

	if len(userDataBytes) > maxUserDataBytes {
		return fmt.Errorf("user-data script is %d bytes, exceeding EC2 limit of %d bytes", len(userDataBytes), maxUserDataBytes)
	}

	// Run independent pre-launch read operations concurrently with shared cancellation.
	gamesVolName := cloudutil.GamesStorageName(name)
	preCtx, preCancel := context.WithCancel(ctx)
	defer preCancel()

	var (
		preWG            sync.WaitGroup
		dupErr           error
		statusErr        error
		resolvedAMI      string
		amiErr           error
		existingGamesVol *existingEBSVolume
		volErr           error
		preloadedAZs     []string
		preloadedAZErr   error
		hasPreloadedAZ   bool
	)

	// Guard against creating duplicate EC2 instances with the same Name tag.
	preWG.Add(1)
	go func() {
		defer preWG.Done()
		st, err := GetStatusWithoutPricing(preCtx, env)
		if err != nil {
			statusErr = fmt.Errorf("check existing AWS instance before launch: %w", err)
			preCancel()
			return
		}
		if st.Exists {
			dupErr = fmt.Errorf("AWS instance %q already exists (%s, status=%s) in %s; start or delete it before creating a new one",
				st.Name, st.InstanceID, st.Status, st.Region)
			preCancel()
		}
	}()

	if amiID == "" {
		// Boot free Ubuntu 22.04 (used for both Linux mode and Windows 11 Pro reinstall)
		preWG.Add(1)
		go func() {
			defer preWG.Done()
			amiRaw, err := runAWS(preCtx, region, "ssm", "get-parameter",
				"--name", "/aws/service/canonical/ubuntu/server/22.04/stable/current/amd64/hvm/ebs-gp2/ami-id",
				"--query", "Parameter.Value", "--output", "text")
			if err != nil {
				if isWindows {
					amiErr = fmt.Errorf("resolve Ubuntu 22.04 base AMI for Windows 11 Pro reinstall: %w", err)
				} else {
					amiErr = fmt.Errorf("resolve Ubuntu AMI: %w", err)
				}
				preCancel()
				return
			}
			resolvedAMI = strings.TrimSpace(string(amiRaw))
		}()
	}

	if gamesDiskGB > 0 {
		preWG.Add(1)
		go func() {
			defer preWG.Done()
			vol, err := findAvailableGamesVolume(preCtx, region, gamesVolName)
			if err != nil {
				volErr = fmt.Errorf("lookup persistent games volume %q: %w", gamesVolName, err)
				preCancel()
				return
			}
			existingGamesVol = vol
		}()
	} else {
		// No games volume can pin the Availability Zone, so overlap AZ discovery with pre-launch reads.
		hasPreloadedAZ = true
		preWG.Add(1)
		go func() {
			defer preWG.Done()
			preloadedAZs, preloadedAZErr = listEligibleAvailabilityZones(preCtx, region, instType)
		}()
	}

	preWG.Wait()
	preCancel()

	if err := firstError(ctx, dupErr, statusErr, amiErr, volErr); err != nil {
		return err
	}
	if amiID == "" {
		amiID = resolvedAMI
	}

	if err := ValidateAMIID(amiID); err != nil {
		return err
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

	if _, err := tmpFile.Write(userDataBytes); err != nil {
		_ = tmpFile.Close()
		return fmt.Errorf("write user-data temp file: %w", err)
	}
	if err := tmpFile.Close(); err != nil {
		return fmt.Errorf("close user-data temp file: %w", err)
	}

	bdms := []blockDeviceMapping{
		{
			DeviceName: "/dev/sda1",
			Ebs: ebsBlockDevice{
				VolumeSize:          diskGB,
				VolumeType:          diskType,
				DeleteOnTermination: true,
			},
		},
	}
	if gamesDiskGB > 0 && existingGamesVol == nil {
		bdms = append(bdms, blockDeviceMapping{
			DeviceName: "/dev/sdf",
			Ebs: ebsBlockDevice{
				VolumeSize:          gamesDiskGB,
				VolumeType:          diskType,
				DeleteOnTermination: false,
			},
		})
	}
	blockDevJSON, err := json.Marshal(bdms)
	if err != nil {
		return fmt.Errorf("encode EC2 block device mappings: %w", err)
	}
	commonTags := []ec2Tag{
		{Key: "Name", Value: name},
		{Key: "ManagedBy", Value: "cloudrig-slint"},
		{Key: tailscaleHostnameTagKey, Value: tsHostname},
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
		"--user-data", userDataScheme + tmpPath,
		"--tag-specifications", string(tagsJSON),
		"--metadata-options", `{"InstanceMetadataTags":"enabled"}`,
	}
	if keyName != "" {
		baseArgs = append(baseArgs, "--key-name", keyName)
	}
	if useSpot {
		baseArgs = append(baseArgs, "--instance-market-options", `{"MarketType":"spot","SpotOptions":{"SpotInstanceType":"persistent","InstanceInterruptionBehavior":"stop"}}`)
	}

	var runRaw []byte
	if existingGamesVol != nil && existingGamesVol.AvailabilityZone != "" {
		if err := ValidateAvailabilityZone(existingGamesVol.AvailabilityZone); err != nil {
			return err
		}
		placementJSON, err := json.Marshal(ec2Placement{AvailabilityZone: existingGamesVol.AvailabilityZone})
		if err != nil {
			return fmt.Errorf("encode EC2 placement: %w", err)
		}
		args := append(slices.Clone(baseArgs), "--placement", string(placementJSON))
		runRaw, err = runAWS(ctx, region, args...)
		if err != nil {
			if IsCapacityError(err) {
				mode := "Spot"
				if !useSpot {
					mode = "On-Demand"
				}
				return fmt.Errorf(
					"%s capacity unavailable for %s in pinned Availability Zone %s (required by existing persistent games volume %s): %w; retry later, switch to On-Demand or another instance type, or migrate volume %s to another Availability Zone via an EBS snapshot",
					mode, instType, existingGamesVol.AvailabilityZone, existingGamesVol.VolumeID, err, existingGamesVol.VolumeID,
				)
			}
			return err
		}
	} else {
		var azs []string
		var azErr error
		if hasPreloadedAZ {
			azs, azErr = preloadedAZs, preloadedAZErr
		} else {
			azs, azErr = listEligibleAvailabilityZones(ctx, region, instType)
		}
		if azErr != nil || len(azs) == 0 {
			// Fall back to a single unplaced launch if AZ offerings couldn't be enumerated.
			runRaw, err = runAWS(ctx, region, baseArgs...)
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
				if err := ValidateAvailabilityZone(az); err != nil {
					return err
				}
				if idx > 0 && opts.OnProgress != nil {
					opts.OnProgress(fmt.Sprintf("Availability Zone %s out of capacity — retrying in %s (%d/%d)...", azs[idx-1], az, idx+1, len(azs)))
				}
				placementJSON, err := json.Marshal(ec2Placement{AvailabilityZone: az})
				if err != nil {
					return fmt.Errorf("encode EC2 placement: %w", err)
				}
				args := append(slices.Clone(baseArgs), "--placement", string(placementJSON))
				var runErr error
				runRaw, runErr = runAWS(ctx, region, args...)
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
					mode, cloudutil.FormatList(exhaustedAZs), instType, lastCapErr)
			}
		}
	}

	needGamesVol := gamesDiskGB > 0
	cron := strings.TrimSpace(env.Get("AWS_DAILY_STOP_CRON"))
	needWatchdog := cron != ""
	if !needGamesVol && !needWatchdog {
		return nil
	}

	var runResp struct {
		Instances []struct {
			InstanceId            string `json:"InstanceId"`
			SpotInstanceRequestId string `json:"SpotInstanceRequestId"`
			Placement             struct {
				AvailabilityZone string `json:"AvailabilityZone"`
			} `json:"Placement"`
			BlockDeviceMappings []instanceBlockDeviceMapping `json:"BlockDeviceMappings"`
		} `json:"Instances"`
	}
	if err := json.Unmarshal(runRaw, &runResp); err != nil || len(runResp.Instances) == 0 {
		if needGamesVol {
			return fmt.Errorf("parse launched EC2 instance for games volume setup: %w", err)
		}
		return fmt.Errorf("EC2 instance launched, but could not parse InstanceId to arm AWS daily stop schedule")
	}
	launchedInst := runResp.Instances[0]
	instID := strings.TrimSpace(launchedInst.InstanceId)
	spotReqID := strings.TrimSpace(launchedInst.SpotInstanceRequestId)
	if err := ValidateInstanceID(instID); err != nil {
		return err
	}

	expectNewGamesVol := needGamesVol && existingGamesVol == nil
	var createdGamesVolID string
	if expectNewGamesVol {
		createdGamesVolID = findGamesVolumeIDFromBDMs(launchedInst.BlockDeviceMappings)
	}
	scheduleAttempted := false

	failWithRollback := func(postErr error) error {
		rbErr := rollbackLaunchedInstance(
			ctx, env, region, instID, spotReqID, createdGamesVolID,
			useSpot, expectNewGamesVol, scheduleAttempted,
		)
		return errors.Join(postErr, rbErr)
	}

	var volID string
	if needGamesVol && existingGamesVol != nil {
		volID = strings.TrimSpace(existingGamesVol.VolumeID)
		if err := ValidateVolumeID(volID); err != nil {
			return failWithRollback(err)
		}
	}

	postCtx, postCancel := context.WithCancel(ctx)
	defer postCancel()

	var (
		readyWG      sync.WaitGroup
		watchdogWG   sync.WaitGroup
		instReadyErr error
		watchdogErr  error
	)

	if needWatchdog {
		scheduleAttempted = true
		watchdogWG.Add(1)
		go func() {
			defer watchdogWG.Done()
			if err := EnsureDailyStopSchedule(postCtx, env, instID); err != nil {
				watchdogErr = fmt.Errorf("EC2 instance %s launched, but failed to configure AWS daily stop schedule: %w", instID, err)
				postCancel()
			}
		}()
	}

	if needGamesVol {
		if existingGamesVol != nil {
			// Volume resize branch: expand an existing volume while waiting for the instance.
			readyWG.Add(1)
			go func() {
				defer readyWG.Done()
				if existingGamesVol.SizeGB > 0 && gamesDiskGB > existingGamesVol.SizeGB {
					_, _ = runAWS(postCtx, region, "ec2", "modify-volume",
						"--volume-id", volID,
						"--size", fmt.Sprintf("%d", gamesDiskGB))
				}
			}()

			// Instance readiness branch: wait for the launched instance to reach running state.
			readyWG.Add(1)
			go func() {
				defer readyWG.Done()
				if _, err := runAWS(postCtx, region, "ec2", "wait", "instance-running", "--instance-ids", instID); err != nil {
					instReadyErr = fmt.Errorf("wait for instance %s to run before attaching games volume %s: %w", instID, volID, err)
					postCancel()
				}
			}()

			readyWG.Wait()
			if instReadyErr != nil || postCtx.Err() != nil {
				postCancel()
				watchdogWG.Wait()
				postErr := firstError(ctx, instReadyErr, watchdogErr)
				if postErr == nil {
					postErr = postCtx.Err()
				}
				return failWithRollback(postErr)
			}

			if _, err := runAWS(postCtx, region, "ec2", "attach-volume",
				"--volume-id", volID,
				"--instance-id", instID,
				"--device", "/dev/sdf",
			); err != nil {
				attachErr := fmt.Errorf("attach persistent games volume %s to %s: %w", volID, instID, err)
				postCancel()
				watchdogWG.Wait()
				return failWithRollback(firstError(ctx, attachErr, watchdogErr))
			}

			modifyBDMJSON, err := json.Marshal([]blockDeviceMapping{
				{
					DeviceName: "/dev/sdf",
					Ebs: ebsBlockDevice{
						DeleteOnTermination: false,
					},
				},
			})
			if err != nil {
				postCancel()
				watchdogWG.Wait()
				return failWithRollback(fmt.Errorf("encode games volume block device mapping: %w", err))
			}
			if _, err := runAWS(postCtx, region, "ec2", "modify-instance-attribute",
				"--instance-id", instID,
				"--block-device-mappings", string(modifyBDMJSON),
			); err != nil {
				modifyErr := fmt.Errorf("preserve persistent games volume %s on termination: %w", volID, err)
				postCancel()
				watchdogWG.Wait()
				return failWithRollback(firstError(ctx, modifyErr, watchdogErr))
			}
		} else {
			if createdGamesVolID == "" {
				if _, err := runAWS(postCtx, region, "ec2", "wait", "instance-running", "--instance-ids", instID); err != nil {
					waitErr := fmt.Errorf("wait for instance %s to run before tagging games volume: %w", instID, err)
					postCancel()
					watchdogWG.Wait()
					return failWithRollback(firstError(ctx, waitErr, watchdogErr))
				}
				descSpotID, descVolID, err := describeInstanceLaunchMeta(postCtx, region, instID)
				if err != nil {
					descErr := fmt.Errorf("describe instance %s for games volume ID: %w", instID, err)
					postCancel()
					watchdogWG.Wait()
					return failWithRollback(firstError(ctx, descErr, watchdogErr))
				}
				if spotReqID == "" {
					spotReqID = descSpotID
				}
				createdGamesVolID = descVolID
			}
			if err := ValidateVolumeID(createdGamesVolID); err != nil {
				valErr := fmt.Errorf("resolve /dev/sdf games volume ID for instance %s: %w", instID, err)
				postCancel()
				watchdogWG.Wait()
				return failWithRollback(firstError(ctx, valErr, watchdogErr))
			}
			gamesTagsJSON, err := json.Marshal([]ec2Tag{
				{Key: "Name", Value: gamesVolName},
				{Key: "ManagedBy", Value: "cloudrig-slint"},
			})
			if err != nil {
				postCancel()
				watchdogWG.Wait()
				return failWithRollback(fmt.Errorf("encode games volume tags: %w", err))
			}
			if _, err := runAWS(postCtx, region, "ec2", "create-tags",
				"--resources", createdGamesVolID,
				"--tags", string(gamesTagsJSON),
			); err != nil {
				tagErr := fmt.Errorf("tag persistent games volume %s as %q: %w", createdGamesVolID, gamesVolName, err)
				postCancel()
				watchdogWG.Wait()
				return failWithRollback(firstError(ctx, tagErr, watchdogErr))
			}
		}
	}

	watchdogWG.Wait()
	if watchdogErr != nil {
		return failWithRollback(watchdogErr)
	}
	return nil
}

// firstError returns the highest-priority error from errs, preferring non-cancellation
// errors when parentCtx itself has not been canceled so a sibling's cancellation does
// not mask the root cause.
func firstError(parentCtx context.Context, errs ...error) error {
	if parentCtx.Err() == nil {
		for _, err := range errs {
			if err != nil && !errors.Is(err, context.Canceled) {
				return err
			}
		}
	}
	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	return nil
}

func requireExistingInstance(ctx context.Context, env *config.Env) (*InstanceStatus, error) {
	st, err := GetStatusWithoutPricing(ctx, env)
	if err != nil {
		return nil, fmt.Errorf("check AWS instance status: %w", err)
	}
	if !st.Exists {
		return nil, fmt.Errorf("no AWS instance named %q found in %s", env.Get("AWS_INSTANCE_NAME"), env.Get("AWS_REGION"))
	}
	return st, nil
}

func waitUntilRunningWithFetch(ctx context.Context, label string, fetch func(context.Context) (*InstanceStatus, error)) (*InstanceStatus, error) {
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		waitTimeout := startWaitTimeout
		if waitTimeout <= 0 {
			waitTimeout = defaultStartWaitTimeout
		}
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, waitTimeout)
		defer cancel()
	}

	pollDelay := defaultStartPollDelay
	if startPollDelay != defaultStartPollDelay && startPollDelay > 0 {
		pollDelay = startPollDelay
	} else if startWaitInterval > 0 {
		pollDelay = startWaitInterval
	}

	for {
		st, err := fetch(ctx)
		if err != nil {
			return nil, fmt.Errorf("wait for AWS instance running: %w", err)
		}
		if !st.Exists {
			return nil, fmt.Errorf("AWS instance %q disappeared while waiting for running state", label)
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

// WaitUntilRunning polls EC2 until the configured instance reaches the RUNNING
// state or the context deadline/cancellation triggers.
func WaitUntilRunning(ctx context.Context, env *config.Env) (*InstanceStatus, error) {
	return waitUntilRunningWithFetch(ctx, env.Get("AWS_INSTANCE_NAME"), func(pollCtx context.Context) (*InstanceStatus, error) {
		return GetStatusWithoutPricing(pollCtx, env)
	})
}

// WaitUntilRunningByID polls EC2 until the specified instance ID reaches the
// RUNNING state or the context deadline/cancellation triggers.
func WaitUntilRunningByID(ctx context.Context, region, instanceID string) (*InstanceStatus, error) {
	return waitUntilRunningWithFetch(ctx, instanceID, func(pollCtx context.Context) (*InstanceStatus, error) {
		return GetStatusByIDWithoutPricing(pollCtx, region, instanceID)
	})
}

func watchdogLimitsFromEnv(env *config.Env) (idleMin, maxHours int) {
	idleMin = 15
	maxHours = 6
	if env == nil {
		return idleMin, maxHours
	}
	idleMin = env.GetInt("GAME_IDLE_MIN", 15)
	if idleMin < 0 {
		idleMin = 15
	}
	maxHours = env.GetInt("GAME_MAX_SESSION_HOURS", 6)
	if maxHours < 0 {
		maxHours = 6
	}
	return idleMin, maxHours
}

func buildStoppedInstanceUserData(env *config.Env) ([]byte, bool, error) {
	if env == nil {
		return nil, false, nil
	}
	isWindows := strings.EqualFold(strings.TrimSpace(env.Get("VM_OS_MODE")), "windows")
	var userDataBytes []byte
	if isWindows {
		// Always use the non-destructive boot script for existing stopped Windows VMs.
		userData, err := wrapEC2PowerShellUserData(gcp.BuildWindowsBootScript(env))
		if err != nil {
			return nil, false, err
		}
		userDataBytes = []byte(userData)
	} else {
		if err := env.EnsureProvisioningCredentials(false); err != nil {
			// Provisioning credentials are not required to update watchdog tags/IMDSv2;
			// skip user-data rewrite if they are absent in .env.
			return nil, false, nil
		}
		script, err := gcp.BuildStartupScript(env)
		if err != nil {
			return nil, false, err
		}
		compressed, err := gzipUserData(script)
		if err != nil {
			return nil, false, err
		}
		userDataBytes = compressed
	}
	if len(userDataBytes) > maxUserDataBytes {
		return nil, false, fmt.Errorf("user-data script is %d bytes, exceeding EC2 limit of %d bytes", len(userDataBytes), maxUserDataBytes)
	}
	return userDataBytes, true, nil
}

func syncWatchdogMetadataForStatus(ctx context.Context, env *config.Env, st *InstanceStatus) error {
	region := strings.TrimSpace(env.Get("AWS_REGION"))
	if err := ValidateRegion(region); err != nil {
		return err
	}
	if err := ValidateInstanceID(st.InstanceID); err != nil {
		return err
	}

	idleMin, maxHours := watchdogLimitsFromEnv(env)
	tagsJSON, err := json.Marshal([]ec2Tag{
		{Key: "CloudRigIdleMin", Value: strconv.Itoa(idleMin)},
		{Key: "CloudRigMaxSessionHours", Value: strconv.Itoa(maxHours)},
	})
	if err != nil {
		return fmt.Errorf("encode EC2 watchdog tags: %w", err)
	}

	if _, err := runAWS(ctx, region, "ec2", "create-tags",
		"--resources", st.InstanceID,
		"--tags", string(tagsJSON),
	); err != nil {
		return fmt.Errorf("update EC2 watchdog tags on %s: %w", st.InstanceID, err)
	}

	if _, err := runAWS(ctx, region, "ec2", "modify-instance-metadata-options",
		"--instance-id", st.InstanceID,
		"--instance-metadata-tags", "enabled",
	); err != nil {
		return fmt.Errorf("enable IMDSv2 instance metadata tags on %s: %w", st.InstanceID, err)
	}

	if strings.EqualFold(st.Status, "STOPPED") {
		userDataBytes, ok, err := buildStoppedInstanceUserData(env)
		if err != nil {
			return fmt.Errorf("build refreshed EC2 user-data for %s: %w", st.InstanceID, err)
		}
		if ok {
			tmpFile, err := os.CreateTemp("", "cloudrig-userdata-sync-*")
			if err != nil {
				return fmt.Errorf("create user-data temp file: %w", err)
			}
			tmpPath := tmpFile.Name()
			defer os.Remove(tmpPath)

			if runtime.GOOS != "windows" {
				if err := tmpFile.Chmod(0o600); err != nil {
					_ = tmpFile.Close()
					return fmt.Errorf("chmod user-data temp file: %w", err)
				}
			}
			if _, err := tmpFile.Write(userDataBytes); err != nil {
				_ = tmpFile.Close()
				return fmt.Errorf("write user-data temp file: %w", err)
			}
			if err := tmpFile.Close(); err != nil {
				return fmt.Errorf("close user-data temp file: %w", err)
			}
			if _, err := runAWS(ctx, region, "ec2", "modify-instance-attribute",
				"--instance-id", st.InstanceID,
				"--user-data", "fileb://"+tmpPath,
			); err != nil {
				return fmt.Errorf("refresh EC2 user-data on stopped instance %s: %w", st.InstanceID, err)
			}
		}
	}

	return nil
}

// SyncWatchdogMetadata tags the configured EC2 instance with CloudRigIdleMin and
// CloudRigMaxSessionHours, enables IMDSv2 instance metadata tags, and refreshes
// user-data when the instance is stopped.
func SyncWatchdogMetadata(ctx context.Context, env *config.Env) error {
	st, err := requireExistingInstance(ctx, env)
	if err != nil {
		return err
	}
	return syncWatchdogMetadataForStatus(ctx, env, st)
}

// SyncWatchdogMetadataByID syncs Layer 2 watchdog metadata for a specific EC2 instance ID.
func SyncWatchdogMetadataByID(ctx context.Context, env *config.Env, instanceID string) error {
	region := strings.TrimSpace(env.Get("AWS_REGION"))
	st, err := GetStatusByID(ctx, region, instanceID)
	if err != nil {
		return err
	}
	if !st.Exists {
		return fmt.Errorf("AWS EC2 instance %q not found in %s", instanceID, region)
	}
	return syncWatchdogMetadataForStatus(ctx, env, st)
}

// StartInstance starts a stopped EC2 instance and waits until it reaches RUNNING.
// Before starting a stopped instance, it refreshes watchdog tags, IMDSv2 metadata
// tags, and EC2 user-data so drifted VMs always boot with current limits.
func StartInstance(ctx context.Context, env *config.Env) error {
	st, err := requireExistingInstance(ctx, env)
	if err != nil {
		return err
	}
	if err := ValidateInstanceID(st.InstanceID); err != nil {
		return err
	}
	if st.Status != "RUNNING" {
		if err := syncWatchdogMetadataForStatus(ctx, env, st); err != nil {
			return err
		}
		if _, err = runAWS(ctx, strings.TrimSpace(env.Get("AWS_REGION")), "ec2", "start-instances", "--instance-ids", st.InstanceID); err != nil {
			return err
		}
	}
	_, err = WaitUntilRunning(ctx, env)
	return err
}

// StartInstanceByID starts a specific EC2 instance by ID and waits until it reaches RUNNING.
func StartInstanceByID(ctx context.Context, region, instanceID string) error {
	region = strings.TrimSpace(region)
	instanceID = strings.TrimSpace(instanceID)
	if err := ValidateRegion(region); err != nil {
		return err
	}
	if err := ValidateInstanceID(instanceID); err != nil {
		return err
	}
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

func terminateInstanceStatus(ctx context.Context, region string, st *InstanceStatus) error {
	region = strings.TrimSpace(region)
	if err := ValidateRegion(region); err != nil {
		return err
	}
	if err := ValidateInstanceID(st.InstanceID); err != nil {
		return err
	}
	if st.SpotInstanceRequestID != "" {
		if _, err := runAWS(ctx, region, "ec2", "cancel-spot-instance-requests", "--spot-instance-request-ids", st.SpotInstanceRequestID); err != nil {
			return fmt.Errorf("cancel spot instance request %s: %w", st.SpotInstanceRequestID, err)
		}
	}
	if _, err := runAWS(ctx, region, "ec2", "terminate-instances", "--instance-ids", st.InstanceID); err != nil {
		return err
	}
	trackedName := strings.TrimSpace(st.Name)
	if trackedName == strings.TrimSpace(st.InstanceID) {
		trackedName = ""
	}
	recordTerminatedInstance(region, trackedName, st.VolumeIDs)
	return nil
}

func waitInstanceTerminated(ctx context.Context, region, instanceID string) error {
	if _, err := runAWS(ctx, region, "ec2", "wait", "instance-terminated", "--instance-ids", instanceID); err != nil {
		return fmt.Errorf("wait for instance %s termination: %w", instanceID, err)
	}
	return nil
}

func deleteInstanceStatus(ctx context.Context, region string, st *InstanceStatus, waitTerminated bool) error {
	if err := terminateInstanceStatus(ctx, region, st); err != nil {
		return err
	}
	if waitTerminated {
		return waitInstanceTerminated(ctx, strings.TrimSpace(region), st.InstanceID)
	}
	return nil
}

// DeleteInstance cancels any persistent Spot request, terminates the EC2 instance,
// optionally waits for `aws ec2 wait instance-terminated` so attached EBS volumes
// become available before cleanup, and removes its EventBridge daily stop schedule.
func DeleteInstance(ctx context.Context, env *config.Env, waitTerminated bool) error {
	st, err := requireExistingInstance(ctx, env)
	if err != nil {
		return err
	}
	if strings.TrimSpace(st.Name) == "" {
		st.Name = strings.TrimSpace(env.Get("AWS_INSTANCE_NAME"))
	}
	region := strings.TrimSpace(env.Get("AWS_REGION"))
	if err := terminateInstanceStatus(ctx, region, st); err != nil {
		return err
	}
	var waitErr error
	if waitTerminated {
		waitErr = waitInstanceTerminated(ctx, region, st.InstanceID)
	}
	schedCtx := ctx
	if schedCtx.Err() != nil {
		timeout := rollbackCleanupTimeout
		if timeout <= 0 {
			timeout = 90 * time.Second
		}
		var cancel context.CancelFunc
		schedCtx, cancel = context.WithTimeout(context.WithoutCancel(ctx), timeout)
		defer cancel()
	}
	schedErr := DeleteDailyStopSchedule(schedCtx, env)
	return errors.Join(waitErr, schedErr)
}

// DeleteInstanceByID cancels any persistent Spot request before terminating a specific EC2 instance by ID,
// optionally waiting for `aws ec2 wait instance-terminated` and deleting its EventBridge daily stop schedule.
func DeleteInstanceByID(ctx context.Context, region, instanceID string, waitTerminated bool) error {
	region = strings.TrimSpace(region)
	instanceID = strings.TrimSpace(instanceID)
	if err := ValidateRegion(region); err != nil {
		return err
	}
	if err := ValidateInstanceID(instanceID); err != nil {
		return err
	}
	st, err := GetStatusByIDWithoutPricing(ctx, region, instanceID)
	if err != nil {
		return fmt.Errorf("check AWS instance %s status: %w", instanceID, err)
	}
	if !st.Exists {
		return fmt.Errorf("no AWS instance %q found in %s", instanceID, region)
	}
	if err := deleteInstanceStatus(ctx, region, st, waitTerminated); err != nil {
		return err
	}
	if name := strings.TrimSpace(st.Name); name != "" && name != st.InstanceID {
		return DeleteDailyStopScheduleByName(ctx, region, name)
	}
	return nil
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

// DeleteInstanceVolumes deletes EBS volumes belonging to a specific CloudRig
// instance: any explicitly provided/attached volume IDs (waiting for them to
// detach) plus an available CloudRig-managed volume matching
// cloudutil.GamesStorageName(instanceName) with tag ManagedBy=cloudrig-slint.
func DeleteInstanceVolumes(ctx context.Context, region, instanceName string, volumeIDs ...string) (int, error) {
	region = strings.TrimSpace(region)
	if err := ValidateRegion(region); err != nil {
		return 0, err
	}

	var errs []error
	toDelete := make([]string, 0)
	seen := map[string]struct{}{}
	addVolume := func(id string) {
		id = strings.TrimSpace(id)
		if err := ValidateVolumeID(id); err != nil {
			return
		}
		if _, ok := seen[id]; ok {
			return
		}
		seen[id] = struct{}{}
		toDelete = append(toDelete, id)
	}

	if len(volumeIDs) > 0 {
		ready, waitErrs := waitForDetachedVolumes(ctx, region, volumeIDs)
		for _, id := range ready {
			addVolume(id)
		}
		errs = append(errs, waitErrs...)
	}

	instanceName = strings.TrimSpace(instanceName)
	if instanceName != "" {
		gamesVolName := cloudutil.GamesStorageName(instanceName)
		filtersJSON, err := json.Marshal([]ec2Filter{
			{Name: "status", Values: []string{"available"}},
			{Name: "tag:ManagedBy", Values: []string{"cloudrig-slint"}},
			{Name: "tag:Name", Values: []string{gamesVolName}},
		})
		if err != nil {
			errs = append(errs, fmt.Errorf("encode volume filters: %w", err))
		} else {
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

// DeleteRelatedVolumes deletes EBS volumes scoped to the recently terminated
// CloudRig instance (or the default configured instance when no instance was
// recently terminated in this process).
func DeleteRelatedVolumes(ctx context.Context, env *config.Env, extraVolumeIDs ...string) (int, error) {
	region := strings.TrimSpace(env.Get("AWS_REGION"))
	if err := ValidateRegion(region); err != nil {
		return 0, err
	}

	instanceName, tracked, recorded := consumeTerminatedInstance(region)
	if !tracked {
		instanceName = strings.TrimSpace(env.Get("AWS_INSTANCE_NAME"))
	}
	volumeIDs := append(recorded, extraVolumeIDs...)
	return DeleteInstanceVolumes(ctx, region, instanceName, volumeIDs...)
}
