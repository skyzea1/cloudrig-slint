package gcp

import (
	"cmp"
	"context"
	"fmt"
	"net/http"
	"net/url"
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

// EnsureDailyStopSchedule creates a native Google Compute Engine Instance
// Schedule resource policy that forces a daily VM stop on Google's side even
// if the VM OS hangs or loses network connectivity (zero extra cloud cost).
func (c *Client) EnsureDailyStopSchedule(ctx context.Context, instanceName, cronExpr, timeZone string) (string, error) {
	if strings.TrimSpace(cronExpr) == "" {
		return "", nil
	}
	timeZone = cmp.Or(strings.TrimSpace(timeZone), "UTC")
	region := c.EffectiveRegion()
	if region == "" {
		return "", fmt.Errorf("GCP region is required to ensure daily stop schedule")
	}
	policyName := SchedulePolicyName(instanceName)
	getURL, err := c.computeURLWithQuery(url.Values{"fields": {fieldsNameOnly}}, "projects", c.Project, "regions", region, "resourcePolicies", policyName)
	if err != nil {
		return "", err
	}
	policyRef := fmt.Sprintf("projects/%s/regions/%s/resourcePolicies/%s", c.Project, region, policyName)

	if _, err := c.doJSON(ctx, http.MethodGet, getURL, nil, nil); err == nil {
		return policyRef, nil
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
	if _, err := c.doJSON(ctx, http.MethodPost, createURL, payload, nil); err != nil {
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
	if _, err := c.doJSON(ctx, http.MethodDelete, reqURL, nil, nil); err != nil {
		if IsNotFound(err) {
			return nil
		}
		return err
	}
	return nil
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
