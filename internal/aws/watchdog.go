package aws

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/skyzea1/cloudrig-slint/internal/config"
)

const (
	schedulerRoleName  = "CloudRigEventBridgeStopRole"
	schedulerTargetARN = "arn:aws:scheduler:::aws-sdk:ec2:stopInstances"
	managedByTagValue  = "cloudrig-slint"
)

var schedulerRetryDelay = 2 * time.Second

// ScheduleName returns the EventBridge Scheduler schedule name for an instance.
func ScheduleName(instanceName string) string {
	clean := sanitizeIdentifier(strings.TrimSpace(instanceName))
	if clean == "" {
		clean = "cloudrig-box"
	}
	name := clean + "-daily-stop"
	if !strings.HasPrefix(strings.ToLower(name), "cloudrig-") {
		name = "cloudrig-" + name
	}
	if len(name) > 64 {
		name = name[:64]
	}
	return name
}

// ScheduleNameForInstance returns an EventBridge Scheduler schedule name unique
// to instanceID so arming daily stop on a secondary VM never overwrites the
// default VM's schedule (even if both share the same Name tag).
func ScheduleNameForInstance(instanceName, instanceID string) string {
	cleanID := sanitizeIdentifier(strings.TrimSpace(instanceID))
	if cleanID == "" {
		return ScheduleName(instanceName)
	}
	const suffix = "-daily-stop"
	cleanName := sanitizeIdentifier(strings.TrimSpace(instanceName))
	if cleanName == "" || strings.EqualFold(cleanName, cleanID) {
		name := cleanID + suffix
		if !strings.HasPrefix(strings.ToLower(name), "cloudrig-") {
			name = "cloudrig-" + name
		}
		if len(name) > 64 {
			name = name[:64]
		}
		return name
	}

	prefix := cleanName
	if !strings.HasPrefix(strings.ToLower(prefix), "cloudrig-") {
		prefix = "cloudrig-" + prefix
	}
	tail := "-" + cleanID + suffix
	maxPrefix := 64 - len(tail)
	if maxPrefix < len("cloudrig") {
		name := "cloudrig-" + cleanID + suffix
		if len(name) > 64 {
			name = name[:64]
		}
		return name
	}
	if len(prefix) > maxPrefix {
		prefix = strings.TrimRight(prefix[:maxPrefix], "-")
	}
	return prefix + tail
}

func sanitizeIdentifier(s string) string {
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.' {
			b.WriteRune(r)
		} else {
			b.WriteByte('-')
		}
	}
	return strings.Trim(b.String(), "-")
}

// ToAWSSchedulerCron converts a validated 5-field standard cron expression
// (min hour dom month dow) into a 6-field AWS EventBridge Scheduler cron(...)
// expression, enforcing AWS's '?' rule between day-of-month and day-of-week.
func ToAWSSchedulerCron(fiveField string) (string, error) {
	trimmed := strings.TrimSpace(fiveField)
	if msg := config.ValidateCron(trimmed); msg != "" {
		return "", fmt.Errorf("invalid cron expression %q: %s", trimmed, msg)
	}
	fields := strings.Fields(trimmed)
	min, hour, dom, month, dow := fields[0], fields[1], fields[2], fields[3], fields[4]

	switch {
	case dom == "*" && dow == "*":
		dow = "?"
	case dom == "*" && dow != "*":
		dom = "?"
		var err error
		dow, err = convertDOWToAWS(dow)
		if err != nil {
			return "", err
		}
	case dom != "*" && dow == "*":
		dow = "?"
	default:
		return "", fmt.Errorf("AWS EventBridge Scheduler requires either day-of-month or day-of-week to be '*' (got %q)", trimmed)
	}
	return fmt.Sprintf("cron(%s %s %s %s %s *)", min, hour, dom, month, dow), nil
}

// convertDOWToAWS maps standard 0-7 (0 or 7 = SUN) day-of-week tokens to AWS
// EventBridge Scheduler 1-7 (1 = SUN .. 7 = SAT).
func convertDOWToAWS(dow string) (string, error) {
	parts := strings.Split(dow, ",")
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		base := part
		step := ""
		if idx := strings.IndexByte(part, '/'); idx >= 0 {
			base = part[:idx]
			step = part[idx+1:]
		}
		if base == "*" {
			if step != "" {
				out = append(out, "*/"+step)
			} else {
				out = append(out, "*")
			}
			continue
		}
		if strings.Contains(base, "-") {
			loStr, hiStr, _ := strings.Cut(base, "-")
			lo, err1 := strconv.Atoi(loStr)
			hi, err2 := strconv.Atoi(hiStr)
			if err1 != nil || err2 != nil {
				return "", fmt.Errorf("invalid day-of-week range %q", part)
			}
			if lo == 0 && hi == 7 {
				if step != "" {
					out = append(out, "1-7/"+step)
				} else {
					out = append(out, "1-7")
				}
				continue
			}
			if hi == 7 && lo > 0 && lo < 7 {
				if step != "" {
					stepVal, _ := strconv.Atoi(step)
					var vals []string
					for d := lo; d <= hi; d += stepVal {
						vals = append(vals, strconv.Itoa(mapCronDOWToAWS(d)))
					}
					out = append(out, strings.Join(vals, ","))
				} else {
					out = append(out, fmt.Sprintf("%d-7,1", lo+1))
				}
				continue
			}
			loAWS := mapCronDOWToAWS(lo)
			hiAWS := mapCronDOWToAWS(hi)
			if step != "" {
				out = append(out, fmt.Sprintf("%d-%d/%s", loAWS, hiAWS, step))
			} else {
				out = append(out, fmt.Sprintf("%d-%d", loAWS, hiAWS))
			}
			continue
		}
		n, err := strconv.Atoi(base)
		if err != nil {
			return "", fmt.Errorf("invalid day-of-week value %q", part)
		}
		mapped := mapCronDOWToAWS(n)
		if step != "" {
			out = append(out, fmt.Sprintf("%d/%s", mapped, step))
		} else {
			out = append(out, strconv.Itoa(mapped))
		}
	}
	return strings.Join(out, ","), nil
}

func mapCronDOWToAWS(d int) int {
	if d == 0 || d == 7 {
		return 1
	}
	return d + 1
}

// EnsureSchedulerRole creates or updates a least-privilege IAM role trusted by
// Amazon EventBridge Scheduler with permission to stop only the specified
// CloudRig-managed EC2 instance.
func EnsureSchedulerRole(ctx context.Context, region, instanceName, instanceID string) (string, bool, error) {
	roleCtx, roleCancel := context.WithCancel(ctx)
	defer roleCancel()

	var (
		wg          sync.WaitGroup
		accountID   string
		identErr    error
		roleARN     string
		createdRole bool
		roleErr     error
	)

	wg.Add(1)
	go func() {
		defer wg.Done()
		identRaw, err := runAWSFunc(roleCtx, region, "sts", "get-caller-identity")
		if err != nil {
			identErr = fmt.Errorf("resolve AWS account ID: %w", err)
			roleCancel()
			return
		}
		var ident struct {
			Account string `json:"Account"`
		}
		if err := json.Unmarshal(identRaw, &ident); err != nil || strings.TrimSpace(ident.Account) == "" {
			identErr = fmt.Errorf("parse AWS account ID from sts get-caller-identity")
			roleCancel()
			return
		}
		accountID = strings.TrimSpace(ident.Account)
	}()

	wg.Add(1)
	go func() {
		defer wg.Done()
		roleRaw, err := runAWSFunc(roleCtx, region, "iam", "get-role", "--role-name", schedulerRoleName)
		if err == nil {
			var resp struct {
				Role struct {
					Arn string `json:"Arn"`
				} `json:"Role"`
			}
			if json.Unmarshal(roleRaw, &resp) == nil {
				roleARN = strings.TrimSpace(resp.Role.Arn)
			}
			return
		}
		if roleCtx.Err() != nil {
			roleErr = roleCtx.Err()
			return
		}
		trustDoc := `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"Service":"scheduler.amazonaws.com"},"Action":"sts:AssumeRole"}]}`
		createRaw, cErr := runAWSFunc(roleCtx, region, "iam", "create-role",
			"--role-name", schedulerRoleName,
			"--assume-role-policy-document", trustDoc,
			"--description", "CloudRig EventBridge Scheduler role for daily EC2 auto-stop",
		)
		if cErr != nil {
			roleErr = fmt.Errorf("create IAM role %s: %w", schedulerRoleName, cErr)
			roleCancel()
			return
		}
		var resp struct {
			Role struct {
				Arn string `json:"Arn"`
			} `json:"Role"`
		}
		if err := json.Unmarshal(createRaw, &resp); err != nil || strings.TrimSpace(resp.Role.Arn) == "" {
			roleErr = fmt.Errorf("parse ARN for created IAM role %s", schedulerRoleName)
			roleCancel()
			return
		}
		roleARN = strings.TrimSpace(resp.Role.Arn)
		createdRole = true
	}()

	wg.Wait()
	roleCancel()

	if err := firstError(ctx, identErr, roleErr); err != nil {
		return "", createdRole, err
	}

	instanceARN := fmt.Sprintf("arn:aws:ec2:%s:%s:instance/%s", region, accountID, instanceID)
	policyDoc, err := json.Marshal(map[string]any{
		"Version": "2012-10-17",
		"Statement": []map[string]any{
			{
				"Effect":   "Allow",
				"Action":   []string{"ec2:StopInstances"},
				"Resource": instanceARN,
				"Condition": map[string]any{
					"StringEquals": map[string]string{
						"ec2:ResourceTag/ManagedBy": managedByTagValue,
					},
				},
			},
		},
	})
	if err != nil {
		return "", createdRole, err
	}

	policyName := "CloudRigStop-" + sanitizeIdentifier(region+"-"+instanceName)
	if len(policyName) > 128 {
		policyName = policyName[:128]
	}
	if _, err := runAWSFunc(ctx, region, "iam", "put-role-policy",
		"--role-name", schedulerRoleName,
		"--policy-name", policyName,
		"--policy-document", string(policyDoc),
	); err != nil {
		return "", createdRole, fmt.Errorf("attach least-privilege stop policy to %s: %w", schedulerRoleName, err)
	}
	return roleARN, createdRole, nil
}

// EnsureDailyStopSchedule creates or updates an Amazon EventBridge Scheduler
// daily stop rule targeting ec2:stopInstances for the default EC2 instance.
func EnsureDailyStopSchedule(ctx context.Context, env *config.Env, instanceID string) error {
	instanceName := env.Get("AWS_INSTANCE_NAME")
	return ensureDailyStopScheduleNamed(ctx, env, ScheduleName(instanceName), instanceName, instanceID)
}

// EnsureDailyStopScheduleForInstance creates or updates an Amazon EventBridge
// Scheduler daily stop rule with a schedule name and IAM policy unique to
// instanceID so secondary VMs never overwrite the default VM's schedule.
func EnsureDailyStopScheduleForInstance(ctx context.Context, env *config.Env, instanceName, instanceID string) error {
	schedName := ScheduleNameForInstance(instanceName, instanceID)
	policySuffix := strings.TrimSpace(instanceID)
	if policySuffix == "" {
		policySuffix = instanceName
	}
	return ensureDailyStopScheduleNamed(ctx, env, schedName, policySuffix, instanceID)
}

func ensureDailyStopScheduleNamed(ctx context.Context, env *config.Env, schedName, policySuffix, instanceID string) error {
	cronExpr := strings.TrimSpace(env.Get("AWS_DAILY_STOP_CRON"))
	if cronExpr == "" {
		return nil
	}
	tz := cmp.Or(strings.TrimSpace(env.Get("AWS_TIMEZONE")), "UTC")
	if msg := config.ValidateTimezone(tz); msg != "" {
		return fmt.Errorf("invalid AWS_TIMEZONE %q: %s", tz, msg)
	}
	awsCron, err := ToAWSSchedulerCron(cronExpr)
	if err != nil {
		return err
	}

	region := env.Get("AWS_REGION")

	schedCtx, schedCancel := context.WithCancel(ctx)
	defer schedCancel()

	var (
		wg          sync.WaitGroup
		roleARN     string
		createdRole bool
		roleErr     error
		action      = "create-schedule"
		getSchedErr error
	)

	wg.Add(1)
	go func() {
		defer wg.Done()
		var err error
		roleARN, createdRole, err = EnsureSchedulerRole(schedCtx, region, policySuffix, instanceID)
		if err != nil {
			roleErr = err
			schedCancel()
		}
	}()

	wg.Add(1)
	go func() {
		defer wg.Done()
		if _, getErr := runAWSFunc(schedCtx, region, "scheduler", "get-schedule", "--name", schedName); getErr == nil {
			action = "update-schedule"
		} else if !isScheduleNotFound(getErr) {
			getSchedErr = fmt.Errorf("check existing EventBridge schedule %s: %w", schedName, getErr)
			schedCancel()
		}
	}()

	wg.Wait()
	schedCancel()

	if err := firstError(ctx, roleErr, getSchedErr); err != nil {
		return err
	}

	inputJSON, err := json.Marshal(map[string][]string{
		"InstanceIds": {instanceID},
	})
	if err != nil {
		return err
	}
	targetJSON, err := json.Marshal(map[string]string{
		"Arn":     schedulerTargetARN,
		"RoleArn": roleARN,
		"Input":   string(inputJSON),
	})
	if err != nil {
		return err
	}

	args := []string{
		"scheduler", action,
		"--name", schedName,
		"--schedule-expression", awsCron,
		"--schedule-expression-timezone", tz,
		"--flexible-time-window", `{"Mode":"OFF"}`,
		"--target", string(targetJSON),
		"--state", "ENABLED",
		"--description", "CloudRig cloud-side daily auto-stop watchdog",
	}

	maxAttempts := 1
	if createdRole {
		maxAttempts = 4
	}
	var lastErr error
	for attempt := 0; attempt < maxAttempts; attempt++ {
		if _, err := runAWSFunc(ctx, region, args...); err == nil {
			return nil
		} else {
			lastErr = err
			if attempt+1 < maxAttempts && isRolePropagationError(err) {
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-time.After(schedulerRetryDelay):
				}
				continue
			}
			break
		}
	}
	return fmt.Errorf("%s %s failed: %w", action, schedName, lastErr)
}

// AttachDailyStopSchedule resolves the existing CloudRig EC2 instance and
// creates or updates its EventBridge Scheduler daily stop rule.
func AttachDailyStopSchedule(ctx context.Context, env *config.Env) error {
	cronExpr := strings.TrimSpace(env.Get("AWS_DAILY_STOP_CRON"))
	if msg := config.ValidateAWSCron(cronExpr); msg != "" {
		return fmt.Errorf("invalid AWS_DAILY_STOP_CRON %q: %s", cronExpr, msg)
	}
	tz := cmp.Or(strings.TrimSpace(env.Get("AWS_TIMEZONE")), "UTC")
	if msg := config.ValidateTimezone(tz); msg != "" {
		return fmt.Errorf("invalid AWS_TIMEZONE %q: %s", tz, msg)
	}
	st, err := requireExistingInstance(ctx, env)
	if err != nil {
		return err
	}
	return EnsureDailyStopSchedule(ctx, env, st.InstanceID)
}

// AttachDailyStopScheduleByID resolves an explicit EC2 instance by ID and
// creates or updates a per-instance-ID EventBridge Scheduler daily stop rule.
func AttachDailyStopScheduleByID(ctx context.Context, env *config.Env, instanceID string) error {
	cronExpr := strings.TrimSpace(env.Get("AWS_DAILY_STOP_CRON"))
	if msg := config.ValidateCron(cronExpr); msg != "" {
		return fmt.Errorf("invalid AWS_DAILY_STOP_CRON %q: %s", cronExpr, msg)
	}
	tz := cmp.Or(strings.TrimSpace(env.Get("AWS_TIMEZONE")), "UTC")
	if msg := config.ValidateTimezone(tz); msg != "" {
		return fmt.Errorf("invalid AWS_TIMEZONE %q: %s", tz, msg)
	}
	instanceID = strings.TrimSpace(instanceID)
	if err := ValidateInstanceID(instanceID); err != nil {
		return err
	}
	st, err := GetStatusByID(ctx, env.Get("AWS_REGION"), instanceID)
	if err != nil {
		return err
	}
	if !st.Exists {
		return fmt.Errorf("AWS instance %q does not exist", instanceID)
	}
	return EnsureDailyStopScheduleForInstance(ctx, env, st.Name, st.InstanceID)
}

// DeleteDailyStopSchedule removes the EventBridge Scheduler daily stop rule
// for the configured CloudRig EC2 instance. Missing schedules are ignored.
func DeleteDailyStopSchedule(ctx context.Context, env *config.Env) error {
	return DeleteDailyStopScheduleByName(ctx, env.Get("AWS_REGION"), env.Get("AWS_INSTANCE_NAME"))
}

// DeleteDailyStopScheduleByName removes the EventBridge Scheduler daily stop
// rule for a specific CloudRig EC2 instance name in the given region.
// Missing schedules or empty instance names are ignored.
func DeleteDailyStopScheduleByName(ctx context.Context, region, instanceName string) error {
	region = strings.TrimSpace(region)
	instanceName = strings.TrimSpace(instanceName)
	if instanceName == "" {
		return nil
	}
	if err := ValidateRegion(region); err != nil {
		return err
	}
	schedName := ScheduleName(instanceName)
	if _, err := runAWSFunc(ctx, region, "scheduler", "delete-schedule", "--name", schedName); err != nil {
		if isScheduleNotFound(err) {
			return nil
		}
		return fmt.Errorf("delete EventBridge schedule %s: %w", schedName, err)
	}
	return nil
}

func isScheduleNotFound(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "ResourceNotFoundException") || strings.Contains(msg, "does not exist")
}

func isRolePropagationError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "execution role") || strings.Contains(msg, "cannot be assumed") || strings.Contains(msg, "validationexception")
}
