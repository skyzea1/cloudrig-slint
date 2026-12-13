package gcp

import (
	"cmp"
	"context"
	"fmt"
	"net/http"
	"strings"
)

// ScheduleInfo summarizes an existing GCP Instance Schedule resource policy.
type ScheduleInfo struct {
	Name     string `json:"name"`
	Region   string `json:"region"`
	Schedule string `json:"schedule"`
	TimeZone string `json:"time_zone"`
}

// RegionFromZone extracts the GCP region from a zone (e.g. asia-southeast1-b -> asia-southeast1).
func RegionFromZone(zone string) string {
	idx := strings.LastIndex(zone, "-")
	if idx <= 0 {
		return zone
	}
	return zone[:idx]
}

// SchedulePolicyName returns the GCP Instance Schedule resource policy name.
func SchedulePolicyName(instanceName string) string {
	return instanceName + "-daily-stop"
}

// EnsureDailyStopSchedule creates (or reconciles) a native Google Compute Engine
// Instance Schedule resource policy that forces a daily VM stop on Google's side
// even if the VM OS hangs or loses network connectivity (zero extra cloud cost).
func (c *Client) EnsureDailyStopSchedule(ctx context.Context, instanceName, cronExpr, timeZone string) (string, error) {
	cronExpr = strings.TrimSpace(cronExpr)
	if cronExpr == "" {
		return "", nil
	}
	timeZone = cmp.Or(strings.TrimSpace(timeZone), "UTC")
	region := c.EffectiveRegion()
	policyName := SchedulePolicyName(instanceName)
	policyRef := fmt.Sprintf("projects/%s/regions/%s/resourcePolicies/%s", c.Project, region, policyName)

	getURL := fmt.Sprintf("%s/%s", computeBaseURL, policyRef)
	var existing struct {
		Name                   string `json:"name"`
		InstanceSchedulePolicy *struct {
			TimeZone       string `json:"timeZone"`
			VMStopSchedule *struct {
				Schedule string `json:"schedule"`
			} `json:"vmStopSchedule"`
		} `json:"instanceSchedulePolicy"`
	}
	code, err := c.doJSON(ctx, http.MethodGet, getURL, nil, &existing)
	if err != nil {
		return "", err
	}
	if code == http.StatusOK {
		var existingSchedule, existingTZ string
		if existing.InstanceSchedulePolicy != nil {
			existingTZ = strings.TrimSpace(existing.InstanceSchedulePolicy.TimeZone)
			if existing.InstanceSchedulePolicy.VMStopSchedule != nil {
				existingSchedule = strings.TrimSpace(existing.InstanceSchedulePolicy.VMStopSchedule.Schedule)
			}
		}
		if existingSchedule == cronExpr && existingTZ == timeZone {
			return policyRef, nil
		}
		if err := c.detachDailyStopSchedule(ctx, instanceName, policyRef); err != nil {
			return "", fmt.Errorf("detach drifted daily stop schedule: %w", err)
		}
		if err := c.DeleteDailyStopSchedule(ctx, instanceName); err != nil {
			return "", fmt.Errorf("delete drifted daily stop schedule: %w", err)
		}
	}

	payload := map[string]any{
		"name":        policyName,
		"description": "CloudRig cloud-side daily auto-stop watchdog",
		"instanceSchedulePolicy": map[string]any{
			"vmStopSchedule": map[string]string{
				"schedule": cronExpr,
			},
			"timeZone": timeZone,
		},
	}
	createURL := fmt.Sprintf("%s/projects/%s/regions/%s/resourcePolicies", computeBaseURL, c.Project, region)
	var op gceOperation
	if _, err := c.doJSON(ctx, http.MethodPost, createURL, payload, &op); err != nil {
		return "", err
	}
	if err := c.waitRegionalOp(ctx, op.Name); err != nil {
		return "", err
	}
	return policyRef, nil
}

func (c *Client) detachDailyStopSchedule(ctx context.Context, instanceName, policyRef string) error {
	if strings.TrimSpace(c.Zone) == "" || strings.TrimSpace(instanceName) == "" {
		return nil
	}
	url := fmt.Sprintf("%s/projects/%s/zones/%s/instances/%s/removeResourcePolicies", computeBaseURL, c.Project, c.Zone, instanceName)
	payload := map[string]any{
		"resourcePolicies": []string{policyRef},
	}
	var op gceOperation
	code, err := c.doJSON(ctx, http.MethodPost, url, payload, &op)
	if err != nil {
		return err
	}
	if code == http.StatusNotFound || op.Name == "" {
		return nil
	}
	return c.waitOp(ctx, op.Name)
}

// DeleteDailyStopSchedule removes the daily stop resource policy for an instance.
// Missing policies (404) are treated as already deleted.
func (c *Client) DeleteDailyStopSchedule(ctx context.Context, instanceName string) error {
	region := c.EffectiveRegion()
	policyName := SchedulePolicyName(instanceName)
	url := fmt.Sprintf("%s/projects/%s/regions/%s/resourcePolicies/%s", computeBaseURL, c.Project, region, policyName)
	var op gceOperation
	code, err := c.doJSON(ctx, http.MethodDelete, url, nil, &op)
	if err != nil {
		return err
	}
	if code == http.StatusNotFound || op.Name == "" {
		return nil
	}
	return c.waitRegionalOp(ctx, op.Name)
}

// ListResourcePolicies lists GCP Instance Schedule policies in the client's region.
func (c *Client) ListResourcePolicies(ctx context.Context) ([]ScheduleInfo, error) {
	region := c.EffectiveRegion()
	url := fmt.Sprintf("%s/projects/%s/regions/%s/resourcePolicies", computeBaseURL, c.Project, region)
	var resp struct {
		Items []struct {
			Name                   string `json:"name"`
			InstanceSchedulePolicy *struct {
				TimeZone       string `json:"timeZone"`
				VMStopSchedule *struct {
					Schedule string `json:"schedule"`
				} `json:"vmStopSchedule"`
			} `json:"instanceSchedulePolicy"`
		} `json:"items"`
	}
	if _, err := c.doJSON(ctx, http.MethodGet, url, nil, &resp); err != nil {
		return nil, err
	}
	out := make([]ScheduleInfo, 0, len(resp.Items))
	for _, it := range resp.Items {
		sched := ""
		tz := ""
		if it.InstanceSchedulePolicy != nil {
			tz = it.InstanceSchedulePolicy.TimeZone
			if it.InstanceSchedulePolicy.VMStopSchedule != nil {
				sched = it.InstanceSchedulePolicy.VMStopSchedule.Schedule
			}
		}
		out = append(out, ScheduleInfo{
			Name:     it.Name,
			Region:   region,
			Schedule: sched,
			TimeZone: tz,
		})
	}
	return out, nil
}

// AttachDailyStopSchedule attaches the cloud-side daily stop schedule to an existing VM.
func (c *Client) AttachDailyStopSchedule(ctx context.Context, instanceName, cronExpr, timeZone string) error {
	cronExpr = strings.TrimSpace(cronExpr)
	if cronExpr == "" {
		return fmt.Errorf("GCP_DAILY_STOP_CRON is empty; set a valid cron expression (e.g. '0 4 * * *') before arming the daily stop schedule")
	}
	policyRef, err := c.EnsureDailyStopSchedule(ctx, instanceName, cronExpr, timeZone)
	if err != nil {
		return err
	}
	url := fmt.Sprintf("%s/projects/%s/zones/%s/instances/%s/addResourcePolicies", computeBaseURL, c.Project, c.Zone, instanceName)
	payload := map[string]any{
		"resourcePolicies": []string{policyRef},
	}
	var op gceOperation
	if _, err := c.doJSON(ctx, http.MethodPost, url, payload, &op); err != nil {
		return err
	}
	return c.waitOp(ctx, op.Name)
}
