package aws

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/skyzea1/cloudrig-slint/internal/config"
)

// ScheduleInfo summarizes an AWS EventBridge Scheduler daily forced stop schedule.
type ScheduleInfo struct {
	Name     string `json:"name"`
	Region   string `json:"region"`
	Schedule string `json:"schedule"`
	TimeZone string `json:"time_zone"`
	State    string `json:"state,omitempty"`
}

func sanitizeAWSResourceName(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(strings.TrimSpace(s)) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' {
			b.WriteRune(r)
		} else if r == '_' || r == '.' || r == ' ' {
			b.WriteByte('-')
		}
	}
	out := strings.Trim(b.String(), "-")
	if out == "" {
		return "cloudrig-box"
	}
	return out
}

// ScheduleName returns the EventBridge Scheduler name for a CloudRig EC2 instance.
func ScheduleName(instanceName string) string {
	base := "cloudrig-" + sanitizeAWSResourceName(instanceName) + "-daily-stop"
	if len(base) > 64 {
		base = strings.TrimRight(base[:64], "-")
	}
	return base
}

// RoleName returns the least-privilege IAM role name used by EventBridge Scheduler.
func RoleName(instanceName string) string {
	base := "cloudrig-sched-" + sanitizeAWSResourceName(instanceName)
	if len(base) > 64 {
		base = strings.TrimRight(base[:64], "-")
	}
	return base
}

// Cron5ToEventBridge converts a standard 5-field Unix cron expression
// (e.g. "0 4 * * *") into an AWS EventBridge Scheduler 6-field cron expression
// (e.g. "cron(0 4 * * ? *)"). Existing cron(...) or rate(...) expressions are
// accepted as-is.
func Cron5ToEventBridge(raw string) (string, error) {
	expr := strings.TrimSpace(raw)
	if expr == "" {
		return "", fmt.Errorf("AWS daily stop cron expression is empty (e.g. 0 4 * * *)")
	}
	low := strings.ToLower(expr)
	if strings.HasPrefix(low, "cron(") || strings.HasPrefix(low, "rate(") {
		if !strings.HasSuffix(expr, ")") {
			return "", fmt.Errorf("invalid EventBridge schedule expression %q: missing closing ')'", expr)
		}
		return expr, nil
	}
	fields := strings.Fields(expr)
	if len(fields) != 5 {
		return "", fmt.Errorf("expected 5-field cron expression (e.g. '0 4 * * *') or EventBridge 'cron(...)', got %q", expr)
	}
	min, hour, dom, month, dow := fields[0], fields[1], fields[2], fields[3], fields[4]
	if dom == "*" && dow == "*" {
		dow = "?"
	} else if dom != "?" && dow != "?" {
		if dow == "*" {
			dow = "?"
		} else if dom == "*" {
			dom = "?"
		} else {
			return "", fmt.Errorf("AWS EventBridge cron cannot specify both day-of-month (%q) and day-of-week (%q); use '*' or '?' for one of them", dom, dow)
		}
	}
	return fmt.Sprintf("cron(%s %s %s %s %s *)", min, hour, dom, month, dow), nil
}

func buildSchedulerTrustPolicy(accountID string) string {
	policy := map[string]any{
		"Version": "2012-10-17",
		"Statement": []map[string]any{
			{
				"Effect": "Allow",
				"Principal": map[string]string{
					"Service": "scheduler.amazonaws.com",
				},
				"Action": "sts:AssumeRole",
				"Condition": map[string]any{
					"StringEquals": map[string]string{
						"aws:SourceAccount": accountID,
					},
				},
			},
		},
	}
	b, _ := json.Marshal(policy)
	return string(b)
}

func buildStopInstancePolicy(region, accountID, instanceID string) string {
	instanceARN := fmt.Sprintf("arn:aws:ec2:%s:%s:instance/%s", region, accountID, instanceID)
	policy := map[string]any{
		"Version": "2012-10-17",
		"Statement": []map[string]any{
			{
				"Sid":      "CloudRigStopSingleInstance",
				"Effect":   "Allow",
				"Action":   []string{"ec2:StopInstances"},
				"Resource": instanceARN,
			},
		},
	}
	b, _ := json.Marshal(policy)
	return string(b)
}

func isAccessDeniedError(err error) bool {
	if err == nil {
		return false
	}
	low := strings.ToLower(err.Error())
	return strings.Contains(low, "accessdenied") ||
		strings.Contains(low, "unauthorized") ||
		strings.Contains(low, "not authorized") ||
		strings.Contains(low, "forbidden")
}

func formatWatchdogPermissionError(step string, err error) error {
	return fmt.Errorf(
		"AWS %s denied due to missing IAM permissions (%v). Grant your AWS user iam:GetRole, iam:CreateRole, iam:PutRolePolicy, iam:PassRole (for scheduler.amazonaws.com), and scheduler:GetSchedule/CreateSchedule/UpdateSchedule, then retry Arm AWS Daily Stop",
		step, err,
	)
}

func getCallerAccountID(ctx context.Context, region string) (string, error) {
	raw, err := runAWS(ctx, region, "sts", "get-caller-identity")
	if err != nil {
		return "", fmt.Errorf("resolve AWS account ID: %w", err)
	}
	var resp struct {
		Account string `json:"Account"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return "", fmt.Errorf("parse AWS caller identity: %w", err)
	}
	if strings.TrimSpace(resp.Account) == "" {
		return "", fmt.Errorf("AWS caller identity returned empty Account ID")
	}
	return strings.TrimSpace(resp.Account), nil
}

func ensureSchedulerRole(ctx context.Context, region, accountID, instanceName, instanceID string) (string, bool, error) {
	roleName := RoleName(instanceName)
	created := false
	roleARN := ""

	raw, err := runAWS(ctx, region, "iam", "get-role", "--role-name", roleName)
	if err == nil {
		var resp struct {
			Role struct {
				Arn string `json:"Arn"`
			} `json:"Role"`
		}
		if json.Unmarshal(raw, &resp) == nil && resp.Role.Arn != "" {
			roleARN = resp.Role.Arn
		}
	} else {
		if isAccessDeniedError(err) {
			return "", false, formatWatchdogPermissionError("IAM get-role", err)
		}
		// Role does not exist yet — create least-privilege EventBridge Scheduler execution role.
		trustDoc := buildSchedulerTrustPolicy(accountID)
		cRaw, cErr := runAWS(ctx, region, "iam", "create-role",
			"--role-name", roleName,
			"--assume-role-policy-document", trustDoc,
			"--description", "CloudRig least-privilege EventBridge Scheduler role for daily EC2 stop",
		)
		if cErr != nil {
			if isAccessDeniedError(cErr) {
				return "", false, formatWatchdogPermissionError("IAM create-role", cErr)
			}
			return "", false, fmt.Errorf("create IAM role %s: %w", roleName, cErr)
		}
		var cResp struct {
			Role struct {
				Arn string `json:"Arn"`
			} `json:"Role"`
		}
		if json.Unmarshal(cRaw, &cResp) == nil && cResp.Role.Arn != "" {
			roleARN = cResp.Role.Arn
		}
		created = true
	}

	if roleARN == "" {
		roleARN = fmt.Sprintf("arn:aws:iam::%s:role/%s", accountID, roleName)
	}

	// Always update the inline least-privilege policy so it matches the current EC2 instance ARN.
	permDoc := buildStopInstancePolicy(region, accountID, instanceID)
	if _, err := runAWS(ctx, region, "iam", "put-role-policy",
		"--role-name", roleName,
		"--policy-name", "CloudRigStopEC2Instance",
		"--policy-document", permDoc,
	); err != nil {
		if isAccessDeniedError(err) {
			return "", created, formatWatchdogPermissionError("IAM put-role-policy", err)
		}
		return "", created, fmt.Errorf("attach least-privilege ec2:StopInstances policy to %s: %w", roleName, err)
	}

	return roleARN, created, nil
}

// EnsureDailyStopSchedule creates or updates an AWS EventBridge Scheduler daily
// forced stop rule targeting the CloudRig EC2 instance with a least-privilege
// IAM execution role scoped strictly to ec2:StopInstances for that instance.
func EnsureDailyStopSchedule(ctx context.Context, env *config.Env, cronOverride, tzOverride string) (*ScheduleInfo, error) {
	region := cmp.Or(strings.TrimSpace(env.Get("AWS_REGION")), "ap-southeast-1")
	name := cmp.Or(strings.TrimSpace(env.Get("AWS_INSTANCE_NAME")), "cloudrig-box")
	cronRaw := cmp.Or(strings.TrimSpace(cronOverride), strings.TrimSpace(env.Get("AWS_DAILY_STOP_CRON")), "0 4 * * *")
	timeZone := cmp.Or(strings.TrimSpace(tzOverride), strings.TrimSpace(env.Get("AWS_TIMEZONE")), "UTC")

	ebCron, err := Cron5ToEventBridge(cronRaw)
	if err != nil {
		return nil, err
	}

	st, err := requireExistingInstance(ctx, env)
	if err != nil {
		return nil, err
	}

	accountID, err := getCallerAccountID(ctx, region)
	if err != nil {
		return nil, err
	}

	roleARN, roleCreated, err := ensureSchedulerRole(ctx, region, accountID, name, st.InstanceID)
	if err != nil {
		return nil, err
	}

	schedName := ScheduleName(name)
	inputJSON, _ := json.Marshal(map[string][]string{
		"InstanceIds": {st.InstanceID},
	})
	targetJSON, _ := json.Marshal(map[string]string{
		"Arn":     "arn:aws:scheduler:::aws-sdk:ec2:stopInstances",
		"RoleArn": roleARN,
		"Input":   string(inputJSON),
	})

	action := "create-schedule"
	if _, getErr := runAWS(ctx, region, "scheduler", "get-schedule", "--name", schedName); getErr == nil {
		action = "update-schedule"
	} else if isAccessDeniedError(getErr) {
		return nil, formatWatchdogPermissionError("EventBridge Scheduler get-schedule", getErr)
	}

	args := []string{
		"scheduler", action,
		"--name", schedName,
		"--schedule-expression", ebCron,
		"--schedule-expression-timezone", timeZone,
		"--flexible-time-window", `{"Mode":"OFF"}`,
		"--target", string(targetJSON),
		"--state", "ENABLED",
		"--description", "CloudRig cloud-side daily auto-stop watchdog",
	}

	var schedErr error
	attempts := 1
	if roleCreated {
		attempts = 3
	}
	for i := 0; i < attempts; i++ {
		if i > 0 {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(3 * time.Second):
			}
		}
		_, schedErr = runAWS(ctx, region, args...)
		if schedErr == nil {
			break
		}
		// Retry briefly only when a brand-new IAM role hasn't propagated to EventBridge yet.
		if !roleCreated || !strings.Contains(strings.ToLower(schedErr.Error()), "assume") {
			break
		}
	}
	if schedErr != nil {
		if isAccessDeniedError(schedErr) {
			return nil, formatWatchdogPermissionError("EventBridge Scheduler "+action, schedErr)
		}
		return nil, fmt.Errorf("configure AWS EventBridge daily stop schedule %s: %w", schedName, schedErr)
	}

	return &ScheduleInfo{
		Name:     schedName,
		Region:   region,
		Schedule: ebCron,
		TimeZone: timeZone,
		State:    "ENABLED",
	}, nil
}

// DeleteDailyStopSchedule removes the EventBridge Scheduler rule for the instance.
// Missing schedules are treated as already deleted.
func DeleteDailyStopSchedule(ctx context.Context, env *config.Env) error {
	region := cmp.Or(strings.TrimSpace(env.Get("AWS_REGION")), "ap-southeast-1")
	name := cmp.Or(strings.TrimSpace(env.Get("AWS_INSTANCE_NAME")), "cloudrig-box")
	schedName := ScheduleName(name)
	_, err := runAWS(ctx, region, "scheduler", "delete-schedule", "--name", schedName)
	if err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "resourcenotfound") {
			return nil
		}
		return err
	}
	return nil
}

// ListDailyStopSchedules returns CloudRig-managed EventBridge Scheduler stop schedules
// in the given AWS region (best-effort; returns nil if Scheduler is unavailable or unauthorized).
func ListDailyStopSchedules(ctx context.Context, region string) []ScheduleInfo {
	raw, err := runAWS(ctx, region, "scheduler", "list-schedules", "--name-prefix", "cloudrig-")
	if err != nil {
		return nil
	}
	var listResp struct {
		Schedules []struct {
			Name  string `json:"Name"`
			State string `json:"State"`
		} `json:"Schedules"`
	}
	if json.Unmarshal(raw, &listResp) != nil || len(listResp.Schedules) == 0 {
		return nil
	}
	out := make([]ScheduleInfo, 0, len(listResp.Schedules))
	for _, s := range listResp.Schedules {
		if s.Name == "" {
			continue
		}
		info := ScheduleInfo{
			Name:   s.Name,
			Region: region,
			State:  s.State,
		}
		if detailRaw, err := runAWS(ctx, region, "scheduler", "get-schedule", "--name", s.Name); err == nil {
			var detail struct {
				ScheduleExpression         string `json:"ScheduleExpression"`
				ScheduleExpressionTimezone string `json:"ScheduleExpressionTimezone"`
				State                      string `json:"State"`
			}
			if json.Unmarshal(detailRaw, &detail) == nil {
				info.Schedule = detail.ScheduleExpression
				info.TimeZone = detail.ScheduleExpressionTimezone
				if detail.State != "" {
					info.State = detail.State
				}
			}
		}
		out = append(out, info)
	}
	return out
}
