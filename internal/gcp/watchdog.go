package gcp

import (
	"cmp"
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/skyzea1/cloudrig-slint/internal/config"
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

type gceResourcePolicyResp struct {
	Name                   string `json:"name"`
	InstanceSchedulePolicy *struct {
		TimeZone       string `json:"timeZone"`
		VMStopSchedule *struct {
			Schedule string `json:"schedule"`
		} `json:"vmStopSchedule"`
	} `json:"instanceSchedulePolicy"`
}

// EnsureDailyStopSchedule creates (or replaces if schedule/timezone drifted) a
// native Google Compute Engine Instance Schedule resource policy that forces a
// daily VM stop on Google's side even if the VM OS hangs or loses network
// connectivity (zero extra cloud cost). It polls regional operations to DONE
// before returning so callers can safely attach the policy immediately.
func (c *Client) EnsureDailyStopSchedule(ctx context.Context, instanceName, cronExpr, timeZone string) (string, error) {
	cronExpr = strings.TrimSpace(cronExpr)
	if cronExpr == "" {
		return "", nil
	}
	if msg := config.ValidateCron(cronExpr); msg != "" {
		return "", fmt.Errorf("invalid daily stop cron %q: %s", cronExpr, msg)
	}
	timeZone = cmp.Or(strings.TrimSpace(timeZone), "UTC")
	if msg := config.ValidateTimezone(timeZone); msg != "" {
		return "", fmt.Errorf("invalid timezone %q: %s", timeZone, msg)
	}
	region := c.EffectiveRegion()
	if region == "" {
		return "", fmt.Errorf("GCP region is required to ensure daily stop schedule")
	}
	policyName := SchedulePolicyName(instanceName)
	getURL, err := c.computeURLWithQuery(url.Values{"fields": {fieldsResourcePolicy}}, "projects", c.Project, "regions", region, "resourcePolicies", policyName)
	if err != nil {
		return "", err
	}
	policyRef := fmt.Sprintf("projects/%s/regions/%s/resourcePolicies/%s", c.Project, region, policyName)

	var existing gceResourcePolicyResp
	_, err = c.doJSON(ctx, http.MethodGet, getURL, nil, &existing)
	if err == nil {
		existingCron := ""
		existingTZ := ""
		if existing.InstanceSchedulePolicy != nil {
			existingTZ = strings.TrimSpace(existing.InstanceSchedulePolicy.TimeZone)
			if existing.InstanceSchedulePolicy.VMStopSchedule != nil {
				existingCron = strings.TrimSpace(existing.InstanceSchedulePolicy.VMStopSchedule.Schedule)
			}
		}
		if existingCron == cronExpr && existingTZ == timeZone {
			return policyRef, nil
		}
		// Existing policy differs in cron or timezone: detach (if attached), delete, and recreate.
		if c.Zone != "" {
			detachURL, err := c.computeURL("projects", c.Project, "zones", c.Zone, "instances", instanceName, "removeResourcePolicies")
			if err != nil {
				return "", err
			}
			var detachOp gceOperation
			if _, dErr := c.doJSON(ctx, http.MethodPost, detachURL, map[string]any{
				"resourcePolicies": []string{policyRef},
			}, &detachOp); dErr == nil && detachOp.Name != "" {
				if err := c.waitOp(ctx, detachOp.Name); err != nil {
					return "", fmt.Errorf("detach outdated schedule policy %s: %w", policyName, err)
				}
			}
		}
		if err := c.DeleteDailyStopSchedule(ctx, instanceName); err != nil {
			return "", fmt.Errorf("replace outdated schedule policy %s: %w", policyName, err)
		}
	} else if !IsNotFound(err) {
		return "", err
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
	createURL, err := c.computeURL("projects", c.Project, "regions", region, "resourcePolicies")
	if err != nil {
		return "", err
	}
	var op gceOperation
	if _, err := c.doJSON(ctx, http.MethodPost, createURL, payload, &op); err != nil {
		return "", err
	}
	if err := c.waitRegionalOp(ctx, region, op.Name); err != nil {
		return "", err
	}
	return policyRef, nil
}

// DeleteDailyStopSchedule removes the daily stop resource policy for an instance.
// Missing policies (404) are treated as already deleted.
func (c *Client) DeleteDailyStopSchedule(ctx context.Context, instanceName string) error {
	region := c.EffectiveRegion()
	if region == "" {
		return fmt.Errorf("GCP region is required to delete daily stop schedule")
	}
	policyName := SchedulePolicyName(instanceName)
	reqURL, err := c.computeURL("projects", c.Project, "regions", region, "resourcePolicies", policyName)
	if err != nil {
		return err
	}
	var op gceOperation
	if _, err := c.doJSON(ctx, http.MethodDelete, reqURL, nil, &op); err != nil {
		if IsNotFound(err) {
			return nil
		}
		return err
	}
	return c.waitRegionalOp(ctx, region, op.Name)
}

// ListResourcePolicies lists GCP Instance Schedule policies in the client's region.
func (c *Client) ListResourcePolicies(ctx context.Context) ([]ScheduleInfo, error) {
	region := c.EffectiveRegion()
	if region == "" {
		return nil, fmt.Errorf("GCP region is required to list resource policies")
	}
	reqURL, err := c.computeURLWithQuery(url.Values{"fields": {fieldsResourcePoliciesList}}, "projects", c.Project, "regions", region, "resourcePolicies")
	if err != nil {
		return nil, err
	}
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
	if _, err := c.doJSON(ctx, http.MethodGet, reqURL, nil, &resp); err != nil {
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
	if err := validateGCPName("instance", instanceName); err != nil {
		return err
	}
	_, found, err := c.resolveInstanceZone(ctx, instanceName)
	if err != nil {
		return err
	}
	if !found {
		return fmt.Errorf("GCP instance %q not found in project %s", instanceName, c.Project)
	}
	policyRef, err := c.EnsureDailyStopSchedule(ctx, instanceName, cronExpr, timeZone)
	if err != nil || policyRef == "" {
		return err
	}
	reqURL, err := c.computeURL("projects", c.Project, "zones", c.Zone, "instances", instanceName, "addResourcePolicies")
	if err != nil {
		return err
	}
	payload := map[string]any{
		"resourcePolicies": []string{policyRef},
	}
	return c.postAndWait(ctx, reqURL, payload, c.waitOp)
}
